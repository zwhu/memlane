package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type failingCodePathRevoker struct {
	engine.MemoryEngine
}

func (failingCodePathRevoker) RevokeCodePaths(context.Context, string, []string) error {
	return errors.New("code revocation write failed")
}

func TestProjectRegistrationRequiresCodeRevocation(t *testing.T) {
	s, store, _ := testServer(t, func(c *Config) {
		c.Engine = failingCodePathRevoker{MemoryEngine: c.Engine}
	})
	ctx := t.Context()
	parent, err := store.GetProject(ctx, "p")
	must(t, err)
	parent.CodeDatasetID = "parent-code"
	must(t, store.UpsertProject(ctx, parent))
	child := filepath.Join(parent.Aliases[0], "nested")

	t.Run("invalid initial ACL", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{
			"id": "invalid-acl", "name": "Invalid ACL", "aliases": []string{child},
			"agent_access": map[string]string{"unknown-agent": "maintain"},
		})
		must(t, err)
		manage(t, s, "POST", "/api/projects", string(body), http.StatusNotFound)
	})
	t.Run("create", func(t *testing.T) {
		body, err := json.Marshal(map[string]any{"id": "new", "name": "New", "aliases": []string{child}})
		must(t, err)
		manage(t, s, "POST", "/api/projects", string(body), http.StatusBadGateway)
		if _, err := store.GetProject(ctx, "new"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("new project lookup after failed revocation = %v", err)
		}
	})
	t.Run("add alias", func(t *testing.T) {
		must(t, store.UpsertProject(ctx, domain.Project{ID: "child", Name: "Child"}))
		body, err := json.Marshal(map[string]string{"path": child})
		must(t, err)
		manage(t, s, "POST", "/api/projects/child/aliases", string(body), http.StatusBadGateway)
		project, err := store.GetProject(ctx, "child")
		must(t, err)
		if len(project.Aliases) != 0 {
			t.Fatalf("child aliases persisted after failed revocation: %v", project.Aliases)
		}
	})
}
