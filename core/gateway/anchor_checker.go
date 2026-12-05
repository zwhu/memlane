package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

const anchorInterval = 5 * time.Minute

type codeAnchor struct {
	Path string `json:"path"`
	SHA  string `json:"blob_sha"`
}

type anchorChecker struct {
	mu   sync.Mutex
	next map[string]time.Time
}

func (c *anchorChecker) claim(projectID string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Before(c.next[projectID]) {
		return false
	}
	if c.next == nil {
		c.next = make(map[string]time.Time)
	}
	c.next[projectID] = now.Add(anchorInterval)
	return true
}

var anchorPathPattern = regexp.MustCompile(`^(?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_-][A-Za-z0-9_.-]*\.[A-Za-z0-9_-]+$`)
var anchorLineSuffix = regexp.MustCompile(`:[0-9]+(?:-[0-9]+)?$`)
var anchorSHAPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

func validAnchorPath(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\:\x00")
}

// extractCodeAnchors only uses the caller's Git tree snapshot and never reads workspace files.
func extractCodeAnchors(root, text string, blobs map[string]string) []codeAnchor {
	out := []codeAnchor{}
	if !filepath.IsAbs(root) {
		return out
	}
	seen := make(map[string]bool)
	for _, name := range strings.FieldsFunc(text, func(r rune) bool {
		return strings.ContainsRune(" \t\r\n\x60\"'()[],;!?", r)
	}) {
		name = anchorLineSuffix.ReplaceAllString(strings.TrimSuffix(name, ":"), "")
		if !anchorPathPattern.MatchString(name) {
			continue
		}
		if sha := blobs[name]; validAnchorPath(name) && !seen[name] && anchorSHAPattern.MatchString(sha) {
			out = append(out, codeAnchor{name, sha})
			seen[name] = true
		}
	}
	return out
}

func anchorGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects", "-C", root}, args...)...)
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1")
	return cmd.Output()
}

// A relative anchor has one meaning only when the project resolves to one Git worktree.
func anchorProjectRoot(ctx context.Context, aliases []string) (string, error) {
	var root string
	for _, alias := range aliases {
		if !filepath.IsAbs(alias) {
			return "", domain.ErrInvalidArgument
		}
		raw, err := anchorGit(ctx, alias, "rev-parse", "--show-toplevel")
		if err != nil {
			return "", errors.New("anchor workspace Git root unavailable")
		}
		candidate, err := filepath.EvalSymlinks(strings.TrimSuffix(string(raw), "\n"))
		if err != nil {
			return "", err
		}
		if root != "" && root != candidate {
			return "", nil
		}
		root = candidate
	}
	return root, nil
}

func readAnchorTree(ctx context.Context, root string) (map[string]string, error) {
	if !filepath.IsAbs(root) {
		return nil, domain.ErrInvalidArgument
	}
	raw, err := anchorGit(ctx, root, "ls-tree", "-rz", "--full-tree", "HEAD")
	if err != nil {
		return nil, err
	}
	blobs := make(map[string]string)
	for record := range strings.SplitSeq(string(raw), "\x00") {
		info, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(info)
		if !ok || len(fields) != 3 || !validAnchorPath(name) {
			continue
		}
		blobs[name] = ""
		if fields[1] == "blob" && anchorSHAPattern.MatchString(fields[2]) {
			blobs[name] = fields[2]
		}
	}
	return blobs, nil
}

// CheckProjectAnchors compares committed blobs for a project at most once per window.
func (s *Server) CheckProjectAnchors(ctx context.Context, projectID string) error {
	store := s.store
	if store == nil {
		return domain.ErrInvalidArgument
	}
	project, err := store.GetProject(ctx, projectID)
	if err != nil || project.Status != "active" || len(project.Aliases) == 0 {
		return err
	}
	if !s.anchors.claim(projectID, time.Now()) {
		return nil
	}

	root, err := anchorProjectRoot(ctx, project.Aliases)
	if err != nil || root == "" {
		return err
	}
	blobs, err := readAnchorTree(ctx, root)
	if err != nil {
		return err
	}
	rows, err := store.Reader().QueryContext(ctx, `SELECT id,title,content,content_hash,code_anchors_json FROM memories
 WHERE dataset_id=? AND lifecycle_state='active'
 AND (kind IN ('memory','direct') OR json_array_length(code_anchors_json)>0)`, project.DatasetID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type change struct {
		id, hash, before, after, path, reason string
	}
	var changes []change
	for rows.Next() {
		var item change
		var title, body string
		if err := rows.Scan(&item.id, &title, &body, &item.hash, &item.before); err != nil {
			return err
		}
		var anchors []codeAnchor
		if json.Unmarshal([]byte(item.before), &anchors) != nil {
			continue
		}
		if len(anchors) == 0 {
			if anchors = extractCodeAnchors(root, title+" "+body, blobs); len(anchors) > 0 {
				raw, err := json.Marshal(anchors)
				if err != nil {
					return err
				}
				item.after = string(raw)
				changes = append(changes, item)
			}
			continue
		}
		for _, anchor := range anchors {
			if !validAnchorPath(anchor.Path) || !anchorSHAPattern.MatchString(anchor.SHA) || blobs[anchor.Path] == anchor.SHA {
				continue
			}
			item.path, item.reason = anchor.Path, "blob_changed"
			if _, exists := blobs[anchor.Path]; !exists {
				item.reason = "file_deleted"
			}
			changes = append(changes, item)
			break
		}
	}
	if err := rows.Err(); err != nil || len(changes) == 0 {
		return err
	}
	return store.WriteTx(ctx, func(tx *sql.Tx) error {
		var rawAliases string
		err := tx.QueryRowContext(ctx, `SELECT aliases_json FROM projects WHERE id=? AND dataset_id=? AND status='active'`,
			projectID, project.DatasetID).Scan(&rawAliases)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var aliases []string
		if err := json.Unmarshal([]byte(rawAliases), &aliases); err != nil || !slices.Equal(aliases, project.Aliases) {
			return err
		}
		for _, c := range changes {
			args := []any{project.DatasetID, c.id, c.hash, c.before}
			const match = " WHERE dataset_id=? AND id=? AND content_hash=? AND code_anchors_json=? AND lifecycle_state='active'"
			if c.reason == "" {
				_, err = tx.ExecContext(ctx, "UPDATE memories SET code_anchors_json=?"+match, append([]any{c.after}, args...)...)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE memories SET lifecycle_state='stale',
 meta_json=json_set(meta_json,'$.anchor_stale',json_object('reason',?,'path',?,'checked_at',?))`+match,
					append([]any{c.reason, c.path, domain.NowUTCNS()}, args...)...)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Server) runAnchorChecks(ctx context.Context) {
	ticker := time.NewTicker(anchorInterval)
	defer ticker.Stop()
	for {
		projects, err := s.store.ListProjects(ctx)
		if err == nil {
			for _, project := range projects {
				checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				_ = s.CheckProjectAnchors(checkCtx, project.ID)
				cancel()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
