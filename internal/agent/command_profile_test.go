package agent

import (
	"context"
	"encoding/base64"
	"io"
	"log"
	"testing"

	"github.com/kalitkin/router/internal/profile"
	"github.com/kalitkin/router/internal/singbox"
)

func newTestAgent(t *testing.T) *Agent {
	t.Helper()
	dir := t.TempDir()
	a := &Agent{
		cfg:   Config{Dir: dir, Mode: "managed"},
		sb:    singbox.NewManager(dir),
		log:   log.New(io.Discard, "", 0),
		store: profile.NewStore(dir),
	}
	a.lifecycle = &profile.Lifecycle{Store: a.store, SkipCheck: true}
	return a
}

const cmdTestURILines = "vless://11111111-2222-3333-4444-555555555555@a.example.com:443?security=tls#SrvOne\n"

func TestExecuteProfileImportContentB64(t *testing.T) {
	a := newTestAgent(t)
	cmd := &Command{
		ID:   "cmd-1",
		Type: "profile_import",
		Params: map[string]string{
			"content_b64": base64.StdEncoding.EncodeToString([]byte(cmdTestURILines)),
		},
	}
	res := a.executeCommand(cmd)
	if !res.Success {
		t.Fatalf("profile_import failed: %+v", res)
	}
	id := res.Output["profile_id"]
	if id == "" {
		t.Fatalf("no profile_id in output: %v", res.Output)
	}
	if _, _, err := a.store.Get(id); err != nil {
		t.Errorf("imported profile not in store: %v", err)
	}
}

func TestExecuteProfileImportURLStubFetch(t *testing.T) {
	a := newTestAgent(t)
	a.lifecycle.FetchFunc = func(ctx context.Context, rawURL string) ([]byte, error) {
		return []byte(cmdTestURILines), nil
	}
	cmd := &Command{
		ID:   "cmd-2",
		Type: "profile_import",
		Params: map[string]string{
			"url":      "https://provider.example/sub?token=x",
			"activate": "1",
		},
	}
	res := a.executeCommand(cmd)
	if !res.Success {
		t.Fatalf("profile_import url failed: %+v", res)
	}
	// Activation attempts a real sing-box apply; on a dev/CI box without
	// sing-box service it fails gracefully — import itself must succeed.
	if res.Output["activated"] != "true" && res.Output["activated"] != "false" {
		t.Errorf("activated output = %q, want true/false", res.Output["activated"])
	}
}

func TestExecuteProfileActivateUnknownFails(t *testing.T) {
	a := newTestAgent(t)
	res := a.executeCommand(&Command{ID: "c3", Type: "profile_activate", Params: map[string]string{"profile_id": "nope"}})
	if res.Success {
		t.Error("activate unknown profile: expected failure")
	}
}

func TestExecuteProfileDelete(t *testing.T) {
	a := newTestAgent(t)
	meta, err := a.lifecycle.ImportData([]byte(cmdTestURILines), "", "")
	if err != nil {
		t.Fatal(err)
	}
	res := a.executeCommand(&Command{ID: "c4", Type: "profile_delete", Params: map[string]string{"profile_id": meta.ID}})
	if !res.Success {
		t.Fatalf("profile_delete failed: %+v", res)
	}
	if _, _, err := a.store.Get(meta.ID); err == nil {
		t.Error("profile still in store after delete")
	}
}

func TestExecuteProfileRefreshFileFails(t *testing.T) {
	a := newTestAgent(t)
	meta, err := a.lifecycle.ImportData([]byte(cmdTestURILines), "", "")
	if err != nil {
		t.Fatal(err)
	}
	res := a.executeCommand(&Command{ID: "c5", Type: "profile_refresh", Params: map[string]string{"profile_id": meta.ID}})
	if res.Success {
		t.Error("refresh of file profile: expected failure (no URL source)")
	}
}

func TestExecuteUseCloudClearsActive(t *testing.T) {
	a := newTestAgent(t)
	meta, err := a.lifecycle.ImportData([]byte(cmdTestURILines), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.SetActive(meta.ID); err != nil {
		t.Fatal(err)
	}
	res := a.executeCommand(&Command{ID: "c6", Type: "use_cloud"})
	if !res.Success {
		t.Fatalf("use_cloud failed: %+v", res)
	}
	if got := a.store.ActiveID(); got != "" {
		t.Errorf("ActiveID after use_cloud = %q, want empty", got)
	}
}

func TestProfileInfosReport(t *testing.T) {
	a := newTestAgent(t)
	mk := func(id, name string) profile.Meta {
		return profile.Meta{
			ID: id, Name: name, SourceType: "uri_file", Parser: "uri/v1",
			State: profile.StateValidated, OutboundCount: 1, ConfigHash: "h-" + id,
		}
	}
	if err := a.store.Save(mk("p-one", "One"), nil, []byte("{}"), ""); err != nil {
		t.Fatal(err)
	}
	if err := a.store.Save(mk("p-two", "Two"), nil, []byte("{}"), ""); err != nil {
		t.Fatal(err)
	}
	if err := a.store.SetActive("p-two"); err != nil {
		t.Fatal(err)
	}
	if err := a.store.MarkLastKnownGood("p-two"); err != nil {
		t.Fatal(err)
	}

	infos := a.profileInfos()
	if len(infos) != 2 {
		t.Fatalf("len(infos) = %d, want 2", len(infos))
	}
	for _, in := range infos {
		if in.ID == "p-two" {
			if !in.Active {
				t.Error("p-two should be marked active")
			}
			if !in.LastKnownGood {
				t.Error("p-two should be marked last_known_good")
			}
		}
		if in.ID == "p-one" && in.Active {
			t.Error("p-one must not be active")
		}
	}
}

func TestApplyStoredProfileFailureRecordsState(t *testing.T) {
	a := newTestAgent(t)
	meta, err := a.lifecycle.ImportData([]byte(cmdTestURILines), "", "")
	if err != nil {
		t.Fatal(err)
	}
	// No sing-box service on this box: Apply must fail and be recorded,
	// without touching the active pointer.
	if err := a.activateStoredProfile(meta.ID); err == nil {
		t.Fatal("expected apply failure without sing-box service")
	}
	got, _, _ := a.store.Get(meta.ID)
	if got.State != profile.StateFailed {
		t.Errorf("state = %q, want failed (err=%q)", got.State, got.LastError)
	}
	if a.store.ActiveID() != "" {
		t.Errorf("active pointer changed on failed apply: %q", a.store.ActiveID())
	}
}
