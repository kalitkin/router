package profile

import (
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// ── Clash YAML (Meta/Clash/Clash.Meta style) ──────────────────────────────────
//
// Clash configs describe the same reality as sing-box outbounds, but through a
// different schema (`proxies:` list + `proxy-groups:` + `rules:`). For the
// router only the proxy endpoints matter: groups and rules are flattened into
// the sing-box selector/urltest pair produced by normalizeSingBox.

// clashProxy is the subset of the Clash `proxies:` mapping we understand.
type clashProxy struct {
	Name   string `yaml:"name"`
	Type   string `yaml:"type"`
	Server string `yaml:"server"`
	Port   int    `yaml:"port"`
	// vless / trojan shared
	UUID     string `yaml:"uuid"`
	Password string `yaml:"password"`
	Flow     string `yaml:"flow"`
	TLS      bool   `yaml:"tls"`
	SNI      string `yaml:"sni"`
	FP       string `yaml:"fp"`
	ALPN     string `yaml:"alpn"`
	Network  string `yaml:"network"`
	Path     string `yaml:"path"`
	Host     string `yaml:"host"`
	Service  string `yaml:"service-name"`
	// shadowsocks
	Cipher string `yaml:"cipher"`
	// hysteria2
	Obfs         string `yaml:"obfs"`
	ObfsPassword string `yaml:"obfs-password"`
	UpMBps       int    `yaml:"upMbps"`
	DownMBps     int    `yaml:"downMbps"`
	UDP          bool   `yaml:"udp"`
}

// clashDocument is the top level of a Clash config. Only `proxies` is required;
// `proxy-groups` and `rules` are intentionally not decoded (they are flattened
// into the sing-box selector, not replayed).
type clashDocument struct {
	Proxies []clashProxy `yaml:"proxies"`
}

// parseClashYAML converts a Clash `proxies:` list into sing-box outbounds and
// completes the config with the usual invariants (selector, direct, tun).
func parseClashYAML(data []byte) (*Result, error) {
	var doc clashDocument
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("unsupported config format: not valid YAML (%v)", err)
	}
	if len(doc.Proxies) == 0 {
		return nil, fmt.Errorf("unsupported config format: no proxies in clash-yaml config")
	}

	warnings := make([]string, 0, len(doc.Proxies))
	outbounds := make([]map[string]any, 0, len(doc.Proxies))
	for i, p := range doc.Proxies {
		ob, err := clashToOutbound(p)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("proxy %q skipped (%v)", p.Name, err))
			continue
		}
		if ob["tag"] == "" {
			if p.Name != "" {
				ob["tag"] = p.Name
			} else {
				ob["tag"] = fmt.Sprintf("proxy-%d", i+1)
				warnings = append(warnings, fmt.Sprintf("proxy #%d has no name, used as index %d", i, i+1))
			}
		}
		outbounds = append(outbounds, ob)
	}
	if len(outbounds) == 0 {
		return nil, fmt.Errorf("unsupported config format: no supported proxy types found (vless/trojan/hysteria2/ss only)")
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
		Parser:    ParserClashYAML,
		Warnings:  warnings,
		Outbounds: count,
		Name:      firstProxyTag(normalized),
	}, nil
}

func clashToOutbound(p clashProxy) (map[string]any, error) {
	ob := map[string]any{}
	switch strings.ToLower(p.Type) {
	case "vless", "trojan", "hysteria2", "ss", "shadowsocks":
	default:
		return nil, fmt.Errorf("unsupported proxy type %q (only vless/trojan/hysteria2/ss are carried to the router)", p.Type)
	}
	if p.Server == "" || p.Port <= 0 {
		return nil, fmt.Errorf("missing server/port")
	}
	ob["type"] = strings.ToLower(p.Type)
	ob["server"] = p.Server
	ob["server_port"] = p.Port

	switch strings.ToLower(p.Type) {
	case "vless":
		if p.UUID == "" {
			return nil, fmt.Errorf("missing uuid")
		}
		ob["uuid"] = p.UUID
		if p.Flow != "" {
			ob["flow"] = p.Flow
		}
		if p.TLS || p.Network != "tcp" {
			ob["tls"] = clashTLS(p)
		}
		if tr, err := clashTransport(p); err != nil {
			return nil, err
		} else if tr != nil {
			ob["transport"] = tr
		}
	case "trojan":
		if p.Password == "" {
			return nil, fmt.Errorf("missing password")
		}
		ob["password"] = p.Password
		if p.TLS {
			ob["tls"] = clashTLS(p)
		}
		if tr, err := clashTransport(p); err != nil {
			return nil, err
		} else if tr != nil {
			ob["transport"] = tr
		}
	case "ss", "shadowsocks":
		if p.Cipher == "" {
			return nil, fmt.Errorf("missing cipher")
		}
		ob["method"] = p.Cipher
		ob["password"] = p.Password
	case "hysteria2":
		if p.Password == "" {
			return nil, fmt.Errorf("missing password")
		}
		ob["tls"] = map[string]any{"enabled": true, "server_name": firstNonEmpty(p.SNI, p.Server)}
		if obf := strings.ToLower(p.Obfs); obf == "salamander" || obf == "safemoon" {
			ob["obfs"] = map[string]any{"type": "salamander", "password": p.ObfsPassword}
		}
		if p.UDP {
			ob["udp"] = true
		}
		if p.UpMBps > 0 || p.DownMBps > 0 {
			ob["up_mbps"] = p.UpMBps
			ob["down_mbps"] = p.DownMBps
		}
	}
	return ob, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func clashTLS(p clashProxy) map[string]any {
	tls := map[string]any{"enabled": true, "server_name": firstNonEmpty(p.SNI, p.Server)}
	if p.FP != "" {
		tls["utls"] = map[string]any{"enabled": true, "fingerprint": p.FP}
	}
	if p.ALPN != "" {
		tls["alpn"] = strings.Split(p.ALPN, ",")
	}
	return tls
}

func clashTransport(p clashProxy) (map[string]any, error) {
	switch strings.ToLower(p.Network) {
	case "", "tcp":
		return nil, nil
	case "ws":
		tr := map[string]any{"type": "ws", "path": firstNonEmpty(p.Path, "/")}
		if p.Host != "" {
			tr["headers"] = map[string]any{"Host": p.Host}
		}
		return tr, nil
	case "grpc":
		return map[string]any{"type": "grpc", "service_name": firstNonEmpty(p.Service, "probe")}, nil
	case "h2", "http2", "http":
		tr := map[string]any{"type": "http"}
		if p.Host != "" {
			tr["host"] = []string{p.Host}
		}
		if p.Path != "" {
			tr["path"] = p.Path
		}
		return tr, nil
	default:
		return nil, fmt.Errorf("unsupported network %q", p.Network)
	}
}
