package profile

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSingBoxCheckIntegration validates that configs produced by the
// importer pass the real `sing-box check` of the core that would run them.
// Gated by VPND_TEST_SINGBOX=<path to sing-box binary>; skipped otherwise
// (CI runners don't ship sing-box).
func TestSingBoxCheckIntegration(t *testing.T) {
	bin := os.Getenv("VPND_TEST_SINGBOX")
	if bin == "" {
		t.Skip("VPND_TEST_SINGBOX not set")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("VPND_TEST_SINGBOX=%q: %v", bin, err)
	}

	cases := map[string][]byte{
		"singbox-json passthrough": []byte(minimalSingBoxJSON),
		"vless reality uri":        []byte("vless://11111111-2222-3333-4444-555555555555@de.example.com:443?security=reality&encryption=none&pbk=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&fp=chrome&sni=www.example.com&sid=ab12&flow=xtls-rprx-vision&type=tcp#DE"),
		"vless ws uri":             []byte("vless://11111111-2222-3333-4444-555555555555@ws.example.com:443?security=tls&type=ws&path=%2Fws&host=cdn.example.com#WS"),
		"hysteria2 uri":            []byte("hysteria2://hypass@hy.example.com:443?insecure=1&sni=hy.example.com&obfs=salamander&obfs-password=obfspw#Hy2"),
		"trojan uri":               []byte("trojan://s3cret@tr.example.com:443?sni=tr.example.com#Trojan"),
		"shadowsocks uri":          []byte("ss://" + ssCredsB64() + "@ss.example.com:8388#SS"),
	}

	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := ParseBytes(data)
			if err != nil {
				t.Fatalf("ParseBytes: %v", err)
			}
			dir := t.TempDir()
			p := filepath.Join(dir, "config.json")
			if err := os.WriteFile(p, res.Config, 0600); err != nil {
				t.Fatal(err)
			}
			if err := CheckWithBinary(bin, p); err != nil {
				t.Errorf("sing-box check failed: %v\nconfig:\n%s", err, res.Config)
			}
		})
	}
}

func ssCredsB64() string {
	// aes-256-gcm:secretpass (raw URL-safe base64, no padding)
	return "YWVzLTI1Ni1nY206c2VjcmV0cGFzcw"
}
