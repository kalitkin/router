package profile

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testURILines = "vless://11111111-2222-3333-4444-555555555555@a.example.com:443?security=tls#SrvOne\n"

func newTestLifecycle(t *testing.T) (*Lifecycle, *Store) {
	t.Helper()
	store := NewStore(t.TempDir())
	lc := &Lifecycle{
		Store: store,
		ValidateFunc: func(configPath string) error {
			data, err := os.ReadFile(configPath)
			if err != nil {
				return err
			}
			if !strings.Contains(string(data), `"outbounds"`) {
				return fmt.Errorf("candidate config missing outbounds")
			}
			return nil
		},
	}
	return lc, store
}

func TestImportDataValidatesAndStores(t *testing.T) {
	lc, store := newTestLifecycle(t)
	meta, err := lc.ImportData([]byte(testURILines), "", "")
	if err != nil {
		t.Fatalf("ImportData: %v", err)
	}
	if meta.State != StateValidated {
		t.Errorf("State = %q, want validated", meta.State)
	}
	if meta.SourceType != "uri_file" {
		t.Errorf("SourceType = %q, want uri_file", meta.SourceType)
	}
	if !ValidID(meta.ID) {
		t.Errorf("ID %q not valid", meta.ID)
	}
	got, cfg, err := store.Get(meta.ID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if got.ID != meta.ID || len(cfg) == 0 {
		t.Errorf("stored meta=%+v cfgLen=%d", got, len(cfg))
	}
}

func TestImportDataValidatorFailureStoresNothing(t *testing.T) {
	lc, store := newTestLifecycle(t)
	lc.ValidateFunc = func(string) error { return fmt.Errorf("sing-box check: bad config") }

	_, err := lc.ImportData([]byte(testURILines), "", "")
	if err == nil {
		t.Fatal("expected validation error")
	}
	list, _ := store.List()
	if len(list) != 0 {
		t.Errorf("profile was stored despite validation failure: %v", list)
	}
}

func TestImportURLViaStubFetch(t *testing.T) {
	lc, store := newTestLifecycle(t)
	lc.FetchFunc = func(ctx context.Context, rawURL string) ([]byte, error) {
		return []byte(testURILines), nil
	}
	meta, err := lc.ImportURL(context.Background(), "https://provider.example/sub?token=abc", "")
	if err != nil {
		t.Fatalf("ImportURL: %v", err)
	}
	if meta.SourceType != "uri_url" {
		t.Errorf("SourceType = %q, want uri_url", meta.SourceType)
	}
	url, err := store.SourceURL(meta.ID)
	if err != nil || url == "" {
		t.Errorf("SourceURL = %q err=%v", url, err)
	}
}

func TestFetchURLBlocksPrivateResolution(t *testing.T) {
	old := dnsLookupIP
	defer func() { dnsLookupIP = old }()
	dnsLookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("10.0.0.5")}, nil
	}
	_, err := FetchURL(context.Background(), "https://internal.example/sub")
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Errorf("err = %v, want blocked private address", err)
	}
}

func TestFetchURLBlocksLoopbackLiteral(t *testing.T) {
	_, err := FetchURL(context.Background(), "http://127.0.0.1:8080/sub")
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Errorf("err = %v, want blocked loopback", err)
	}
}

func TestFetchURLRejectsBadScheme(t *testing.T) {
	_, err := FetchURL(context.Background(), "ftp://example.com/sub")
	if err == nil || !strings.Contains(err.Error(), "scheme") {
		t.Errorf("err = %v, want scheme rejection", err)
	}
}

