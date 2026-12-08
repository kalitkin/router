package profile

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func parseCfg(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("normalized config is not valid JSON: %v\n%s", err, data)
	}
	return cfg
}

func outboundsOf(t *testing.T, cfg map[string]any) []map[string]any {
	t.Helper()
	raw, ok := cfg["outbounds"].([]any)
	if !ok {
		t.Fatalf("outbounds missing/not array: %v", cfg["outbounds"])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, o := range raw {
		m, _ := o.(map[string]any)
		out = append(out, m)
	}
	return out
}

func mustOutbound(t *testing.T, cfg map[string]any, tag string) map[string]any {
	t.Helper()
	for _, o := range outboundsOf(t, cfg) {
		if o["tag"] == tag {
			return o
		}
	}
	t.Fatalf("outbound %q not found in %v", tag, outboundsOf(t, cfg))
	return nil
}

const minimalSingBoxJSON = `{
  "inbounds": [{"type":"tun","tag":"tun-in","interface_name":"singtun0","address":["172.19.0.1/30"]}],
  "outbounds": [
    {"type":"vless","tag":"proxy","server":"de.example.com","server_port":443,"uuid":"11111111-2222-3333-4444-555555555555"},
    {"type":"direct","tag":"direct"}
  ],
  "route": {"final": "proxy"}
}`

func TestParseSingBoxJSONPassthrough(t *testing.T) {
	res, err := ParseBytes([]byte(minimalSingBoxJSON))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	if res.Parser != "singbox-json/v1" {
		t.Errorf("Parser = %q", res.Parser)
	}
	cfg := parseCfg(t, res.Config)
	ob := mustOutbound(t, cfg, "proxy")
	if ob["type"] != "vless" || ob["server"] != "de.example.com" {
		t.Errorf("proxy outbound = %v", ob)
	}
}

func TestParseSingBoxJSONWrapsMissingSelector(t *testing.T) {
	data := []byte(`{
	  "outbounds": [
	    {"type":"vless","tag":"de-1","server":"de.example.com","server_port":443,"uuid":"11111111-2222-3333-4444-555555555555"},
	    {"type":"trojan","tag":"nl-1","server":"nl.example.com","server_port":443,"password":"secret"}
	  ]
	}`)
	res, err := ParseBytes(data)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	cfg := parseCfg(t, res.Config)
	sel := mustOutbound(t, cfg, "proxy")
	if sel["type"] != "selector" {
		t.Errorf("proxy outbound type = %v, want selector", sel["type"])
	}
	members, _ := sel["outbounds"].([]any)
	if len(members) != 2 {
		t.Errorf("selector members = %v, want 2", members)
	}
	mustOutbound(t, cfg, "direct") // direct must be appended
	mustOutbound(t, cfg, "Best Latency")
}

func TestParseVLESSRealityURI(t *testing.T) {
	line := "vless://11111111-2222-3333-4444-555555555555@de.example.com:443?security=reality&encryption=none&pbk=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&fp=chrome&sni=www.example.com&sid=ab12&flow=xtls-rprx-vision&type=tcp#DE%20Reality"
	ob, err := parseURI(line)
	if err != nil {
		t.Fatalf("parseURI: %v", err)
	}
	if ob["type"] != "vless" || ob["server"] != "de.example.com" || ob["server_port"] != 443 {
		t.Errorf("outbound = %v", ob)
	}
	if ob["tag"] != "DE Reality" {
		t.Errorf("tag = %v", ob["tag"])
	}
	if ob["flow"] != "xtls-rprx-vision" {
		t.Errorf("flow = %v", ob["flow"])
	}
	tls, _ := ob["tls"].(map[string]any)
	reality, _ := tls["reality"].(map[string]any)
	if reality["public_key"] != "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" || reality["short_id"] != "ab12" {
		t.Errorf("reality = %v", reality)
	}
	if tls["server_name"] != "www.example.com" {
		t.Errorf("tls.server_name = %v", tls["server_name"])
	}
}

func TestParseVLESSWSURI(t *testing.T) {
	line := "vless://11111111-2222-3333-4444-555555555555@ws.example.com:443?security=tls&type=ws&path=%2Fws&host=cdn.example.com#WS-One"
	ob, err := parseURI(line)
	if err != nil {
		t.Fatalf("parseURI: %v", err)
	}
	tr, _ := ob["transport"].(map[string]any)
	if tr["type"] != "ws" || tr["path"] != "/ws" {
		t.Errorf("transport = %v", tr)
	}
	headers, _ := tr["headers"].(map[string]any)
	if headers["Host"] != "cdn.example.com" {
		t.Errorf("transport.headers = %v", headers)
	}
}

func TestParseVMessURI(t *testing.T) {
	payload := map[string]any{
		"v": "2", "ps": "VM Name", "add": "nl.example.com", "port": "443",
		"id": "11111111-2222-3333-4444-555555555555", "aid": 0, "scy": "auto",
		"net": "ws", "type": "none", "host": "cdn.example.com", "path": "/vm",
		"tls": "tls", "sni": "sni.example.com",
	}
	raw, _ := json.Marshal(payload)
	line := "vmess://" + base64.StdEncoding.EncodeToString(raw)
	ob, err := parseURI(line)
	if err != nil {
		t.Fatalf("parseURI: %v", err)
	}
	if ob["type"] != "vmess" || ob["server"] != "nl.example.com" || ob["tag"] != "VM Name" {
		t.Errorf("outbound = %v", ob)
	}
	tls, _ := ob["tls"].(map[string]any)
	if tls["enabled"] != true || tls["server_name"] != "sni.example.com" {
		t.Errorf("tls = %v", tls)
	}
}

func TestParseTrojanURI(t *testing.T) {
	ob, err := parseURI("trojan://s3cret@tr.example.com:443?sni=tr.example.com#Trojan-One")
	if err != nil {
		t.Fatalf("parseURI: %v", err)
	}
	if ob["type"] != "trojan" || ob["password"] != "s3cret" || ob["tag"] != "Trojan-One" {
		t.Errorf("outbound = %v", ob)
	}
}

func TestParseShadowsocksURI(t *testing.T) {
	creds := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:secretpass"))
	ob, err := parseURI("ss://" + creds + "@ss.example.com:8388#SS-One")
	if err != nil {
		t.Fatalf("parseURI: %v", err)
	}
	if ob["type"] != "shadowsocks" || ob["method"] != "aes-256-gcm" || ob["password"] != "secretpass" {
		t.Errorf("outbound = %v", ob)
	}
	if ob["server_port"] != 8388 {
		t.Errorf("server_port = %v", ob["server_port"])
	}
}

func TestParseHysteria2URI(t *testing.T) {
	ob, err := parseURI("hysteria2://hypass@hy.example.com:443?insecure=1&sni=hy.example.com&obfs=salamander&obfs-password=obfspw#Hy2-One")
	if err != nil {
		t.Fatalf("parseURI: %v", err)
	}
	if ob["type"] != "hysteria2" || ob["password"] != "hypass" {
		t.Errorf("outbound = %v", ob)
	}
	tls, _ := ob["tls"].(map[string]any)
	if tls["insecure"] != true || tls["server_name"] != "hy.example.com" {
		t.Errorf("tls = %v", tls)
	}
	obfs, _ := ob["obfs"].(map[string]any)
	if obfs["type"] != "salamander" || obfs["password"] != "obfspw" {
		t.Errorf("obfs = %v", obfs)
	}
}

func TestParseBase64SubscriptionURIs(t *testing.T) {
	lines := "vless://11111111-2222-3333-4444-555555555555@a.example.com:443?security=tls#One\n" +
		"trojan://pw@b.example.com:443#Two\n"
	enc := base64.StdEncoding.EncodeToString([]byte(lines))
	res, err := ParseBytes([]byte(enc))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	if res.Outbounds != 2 {
		t.Errorf("Outbounds = %d, want 2", res.Outbounds)
	}
	cfg := parseCfg(t, res.Config)
	mustOutbound(t, cfg, "One")
	mustOutbound(t, cfg, "Two")
	mustOutbound(t, cfg, "proxy")
}

func TestParseBase64SubscriptionJSON(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString([]byte(minimalSingBoxJSON))
	res, err := ParseBytes([]byte(enc))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	cfg := parseCfg(t, res.Config)
	mustOutbound(t, cfg, "proxy")
}

func TestParseGarbageRejected(t *testing.T) {
	_, err := ParseBytes([]byte("hello world, definitely not a config"))
	if err == nil {
		t.Fatal("expected error for garbage input")
	}
	if !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("error = %v, want mention of supported formats", err)
	}
}

