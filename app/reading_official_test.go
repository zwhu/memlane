package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

// Opt-in read-only evidence against the already running official service.
// It never invokes search, a model, ingestion or indexing, and logs no raw text.
func TestReadingOfficialReadonly(t *testing.T) {
	path := os.Getenv("MEMLANE_READING_CONFIG")
	if path == "" {
		t.Skip("requires explicit existing official config")
	}
	config, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	desktop := New(config, nil)
	control, ok := desktop.accessClient()
	if !ok {
		t.Fatal("official reading check requires the project directory")
	}
	directory, err := control.directory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	desktop.applyAccessDirectory(directory)
	loader := newReadingTitles()
	type receipt struct {
		Document     string `json:"document_id"`
		Hash         string `json:"raw_sha256"`
		Versioned    bool   `json:"versioned"`
		Recognized   bool   `json:"recognized"`
		TitleDerived bool   `json:"title_derived"`
		CopiesDiffer bool   `json:"copies_differ"`
	}
	receipts := []receipt{}
	for _, project := range desktop.Config.Projects {
		items, _, err := desktop.Client.documents(ctx, project, 0, false)
		if err != nil {
			t.Fatalf("list knowledge for project %s: %v", project.ID, err)
		}
		for _, item := range items {
			read, err := loader.read(ctx, desktop.Client, item, "official-readonly", false, false)
			if err != nil {
				t.Fatal(err)
			}
			p := itemPresentation(read)
			if read.Body == "" || !read.BodyLoaded || p.DisplayTitle == "" {
				t.Fatal("missing official readable data")
			}
			receipts = append(receipts, receipt{read.ID, fmt.Sprintf("%x", sha256.Sum256([]byte(read.Body))), read.Document.ContentHash != "" || read.Document.Updated != "", p.WrapperRecognized, read.Title == p.DisplayTitle, p.VisibleBody != read.Body})
		}
	}
	encoded, _ := json.Marshal(receipts)
	t.Logf("read %d documents across %d registered projects", len(receipts), len(desktop.Config.Projects))
	t.Log("READING_OFFICIAL_METADATA " + string(encoded))
}
