package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type CodexThreadName struct {
	ID, Name, Workspace string
}

// Codex stores the generated or user-edited thread name separately from the
// first-message preview in threads.title. Read only from the active state version.
func ReadCodexThreadNames(ctx context.Context, profile string, ids []string, search string) ([]CodexThreadName, error) {
	entries, err := os.ReadDir(profile)
	if err != nil {
		return nil, err
	}
	var path string
	version := -1
	for _, entry := range entries {
		if part, ok := stateDBVersion(entry.Name()); ok {
			if v, err := strconv.Atoi(part); err == nil && v > version {
				version, path = v, filepath.Join(profile, entry.Name())
			}
		}
	}
	if path == "" {
		return nil, nil
	}
	return ReadHostSessionDB(path, func(db *sql.DB) ([]CodexThreadName, error) {
		return selectCodexNames(ctx, db, ids, search)
	})
}

func stateDBVersion(name string) (string, bool) {
	part, prefix := strings.CutPrefix(name, "state_")
	part, suffix := strings.CutSuffix(part, ".sqlite")
	return part, prefix && suffix
}

func selectCodexNames(ctx context.Context, db *sql.DB, ids []string, search string) ([]CodexThreadName, error) {
	query := "SELECT id,name,cwd FROM threads WHERE name<>'' AND "
	var arg any
	if search != "" {
		query += "instr(lower(name),lower(?))>0"
		arg = search
	} else {
		query += "id IN (SELECT value FROM json_each(?))"
		raw, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		arg = string(raw)
	}
	rows, err := db.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []CodexThreadName
	for rows.Next() {
		var n CodexThreadName
		if err := rows.Scan(&n.ID, &n.Name, &n.Workspace); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, rows.Err()
}
