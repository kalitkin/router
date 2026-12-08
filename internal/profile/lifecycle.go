package profile

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Lifecycle ties together parsing, sing-box validation and the profile
// store. Importing never applies a config by itself — activation is the
// agent's job (it polls the store, backs up, applies and rolls back on
// failure). Import only guarantees: parsed, validated, stored.
type Lifecycle struct {
	Store *Store

	// BinaryPath is an explicit sing-box binary for `check`. Empty means
	// auto-discover from the credentials-dir layout / PATH.
	BinaryPath string
	// SkipCheck bypasses sing-box validation entirely (tests, emergencies).
	SkipCheck bool
	// ValidateFunc overrides validation (tests). Receives a temp config path.
	ValidateFunc func(configPath string) error
	// FetchFunc overrides URL fetching (tests). Nil means FetchURL.
	FetchFunc func(ctx context.Context, rawURL string) ([]byte, error)
}

func (lc *Lifecycle) fetch(ctx context.Context, rawURL string) ([]byte, error) {
	if lc.FetchFunc != nil {
		return lc.FetchFunc(ctx, rawURL)
	}
	return FetchURL(ctx, rawURL)
}

// ImportData parses raw source bytes (file content), validates the
// normalized config with the on-device sing-box, and stores the profile.
// sourceURL is "" for file imports.
func (lc *Lifecycle) ImportData(data []byte, sourceURL, name string) (Meta, error) {
	domains, ips := lc.bypassLists()
	res, err := ParseBytesWithBypass(data, domains, ips)
	if err != nil {
		return Meta{}, err
	}
	if err := lc.ValidateConfig(res.Config); err != nil {
		return Meta{}, fmt.Errorf("validation failed: %w", err)
	}

	resolvedName := name
	if resolvedName == "" {
		resolvedName = res.Name
	}
	if resolvedName == "" {
		resolvedName = "profile"
	}
	fromURL := sourceURL != ""
	meta := Meta{
		ID:            MakeID(resolvedName, HashBytes(data)),
		Name:          resolvedName,
		SourceType:    sourceTypeFor(res.Parser, res.WasBase64, fromURL),
		RawHash:       HashBytes(data),
		ConfigHash:    HashBytes(res.Config),
		Parser:        res.Parser,
		State:         StateValidated,
		OutboundCount: res.Outbounds,
		Warnings:      res.Warnings,
	}
	if fromURL {
		now := time.Now()
		meta.LastFetchAt = &now
	}
	if err := lc.Store.Save(meta, data, res.Config, sourceURL); err != nil {
		return Meta{}, err
	}
	got, _, err := lc.Store.Get(meta.ID)
	if err != nil {
		return Meta{}, err
	}
	return got, nil
}

// ImportURL fetches a subscription from rawURL and imports it as a URL
// profile (refreshable later via Refresh).
func (lc *Lifecycle) ImportURL(ctx context.Context, rawURL, name string) (Meta, error) {
	data, err := lc.fetch(ctx, rawURL)
	if err != nil {
		return Meta{}, err
	}
	return lc.ImportData(data, rawURL, name)
}

// Refresh re-fetches a URL profile's source. Returns unchanged=true when
// the fetched body is identical to what is stored. On validation failure
// the previously stored config is kept untouched and the profile is marked
// failed with the error recorded.
func (lc *Lifecycle) Refresh(ctx context.Context, id string) (bool, error) {
	meta, _, err := lc.Store.Get(id)
	if err != nil {
		return false, err
	}
	srcURL, err := lc.Store.SourceURL(id)
	if err != nil {
		return false, err
	}
	if srcURL == "" {
		return false, fmt.Errorf("profile %q has no URL source (file import)", id)
	}

	data, err := lc.fetch(ctx, srcURL)
	if err != nil {
		return false, err
	}
	if HashBytes(data) == meta.RawHash {
		if err := lc.touchFetch(id); err != nil {
			return false, err
		}
		return true, nil
	}

	domains, ips := lc.bypassLists()
	res, err := ParseBytesWithBypass(data, domains, ips)
	if err != nil {
		_ = lc.Store.SetState(id, StateFailed, err.Error())
		return false, err
	}
	if err := lc.ValidateConfig(res.Config); err != nil {
		_ = lc.Store.SetState(id, StateFailed, fmt.Sprintf("validation failed: %v", err))
		return false, fmt.Errorf("validation failed: %w", err)
	}

	now := time.Now()
	meta.RawHash = HashBytes(data)
	meta.ConfigHash = HashBytes(res.Config)
	meta.Parser = res.Parser
	meta.SourceType = sourceTypeFor(res.Parser, res.WasBase64, true)
	meta.OutboundCount = res.Outbounds
	meta.Warnings = res.Warnings
	meta.State = StateValidated
	meta.LastError = ""
	meta.LastFetchAt = &now
	if err := lc.Store.Save(meta, data, res.Config, srcURL); err != nil {
		return false, err
	}
	return false, nil
}

