package profile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// ── Xray JSON subset ──────────────────────────────────────────────────────────
//
// Xray exposes a different config shape: `outbounds[]` with `protocol` +
// `settings` + `streamSettings`. sing-box wants `type` + flat TLS/reality
// fields + `transport`. Only the client-side subset is supported: vless,
// vmess (vnext), trojan, ss, hysteria2. Nothing is guessed: unknown protocol
// or stream transport is a hard error, because a silently dropped endpoint
// would make the whole profile unreachable.

type xrayConfig struct {
	Outbounds []xrayOutbound `json:"outbounds"`
}

type xrayOutbound struct {
	Tag       string          `json:"tag"`
	Protocol  string          `json:"protocol"`
	Settings  json.RawMessage `json:"settings"`
	Stream    json.RawMessage `json:"streamSettings"`
	Transport json.RawMessage `json:"transport"`
	Remark    string          `json:"remark"`
	// Xray v25+ style: sing-box-like `tls`/`reality` blocks may appear directly.
	TLS           json.RawMessage `json:"tls"`
	Reality       json.RawMessage `json:"reality"`
	Network       string          `json:"network"`
	Port          int             `json:"port"`
	Address       string          `json:"address"`
	Id            string          `json:"id"`
	Password      string          `json:"password"`
	Method        string          `json:"method"`
	Encrypted     string          `json:"encrypted"`
	HeaderType    string          `json:"headerType"`
	Path          string          `json:"path"`
	Host          string          `json:"host"`
	ServiceName   string          `json:"serviceName"`
	Security      string          `json:"security"`
	Flow          string          `json:"flow"`
	Alpn          string          `json:"alpn"`
	PublicKey     string          `json:"publicKey"`
	ShortID       string          `json:"shortId"`
	SNI           string          `json:"sni"`
	Fingerprint   string          `json:"fingerprint"`
	AllowInsecure bool            `json:"allowInsecure"`
}

type xrayVNext struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
	Users   []struct {
		ID       string `json:"id"`
		AlterId  int    `json:"alterId"`
		Security string `json:"security"`
	} `json:"users"`
}

type xrayStreamSettings struct {
	Network         string          `json:"network"`
	Security        string          `json:"security"`
	TLSSettings     json.RawMessage `json:"tlsSettings"`
	RealitySettings json.RawMessage `json:"realitySettings"`
	WSSettings      json.RawMessage `json:"wsSettings"`
	GRPCSettings    json.RawMessage `json:"grpcSettings"`
	HTTPSettings    json.RawMessage `json:"httpSettings"`
}

type xrayTLSSettings struct {
	ServerName    string `json:"serverName"`
	AllowInsecure bool   `json:"allowInsecure"`
	Fingerprint   string `json:"fingerprint"`
	Alpn          string `json:"alpn"`
}

type xrayRealitySettings struct {
	ServerName  string `json:"serverName"`
	Fingerprint string `json:"fingerprint"`
	PublicKey   string `json:"publicKey"`
	ShortID     string `json:"shortId"`
}

type xrayWSSettings struct {
	Path string `json:"path"`
	Host string `json:"host"`
}

type xrayGRPCSettings struct {
	ServiceName string `json:"serviceName"`
}

func parseXrayJSON(data []byte) (*Result, error) {
	var cfg xrayConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("unsupported config format: not valid JSON (%v)", err)
	}
	if len(cfg.Outbounds) == 0 {
		return nil, fmt.Errorf("unsupported config format: no outbounds (not an Xray client config)")
	}

	outbounds := make([]map[string]any, 0, len(cfg.Outbounds))
	warnings := make([]string, 0, len(cfg.Outbounds))
	for _, x := range cfg.Outbounds {
		ob, err := xrayToOutbound(x)
		if err != nil {
			return nil, err
		}
		if ob["tag"] == "" {
			tag := strings.TrimSpace(x.Remark)
			if tag == "" {
				tag = fmt.Sprintf("proxy-%d", len(outbounds)+1)
			}
			ob["tag"] = tag
		}
		outbounds = append(outbounds, ob)
	}

	raw, err := json.Marshal(map[string]any{"outbounds": outbounds})
	if err != nil {
		return nil, fmt.Errorf("marshal normalized config: %w", err)
	}
	normalized, extra, count, err := normalizeSingBox(raw)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, extra...)
	return &Result{
		Config:    normalized,
		Parser:    ParserXrayJSON,
		Warnings:  warnings,
		Outbounds: count,
		Name:      firstProxyTag(normalized),
	}, nil
}

