package agent

import (
	"github.com/kalitkin/router/internal/api"
)

// maxReportedProfiles caps heartbeat metadata size on tiny devices.
const maxReportedProfiles = 50

// activeProfileID returns the store's active profile id ("" if none/unset).
func (a *Agent) activeProfileID() string {
	if a.store == nil {
		return ""
	}
	return a.store.ActiveID()
}

// profileInfos builds the secret-free profile metadata reported in
// heartbeat (Brief §3.1: cloud gets ids/names/states/hashes only — never
// URLs, configs or keys).
func (a *Agent) profileInfos() []api.ProfileInfo {
	if a.store == nil {
		return nil
	}
	list, err := a.store.List()
	if err != nil {
		a.log.Printf("heartbeat: list profiles: %v", err)
		return nil
	}
	if len(list) > maxReportedProfiles {
		list = list[:maxReportedProfiles]
	}
	active := a.store.ActiveID()
	out := make([]api.ProfileInfo, 0, len(list))
	for _, m := range list {
		out = append(out, api.ProfileInfo{
			ID:            m.ID,
			Name:          m.Name,
			SourceType:    m.SourceType,
			State:         m.State,
			Outbounds:     m.OutboundCount,
			ConfigHash:    m.ConfigHash,
			LastKnownGood: m.LastKnownGood,
			Active:        m.ID == active,
		})
	}
	return out
}
