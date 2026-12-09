package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Corpus-driven compatibility lab: every sample under testdata/corpus must be
// classified the way the release notes say. Adding a sample = adding a row.
// Samples named *.expect-fail are negative samples: the importer MUST reject
// them, and the error must match the documented reason. This is the regression
// net for the importer: a format that silently drops endpoints fails here
// instead of failing on a customer's router.

type corpusCase struct {
	path        string
	wantOK      bool
	wantParser  string
	wantMinOut  int
	wantWarnMin int    // minimum expected warnings (skipped proxies etc.)
	wantSubstr  string // substring required in warnings when wantOK
}

func corpusCases() []corpusCase {
	return []corpusCase{
		{path: "clash/basic.yaml", wantOK: true, wantParser: ParserClashYAML, wantMinOut: 5, wantWarnMin: 0},
		{path: "clash/partial-warnings.yaml", wantOK: true, wantParser: ParserClashYAML, wantMinOut: 1, wantWarnMin: 2, wantSubstr: "unsupported proxy type"},
		{path: "xray/mixed.json", wantOK: true, wantParser: ParserXrayJSON, wantMinOut: 5},
		{path: "xray/unsupported-protocol.json.expect-fail", wantOK: false, wantSubstr: "unsupported Xray protocol"},
		{path: "xray/http-upgrade.json.expect-fail", wantOK: false, wantSubstr: "http upgrade transport is not supported"},
	}
}

func TestCompatibilityLabCorpus(t *testing.T) {
	root := filepath.Join("..", "..", "testdata", "corpus")
	for _, c := range corpusCases() {
		t.Run(c.path, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(c.path)))
			if err != nil {
				t.Fatalf("read sample: %v", err)
			}
			res, err := ParseBytes(data)
			if !c.wantOK {
				if err == nil {
					t.Fatalf("expected parse failure (contains %q), got success: parser=%s outbounds=%d", c.wantSubstr, res.Parser, res.Outbounds)
				}
				if c.wantSubstr != "" && !strings.Contains(err.Error(), c.wantSubstr) {
					t.Fatalf("error %q does not contain %q", err, c.wantSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			if res.Parser != c.wantParser {
				t.Errorf("parser = %q, want %q", res.Parser, c.wantParser)
			}
			if res.Outbounds < c.wantMinOut {
				t.Errorf("outbounds = %d, want >= %d", res.Outbounds, c.wantMinOut)
			}
			if len(res.Warnings) < c.wantWarnMin {
				t.Errorf("warnings = %v, want >= %d", res.Warnings, c.wantWarnMin)
			}
			if c.wantSubstr != "" {
				joined := strings.Join(res.Warnings, "; ")
				if !strings.Contains(joined, c.wantSubstr) {
					t.Errorf("warnings %q do not contain %q", joined, c.wantSubstr)
				}
			}
			// Normalization invariants must hold for every corpus sample:
			// a proxy selector, a direct outbound and a tunnel inbound, and
			// the final route must point at the proxy.
			cfg := parseCfg(t, res.Config)
			if mustOutbound(t, cfg, "proxy") == nil {
				t.Fatalf("normalized config has no proxy selector: %v", cfg["outbounds"])
			}
			raw, _ := json.Marshal(cfg)
			if !strings.Contains(string(raw), `"tun-in"`) {
				t.Errorf("normalized config has no tun inbound: %s", string(raw))
			}
			route, _ := cfg["route"].(map[string]any)
			if route == nil || route["final"] != "proxy" {
				t.Errorf("route.final = %v, want proxy", route["final"])
			}
		})
	}
}

func TestClashProxyGroupFlattening(t *testing.T) {
	// proxy-groups/rules must not leak into the sing-box config: the router
	// carries endpoints and a selector, not Clash routing semantics.
	data := []byte(`
proxies:
  - name: "Only"
    type: vless
    server: a.example.com
    port: 443
    uuid: 11111111-2222-3333-4444-555555555555
    tls: true
proxy-groups:
  - name: "G"
    type: select
    proxies: ["Only"]
rules:
  - IP-CIDR,1.2.3.4/32,G
`)
	res, err := ParseBytes(data)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	cfg := parseCfg(t, res.Config)
	if res.Outbounds != 1 {
		t.Errorf("outbounds = %d, want 1 (only the endpoint, no group as endpoint)", res.Outbounds)
	}
	raw, _ := json.Marshal(cfg)
	for _, leaked := range []string{"proxy-groups", "rules", "DOMAIN-SUFFIX", "IP-CIDR"} {
		if strings.Contains(string(raw), leaked) {
			t.Errorf("Clash-only key %q leaked into normalized config", leaked)
		}
	}
}

func TestXrayVMessVNext(t *testing.T) {
	data := []byte(`{"outbounds":[{"tag":"V","protocol":"vmess","settings":{"vnext":[{"address":"fi.example.com","port":2053,"users":[{"id":"44444444-5555-6666-7777-888888888888"}]}]},"streamSettings":{"network":"tcp","security":"tls","tlsSettings":{"serverName":"fi.example.com"}}}]}`)
	res, err := ParseBytes(data)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	cfg := parseCfg(t, res.Config)
	ob := mustOutbound(t, cfg, "V")
	if ob["type"] != "vmess" || ob["server"] != "fi.example.com" || ob["server_port"].(float64) != 2053 {
		t.Errorf("vmess outbound = %v", ob)
	}
	tlsBlock, _ := ob["tls"].(map[string]any)
	if tlsBlock == nil || tlsBlock["enabled"] != true {
		t.Errorf("vmess tls block missing: %v", ob["tls"])
	}
}
