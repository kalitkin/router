package profile

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// Parser identifiers stored in profile metadata.
const (
	ParserSingBoxJSON = "singbox-json/v1"
	ParserURI         = "uri/v1"
	ParserClashYAML   = "clash-yaml/v1"
	ParserXrayJSON    = "xray-json/v1"
)

// Result is the outcome of parsing an imported source into a normalized
// sing-box config (pre-patch form: TUN inbound, proxy selector present).
type Result struct {
	Config    []byte
	Parser    string
	Warnings  []string
	Outbounds int
	Name      string // suggested profile name (first proxy outbound tag)
	WasBase64 bool   // source arrived base64-wrapped (subscription style)
}

func marshalJSON(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") }

// ParseBytes detects the source format and normalizes it into a sing-box
// config. Supported: sing-box JSON, Xray JSON (client subset), Clash YAML
// (proxies: list), base64 subscription (JSON or URI list), and plain URI lists
// (vless/vmess/trojan/ss/hysteria2).
func ParseBytes(data []byte) (*Result, error) {
	return ParseBytesWithBypass(data, DefaultBypassDomains, DefaultBypassIPs)
}

// ParseBytesWithBypass is ParseBytes with caller-supplied bypass lists
// (merged from on-device files by the lifecycle).
func ParseBytesWithBypass(data []byte, domains, ips []string) (*Result, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("unsupported config format: empty input (expected sing-box JSON, Xray JSON, Clash YAML, base64 subscription, or URI list)")
	}

	if trimmed[0] == '{' {
		// Xray client configs use `protocol`+`streamSettings`; sing-box uses
		// `type`. Detect first: a sing-box normalizer would otherwise accept
		// an Xray doc and silently drop the credentials from `settings`.
		if looksLikeXrayJSON(trimmed) {
			return parseXrayJSON(trimmed)
		}
		return parseSingBoxBytes(trimmed, false)
	}

	if looksLikeClashYAML(trimmed) {
		return parseClashYAML(trimmed)
	}

	if decoded, ok := decodeBase64Tolerant(string(trimmed)); ok {
		d := bytes.TrimSpace(decoded)
		if len(d) > 0 && d[0] == '{' {
			if looksLikeXrayJSON(d) {
				return parseXrayJSON(d)
			}
			return parseSingBoxBytes(d, true)
		}
		if looksLikeClashYAML(d) {
			return parseClashYAML(d)
		}
		if looksLikeURILines(d) {
			return parseLines(d, domains, ips, true)
		}
	}

	return parseLines(trimmed, domains, ips, false)
}

// looksLikeXrayJSON reports whether the document is an Xray client config:
// an `outbounds` array whose entries use `protocol` rather than sing-box `type`.
func looksLikeXrayJSON(data []byte) bool {
	var probe struct {
		Outbounds []map[string]json.RawMessage `json:"outbounds"`
	}
	if json.Unmarshal(data, &probe) != nil || len(probe.Outbounds) == 0 {
		return false
	}
	first := probe.Outbounds[0]
	_, hasType := first["type"]
	_, hasProtocol := first["protocol"]
	return hasProtocol && !hasType
}

// looksLikeClashYAML reports whether the document declares a top-level
// `proxies:` key (optionally preceded by comments/other top-level keys).
func looksLikeClashYAML(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		return strings.HasPrefix(trimmed, "proxies:")
	}
	return false
}

func parseSingBoxBytes(data []byte, wasBase64 bool) (*Result, error) {
	normalized, warnings, count, err := normalizeSingBox(data)
	if err != nil {
		return nil, err
	}
	return &Result{
		Config:    normalized,
		Parser:    ParserSingBoxJSON,
		Warnings:  warnings,
		Outbounds: count,
		Name:      firstProxyTag(normalized),
		WasBase64: wasBase64,
	}, nil
}