func TestParseDuplicateTagsDeduped(t *testing.T) {
	data := []byte("trojan://pw1@a.example.com:443#Same\ntrojan://pw2@b.example.com:443#Same\n")
	res, err := ParseBytes(data)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	cfg := parseCfg(t, res.Config)
	mustOutbound(t, cfg, "Same")
	mustOutbound(t, cfg, "Same-2")
}

func TestBuiltConfigHasBypassAndFinalProxy(t *testing.T) {
	res, err := ParseBytes([]byte("vless://11111111-2222-3333-4444-555555555555@a.example.com:443?security=tls#One"))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	cfg := parseCfg(t, res.Config)
	route, _ := cfg["route"].(map[string]any)
	if route["final"] != "proxy" {
		t.Errorf("route.final = %v, want proxy", route["final"])
	}
	foundYandex := false
	rules, _ := route["rules"].([]any)
	for _, r := range rules {
		rm, _ := r.(map[string]any)
		if rm["outbound"] == "direct" {
			ds, _ := rm["domain_suffix"].([]any)
			for _, d := range ds {
				if d == "yandex.ru" {
					foundYandex = true
				}
			}
		}
	}
	if !foundYandex {
		t.Error("no direct rule with yandex.ru in domain_suffix (bypass defaults missing)")
	}
}

func TestParseMixedLinesSkipsUnsupportedWithWarning(t *testing.T) {
	data := []byte("vless://11111111-2222-3333-4444-555555555555@a.example.com:443?security=tls#Good\nwireguard://whatever\n")
	res, err := ParseBytes(data)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	if res.Outbounds != 1 {
		t.Errorf("Outbounds = %d, want 1", res.Outbounds)
	}
	joined := strings.Join(res.Warnings, " ")
	if !strings.Contains(joined, "wireguard") {
		t.Errorf("warnings = %v, want mention of skipped wireguard line", res.Warnings)
	}
}
