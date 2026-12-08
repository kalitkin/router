package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/kalitkin/router/internal/api"
)

const (
	pingInterval        = 45 * time.Second
	pingRetryDelay      = 10 * time.Second
	circuitThreshold    = 7
	circuitCooldown     = 5 * time.Minute
	pingRefreshInterval = 3 * time.Minute // how often to re-test all server pings
)

func (a *Agent) heartbeatLoop(ctx context.Context, configCh chan<- string, cmdCh chan<- *Command) {
	consecutiveFails := 0
	circuitOpen := false
	circuitOpenSince := time.Time{}

	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()

	a.doHeartbeat(ctx, &consecutiveFails, &circuitOpen, &circuitOpenSince, configCh, cmdCh)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.doHeartbeat(ctx, &consecutiveFails, &circuitOpen, &circuitOpenSince, configCh, cmdCh)
		}
	}
}

func (a *Agent) doHeartbeat(
	ctx context.Context,
	consecutiveFails *int,
	circuitOpen *bool,
	circuitOpenSince *time.Time,
	configCh chan<- string,
	cmdCh chan<- *Command,
) {
	if *circuitOpen {
		if time.Since(*circuitOpenSince) < circuitCooldown {
			return
		}
		a.log.Println("heartbeat: circuit probing server")
	}

	// Collect current state to report.
	currentServer, _ := a.sb.CurrentServer()

	// Refresh server pings every pingRefreshInterval; send cached value otherwise.
	a.mu.Lock()
	needPingRefresh := time.Since(a.lastPingAt) >= pingRefreshInterval
	a.mu.Unlock()

	if needPingRefresh {
		if raw, err := a.sb.ListServersWithDelay(); err == nil {
			pings := make([]api.ServerInfo, len(raw))
			for i, s := range raw {
				pings[i] = api.ServerInfo{Name: s.Name, PingMS: s.PingMS}
			}
			a.mu.Lock()
			a.lastPings = pings
			a.lastPingAt = time.Now()
			a.mu.Unlock()
		}
	}

	a.mu.Lock()
	availableServers := a.lastPings
	cmdResult := a.lastCmdResult
	a.lastCmdResult = nil        // clear — will be sent this heartbeat
	connectOK := a.lastConnectOK // HEALTH-01: nil until first L3 test
	connRTTMs := a.lastConnRTTMs // HEALTH-01: latest RTT from L3 test
	a.mu.Unlock()

	req := api.HeartbeatReq{
		IP:                localIP(),
		FirmwareVersion:   a.cfg.Firmware,
		AgentVersion:      a.cfg.Version,
		Arch:              detectArch(a.cfg.Dir),
		OTAAppliedVersion: readAppliedOTAVersion(a.cfg.Dir),
		EngineRunning:     a.sb.IsRunning(),
		ActiveProfile:     a.activeProfileID(),
		Profiles:          a.profileInfos(),
		CurrentServer:     currentServer,
		AvailableServers:  availableServers,
		CommandResult:     toAPIResult(cmdResult),
		SingboxRSSKB:      singboxRSSKB(),
		ConntrackCount:    conntrackCount(),
		UptimeSec:         int64(time.Since(a.startedAt).Seconds()),
		ConnectOK:         connectOK,
		ConnRTTMs:         connRTTMs,
	}

	resp, err := a.api.Heartbeat(ctx, req)
	if err != nil {
		*consecutiveFails++
		if *consecutiveFails <= 5 {
			a.log.Printf("heartbeat fail #%d: %v", *consecutiveFails, err)
		}
		if *consecutiveFails >= circuitThreshold && !*circuitOpen {
			*circuitOpen = true
			*circuitOpenSince = time.Now()
			a.log.Printf("heartbeat: circuit OPEN after %d failures", *consecutiveFails)
		}
		// Put result back — do not lose it on transient failure.
		if cmdResult != nil {
			a.mu.Lock()
			if a.lastCmdResult == nil {
				a.lastCmdResult = cmdResult
			}
			a.mu.Unlock()
		}
		return
	}

	if *consecutiveFails > 0 {
		a.log.Printf("heartbeat: recovered after %d failures", *consecutiveFails)
	}
	*consecutiveFails = 0
	if *circuitOpen {
		*circuitOpen = false
		a.log.Println("heartbeat: circuit CLOSED")
	}

	if resp.Status == "DENY" {
		a.log.Println("heartbeat: device DENIED by server")
		return
	}

	// A real, accepted heartbeat proves this binary can run: load creds, dial
	// TLS, authenticate. confirmPendingUpdate watches this counter after an
	// OTA re-exec instead of a channel, so it works across arbitrarily many
	// update cycles without needing to recreate anything.
	a.mu.Lock()
	a.heartbeatOKCount++
	a.mu.Unlock()

	// New config from server -> signal reconcile only when URL changed.
	// Same URL means server has not rotated the subscription — skip the HTTP
	// fetch. The 5-min reconcile ticker still catches any content changes.
	if resp.Config != "" {
		a.mu.Lock()
		urlChanged := resp.Config != a.lastConfigURL
		if urlChanged {
			a.lastConfigURL = resp.Config
		}
		a.mu.Unlock()

		if urlChanged {
			select {
			case configCh <- resp.Config:
			default:
			}
		}
	}

	// Incoming command -> dispatch to commandLoop (dedup by ID).
	// lastCmdID is written only after successful enqueue so that a full channel
	// does not permanently suppress the command on the next heartbeat.
	if resp.Command != nil {
		a.mu.Lock()
		alreadyRan := a.lastCmdID == resp.Command.ID
		a.mu.Unlock()

		if !alreadyRan {
			cmd := fromAPICommand(resp.Command)
			select {
			case cmdCh <- cmd:
				a.mu.Lock()
				a.lastCmdID = resp.Command.ID
				a.mu.Unlock()
			default:
				a.log.Printf("heartbeat: command queue full, will retry next beat %s", cmd.ID)
			}
		}
	}

	if resp.UpdateAvailable {
		a.maybeStartUpdate(resp)
	}
}