func (lc *Lifecycle) touchFetch(id string) error {
	m, err := lc.Store.readMeta(id)
	if err != nil {
		return err
	}
	now := time.Now()
	m.LastFetchAt = &now
	m.UpdatedAt = now
	return lc.Store.writeMeta(m)
}

// ValidateConfig runs `sing-box check` (same core that will run the config)
// against a candidate config written to a temp file.
func (lc *Lifecycle) ValidateConfig(config []byte) error {
	if lc.SkipCheck {
		return nil
	}
	tmp, err := os.CreateTemp("", "vpnd-check-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(config); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()

	if lc.ValidateFunc != nil {
		return lc.ValidateFunc(tmp.Name())
	}

	bin := lc.BinaryPath
	if bin == "" {
		bin = DiscoverSingBoxBinary(lc.Store.baseDir)
	}
	if bin == "" {
		return fmt.Errorf("sing-box binary not found (install sing-box next to vpnd, or pass SkipCheck)")
	}
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("sing-box binary %q not found: %w", bin, err)
	}
	return CheckWithBinary(bin, tmp.Name())
}

// CheckWithBinary runs `sing-box check -c <path>` with a timeout and
// returns a truncated, log-safe error on failure.
func CheckWithBinary(binary, configPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "check", "-c", configPath)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("sing-box check timed out after 15s")
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 500 {
			msg = msg[:500] + "…"
		}
		return fmt.Errorf("sing-box check failed: %v: %s", err, msg)
	}
	return nil
}

// DiscoverSingBoxBinary finds the sing-box binary for a credentials dir
// layout: <etc>/../usr/bin/sing-box covers both OpenWrt (/etc/vpn ->
// /usr/bin/sing-box) and Keenetic (/opt/etc/vpn -> /opt/usr/bin/sing-box).
// Falls back to well-known absolute paths and finally PATH.
func DiscoverSingBoxBinary(baseDir string) string {
	etcDir := filepath.Dir(baseDir)
	candidates := []string{
		filepath.Join(etcDir, "..", "usr", "bin", "sing-box"),
		"/usr/bin/sing-box",
		"/opt/usr/bin/sing-box",
		filepath.Join(etcDir, "usr", "bin", "sing-box"),
		"/tmp/sing-box",
	}
	for _, c := range candidates {
		if isExecutableFile(c) {
			return filepath.Clean(c)
		}
	}
	if p, err := exec.LookPath("sing-box"); err == nil {
		return p
	}
	return ""
}

func isExecutableFile(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return st.Mode().Perm()&0o111 != 0
}

// bypassLists merges built-in defaults with on-device bypass files
// (<baseDir>/bypass_domains.txt, bypass_ips.txt) when present.
func (lc *Lifecycle) bypassLists() ([]string, []string) {
	domains := append([]string{}, DefaultBypassDomains...)
	ips := append([]string{}, DefaultBypassIPs...)
	domains = appendUniqueLines(domains, lc.Store.baseDir, "bypass_domains.txt")
	ips = appendUniqueLines(ips, lc.Store.baseDir, "bypass_ips.txt")
	return domains, ips
}

func appendUniqueLines(dst []string, dir, name string) []string {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return dst
	}
	seen := map[string]bool{}
	for _, d := range dst {
		seen[d] = true
	}
	for _, line := range strings.Split(string(data), "\n") {
		v := strings.TrimSpace(line)
		if v == "" || strings.HasPrefix(v, "#") || seen[v] {
			continue
		}
		seen[v] = true
		dst = append(dst, v)
	}
	return dst
}

func sourceTypeFor(parser string, wasBase64, fromURL bool) string {
	if wasBase64 {
		if fromURL {
			return "subscription_url"
		}
		return "subscription_file"
	}
	if parser == ParserSingBoxJSON {
		if fromURL {
			return "singbox_json_url"
		}
		return "singbox_json_file"
	}
	if fromURL {
		return "uri_url"
	}
	return "uri_file"
}

// MakeID builds a stable profile id from a display name and raw hash:
// re-importing identical content maps to the same id (idempotent import).
func MakeID(name, rawHash string) string {
	slug := slugify(name)
	if slug == "" {
		slug = "profile"
	}
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	suffix := rawHash
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	id := slug + "-" + suffix
	if !ValidID(id) {
		return "profile-" + suffix
	}
	return id
}

func slugify(s string) string {
	var b strings.Builder
	lastDash := true // trim leading dashes
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.TrimRight(b.String(), "-")
}
