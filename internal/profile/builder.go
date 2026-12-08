package profile

import (
	"fmt"
)

// DefaultBypassDomains are Russian services that go direct (no tunnel) in
// configs built from raw URIs. Full lists live in files/bypass_*.txt and are
// merged by the lifecycle when present on the device.
var DefaultBypassDomains = []string{
	"yandex.ru", "yandex.net", "ya.ru", "yandexwebcache.net",
	"vk.com", "ok.ru", "mail.ru", "dzen.ru",
	"gosuslugi.ru", "sberbank.ru", "tbank.ru", "tinkoff.ru",
	"avito.ru", "wildberries.ru", "ozon.ru",
	"kinopoisk.ru", "rutube.ru", "habr.com", "pikabu.ru",
	"vc.ru", "dtf.ru", "lenta.ru", "rbc.ru", "vedomosti.ru",
	"kommersant.ru", "gazeta.ru", "championat.com", "sports.ru",
	"kanobu.ru", "stopgame.ru",
}

// DefaultBypassIPs are well-known RU CIDRs routed direct by default.
var DefaultBypassIPs = []string{
	"77.88.0.0/18", // Yandex
}

// tunInbound is the placeholder inbound used in imported configs. The
// singbox.Manager patch step (patchRouterConfig) replaces it with
// redirect+tproxy inbounds suitable for OpenWrt/Keenetic at apply time.
func tunInbound() map[string]any {
	return map[string]any{
		"type":           "tun",
		"tag":            "tun-in",
		"interface_name": "singtun0",
		"address":        []string{"172.19.0.1/30"},
		"mtu":            9000,
		"auto_route":     false,
		"strict_route":   false,
	}
}

func defaultDNSBlock() map[string]any {
	return map[string]any{
		"servers": []any{
			map[string]any{"tag": "local", "type": "local"},
			map[string]any{"tag": "remote", "type": "https", "server": "1.1.1.1", "detour": "proxy"},
		},
		"final": "remote",
	}
}

// dedupeTags assigns missing tags and makes all outbound tags unique.
func dedupeTags(obs []map[string]any, warnings *[]string) {
	seen := map[string]int{}
	for i, ob := range obs {
		tag, _ := ob["tag"].(string)
		if tag == "" {
			tag = fmt.Sprintf("out-%d", i+1)
			ob["tag"] = tag
			*warnings = append(*warnings, fmt.Sprintf("outbound #%d had no tag, assigned %q", i+1, tag))
		}
		for {
			n := seen[tag]
			seen[tag] = n + 1
			if n == 0 {
				break
			}
			newTag := fmt.Sprintf("%s-%d", tag, n+1)
			*warnings = append(*warnings, fmt.Sprintf("duplicate outbound tag %q renamed to %q", tag, newTag))
			tag = newTag
			ob["tag"] = tag
		}
	}
}

// buildConfig assembles a minimal sing-box config around imported proxy
// outbounds (from URI parsing). The result goes through the same
// normalization as provider JSON, so selector/urltest/direct are added
// there. patchRouterConfig at apply time swaps the TUN inbound for
// redirect+tproxy and rewrites the "tun-in" references below.
func buildConfig(obs []map[string]any, domains, ips []string) ([]byte, []string, error) {
	var warnings []string
	dedupeTags(obs, &warnings)

	rules := []any{
		map[string]any{"inbound": "tun-in", "action": "sniff"},
		map[string]any{"inbound": "tun-in", "protocol": "dns", "action": "hijack-dns"},
	}
	if len(domains) > 0 {
		ds := make([]any, len(domains))
		for i, d := range domains {
			ds[i] = d
		}
		rules = append(rules, map[string]any{
			"inbound": "tun-in", "domain_suffix": ds, "outbound": "direct",
		})
	}
	if len(ips) > 0 {
		cidrs := make([]any, len(ips))
		for i, c := range ips {
			cidrs[i] = c
		}
		rules = append(rules, map[string]any{
			"inbound": "tun-in", "ip_cidr": cidrs, "outbound": "direct",
		})
	}
	rules = append(rules, map[string]any{
		"inbound": "tun-in", "ip_is_private": true, "outbound": "direct",
	})

	anyObs := make([]any, len(obs))
	for i, ob := range obs {
		anyObs[i] = ob
	}
	cfg := map[string]any{
		"dns":       defaultDNSBlock(),
		"inbounds":  []any{tunInbound()},
		"outbounds": anyObs,
		"route": map[string]any{
			"rules": rules,
			"final": "proxy",
		},
	}
	// Serialize then run through the JSON normalization path so both import
	// routes share selector/direct/urltest handling.
	raw, err := marshalJSON(cfg)
	if err != nil {
		return nil, nil, err
	}
	normalized, normWarnings, _, err := normalizeSingBox(raw)
	if err != nil {
		return nil, nil, err
	}
	return normalized, append(warnings, normWarnings...), nil
}
