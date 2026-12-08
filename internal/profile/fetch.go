package profile

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxFetchBytes caps subscription downloads (same order as the API client's
// 2MB sing-box config cap).
const maxFetchBytes = 2 * 1024 * 1024

const maxFetchURLLen = 2048

// dnsLookupIP is a seam for tests; production uses the system resolver.
var dnsLookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

// checkFetchURL validates a subscription URL before fetching: http/https
// only, and the host must not resolve to private/loopback/link-local
// addresses (SSRF guard — Brief §10). Note the residual DNS-rebinding TOCTOU
// window between this check and dial; pinning the dialer to the checked IPs
// is a future hardening step, the check still stops direct private targets.
func checkFetchURL(ctx context.Context, rawURL string) (*url.URL, error) {
	if len(rawURL) > maxFetchURLLen {
		return nil, fmt.Errorf("url too long (%d > %d bytes)", len(rawURL), maxFetchURLLen)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported url scheme %q (only http/https)", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("url has no host")
	}
	if strings.EqualFold(host, "localhost") {
		return nil, fmt.Errorf("blocked fetch to localhost")
	}

	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		resolved, err := dnsLookupIP(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("dns lookup %s: %w", host, err)
		}
		ips = resolved
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("dns lookup %s: no addresses", host)
	}
	for _, ip := range ips {
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
			return nil, fmt.Errorf("blocked fetch to private/loopback address %s (%s)", host, ip)
		}
	}
	return u, nil
}

// FetchURL downloads a subscription body with SSRF checks, redirect
// re-validation, size cap and timeout. The router fetching its own
// subscription (rather than the cloud fetching on its behalf) is the
// preferred shape per Brief §3.1/§10.
func FetchURL(ctx context.Context, rawURL string) ([]byte, error) {
	if _, err := checkFetchURL(ctx, rawURL); err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			_, err := checkFetchURL(req.Context(), req.URL.String())
			return err
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "BackDoor-Router/1.0 subscription-fetcher")
	req.Header.Set("Accept", "application/json, text/plain, */*")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes+1))
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	if len(body) > maxFetchBytes {
		return nil, fmt.Errorf("fetch: response exceeds %d bytes", maxFetchBytes)
	}
	return body, nil
}