func parseLines(data []byte, domains, ips []string, wasBase64 bool) (*Result, error) {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var obs []map[string]any
	var warnings []string
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ob, err := parseURI(line)
		if err != nil {
			scheme := line
			if idx := strings.Index(line, "://"); idx > 0 {
				scheme = leafScheme(line[:idx])
			}
			warnings = append(warnings, fmt.Sprintf("line %d skipped (%s): %v", i+1, scheme, err))
			continue
		}
		obs = append(obs, ob)
	}
	if len(obs) == 0 {
		return nil, fmt.Errorf("unsupported config format: no recognizable sing-box JSON or proxy URIs (vless/vmess/trojan/ss/hysteria2) found")
	}
	cfg, buildWarnings, err := buildConfig(obs, domains, ips)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, buildWarnings...)
	return &Result{
		Config:    cfg,
		Parser:    ParserURI,
		Warnings:  warnings,
		Outbounds: len(obs),
		Name:      firstProxyTag(cfg),
		WasBase64: wasBase64,
	}, nil
}

func leafScheme(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func looksLikeURILines(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return strings.Contains(line, "://")
	}
	return false
}

// decodeBase64Tolerant decodes base64 in std/url alphabets, padded or raw.
func decodeBase64Tolerant(s string) ([]byte, bool) {
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		}
		return r
	}, s)
	if s == "" {
		return nil, false
	}
	for _, r := range s {
		ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			r == '+' || r == '/' || r == '-' || r == '_' || r == '='
		if !ok {
			return nil, false
		}
	}
	encs := []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	}
	for _, enc := range encs {
		if b, err := enc.DecodeString(s); err == nil {
			return b, true
		}
	}
	// Try padding fix for padded encodings.
	pad := (4 - len(s)%4) % 4
	if pad > 0 {
		padded := s + strings.Repeat("=", pad)
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			if b, err := enc.DecodeString(padded); err == nil {
				return b, true
			}
		}
	}
	return nil, false
}

func firstProxyTag(cfgBytes []byte) string {
	var cfg map[string]any
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		return ""
	}
	obs, _ := cfg["outbounds"].([]any)
	for _, o := range obs {
		m, _ := o.(map[string]any)
		t, _ := m["type"].(string)
		switch t {
		case "selector", "urltest", "direct", "block":
			continue
		}
		if tag, _ := m["tag"].(string); tag != "" {
			return tag
		}
	}
	return ""
}

// ── sing-box JSON normalization ──────────────────────────────────────────────