// ── metrics helpers ────────────────────────────────────────────────────────────

// detectArch returns the architecture name used in OTA/CDN paths
// (e.g. "mipsel_24kc", "aarch64_cortex-a53"): 1) the <dir>/arch file written
// by installers, 2) DISTRIB_ARCH from /etc/openwrt_release, 3) runtime.GOARCH
// as a last resort (closer to the generic CDN aliases like "arm64"/"mipsle").
func detectArch(dir string) string {
	return detectArchFrom(dir, "/etc/openwrt_release")
}

func detectArchFrom(dir, openwrtReleasePath string) string {
	if data, err := os.ReadFile(filepath.Join(dir, "arch")); err == nil {
		if v := strings.TrimSpace(string(data)); v != "" {
			return v
		}
	}
	if data, err := os.ReadFile(openwrtReleasePath); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "DISTRIB_ARCH=") {
				v := strings.Trim(strings.TrimPrefix(line, "DISTRIB_ARCH="), "'\" \t\r")
				if v != "" {
					return v
				}
			}
		}
	}
	return runtime.GOARCH
}

// singboxRSSKB returns VmRSS of the sing-box process in kB (0 if not found).
func singboxRSSKB() int64 {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || len(name) == 0 || name[0] < '1' || name[0] > '9' {
			continue
		}
		comm, _ := os.ReadFile("/proc/" + name + "/comm")
		if strings.TrimSpace(string(comm)) != "sing-box" {
			continue
		}
		status, _ := os.ReadFile("/proc/" + name + "/status")
		for _, line := range strings.Split(string(status), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					n, _ := strconv.ParseInt(fields[1], 10, 64)
					return n
				}
			}
		}
	}
	return 0
}

// conntrackCount returns the current nf_conntrack entry count (0 if unavailable).
func conntrackCount() int {
	data, err := os.ReadFile("/proc/sys/net/netfilter/nf_conntrack_count")
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return n
}

// ── type converters (api <-> agent) ─────────────────────────────────────────────

func toAPIResult(r *CommandResult) *api.CommandResult {
	if r == nil {
		return nil
	}
	return &api.CommandResult{
		ID:      r.ID,
		Success: r.Success,
		Output:  r.Output,
		Error:   r.Error,
	}
}

func fromAPICommand(c *api.Command) *Command {
	return &Command{
		ID:        c.ID,
		Type:      c.Type,
		Params:    c.Params,
		ExpiresAt: c.ExpiresAt,
	}
}
