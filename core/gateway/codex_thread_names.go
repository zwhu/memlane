package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

// Native names are optional display metadata. Restrict each match to its
// registered host profile and the project owning the thread's working directory.
type codexThreadKey struct {
	Dataset string
	Agent   string
	ID      string
}

func hasUnregisteredCodexSession(ctx context.Context, db sqlRead) bool {
	if db == nil {
		return false
	}
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE status<>'deleted' AND agent_id='codex')`).Scan(&exists); err != nil {
		return false
	}
	return exists != 0
}

func codexThreadNames(ctx context.Context, db sqlRead, ids map[string][]string, search string, disc ...agents.DiscoveryOptions) map[codexThreadKey]string {
	names := make(map[codexThreadKey]string)
	if len(ids) == 0 && search == "" {
		return names
	}
	profiles, err := domain.CodexTitleProfiles(ctx, db)
	if err != nil {
		return names
	}
	hasCodexAgent := false
	for _, p := range profiles {
		if p[0] == agents.HostCodex {
			hasCodexAgent = true
			break
		}
	}
	if !hasCodexAgent && (len(ids[agents.HostCodex]) > 0 || (search != "" && hasUnregisteredCodexSession(ctx, db))) {
		var d agents.DiscoveryOptions
		if len(disc) > 0 {
			d = disc[0]
		}
		if strings.TrimSpace(d.Home) == "" && len(d.RuntimeOverrides) == 0 {
			if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
				d.Home = home
			}
			if d.Environ == nil {
				d.Environ = os.Getenv
			}
		} else if d.Environ == nil {
			d.Environ = func(string) string { return "" }
		}
		defaultProfile := agents.ResolveHostRuntime(agents.HostCodex, d).ProfileDir
		if defaultProfile == "" {
			defaultProfile = agents.DefaultProfileDir(agents.HostCodex, d)
		}
		if defaultProfile != "" {
			profiles = append(profiles, [2]string{agents.HostCodex, defaultProfile})
		}
	}
	if len(profiles) == 0 {
		return names
	}
	home := agents.CurrentUserHomeDir()
	if len(disc) > 0 && strings.TrimSpace(disc[0].Home) != "" {
		home = filepath.Clean(strings.TrimSpace(disc[0].Home))
	}
	var (
		projects   map[string]string
		allowedTCC map[string]bool
	)
	for _, profile := range profiles {
		if search == "" && len(ids[profile[0]]) == 0 {
			continue
		}
		threads, err := agents.ReadCodexThreadNames(ctx, profile[1], ids[profile[0]], search)
		if err != nil || len(threads) == 0 {
			continue
		}
		if projects == nil {
			aliases, err := domain.CodexTitleAliases(ctx, db)
			if err != nil {
				return names
			}
			projects = make(map[string]string, len(aliases))
			rawAliases := make([]string, 0, len(aliases))
			for _, alias := range aliases {
				rawAliases = append(rawAliases, alias[0])
				if canon := domain.CanonicalWorkspacePath(alias[0]); canon != "" {
					projects[canon] = domain.CatalogIdentityKey(alias[1])
				}
			}
			allowedTCC = agents.AllowedTCCFolders(rawAliases, home)
		}
		for _, thread := range threads {
			if hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Content: thread.Name}).Blocked {
				continue
			}
			if agents.IsUnmanagedTCCPath(thread.Workspace, home, allowedTCC) {
				continue
			}
			dir := domain.CanonicalWorkspacePath(thread.Workspace)
			if dir == "" {
				continue
			}
			for ; ; dir = filepath.Dir(dir) {
				if dataset, ok := projects[dir]; ok {
					names[codexThreadKey{dataset, profile[0], thread.ID}] = strings.TrimSpace(thread.Name)
					break
				}
				if dir == filepath.Dir(dir) {
					break
				}
			}
		}
	}
	return names
}

func applyCodexThreadNames(ctx context.Context, db sqlRead, items []rawItem, disc ...agents.DiscoveryOptions) {
	var sessions []*rawItem
	ids := map[string][]string{}
	collect := func(item *rawItem) {
		if item.Kind == "session" && item.AgentID != "" && item.SessionID != "" && item.AuxiliaryKind == "" {
			sessions = append(sessions, item)
			ids[item.AgentID] = append(ids[item.AgentID], strings.TrimPrefix(item.SessionID, "codex_"))
		}
	}
	for i := range items {
		collect(&items[i])
		for j := range items[i].ChildrenPreview {
			collect(&items[i].ChildrenPreview[j])
		}
	}
	names := codexThreadNames(ctx, db, ids, "", disc...)
	for _, item := range sessions {
		key := codexThreadKey{domain.CatalogIdentityKey(item.DatasetID), item.AgentID, strings.TrimPrefix(item.SessionID, "codex_")}
		if name := names[key]; name != "" {
			item.Title, item.Label, item.HostNamed = name, name, true
		}
	}
}

// Listed identities with no stored agent use capture receipts first and an
// unambiguous registered principal second. Resolve native-title candidates
// through that same path before applying the search limit.
func codexSearchIdentities(ctx context.Context, db sqlRead, names map[codexThreadKey]string) (string, error) {
	if len(names) == 0 {
		return "[]", nil
	}
	var matches [][4]string
	var ids []string
	for key := range names {
		for _, id := range []string{key.ID, "codex_" + key.ID} {
			ids = append(ids, id)
			matches = append(matches, [4]string{key.Dataset, key.Agent, id, ""})
		}
	}
	idJSON, err := json.Marshal(ids)
	if err != nil {
		return "", err
	}
	rows, err := domain.UntaggedSessionsForTitles(ctx, db, string(idJSON))
	if err != nil {
		return "", err
	}
	candidates := make([]rawItem, 0, len(rows))
	for _, row := range rows {
		candidates = append(candidates, rawItem{Kind: "session", DatasetID: row.DatasetID, SessionID: row.SessionID, UserID: row.UserID})
	}
	if err := backfillRawSessionAgents(ctx, db, candidates); err != nil {
		return "", err
	}
	for _, item := range candidates {
		dataset := domain.CatalogIdentityKey(item.DatasetID)
		if _, ok := names[codexThreadKey{dataset, item.AgentID, strings.TrimPrefix(item.SessionID, "codex_")}]; ok {
			matches = append(matches, [4]string{item.DatasetID, "", item.SessionID, item.UserID})
		}
	}
	raw, err := json.Marshal(matches)
	return string(raw), err
}
