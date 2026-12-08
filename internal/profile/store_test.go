package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testMeta(id, name string) Meta {
	return Meta{
		ID:            id,
		Name:          name,
		SourceType:    "singbox_json_file",
		RawHash:       "rawhash-" + id,
		ConfigHash:    "cfghash-" + id,
		Parser:        "singbox-json/v1",
		State:         StateValidated,
		OutboundCount: 1,
	}
}

func TestStoreSaveGetRoundTrip(t *testing.T) {
	s := NewStore(t.TempDir())
	m := testMeta("home-1", "Home")
	raw := []byte("raw-source")
	cfg := []byte(`{"outbounds":[]}`)

	if err := s.Save(m, raw, cfg, ""); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, gotCfg, err := s.Get("home-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Name != "Home" || got.RawHash != "rawhash-home-1" {
		t.Errorf("Get meta = %+v", got)
	}
	if string(gotCfg) != string(cfg) {
		t.Errorf("config bytes = %s", gotCfg)
	}
	if got.CreatedAt.IsZero() {
		t.Error("CreatedAt was not set")
	}
}

func TestStoreListSortedByCreatedAt(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, id := range []string{"b-prof", "a-prof"} {
		if err := s.Save(testMeta(id, id), nil, []byte("{}"), ""); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
	}
	list, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("List len = %d, want 2", len(list))
	}
	if list[0].ID != "b-prof" || list[1].ID != "a-prof" {
		t.Errorf("List order = %s,%s want b-prof,a-prof (insertion/created order)", list[0].ID, list[1].ID)
	}
}

func TestStoreActivePointerAndDeleteActive(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.Save(testMeta("p1", "One"), nil, []byte("{}"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(testMeta("p2", "Two"), nil, []byte("{}"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetActive("p2"); err != nil {
		t.Fatalf("SetActive: %v", err)
	}
	if got := s.ActiveID(); got != "p2" {
		t.Errorf("ActiveID = %q, want p2", got)
	}
	if err := s.Delete("p2"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := s.ActiveID(); got != "" {
		t.Errorf("ActiveID after deleting active = %q, want empty", got)
	}
	if _, _, err := s.Get("p2"); err == nil {
		t.Error("Get deleted profile: expected error")
	}
}

func TestStoreSetActiveUnknownID(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.SetActive("nope"); err == nil {
		t.Error("SetActive unknown id: expected error")
	}
}

func TestStoreMarkLastKnownGoodClearsOthers(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, id := range []string{"p1", "p2"} {
		if err := s.Save(testMeta(id, id), nil, []byte("{}"), ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.MarkLastKnownGood("p1"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkLastKnownGood("p2"); err != nil {
		t.Fatal(err)
	}
	lkg, ok := s.LastKnownGood()
	if !ok || lkg.ID != "p2" {
		t.Errorf("LastKnownGood = %+v ok=%v, want p2", lkg, ok)
	}
	p1, _, _ := s.Get("p1")
	if p1.LastKnownGood {
		t.Error("p1 still marked LKG after p2 took over")
	}
}

func TestStoreSavePreservesCreatedAt(t *testing.T) {
	s := NewStore(t.TempDir())
	m := testMeta("p1", "One")
	if err := s.Save(m, nil, []byte("{}"), ""); err != nil {
		t.Fatal(err)
	}
	first, _, _ := s.Get("p1")

	time.Sleep(10 * time.Millisecond)
	m2 := testMeta("p1", "One Renamed")
	if err := s.Save(m2, nil, []byte("{}"), ""); err != nil {
		t.Fatal(err)
	}
	second, _, _ := s.Get("p1")
	if !second.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("CreatedAt changed: %v -> %v", first.CreatedAt, second.CreatedAt)
	}
	if second.Name != "One Renamed" {
		t.Errorf("Name not updated: %q", second.Name)
	}
}

func TestStoreRejectsInvalidIDs(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, id := range []string{"", "../evil", "a/b", "UPPER", "with space", strings.Repeat("x", 100)} {
		m := testMeta(id, "x")
		if err := s.Save(m, nil, []byte("{}"), ""); err == nil {
			t.Errorf("Save id %q: expected error", id)
		}
	}
}

func TestStoreSourceURLStoredSeparatelyFromMeta(t *testing.T) {
	s := NewStore(t.TempDir())
	secretURL := "https://provider.example/sub?token=SUPERSECRET"
	if err := s.Save(testMeta("p1", "One"), nil, []byte("{}"), secretURL); err != nil {
		t.Fatal(err)
	}

	got, err := s.SourceURL("p1")
	if err != nil {
		t.Fatalf("SourceURL: %v", err)
	}
	if got != secretURL {
		t.Errorf("SourceURL = %q", got)
	}

	// meta.json on disk must NOT contain the secret query.
	metaBytes, err := os.ReadFile(filepath.Join(s.ProfilesDir(), "p1", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(metaBytes), "SUPERSECRET") {
		t.Error("meta.json leaks the subscription secret")
	}
}

func TestStoreClearActive(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.Save(testMeta("p1", "One"), nil, []byte("{}"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetActive("p1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearActive(); err != nil {
		t.Fatalf("ClearActive: %v", err)
	}
	if got := s.ActiveID(); got != "" {
		t.Errorf("ActiveID after ClearActive = %q", got)
	}
	// Clearing again is a no-op, not an error.
	if err := s.ClearActive(); err != nil {
		t.Errorf("second ClearActive: %v", err)
	}
}

func TestStoreSetStateRecordsError(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.Save(testMeta("p1", "One"), nil, []byte("{}"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetState("p1", StateFailed, "sing-box check: boom"); err != nil {
		t.Fatal(err)
	}
	got, _, _ := s.Get("p1")
	if got.State != StateFailed || got.LastError != "sing-box check: boom" {
		t.Errorf("state=%q err=%q", got.State, got.LastError)
	}
}