// normalizeSingBox validates and completes a provider sing-box config so the
// rest of the system can rely on invariants: a "proxy" selector (or a single
// outbound already tagged "proxy"), a "direct" outbound, a tunnel inbound
// patchRouterConfig can convert, and a route final of "proxy".
// Returns normalized bytes, warnings, proxy outbound count.
func normalizeSingBox(data []byte) ([]byte, []string, int, error) {
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, nil, 0, fmt.Errorf("unsupported config format: not valid JSON (%v)", err)
	}
	rawObs, ok := cfg["outbounds"].([]any)
	if !ok || len(rawObs) == 0 {
		return nil, nil, 0, fmt.Errorf("unsupported config format: no outbounds (not a sing-box config)")
	}

	var warnings []string
	obs := make([]map[string]any, 0, len(rawObs))
	for _, o := range rawObs {
		m, _ := o.(map[string]any)
		if m == nil {
			return nil, nil, 0, fmt.Errorf("unsupported config format: outbound is not an object")
		}
		obs = append(obs, m)
	}
	dedupeTags(obs, &warnings)

	candidates := []string{}
	hasDirect := false
	hasProxySelector := false
	for _, ob := range obs {
		tag, _ := ob["tag"].(string)
		typ, _ := ob["type"].(string)
		switch typ {
		case "direct":
			hasDirect = true
			candidates = exclude(candidates, tag)
		case "selector":
			if tag == "proxy" {
				hasProxySelector = true
			}
		case "urltest", "block":
			// not a selectable proxy candidate
		default:
			candidates = append(candidates, tag)
		}
	}
	if len(candidates) == 0 {
		return nil, nil, 0, fmt.Errorf("unsupported config format: no proxy outbounds")
	}

	if !hasDirect {
		obs = append(obs, map[string]any{"type": "direct", "tag": "direct"})
		warnings = append(warnings, "no direct outbound found, added one")
	}

	_, hasURLTest := findOutbound(obs, "Best Latency")
	if !hasProxySelector {
		singleProxyTagged := len(candidates) == 1 && candidates[0] == "proxy"
		if !singleProxyTagged {
			// A candidate already named "proxy" would collide with the
			// selector tag — retag it.
			for _, ob := range obs {
				if ob["tag"] == "proxy" {
					ob["tag"] = "proxy-1"
					for i, c := range candidates {
						if c == "proxy" {
							candidates[i] = "proxy-1"
						}
					}
					warnings = append(warnings, "renamed outbound \"proxy\" to \"proxy-1\" to free the selector tag")
					break
				}
			}
			obs = append(obs, map[string]any{
				"type": "selector", "tag": "proxy",
				"outbounds": stringsToAny(candidates),
				"default":   candidates[0],
			})
			warnings = append(warnings, "added \"proxy\" selector over imported outbounds")
			hasProxySelector = true
		}
	}
	if hasProxySelector && !hasURLTest {
		obs = append(obs, map[string]any{
			"type": "urltest", "tag": "Best Latency",
			"outbounds": stringsToAny(candidates),
			"url":       "http://www.gstatic.com/generate_204",
			"interval":  "3m",
		})
		warnings = append(warnings, "added \"Best Latency\" urltest outbound")
	}
	cfg["outbounds"] = obsToAny(obs)

	// Inbound invariant: patchRouterConfig converts a TUN inbound into
	// redirect+tproxy. If the provider config has neither, add a TUN.
	if !hasTunnelInbound(cfg) {
		ibs, _ := cfg["inbounds"].([]any)
		ibs = append(ibs, tunInbound())
		cfg["inbounds"] = ibs
		warnings = append(warnings, "no tunnel inbound found, added tun-in placeholder")
	}

	if _, ok := cfg["dns"]; !ok {
		cfg["dns"] = defaultDNSBlock()
		warnings = append(warnings, "no dns block found, added default local+remote")
	}

	route, _ := cfg["route"].(map[string]any)
	if route == nil {
		route = map[string]any{}
	}
	if _, ok := route["final"]; !ok {
		route["final"] = "proxy"
		warnings = append(warnings, "route.final was unset, set to \"proxy\"")
	}
	// sing-box >=1.12 deprecates implicit domain resolution in dial fields;
	// 1.14 rejects configs without it. Point it at the local DNS server.
	if _, ok := route["default_domain_resolver"]; !ok {
		route["default_domain_resolver"] = localDNSTag(cfg)
		warnings = append(warnings, "route.default_domain_resolver was unset, set to local DNS")
	}
	cfg["route"] = route

	out, err := marshalJSON(cfg)
	if err != nil {
		return nil, nil, 0, err
	}
	return out, warnings, len(candidates), nil
}

// localDNSTag returns the tag of the first local-type DNS server, else the
// first DNS server tag, else "local".
func localDNSTag(cfg map[string]any) string {
	dns, _ := cfg["dns"].(map[string]any)
	servers, _ := dns["servers"].([]any)
	var first string
	for _, s := range servers {
		sm, _ := s.(map[string]any)
		tag, _ := sm["tag"].(string)
		if tag == "" {
			continue
		}
		if first == "" {
			first = tag
		}
		if sm["type"] == "local" {
			return tag
		}
	}
	if first != "" {
		return first
	}
	return "local"
}

func hasTunnelInbound(cfg map[string]any) bool {
	ibs, _ := cfg["inbounds"].([]any)
	for _, ib := range ibs {
		m, _ := ib.(map[string]any)
		switch m["type"] {
		case "tun", "redirect", "tproxy":
			return true
		}
	}
	return false
}

