package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/kalitkin/router/internal/agent"
)

const (
	defaultDir     = "/etc/vpn"
	keeneticDir    = "/opt/etc/vpn"
	keeneticNDMDir = "/opt/etc/ndm"
)

// defaultBaseURL is the control-plane endpoint vpnd talks to when neither
// -base-url nor the VPND_BASE_URL env var is set. It is a var (not a const)
// so self-hosters can bake in their own deployment at build time:
//
//	go build -ldflags "-X main.defaultBaseURL=https://your-server.example" ./cmd/vpnd
var defaultBaseURL = "https://self-music.online"

// version is set at build time via -ldflags "-X main.version=..." (see build.sh).
// It is purely informational (reported to the server, and printed by -version
// for the OTA smoke test) — the update-skip/confirm logic never compares it
// against the server's own update_version string, since the two are not
// guaranteed to share a format.
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "profile" {
		os.Exit(runProfileCLI(os.Args[2:]))
	}

	dir := flag.String("dir", "", "credentials directory (auto-detected when empty: "+defaultDir+" on OpenWrt, "+keeneticDir+" on Keenetic)")
	baseURLFlag := flag.String("base-url", "", "control plane base URL (overrides VPND_BASE_URL env and the built-in default)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	if *dir == "" {
		*dir = detectDir()
	}

	creds, standalone, err := loadCreds(*dir)
	if err != nil {
		log.Fatalf("vpnd: %v", err)
	}

	mode := "managed"
	if standalone {
		mode = "standalone"
	}

	cfg := agent.Config{
		Dir:      *dir,
		Token:    creds.token,
		DeviceID: creds.deviceID,
		MAC:      creds.mac,
		Firmware: firmware(),
		BaseURL:  resolveBaseURL(*baseURLFlag, os.Getenv("VPND_BASE_URL"), defaultBaseURL),
		Version:  version,
		Mode:     mode,
	}

	agent.New(cfg).Run()
}

type creds struct {
	token    string
	deviceID string
	mac      string
}

// loadCreds reads device credentials from dir. A missing/empty token means
// Standalone mode (BackDoor Brief §3.2): vpnd then runs purely on local
// profiles imported onto the device and needs no Control Plane credentials
// at all. Returns (creds, standalone, error).
func loadCreds(dir string) (creds, bool, error) {
	token, _ := readFile(dir, "token")
	deviceID, _ := readFile(dir, "device_id")
	mac, _ := readFile(dir, "mac")

	if mac == "" {
		mac = detectMAC()
	}
	c := creds{token: token, deviceID: deviceID, mac: mac}
	return c, token == "", nil
}

func readFile(dir, name string) (string, error) {
	data, err := os.ReadFile(dir + "/" + name)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

var candidateIfaces = []string{"br-lan", "br0", "Bridge0", "eth0", "wan"}

func detectMAC() string {
	return detectMACFrom("/sys/class/net", candidateIfaces)
}

func detectMACFrom(sysClassNet string, ifaces []string) string {
	for _, iface := range ifaces {
		data, err := os.ReadFile(sysClassNet + "/" + iface + "/address")
		if err != nil {
			continue
		}
		mac := strings.TrimSpace(string(data))
		if mac != "" && mac != "00:00:00:00:00:00" {
			return mac
		}
	}
	return ""
}

const (
	openwrtReleasePath  = "/etc/openwrt_release"
	keeneticReleasePath = "/proc/sys/keenetic/release"
)

// detectDir returns the credentials directory for the platform vpnd is
// running on: Keenetic/Entware when its release file or NDM directory is
// present, OpenWrt (defaultDir) otherwise. Init scripts may still override
// it explicitly with -dir.
func detectDir() string {
	return detectDirFrom(keeneticReleasePath, keeneticNDMDir)
}

func detectDirFrom(keeneticReleasePath, keeneticNDMPath string) string {
	if _, err := os.Stat(keeneticReleasePath); err == nil {
		return keeneticDir
	}
	if st, err := os.Stat(keeneticNDMPath); err == nil && st.IsDir() {
		return keeneticDir
	}
	return defaultDir
}

// resolveBaseURL picks the control-plane base URL: explicit -base-url flag
// wins, then the VPND_BASE_URL env var, then the built-in default. Any
// trailing slashes are trimmed so callers can append paths directly.
func resolveBaseURL(flagVal, envVal, defVal string) string {
	v := flagVal
	if v == "" {
		v = envVal
	}
	if v == "" {
		v = defVal
	}
	return strings.TrimRight(v, "/")
}

// firmware returns the router's firmware version string, or "" if neither
// platform's version source is present.
func firmware() string {
	return firmwareFrom(openwrtReleasePath, keeneticReleasePath)
}

func firmwareFrom(openwrtPath, keeneticPath string) string {
	if v := openwrtRelease(openwrtPath); v != "" {
		return v
	}
	return keeneticRelease(keeneticPath)
}

// openwrtRelease parses DISTRIB_RELEASE out of /etc/openwrt_release.
func openwrtRelease(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "DISTRIB_RELEASE=") {
			return strings.Trim(strings.TrimPrefix(line, "DISTRIB_RELEASE="), "'\"")
		}
	}
	return ""
}

// keeneticRelease reads KeeneticOS's version from /proc/sys/keenetic/release.
// This needs no admin credentials, unlike the RCI HTTP API — vpnd is never
// provisioned with the router's admin password.
func keeneticRelease(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