func xrayToOutbound(x xrayOutbound) (map[string]any, error) {
	proto := strings.ToLower(x.Protocol)
	ob := map[string]any{"type": proto, "tag": x.Tag}

	switch proto {
	case "vless":
		uuid, flow, err := xrayFirstUser(x)
		if err != nil {
			return nil, err
		}
		ob["uuid"] = uuid
		ob["flow"] = firstNonEmpty(flow, flowFromSettings(x.Settings))
	case "vmess":
		_, _, users, err := xrayVNextOf(x.Settings)
		if err != nil {
			return nil, err
		}
		if len(users) == 0 {
			return nil, fmt.Errorf("vmess: no users in vnext")
		}
		u := users[0]
		ob["uuid"] = u.ID
		if u.AlterId != 0 {
			// sing-box dropped alter_id; the endpoint still works without it.
			ob["alter_id"] = u.AlterId
		}
		ob["security"] = firstNonEmpty(u.Security, "auto")
	case "trojan":
		pw, err := xrayPassword(x)
		if err != nil {
			return nil, err
		}
		ob["password"] = pw
	case "ss":
		method := firstNonEmpty(x.Method, x.Encrypted, xraySSMethod(x.Settings))
		if method == "" {
			return nil, fmt.Errorf("ss: missing cipher")
		}
		pw, err := xrayPassword(x)
		if err != nil {
			return nil, err
		}
		ob["method"] = method
		ob["password"] = pw
	case "hysteria2":
		pw, err := xrayPassword(x)
		if err != nil {
			return nil, err
		}
		ob["password"] = pw
		ob["tls"] = map[string]any{"enabled": true, "server_name": firstNonEmpty(x.SNI, x.Address)}
	default:
		return nil, fmt.Errorf("unsupported Xray protocol %q (only vless/vmess/trojan/ss/hysteria2 are carried to the router)", x.Protocol)
	}

	var server string
	var port int
	if proto == "vmess" {
		// vmess keeps its endpoint nested in settings.vnext; the flat
		// xrayAddress/xrayPort helpers would not see it.
		var verr error
		server, port, _, verr = xrayVNextOf(x.Settings)
		if verr != nil {
			return nil, verr
		}
	} else {
		var err error
		server, port, err = xrayEndpoint(x)
		if err != nil {
			return nil, err
		}
	}
	ob["server"] = server
	ob["server_port"] = port

	tr, tls, err := xrayTransportTLS(x)
	if err != nil {
		return nil, err
	}
	if tls != nil {
		ob["tls"] = tls
	}
	if tr != nil {
		ob["transport"] = tr
	}
	if x.HeaderType == "http" {
		// Xray http upgrade is not a sing-box transport; surface it loudly
		// instead of silently sending plaintext to a websocket endpoint.
		return nil, fmt.Errorf("http upgrade transport is not supported by the router importer")
	}
	return ob, nil
}

func flowFromSettings(raw json.RawMessage) string {
	var v struct {
		Flow string `json:"flow"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &v)
	}
	return v.Flow
}

// xrayUser is one entry of a vnext users array (vless/vmess).
type xrayUser struct {
	ID       string `json:"id"`
	AlterId  int    `json:"alterId"`
	Security string `json:"security"`
	Flow     string `json:"flow"`
}

// xrayVNextOf extracts the first vnext entry of a vmess/vless settings block.
func xrayVNextOf(raw json.RawMessage) (string, int, []xrayUser, error) {
	var v struct {
		VNext []struct {
			Address string     `json:"address"`
			Port    int        `json:"port"`
			Users   []xrayUser `json:"users"`
		} `json:"vnext"`
	}
	if len(raw) == 0 {
		return "", 0, nil, fmt.Errorf("missing settings")
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", 0, nil, fmt.Errorf("settings: %w", err)
	}
	if len(v.VNext) == 0 {
		return "", 0, nil, fmt.Errorf("no vnext entries")
	}
	first := v.VNext[0]
	users := make([]xrayUser, len(first.Users))
	copy(users, first.Users)
	return first.Address, first.Port, users, nil
}

// xraySSMethod reads the cipher of an ss outbound (Xray stores it as
// settings.method or settings.encrypted).
func xraySSMethod(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v struct {
		Method    string `json:"method"`
		Encrypted string `json:"encrypted"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	return firstNonEmpty(v.Method, v.Encrypted)
}

// xrayFirstUser returns the credentials of the first user entry: uuid and flow.
func xrayFirstUser(x xrayOutbound) (string, string, error) {
	if x.Id != "" {
		return x.Id, firstNonEmpty(x.Flow, flowFromSettings(x.Settings)), nil
	}
	_, _, users, err := xrayVNextOf(x.Settings)
	if err != nil {
		return "", "", fmt.Errorf("vless: %w", err)
	}
	if len(users) == 0 {
		return "", "", fmt.Errorf("vless: no users in vnext")
	}
	return users[0].ID, users[0].Flow, nil
}

func xrayAddress(x xrayOutbound) (string, error) {
	if x.Address != "" {
		return x.Address, nil
	}
	var v struct {
		Address string `json:"address"`
		IP      string `json:"ip"`
		Host    string `json:"host"`
	}
	if len(x.Settings) > 0 {
		_ = json.Unmarshal(x.Settings, &v)
	}
	switch {
	case v.Address != "":
		return v.Address, nil
	case v.IP != "":
		return v.IP, nil
	case x.Address != "":
		return x.Address, nil
	}
	return "", fmt.Errorf("missing server address")
}

func xrayPort(x xrayOutbound) (int, error) {
	if x.Port > 0 {
		return x.Port, nil
	}
	var v struct {
		Port int `json:"port"`
	}
	if len(x.Settings) > 0 {
		_ = json.Unmarshal(x.Settings, &v)
	}
	if v.Port > 0 {
		return v.Port, nil
	}
	return 0, fmt.Errorf("missing server port")
}

// xrayEndpoint returns the server address/port for any supported protocol.
// vless/vmess keep their endpoint nested in settings.vnext; everything else
// uses flat address/port fields.
func xrayEndpoint(x xrayOutbound) (string, int, error) {
	if len(x.Settings) > 0 && bytes.Contains(bytes.TrimSpace(x.Settings), []byte(`"vnext"`)) {
		if addr, port, _, err := xrayVNextOf(x.Settings); err == nil {
			return addr, port, nil
		}
	}
	return xrayAddressPort(x)
}

func xrayAddressPort(x xrayOutbound) (string, int, error) {
	host, err := xrayAddress(x)
	if err != nil {
		return "", 0, err
	}
	port, err := xrayPort(x)
	if err != nil {
		return "", 0, err
	}
	if port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("invalid server port %d", port)
	}
	return host, port, nil
}

