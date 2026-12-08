package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/kalitkin/router/internal/profile"
)

const (
	standalonePollInterval = 10 * time.Second
	standaloneRefreshTicks = 180 // ~30 min between URL profile refreshes
	standaloneFetchTimeout = 60 * time.Second
)

// mode returns the effective run mode for logging ("managed" default).
func (a *Agent) mode() string {
	if a.cfg.Mode == "standalone" {
		return "standalone"
	}
	return "managed"
}

// standaloneReconcileLoop is the Standalone-mode counterpart of
// reconcileLoop (Brief §3.2): it polls the local profile store for the
// active profile and applies it through the same safe path as managed
// mode (backup -> apply -> rollback to last-known-good on failure).
// URL-backed profiles are refreshed periodically; the router fetches
// subscriptions itself, secrets never leave the device.
func (a *Agent) standaloneReconcileLoop(ctx context.Context) {
	a.applyFromDisk()

	lastHash := ""
	a.standaloneCheck(&lastHash)

	ticker := time.NewTicker(standalonePollInterval)
	defer ticker.Stop()

	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick++
			if tick%standaloneRefreshTicks == 0 {
				a.standaloneRefresh()
			}
			a.standaloneCheck(&lastHash)
		}
	}
}

func (a *Agent) standaloneCheck(lastHash *string) {
	id := a.store.ActiveID()
	if id == "" {
		return
	}
	meta, cfgBytes, err := a.store.Get(id)
	if err != nil {
		a.log.Printf("standalone: get active profile %q: %v", id, err)
		return
	}
	if len(cfgBytes) == 0 {
		a.log.Printf("standalone: active profile %s has no config bytes", id)
		return
	}
	h := profile.HashBytes(cfgBytes)
	if h == *lastHash {
		return
	}

	a.log.Printf("standalone: applying profile %s (%q) hash=%s…", id, meta.Name, h[:12])

	if err := a.applyProfileConfig(id, cfgBytes); err != nil {
		*lastHash = h // don't retry the same broken config every tick
		if lkg, ok := a.store.LastKnownGood(); ok && lkg.ID != id {
			a.log.Printf("standalone: reactivating last-known-good profile %s", lkg.ID)
			_ = a.store.SetActive(lkg.ID)
		}
		return
	}
	*lastHash = h
	a.log.Printf("standalone: applied profile %s (%q)", id, meta.Name)
}

func (a *Agent) standaloneRefresh() {
	id := a.store.ActiveID()
	if id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), standaloneFetchTimeout)
	defer cancel()
	changed, err := a.lifecycle.Refresh(ctx, id)
	if err != nil {
		a.log.Printf("standalone: refresh %s: %v", id, err)
		return
	}
	if changed {
		a.log.Printf("standalone: profile %s updated by URL refresh", id)
	} else {
		a.log.Printf("standalone: profile %s unchanged after refresh", id)
	}
}

// applyProfileConfig is the shared safe-apply path for stored profiles:
// backup current sing-box config, apply, roll back on failure. On success
// the profile is marked last-known-good + active-state; on failure it is
// marked failed (the active pointer is the caller's responsibility).
func (a *Agent) applyProfileConfig(id string, cfgBytes []byte) error {
	if err := a.sb.Backup(); err != nil {
		a.log.Printf("apply profile %s: backup warning: %v", id, err)
	}
	if err := a.sb.Apply(cfgBytes); err != nil {
		a.log.Printf("apply profile %s: apply failed: %v — rolling back", id, err)
		if rbErr := a.sb.Rollback(); rbErr != nil {
			a.log.Printf("apply profile %s: rollback failed: %v", id, rbErr)
		}
		_ = a.store.SetState(id, profile.StateFailed, err.Error())
		return err
	}
	_ = a.store.MarkLastKnownGood(id)
	_ = a.store.SetState(id, profile.StateActive, "")
	if saved := a.readSavedServer(); saved != "" {
		if cur, _ := a.sb.CurrentServer(); cur != saved {
			if err := a.sb.SwitchServer(saved); err != nil {
				a.log.Printf("apply profile %s: restore selector %q: %v", id, saved, err)
			}
		}
	}
	return nil
}

// activateStoredProfile applies a stored profile and, only on success,
// makes it the active pointer. Used by cloud profile_activate commands
// and profile_import with activate=1. On failure the previously active
// profile/pointer is untouched (sing-box config was rolled back).
func (a *Agent) activateStoredProfile(id string) error {
	_, cfgBytes, err := a.store.Get(id)
	if err != nil {
		return err
	}
	if len(cfgBytes) == 0 {
		return fmt.Errorf("profile %s has no config", id)
	}
	if err := a.applyProfileConfig(id, cfgBytes); err != nil {
		return err
	}
	return a.store.SetActive(id)
}
