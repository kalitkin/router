package agent

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// execProfileImport handles the profile_import cloud command: the router
// fetches/parses/validates the source itself (Brief §16 — the backend
// passes a command, it does not download the subscription on the user's
// behalf). Params: url XOR content_b64, optional name, activate=1 to also
// apply. Import success is reported even if activation then fails — the
// profile is stored either way and its state reflects the apply outcome.
func (a *Agent) execProfileImport(cmd *Command) CommandResult {
	name := cmd.Params["name"]
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	var metaID, state string
	var outbounds int
	var err error
	switch {
	case cmd.Params["url"] != "":
		m, e := a.lifecycle.ImportURL(ctx, cmd.Params["url"], name)
		metaID, state, outbounds, err = m.ID, m.State, m.OutboundCount, e
	case cmd.Params["content_b64"] != "":
		data, derr := decodeBase64Loose(cmd.Params["content_b64"])
		if derr != nil {
			return failResult(cmd.ID, fmt.Sprintf("decode content_b64: %v", derr))
		}
		m, e := a.lifecycle.ImportData(data, "", name)
		metaID, state, outbounds, err = m.ID, m.State, m.OutboundCount, e
	default:
		return failResult(cmd.ID, "missing param: url or content_b64")
	}
	if err != nil {
		return failResult(cmd.ID, err.Error())
	}

	output := map[string]string{
		"profile_id": metaID,
		"state":      state,
		"outbounds":  strconv.Itoa(outbounds),
	}
	a.log.Printf("command %s: imported profile %s (%s)", cmd.ID, metaID, state)

	if cmd.Params["activate"] == "1" {
		if aerr := a.activateStoredProfile(metaID); aerr != nil {
			output["activated"] = "false"
			output["activate_error"] = aerr.Error()
			a.log.Printf("command %s: activation of %s failed: %v", cmd.ID, metaID, aerr)
		} else {
			output["activated"] = "true"
		}
	}
	return CommandResult{ID: cmd.ID, Success: true, Output: output}
}

func decodeBase64Loose(s string) ([]byte, error) {
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		}
		return r
	}, s)
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	pad := (4 - len(s)%4) % 4
	if pad > 0 {
		padded := s + strings.Repeat("=", pad)
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			if b, err := enc.DecodeString(padded); err == nil {
				return b, nil
			}
		}
	}
	return nil, fmt.Errorf("invalid base64")
}
