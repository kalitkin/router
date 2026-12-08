package agent

import (
	"context"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/kalitkin/router/internal/api"
	"github.com/kalitkin/router/internal/profile"
	"github.com/kalitkin/router/internal/singbox"
)

const (
	reconcileInterval = 5 * time.Minute
	healEvery         = 4
	// L2 health check: restart sing-box only after this many consecutive
	// Clash API failures. A single slow response under swap pressure is not
	// a reason to kill the process (rule_sets would have to reload into RAM).
	l2RestartThreshold = 3
	maxRollbacks       = 3
	rollbackWindow     = 10 * time.Minute
	safeModeWait       = 1 * time.Hour
)

type Config struct {
	Dir      string
	Token    string
	DeviceID string
	MAC      string
	Firmware string
	BaseURL  string
	Version  string // vpnd's own build version, informational (see ota.go)
	// Mode: "managed" (Control Plane heartbeat/commands/OTA) or
	// "standalone" (local profiles only, no cloud credentials — Brief §3.2).
	// Empty means managed, preserving pre-standalone behavior.
	Mode string
}

type Agent struct {
	cfg Config
	api *api.Client
	sb  *singbox.Manager
	log *log.Logger

	// reconcile state
	mu            sync.Mutex
	appliedHash   string
	rollbackCount int
	rollbackSince time.Time
	safeMode      bool
	safeModeUntil time.Time

	// health state
	l2FailCount int
	l3FailCount int
	// HEALTH-01: cached L3 connectivity result reported in heartbeat.
	// nil = not yet tested (omitted from JSON payload).
	lastConnectOK *bool
	lastConnRTTMs int

	// memwatch state
	singboxStartedAt time.Time // updated after every sing-box restart
	lastMemRestart   time.Time // cooldown: memwatch wont restart more often than memWatchCooldown

	// command state
	lastCmdID     string         // dedup: skip already-executed commands
	lastCmdResult *CommandResult // reported on next heartbeat

	// heartbeat state
	lastConfigURL string    // TASK-03: skip reconcile when URL unchanged
	startedAt     time.Time // for UptimeSec in heartbeat

	// server ping cache (TASK-02): refreshed every pingRefreshInterval
	lastPings  []api.ServerInfo
	lastPingAt time.Time

	// ota state (see ota.go)
	otaInProgress    bool
	otaLastVersion   string // server's update_version we last attempted (dedup key)
	otaLastAttempt   time.Time
	heartbeatOKCount int // incremented on every successful heartbeat; used by confirmPendingUpdate to detect the new binary is alive without a channel-lifecycle dance

	// inter-loop signalling
	forceReconcile chan struct{}

	// standalone profile store (local profiles; unused in managed mode
	// beyond the store existing on disk)
	store     *profile.Store
	lifecycle *profile.Lifecycle
}

func New(cfg Config) *Agent {
	a := &Agent{
		cfg:            cfg,
		sb:             singbox.NewManager(cfg.Dir),
		log:            log.New(os.Stderr, "[vpnd] ", log.LstdFlags),
		forceReconcile: make(chan struct{}, 1),
		startedAt:      time.Now(),
		store:          profile.NewStore(cfg.Dir),
	}
	a.lifecycle = &profile.Lifecycle{Store: a.store}
	if cfg.Mode != "standalone" {
		a.api = api.NewClient(cfg.BaseURL, cfg.Token)
	}
	return a
}

// Run starts all loops and blocks until SIGINT/SIGTERM.
func (a *Agent) Run() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	// configCh: heartbeat -> reconcile (new sub_link)
	configCh := make(chan string, 1)
	// cmdCh: heartbeat -> commandLoop (buffer 1: one command in-flight at a time,
	// matching the single Command field in HeartbeatResp)
	cmdCh := make(chan *Command, 1)

	// Approximate sing-box start time for the uptime-based scheduled restart.
	// Will be corrected to an exact timestamp on the first restart.
	if a.sb.IsRunning() {
		a.singboxStartedAt = time.Now()
	}

	var wg sync.WaitGroup

	var loops []func()
	if a.cfg.Mode == "standalone" {
		loops = []func(){
			func() { a.standaloneReconcileLoop(ctx) },
			func() { a.healthLoop(ctx) },
			func() { a.memWatchLoop(ctx) },
		}
	} else {
		loops = []func(){
			func() { a.heartbeatLoop(ctx, configCh, cmdCh) },
			func() { a.reconcileLoop(ctx, configCh) },
			func() { a.healthLoop(ctx) },
			func() { a.commandLoop(ctx, cmdCh) },
			func() { a.memWatchLoop(ctx) },
		}
	}
	for _, fn := range loops {
		wg.Add(1)
		go func(f func()) {
			defer wg.Done()
			f()
		}(fn)
	}

	if a.cfg.Mode != "standalone" {
		a.confirmPendingUpdate()
	}

	a.log.Printf("started: mode=%s device=%s mac=%s version=%s", a.mode(), a.cfg.DeviceID, a.cfg.MAC, a.cfg.Version)

	<-sig
	a.log.Println("shutting down")
	cancel()
	wg.Wait()
}

// noteRestart records that sing-box was just (re)started.
// Call after every successful Restart() to keep memwatch uptime tracking accurate.
func (a *Agent) noteRestart() {
	now := time.Now()
	a.mu.Lock()
	a.singboxStartedAt = now
	a.l2FailCount = 0
	a.l3FailCount = 0
	a.mu.Unlock()
}

// localIP returns the first non-loopback IPv4 on known interfaces.
func localIP() string {
	for _, name := range []string{"br-lan", "br0", "Bridge0", "eth0", "wan"} {
		iface, err := net.InterfaceByName(name)
		if err != nil {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() {
				return ip4.String()
			}
		}
	}
	return ""
}