func TestFetchURLRealHTTPServer(t *testing.T) {
	// Exercises the real fetch path against a public-IP-looking test server
	// by stubbing DNS to a public address while dialing stays overridden:
	// simpler — spin server and allow via lookup returning its dial IP is
	// loopback, which the guard blocks by design. So instead assert the
	// guard (not the transport) is what stops loopback, by checking the
	// error is the SSRF block, already covered above. Here: scheme+path
	// sanity through a stubbed transport is covered by ImportURL tests.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(testURILines))
	}))
	defer srv.Close()
	_, err := FetchURL(context.Background(), srv.URL)
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Errorf("loopback httptest must be blocked by SSRF guard, got err=%v", err)
	}
}

func TestRefreshDetectsChangeAndUnchanged(t *testing.T) {
	lc, store := newTestLifecycle(t)
	body := testURILines
	lc.FetchFunc = func(ctx context.Context, rawURL string) ([]byte, error) {
		return []byte(body), nil
	}
	meta, err := lc.ImportURL(context.Background(), "https://provider.example/sub", "")
	if err != nil {
		t.Fatalf("ImportURL: %v", err)
	}

	unchanged, err := lc.Refresh(context.Background(), meta.ID)
	if err != nil {
		t.Fatalf("Refresh (same): %v", err)
	}
	if !unchanged {
		t.Error("Refresh with identical body reported change")
	}

	body = "trojan://newpw@b.example.com:443#SrvTwo\n"
	unchanged, err = lc.Refresh(context.Background(), meta.ID)
	if err != nil {
		t.Fatalf("Refresh (changed): %v", err)
	}
	if unchanged {
		t.Error("Refresh with changed body reported unchanged")
	}
	got, cfg, err := store.Get(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.OutboundCount != 1 || !strings.Contains(string(cfg), "trojan") {
		t.Errorf("after refresh: meta=%+v cfg=%s", got, cfg)
	}
	if got.LastFetchAt == nil {
		t.Error("LastFetchAt not set after refresh")
	}
}

func TestRefreshFileProfileFails(t *testing.T) {
	lc, _ := newTestLifecycle(t)
	meta, err := lc.ImportData([]byte(testURILines), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lc.Refresh(context.Background(), meta.ID); err == nil {
		t.Error("Refresh on file profile: expected error (no URL source)")
	}
}

func TestDiscoverSingBoxBinaryFromLayout(t *testing.T) {
	base := t.TempDir() // acts as /etc/vpn equivalent root: <tmp>/etc/vpn
	creds := filepath.Join(base, "etc", "vpn")
	binDir := filepath.Join(base, "usr", "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(binDir, "sing-box")
	if err := os.WriteFile(binPath, []byte("fake"), 0644); err != nil {
		t.Fatal(err)
	}
	// Discovery requires the executable bit on non-Windows platforms.
	_ = os.Chmod(binPath, 0755)
	got := DiscoverSingBoxBinary(creds)
	want := filepath.Clean(binPath)
	if got != want {
		t.Errorf("DiscoverSingBoxBinary = %q, want %q", got, want)
	}
}

func TestValidateMissingBinaryFails(t *testing.T) {
	lc, _ := newTestLifecycle(t)
	lc.ValidateFunc = nil
	lc.BinaryPath = filepath.Join(t.TempDir(), "no-such-sing-box")
	if err := lc.ValidateConfig([]byte(`{"outbounds":[]}`)); err == nil {
		t.Error("expected error for missing sing-box binary")
	} else if !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want 'not found'", err)
	}
}

func TestImportDataMergesBypassFile(t *testing.T) {
	lc, store := newTestLifecycle(t)
	if err := os.WriteFile(filepath.Join(store.baseDir, "bypass_domains.txt"), []byte("# comment\nexample-ru.com\n\n"), 0644); err != nil {
		t.Fatal(err)
	}
	meta, err := lc.ImportData([]byte(testURILines), "", "")
	if err != nil {
		t.Fatalf("ImportData: %v", err)
	}
	_, cfg, err := store.Get(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), "example-ru.com") {
		t.Error("bypass file domain not merged into config")
	}
	if !strings.Contains(string(cfg), "yandex.ru") {
		t.Error("default bypass domain missing")
	}
}
