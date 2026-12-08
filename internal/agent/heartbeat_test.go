package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDetectArchFrom(t *testing.T) {
	tests := []struct {
		name          string
		writeArchFile bool
		archFileBody  string
		openwrtBody   string
		writeOpenwrt  bool
		want          string
	}{
		{
			name:          "arch file in creds dir wins over openwrt_release",
			writeArchFile: true,
			archFileBody:  "aarch64_cortex-a53\n",
			writeOpenwrt:  true,
			openwrtBody:   "DISTRIB_ARCH='mipsel_24kc'\n",
			want:          "aarch64_cortex-a53",
		},
		{
			name:         "DISTRIB_ARCH parsed from openwrt_release",
			writeOpenwrt: true,
			openwrtBody:  "DISTRIB_ID='OpenWrt'\nDISTRIB_ARCH='mipsel_24kc'\n",
			want:         "mipsel_24kc",
		},
		{
			name:         "DISTRIB_ARCH without quotes",
			writeOpenwrt: true,
			openwrtBody:  "DISTRIB_ARCH=mipsle\n",
			want:         "mipsle",
		},
		{
			name: "neither source present falls back to GOARCH",
			want: runtime.GOARCH,
		},
		{
			name:          "empty arch file falls through to openwrt_release",
			writeArchFile: true,
			archFileBody:  "\n",
			writeOpenwrt:  true,
			openwrtBody:   "DISTRIB_ARCH='arm_cortex-a7'\n",
			want:          "arm_cortex-a7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.writeArchFile {
				if err := os.WriteFile(filepath.Join(dir, "arch"), []byte(tt.archFileBody), 0644); err != nil {
					t.Fatalf("write arch fixture: %v", err)
				}
			}
			openwrtPath := filepath.Join(dir, "openwrt_release")
			if tt.writeOpenwrt {
				if err := os.WriteFile(openwrtPath, []byte(tt.openwrtBody), 0644); err != nil {
					t.Fatalf("write openwrt_release fixture: %v", err)
				}
			}

			got := detectArchFrom(dir, openwrtPath)
			if got != tt.want {
				t.Errorf("detectArchFrom() = %q, want %q", got, tt.want)
			}
		})
	}
}
