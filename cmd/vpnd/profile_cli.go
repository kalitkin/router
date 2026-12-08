package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/kalitkin/router/internal/profile"
)

// runProfileCLI implements `vpnd profile <command>` — local profile
// management for Standalone mode (Brief §4/§5). It only touches the on-disk
// store (plus sing-box check validation); a running daemon applies the
// active profile within ~10s, a stopped one on next start.
func runProfileCLI(args []string) int {
	dir := detectDir()
	var rest []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-dir", "--dir":
			if i+1 >= len(args) {
				return cliErr("flag %s needs a value", args[i])
			}
			dir = args[i+1]
			i++
		default:
			rest = append(rest, args[i])
		}
	}
	if len(rest) == 0 {
		profileUsage()
		return 2
	}

	store := profile.NewStore(dir)
	lc := &profile.Lifecycle{Store: store}

	switch rest[0] {
	case "import":
		return cliImport(lc, store, rest[1:])
	case "list":
		return cliList(store)
	case "activate":
		if len(rest) < 2 {
			return cliErr("activate needs a profile id")
		}
		if err := store.SetActive(rest[1]); err != nil {
			return cliErr("%v", err)
		}
		fmt.Printf("active profile: %s (running daemon applies it within ~10s)\n", rest[1])
		return 0
	case "delete":
		if len(rest) < 2 {
			return cliErr("delete needs a profile id")
		}
		if err := store.Delete(rest[1]); err != nil {
			return cliErr("%v", err)
		}
		fmt.Printf("deleted profile: %s\n", rest[1])
		return 0
	case "refresh":
		if len(rest) < 2 {
			return cliErr("refresh needs a profile id")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		unchanged, err := lc.Refresh(ctx, rest[1])
		if err != nil {
			return cliErr("%v", err)
		}
		if unchanged {
			fmt.Printf("profile %s: unchanged\n", rest[1])
		} else {
			fmt.Printf("profile %s: updated\n", rest[1])
		}
		return 0
	case "status":
		return cliStatus(store, dir)
	case "show":
		if len(rest) < 2 {
			return cliErr("show needs a profile id")
		}
		return cliShow(store, rest[1])
	case "-h", "--help", "help":
		profileUsage()
		return 0
	default:
		profileUsage()
		return 2
	}
}

func cliImport(lc *profile.Lifecycle, store *profile.Store, args []string) int {
	var file, rawURL, name string
	activate := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-file", "--file":
			if i+1 >= len(args) {
				return cliErr("flag %s needs a value", args[i])
			}
			file = args[i+1]
			i++
		case "-url", "--url":
			if i+1 >= len(args) {
				return cliErr("flag %s needs a value", args[i])
			}
			rawURL = args[i+1]
			i++
		case "-name", "--name":
			if i+1 >= len(args) {
				return cliErr("flag %s needs a value", args[i])
			}
			name = args[i+1]
			i++
		case "-activate", "--activate":
			activate = true
		case "-skip-check", "--skip-check":
			lc.SkipCheck = true
		case "-h", "--help":
			profileUsage()
			return 0
		default:
			return cliErr("unknown import flag %q", args[i])
		}
	}

	var meta profile.Meta
	var err error
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	switch {
	case rawURL != "":
		meta, err = lc.ImportURL(ctx, rawURL, name)
	case file != "":
		var data []byte
		data, err = os.ReadFile(file)
		if err == nil {
			meta, err = lc.ImportData(data, "", name)
		}
	default:
		return cliErr("import needs --file <path> or --url <url>")
	}
	if err != nil {
		return cliErr("%v", err)
	}

	for _, w := range meta.Warnings {
		fmt.Printf("warning: %s\n", w)
	}
	fmt.Printf("imported: id=%s name=%q type=%s parser=%s outbounds=%d state=%s\n",
		meta.ID, meta.Name, meta.SourceType, meta.Parser, meta.OutboundCount, meta.State)

	if activate {
		if err := store.SetActive(meta.ID); err != nil {
			return cliErr("%v", err)
		}
		fmt.Println("active profile set (running daemon applies it within ~10s; if vpnd is stopped, start it)")
	}
	return 0
}

func cliList(store *profile.Store) int {
	list, err := store.List()
	if err != nil {
		return cliErr("%v", err)
	}
	active := store.ActiveID()
	if len(list) == 0 {
		fmt.Println("no profiles imported yet (vpnd profile import --file <cfg.json> | --url <subscription>)")
		return 0
	}
	for _, m := range list {
		markers := ""
		if m.ID == active {
			markers += " *active*"
		}
		if m.LastKnownGood {
			markers += " (last-known-good)"
		}
		fmt.Printf("%-28s %-24s %-10s %-18s outbounds=%d%s\n",
			m.ID, m.Name, m.State, m.SourceType, m.OutboundCount, markers)
	}
	return 0
}

func cliStatus(store *profile.Store, dir string) int {
	token, _ := readFile(dir, "token")
	mode := "managed"
	if token == "" {
		mode = "standalone"
	}
	list, err := store.List()
	if err != nil {
		return cliErr("%v", err)
	}
	active := store.ActiveID()
	if active == "" {
		active = "(none)"
	}
	fmt.Printf("mode: %s\ndir: %s\nactive profile: %s\nprofiles: %d\n", mode, dir, active, len(list))
	return 0
}

func cliShow(store *profile.Store, id string) int {
	m, cfg, err := store.Get(id)
	if err != nil {
		return cliErr("%v", err)
	}
	fmt.Printf("profile_id: %s\nname: %s\nsource_type: %s\nparser: %s\nstate: %s\noutbounds: %d\nconfig_bytes: %d\ncreated_at: %s\nupdated_at: %s\n",
		m.ID, m.Name, m.SourceType, m.Parser, m.State, m.OutboundCount, len(cfg),
		m.CreatedAt.Format(time.RFC3339), m.UpdatedAt.Format(time.RFC3339))
	if m.LastKnownGood {
		fmt.Println("last_known_good: true")
	}
	if m.LastFetchAt != nil {
		fmt.Printf("last_fetch_at: %s\n", m.LastFetchAt.Format(time.RFC3339))
	}
	for _, w := range m.Warnings {
		fmt.Printf("warning: %s\n", w)
	}
	if m.LastError != "" {
		fmt.Printf("last_error: %s\n", m.LastError)
	}
	// Deliberately no source URL / secrets printed.
	return 0
}

func cliErr(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "vpnd profile: "+format+"\n", args...)
	return 1
}

func profileUsage() {
	fmt.Fprint(os.Stderr, strings.TrimSpace(`
Usage: vpnd profile [-dir DIR] <command>

Commands:
  import (--file <path> | --url <url>) [--name NAME] [--activate] [--skip-check]
  list
  show <id>
  activate <id>
  delete <id>
  refresh <id>
  status

Without a token file in DIR, vpnd runs in Standalone mode and applies the
active local profile. With a token (Managed) the cloud keeps driving the
config; imported profiles are stored locally either way.
`)+"\n")
}
