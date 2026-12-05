package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

func TestAnchorCheckerCommittedChanges(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s failed: %v", args[0], err)
		}
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	git("init")
	check(os.Mkdir(filepath.Join(root, "subdir"), 0700))
	check(os.WriteFile(filepath.Join(root, "changed.go"), []byte("before"), 0600))
	check(os.WriteFile(filepath.Join(root, "removed.go"), []byte("before"), 0600))
	git("add", ".")
	git("commit", "-m", "initial")
	store, err := domain.OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	check(err)
	defer store.Close()
	check(store.UpsertProject(ctx, domain.Project{ID: "p", DatasetID: "ds", Name: "Project", Aliases: []string{root, filepath.Join(root, "subdir")}}, 0))
	blobs, err := readAnchorTree(ctx, root)
	check(err)
	for _, name := range []string{"changed.go", "removed.go", "invalid"} {
		path := name
		if name == "invalid" {
			path = "../changed.go"
		}
		check(store.WriteTx(ctx, func(tx *sql.Tx) error {
			raw, err := json.Marshal([]codeAnchor{{Path: path, SHA: blobs["changed.go"]}})
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,code_anchors_json,created_at,updated_at)
 VALUES(?,'ds','memory',?,'','hash',?,'','')`, name, name, string(raw))
			return err
		}))
	}
	s := &Server{cfg: Config{Unified: store}}
	check(s.CheckProjectAnchors(ctx, "p"))
	check(os.WriteFile(filepath.Join(root, "changed.go"), []byte("after"), 0600))
	check(os.Remove(filepath.Join(root, "removed.go")))
	git("add", "-A")
	git("commit", "-m", "change anchors")
	check(s.CheckProjectAnchors(ctx, "p")) // The prior observation is still within the throttle window.
	assertAnchorState(t, ctx, store, "changed.go", "active", "")
	s.anchors.next["p"] = time.Now().Add(-time.Second)
	check(s.CheckProjectAnchors(ctx, "p"))
	assertAnchorState(t, ctx, store, "changed.go", "stale", "blob_changed")
	assertAnchorState(t, ctx, store, "removed.go", "stale", "file_deleted")
	assertAnchorState(t, ctx, store, "invalid", "active", "")
	if anchors := extractCodeAnchors(root, "`changed.go` ../changed.go /changed.go changed.go removed.go", blobs); len(anchors) != 2 {
		t.Fatalf("wrong extracted anchors: %v", anchors)
	}
	anchors := extractCodeAnchors(root, "`changed.go:42` removed.go:10-20 changed.go:99", blobs)
	if len(anchors) != 2 || anchors[0] != (codeAnchor{"changed.go", blobs["changed.go"]}) ||
		anchors[1] != (codeAnchor{"removed.go", blobs["removed.go"]}) {
		t.Fatalf("wrong extracted anchors with line numbers: %v", anchors)
	}
}

func assertAnchorState(t *testing.T, ctx context.Context, store *domain.UnifiedStore, id, state, reason string) {
	t.Helper()
	var gotState, gotReason string
	err := store.Reader().QueryRowContext(ctx, `SELECT lifecycle_state,coalesce(json_extract(meta_json,'$.anchor_stale.reason'),'')
 FROM memories WHERE id=?`, id).Scan(&gotState, &gotReason)
	if err != nil || gotState != state || gotReason != reason {
		t.Fatalf("%s state=%s reason=%s error=%v", id, gotState, gotReason, err)
	}
}
