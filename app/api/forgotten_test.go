package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestForgottenMemoriesClient(t *testing.T) {
	const token = "forgotten-api-client-token-1234"
	var gotListPath, gotListQuery, gotRestorePath, gotRestoreMethod string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		switch r.URL.Path {
		case "/api/projects/proj-1/forgotten":
			gotListPath = r.URL.Path
			gotListQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"sort_key": 1001, "id": "mem-old", "title": "旧方案：默认模型 A", "superseded_by_id": "mem-new"},
				},
				"next_cursor": "cur-2",
			})
		case "/api/projects/proj-1/forgotten/mem-old/restore":
			gotRestorePath = r.URL.Path
			gotRestoreMethod = r.Method
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "memory_id": "mem-old"})
		case "/api/projects/proj-1/forgotten/already-active/restore":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "conflict", "message": "memory is not forgotten"})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not_found"})
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{BaseURL: srv.URL, ManagementToken: token})
	if err != nil {
		t.Fatal(err)
	}

	page, err := client.ListForgottenMemories(t.Context(), "proj-1", ForgottenMemoriesOptions{Limit: 20, Cursor: "cur-1"})
	if err != nil {
		t.Fatalf("ListForgottenMemories: %v", err)
	}
	if gotListPath != "/api/projects/proj-1/forgotten" || gotListQuery != "cursor=cur-1&limit=20" {
		t.Fatalf("list request = %s?%s", gotListPath, gotListQuery)
	}
	if len(page.Items) != 1 || page.Items[0].ID != "mem-old" || page.Items[0].SortKey != 1001 ||
		page.Items[0].Title != "旧方案：默认模型 A" || page.Items[0].SupersededBy != "mem-new" || page.NextCursor != "cur-2" {
		t.Fatalf("unexpected page: %+v", page)
	}

	restored, err := client.RestoreForgottenMemory(t.Context(), "proj-1", "mem-old")
	if err != nil {
		t.Fatalf("RestoreForgottenMemory: %v", err)
	}
	if gotRestoreMethod != http.MethodPost || gotRestorePath != "/api/projects/proj-1/forgotten/mem-old/restore" {
		t.Fatalf("restore request = %s %s", gotRestoreMethod, gotRestorePath)
	}
	if !restored.OK || restored.MemoryID != "mem-old" {
		t.Fatalf("unexpected restore response: %+v", restored)
	}

	_, err = client.RestoreForgottenMemory(t.Context(), "proj-1", "already-active")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !apiErr.IsConflict() {
		t.Fatalf("expected 409 conflict error, got %v", err)
	}

	_, err = client.ListForgottenMemories(t.Context(), "missing-proj", ForgottenMemoriesOptions{})
	if !errors.As(err, &apiErr) || !apiErr.IsNotFound() {
		t.Fatalf("expected 404 not found error, got %v", err)
	}
}
