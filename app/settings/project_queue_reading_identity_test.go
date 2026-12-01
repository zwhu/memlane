package settings

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettingsProjectQueueFencesRepliesWithManagementCredential(t *testing.T) {
	for _, tc := range []struct {
		name             string
		rotateManagement bool
	}{
		{name: "unrelated_service_credential"},
		{name: "active_management_credential", rotateManagement: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			officialToken := filepath.Join(root, "service.token")
			if err := os.WriteFile(officialToken, []byte("service-key"), 0600); err != nil {
				t.Fatal(err)
			}
			gateway := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host == "127.0.0.1:1" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 40) || r.Header.Get("X-Api-Key") != "" {
					t.Errorf("project queue did not use gateway management authorization: %s %s", r.Method, r.URL.Path)
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/capabilities":
					_ = json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: ReadingContract})
				case "GET /v1/projects/p/message-summary":
					_ = json.NewEncoder(w).Encode(ProjectMessageSummary{
						ProjectID: "p", DatasetID: "ds", PendingDocumentsCount: 3,
					})
				default:
					t.Errorf("unexpected queue request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			})
			control := beta3ControlConfig(t, root)
			control.URL = gateway.URL
			a := newTestHost(Config{ProjectControl: control, ServiceURL: "http://127.0.0.1:1", TokenFile: officialToken}, nil)
			a.client.HTTP = gateway.client
			updates := make(chan func(), 1)
			a.dispatch = func(f func()) { updates <- f }
			project := AccessProject{ID: "p", Dataset: "ds"}
			q := a.ProjectQueue(project)

			a.LoadProjectQueue(q, project)
			var apply func()
			select {
			case apply = <-updates:
			case <-time.After(5 * time.Second):
				t.Fatal("project queue response did not arrive")
			}
			rotated := officialToken
			if tc.rotateManagement {
				rotated = control.ManagementTokenFile
			}
			if err := os.WriteFile(rotated, []byte(strings.Repeat("b", 40)), 0600); err != nil {
				t.Fatal(err)
			}
			apply()

			if tc.rotateManagement {
				if q.Loaded || q.PendingDocumentsCount != 0 {
					t.Fatalf("a gateway reply authenticated by the previous token became visible: loaded=%v pending=%d", q.Loaded, q.PendingDocumentsCount)
				}
			} else if !q.Loaded || q.PendingDocumentsCount != 3 || q.DocumentError != "" {
				t.Fatalf("rotating the unused service token invalidated the gateway reply: loaded=%v pending=%d error=%q", q.Loaded, q.PendingDocumentsCount, q.DocumentError)
			}
		})
	}
}