func findOutbound(obs []map[string]any, tag string) (map[string]any, bool) {
	for _, o := range obs {
		if o["tag"] == tag {
			return o, true
		}
	}
	return nil, false
}

func exclude(list []string, v string) []string {
	out := list[:0]
	for _, s := range list {
		if s != v {
			out = append(out, s)
		}
	}
	return out
}

func stringsToAny(list []string) []any {
	out := make([]any, len(list))
	for i, s := range list {
		out[i] = s
	}
	return out
}

func obsToAny(obs []map[string]any) []any {
	out := make([]any, len(obs))
	for i, o := range obs {
		out[i] = o
	}
	return out
}

// ── URI parsing ──────────────────────────────────────────────────────────────

func parseURI(line string) (map[string]any, error) {
	lower := strings.ToLower(line)
	idx := strings.Index(lower, "://")
	if idx < 0 {
		return nil, fmt.Errorf("not a URI")
	}
	scheme := lower[:idx]
	switch scheme {
	case "vless":
		return parseVLESS(line)
	case "vmess":
		return parseVMess(line)
	case "trojan":
		return parseTrojan(line)
	case "ss":
		return parseShadowsocks(line)
	case "hysteria2", "hy2":
		return parseHysteria2(line)
	default:
		return nil, fmt.Errorf("unsupported URI scheme %q", scheme)
	}
}

func hostPort(u *url.URL, defPort int) (string, int, error) {
	host := u.Hostname()
	if host == "" {
		return "", 0, fmt.Errorf("missing server host")
	}
	port := defPort
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", 0, fmt.Errorf("invalid port %q", p)
		}
		port = n
	}
	return host, port, nil
}

func unknownParamsWarning(q url.Values, known map[string]bool) string {
	var unknown []string
	for k := range q {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return ""
	}
	sort.Strings(unknown)
	return "unsupported params ignored: " + strings.Join(unknown, ",")
}

// transportFromQuery builds a sing-box transport block from URI query params.
// Returns nil map for plain TCP.
func transportFromQuery(q url.Values) (map[string]any, error) {
	switch strings.ToLower(q.Get("type")) {
	case "", "tcp":
		return nil, nil
	case "ws":
		tr := map[string]any{"type": "ws", "path": q.Get("path")}
		if tr["path"] == "" || tr["path"] == nil {
			tr["path"] = "/"
		}
		if h := q.Get("host"); h != "" {
			tr["headers"] = map[string]any{"Host": h}
		}
		return tr, nil
	case "grpc":
		return map[string]any{"type": "grpc", "service_name": q.Get("serviceName")}, nil
	case "h2", "http":
		tr := map[string]any{"type": "http"}
		if h := q.Get("host"); h != "" {
			tr["host"] = []string{h}
		}
		if p := q.Get("path"); p != "" {
			tr["path"] = p
		}
		return tr, nil
	default:
		return nil, fmt.Errorf("unsupported transport %q", q.Get("type"))
	}
}

func utlsBlock(fp string) map[string]any {
	if fp == "" {
		fp = "chrome"
	}
	return map[string]any{"enabled": true, "fingerprint": fp}
}

func parseVLESS(line string) (map[string]any, error) {
	u, err := url.Parse(line)
	if err != nil {
		return nil, err
	}
	uuid := u.User.Username()
	if uuid == "" {
		return nil, fmt.Errorf("missing uuid")
	}
	host, port, err := hostPort(u, 443)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	if enc := q.Get("encryption"); enc != "" && !strings.EqualFold(enc, "none") {
		return nil, fmt.Errorf("unsupported vless encryption %q", enc)
	}
	ob := map[string]any{
		"type": "vless", "tag": u.Fragment,
		"server": host, "server_port": port, "uuid": uuid,
	}
	if flow := q.Get("flow"); flow != "" {
		ob["flow"] = flow
	}
	sni := q.Get("sni")
	if sni == "" {
		sni = host
	}
	switch strings.ToLower(q.Get("security")) {
	case "reality":
		ob["tls"] = map[string]any{
			"enabled":     true,
			"server_name": sni,
			"utls":        utlsBlock(q.Get("fp")),
			"reality": map[string]any{
				"enabled":    true,
				"public_key": q.Get("pbk"),
				"short_id":   q.Get("sid"),
			},
		}
	case "tls":
		ob["tls"] = map[string]any{
			"enabled": true, "server_name": sni, "utls": utlsBlock(q.Get("fp")),
		}
	case "", "none":
	default:
		return nil, fmt.Errorf("unsupported vless security %q", q.Get("security"))
	}
	if tr, err := transportFromQuery(q); err != nil {
		return nil, err
	} else if tr != nil {
		ob["transport"] = tr
	}
	applyInsecure(ob, q)
	return ob, nil
}

