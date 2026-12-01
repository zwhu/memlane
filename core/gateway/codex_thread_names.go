package gateway

import (
	"context"
	"encoding/json"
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

func codexThreadNames(ctx context.Context, db sqlRead, ids map[string][]string, search string) map[codexThreadKey]string {
	names := make(map[codexThreadKey]string)
	if len(ids) == 0 && search == "" {
		return names
	}
	profiles, err := readRows(ctx, db, "SELECT id,host_profile FROM registered_agents WHERE kind='codex' AND host_profile<>''", nil, scanStringPair)
	if err != nil || len(profiles) == 0 {
		return names
	}
	var projects map[string]string
	for _, profile := range profiles {
		if search == "" && len(ids[profile[0]]) == 0 {
			continue
		}
		threads, err := agents.ReadCodexThreadNames(ctx, profile[1], ids[profile[0]], search)
		if err != nil || len(threads) == 0 {
			continue
		}
		if projects == nil {
			aliases, err := readRows(ctx, db, "SELECT a.alias_path,p.dataset_id FROM project_aliases a JOIN registered_projects p ON p.id=a.project_id ORDER BY a.project_id DESC", nil, scanStringPair)
			if err != nil {
				return names
			}
			projects = make(map[string]string, len(aliases))
			for _, alias := range aliases {
				projects[alias[0]] = domain.CatalogIdentityKey(alias[1])
			}
		}
		for _, thread := range threads {
			if !filepath.IsAbs(thread.Workspace) || hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Content: thread.Name}).Blocked {
				continue
			}
			for dir := filepath.Clean(thread.Workspace); ; dir = filepath.Dir(dir) {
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

func scanStringPair(row rowScanner) ([2]string, error) {
	var pair [2]string
	err := row.Scan(&pair[0], &pair[1])
	return pair, err
}

func applyCodexThreadNames(ctx context.Context, db sqlRead, items []rawItem) {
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
	names := codexThreadNames(ctx, db, ids, "")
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
	candidates, err := readRows(ctx, db, `WITH wanted(id) AS (SELECT value FROM json_each(?))
		SELECT dataset_id,session_id,user_id FROM conversation WHERE record_kind='session' AND agent_id='' AND session_id IN wanted
		UNION SELECT memlane_catalog_identity(dataset_id),session_id,user_id FROM conversation
		WHERE record_kind='message' AND archive_state IN ('available','legacy_missing') AND agent_id='' AND session_id IN wanted`, []any{string(idJSON)}, func(row rowScanner) (rawItem, error) {
		item := rawItem{Kind: "session"}
		err := row.Scan(&item.DatasetID, &item.SessionID, &item.UserID)
		return item, err
	})
	if err != nil {
		return "", err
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