func xrayPassword(x xrayOutbound) (string, error) {
	if x.Password != "" {
		return x.Password, nil
	}
	var v struct {
		Password string `json:"password"`
	}
	if len(x.Settings) > 0 {
		_ = json.Unmarshal(x.Settings, &v)
	}
	if v.Password == "" {
		return "", fmt.Errorf("%s: missing password", x.Protocol)
	}
	return v.Password, nil
}

func xrayTransportTLS(x xrayOutbound) (map[string]any, map[string]any, error) {
	var st xrayStreamSettings
	if len(x.Stream) > 0 {
		_ = json.Unmarshal(x.Stream, &st)
	}
	if st.Network == "" {
		st.Network = x.Network
	}
	if st.Security == "" {
		st.Security = x.Security
	}

	transport := map[string]any{}
	switch strings.ToLower(st.Network) {
	case "", "tcp":
	case "ws":
		var ws xrayWSSettings
		if len(st.WSSettings) > 0 {
			_ = json.Unmarshal(st.WSSettings, &ws)
		}
		if ws.Path == "" {
			ws.Path = "/"
		}
		transport["type"] = "ws"
		transport["path"] = ws.Path
		if ws.Host != "" {
			transport["headers"] = map[string]any{"Host": ws.Host}
		}
	case "grpc":
		var g xrayGRPCSettings
		if len(st.GRPCSettings) > 0 {
			_ = json.Unmarshal(st.GRPCSettings, &g)
		}
		transport["type"] = "grpc"
		transport["service_name"] = firstNonEmpty(g.ServiceName, "probe")
	case "h2", "http":
		transport["type"] = "http"
	case "httpupgrade":
		var ws xrayWSSettings
		if len(st.WSSettings) > 0 {
			_ = json.Unmarshal(st.WSSettings, &ws)
		}
		transport["type"] = "ws"
		transport["path"] = firstNonEmpty(ws.Path, "/upgrade")
	default:
		return nil, nil, fmt.Errorf("unsupported Xray transport %q", st.Network)
	}

	tls := map[string]any{}
	switch strings.ToLower(st.Security) {
	case "", "none":
		// plaintext transport is allowed (no TLS block is added)
	case "tls":
		var tlsSet xrayTLSSettings
		if len(st.TLSSettings) > 0 {
			_ = json.Unmarshal(st.TLSSettings, &tlsSet)
		}
		tls["enabled"] = true
		tls["server_name"] = firstNonEmpty(tlsSet.ServerName, x.SNI, x.Address)
		if tlsSet.Fingerprint != "" {
			tls["utls"] = map[string]any{"enabled": true, "fingerprint": tlsSet.Fingerprint}
		}
		if tlsSet.Alpn != "" {
			tls["alpn"] = strings.Split(tlsSet.Alpn, ",")
		}
		if tlsSet.AllowInsecure || x.AllowInsecure {
			tls["insecure"] = true
		}
	case "reality":
		var rSet xrayRealitySettings
		if len(st.RealitySettings) > 0 {
			_ = json.Unmarshal(st.RealitySettings, &rSet)
		}
		tls["enabled"] = true
		tls["server_name"] = firstNonEmpty(rSet.ServerName, x.SNI, x.Address)
		if rSet.Fingerprint != "" {
			tls["utls"] = map[string]any{"enabled": true, "fingerprint": rSet.Fingerprint}
		}
		tls["reality"] = map[string]any{
			"enabled":    true,
			"public_key": rSet.PublicKey,
			"short_id":   rSet.ShortID,
		}
	default:
		return nil, nil, fmt.Errorf("unsupported security %q", st.Security)
	}
	if len(transport) > 0 {
		return transport, tls, nil
	}
	if len(tls) > 0 {
		// Plain TCP with TLS: no transport block, but the TLS block is
		// still meaningful and must not be dropped.
		return nil, tls, nil
	}
	return nil, nil, nil
}