func applyInsecure(ob map[string]any, q url.Values) {
	if q.Get("allowInsecure") == "1" || q.Get("allowInsecure") == "true" {
		if tls, ok := ob["tls"].(map[string]any); ok {
			tls["insecure"] = true
		}
	}
}

type vmessPayload struct {
	Name string          `json:"ps"`
	Add  string          `json:"add"`
	Port json.RawMessage `json:"port"`
	ID   string          `json:"id"`
	Aid  int             `json:"aid"`
	Scy  string          `json:"scy"`
	Net  string          `json:"net"`
	Host string          `json:"host"`
	Path string          `json:"path"`
	TLS  string          `json:"tls"`
	SNI  string          `json:"sni"`
}

func portFromRaw(raw json.RawMessage, def int) int {
	if len(raw) == 0 {
		return def
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if v, err := strconv.Atoi(s); err == nil {
			return v
		}
	}
	return def
}

func parseVMess(line string) (map[string]any, error) {
	rest := strings.TrimSpace(line[len("vmess://"):])
	if i := strings.Index(rest, "#"); i >= 0 {
		rest = rest[:i]
	}
	decoded, ok := decodeBase64Tolerant(rest)
	if !ok {
		return nil, fmt.Errorf("vmess payload is not valid base64")
	}
	var p vmessPayload
	if err := json.Unmarshal(decoded, &p); err != nil {
		return nil, fmt.Errorf("vmess payload: %w", err)
	}
	if p.Add == "" || p.ID == "" {
		return nil, fmt.Errorf("vmess payload missing add/id")
	}
	security := p.Scy
	if security == "" {
		security = "auto"
	}
	ob := map[string]any{
		"type": "vmess", "tag": p.Name,
		"server": p.Add, "server_port": portFromRaw(p.Port, 443),
		"uuid": p.ID, "security": security, "alter_id": p.Aid,
	}
	if p.TLS == "tls" {
		sni := p.SNI
		if sni == "" {
			sni = p.Host
		}
		if sni == "" {
			sni = p.Add
		}
		ob["tls"] = map[string]any{"enabled": true, "server_name": sni}
	}
	q := url.Values{"type": {p.Net}, "path": {p.Path}, "host": {p.Host}, "serviceName": {p.Path}}
	if tr, err := transportFromQuery(q); err != nil {
		return nil, err
	} else if tr != nil {
		ob["transport"] = tr
	}
	return ob, nil
}

func parseTrojan(line string) (map[string]any, error) {
	u, err := url.Parse(line)
	if err != nil {
		return nil, err
	}
	password := u.User.Username()
	if password == "" {
		// url.Parse keeps the password unescaped only in Username() when no
		// ':' present; fall back to raw userinfo via User.String().
		password = u.User.String()
	}
	host, port, err := hostPort(u, 443)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	sni := q.Get("sni")
	if sni == "" {
		sni = host
	}
	ob := map[string]any{
		"type": "trojan", "tag": u.Fragment,
		"server": host, "server_port": port, "password": password,
		"tls": map[string]any{"enabled": true, "server_name": sni},
	}
	if tr, err := transportFromQuery(q); err != nil {
		return nil, err
	} else if tr != nil {
		ob["transport"] = tr
	}
	applyInsecure(ob, q)
	return ob, nil
}

func parseShadowsocks(line string) (map[string]any, error) {
	// Strip fragment for legacy decoding; keep name from URL when present.
	name := ""
	target := line
	if u, err := url.Parse(line); err == nil {
		name = u.Fragment
	}
	if i := strings.Index(target, "#"); i >= 0 {
		target = target[:i]
	}
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	if plugin := u.Query().Get("plugin"); plugin != "" {
		return nil, fmt.Errorf("shadowsocks plugin %q is not supported", strings.SplitN(plugin, ";", 2)[0])
	}

	var method, password, hostport string
	if u.User != nil && u.Host != "" {
		userinfo := u.User.Username()
		if pw, hasPw := u.User.Password(); hasPw && !strings.Contains(userinfo, ":") {
			method, password = userinfo, pw
		} else if decoded, ok := decodeBase64Tolerant(userinfo); ok && strings.Contains(string(decoded), ":") {
			m, pw, _ := strings.Cut(string(decoded), ":")
			method, password = m, pw
		} else if strings.Contains(userinfo, ":") {
			m, pw, _ := strings.Cut(userinfo, ":")
			method, password = m, pw
		}
		hostport = u.Host
	}
	if hostport == "" || method == "" {
		// Legacy: ss://BASE64(method:password@host:port)
		rest := strings.TrimPrefix(target, "ss://")
		rest = strings.TrimPrefix(rest, "SS://")
		decoded, ok := decodeBase64Tolerant(rest)
		if !ok {
			return nil, fmt.Errorf("cannot decode shadowsocks URI")
		}
		plain := string(decoded)
		at := strings.LastIndex(plain, "@")
		if at < 0 {
			return nil, fmt.Errorf("legacy shadowsocks URI missing @host")
		}
		creds, hp := plain[:at], plain[at+1:]
		m, pw, found := strings.Cut(creds, ":")
		if !found {
			return nil, fmt.Errorf("legacy shadowsocks URI missing method:password")
		}
		method, password, hostport = m, pw, hp
	}

	host, portStr, err := splitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid shadowsocks port %q", portStr)
	}
	return map[string]any{
		"type": "shadowsocks", "tag": name,
		"server": host, "server_port": port,
		"method": method, "password": password,
	}, nil
}

func splitHostPort(hostport string) (string, string, error) {
	// Handles host:port and [ipv6]:port without importing net (keeps the
	// error surface small and matches url.URL Hostname/Port semantics).
	if strings.HasPrefix(hostport, "[") {
		end := strings.Index(hostport, "]:")
		if end < 0 {
			return "", "", fmt.Errorf("invalid host:port %q", hostport)
		}
		return hostport[1:end], hostport[end+2:], nil
	}
	i := strings.LastIndex(hostport, ":")
	if i < 0 {
		return "", "", fmt.Errorf("missing port in %q", hostport)
	}
	return hostport[:i], hostport[i+1:], nil
}

func parseHysteria2(line string) (map[string]any, error) {
	u, err := url.Parse(line)
	if err != nil {
		return nil, err
	}
	password := u.User.Username()
	if password == "" && u.User != nil {
		password = u.User.String()
	}
	host, port, err := hostPort(u, 443)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	sni := q.Get("sni")
	if sni == "" {
		sni = host
	}
	tls := map[string]any{"enabled": true, "server_name": sni}
	if q.Get("insecure") == "1" || q.Get("insecure") == "true" {
		tls["insecure"] = true
	}
	ob := map[string]any{
		"type": "hysteria2", "tag": u.Fragment,
		"server": host, "server_port": port, "password": password,
		"tls": tls,
	}
	if obfsType := q.Get("obfs"); obfsType != "" {
		if obfsType != "salamander" {
			return nil, fmt.Errorf("unsupported hysteria2 obfs %q", obfsType)
		}
		ob["obfs"] = map[string]any{"type": "salamander", "password": q.Get("obfs-password")}
	}
	return ob, nil
}
