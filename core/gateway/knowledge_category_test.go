package gateway

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func TestKnowledgeCategoryCountsAndFilterFromLessonType(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339)

	type seedRow struct {
		id, kind, category, lessonType, title string
		sortKey                               int64
	}
	rows := []seedRow{
		{id: "m-state-1", kind: "memory", lessonType: "state", title: "Test baseline", sortKey: -100},
		{id: "m-state-2", kind: "memory", lessonType: "state", title: "Feature footprint", sortKey: -99},
		{id: "m-pitfall", kind: "memory", lessonType: "pitfall", title: "Avoid nil map write", sortKey: -98},
		{id: "m-conv", kind: "memory", lessonType: "convention", title: "Run release check", sortKey: -97},
		{id: "m-loc", kind: "memory", lessonType: "location", title: "Gateway routes file", sortKey: -96},
		{id: "m-change", kind: "memory", lessonType: "change", title: "Removed graph routes", sortKey: -95},
		{id: "m-constraint", kind: "memory", lessonType: "constraint", title: "Keep kit zero-business", sortKey: -94},
		{id: "m-other", kind: "memory", lessonType: "other", title: "Misc note", sortKey: -93},
		{id: "m-direct", kind: "direct", title: "Direct saved note", sortKey: -92},
		{id: "m-explicit", kind: "memory", category: "自定义分类", lessonType: "other", title: "Explicit legacy category", sortKey: -91},
	}
	for _, row := range rows {
		_, err := store.Writer().ExecContext(ctx, `INSERT INTO memories(
			id,dataset_id,kind,lifecycle_state,category,lesson_type,title,content,content_hash,effective_date,sort_ts_desc_key,created_at,updated_at
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			row.id, "ds", row.kind, "active", row.category, row.lessonType, row.title, row.title+" body", "hash-"+row.id, "2026-12-09", row.sortKey, now, now)
		must(t, err)
		fake.documents[row.id] = engine.Item{ID: row.id, DatasetID: "ds", Content: row.title + " body", Label: row.title, MimeType: "text/plain"}
	}
	seedDoc(t, store, "common", "c-pref", "common", "preference", time.Now(), -10)

	type knowledgeResp struct {
		Items          []catalogItem  `json:"items"`
		TotalFiltered  int            `json:"total_filtered"`
		CategoryCounts map[string]int `json:"category_counts"`
	}

	all := manageJSON[knowledgeResp](t, s, http.MethodGet, "/api/knowledge?project_id=p", "", http.StatusOK)
	if all.TotalFiltered != len(rows) {
		t.Fatalf("total_filtered = %d, want %d", all.TotalFiltered, len(rows))
	}
	wantCounts := map[string]int{
		"项目状态":    2,
		"踩坑经验":    1,
		"项目约定":    1,
		"代码位置与关联": 1,
		"代码变更":    1,
		"约束条件":    1,
		"其他":      1,
		"直接保存":    1,
		"自定义分类":   1,
	}
	if len(all.CategoryCounts) != len(wantCounts) {
		t.Fatalf("category_counts = %+v, want %+v", all.CategoryCounts, wantCounts)
	}
	for cat, want := range wantCounts {
		if got := all.CategoryCounts[cat]; got != want {
			t.Fatalf("category_counts[%q] = %d, want %d (all=%+v)", cat, got, want, all.CategoryCounts)
		}
	}
	itemCat := map[string]string{}
	for _, it := range all.Items {
		itemCat[it.DocID] = it.Category
	}
	if itemCat["m-pitfall"] != "踩坑经验" || itemCat["m-direct"] != "直接保存" || itemCat["m-explicit"] != "自定义分类" {
		t.Fatalf("unexpected resolved item categories: %+v", itemCat)
	}

	// Filtering by Chinese label returns matching items while preserving full project category_counts.
	byLabel := manageJSON[knowledgeResp](t, s, http.MethodGet, "/api/knowledge?project_id=p&category="+url.QueryEscape("项目约定"), "", http.StatusOK)
	if byLabel.TotalFiltered != 1 || len(byLabel.Items) != 1 || byLabel.Items[0].DocID != "m-conv" {
		t.Fatalf("Chinese category filter mismatch: %+v", byLabel)
	}
	if byLabel.CategoryCounts["项目状态"] != 2 || byLabel.CategoryCounts["项目约定"] != 1 {
		t.Fatalf("category_counts lost full project totals when filtered: %+v", byLabel.CategoryCounts)
	}

	// Filtering by raw English lesson_type also resolves to the same memory.
	byType := manageJSON[knowledgeResp](t, s, http.MethodGet, "/api/knowledge?project_id=p&category=convention", "", http.StatusOK)
	if byType.TotalFiltered != 1 || len(byType.Items) != 1 || byType.Items[0].DocID != "m-conv" {
		t.Fatalf("English lesson_type category filter mismatch: %+v", byType)
	}

	// Single document endpoint returns the same derived category.
	doc := manageJSON[catalogItem](t, s, http.MethodGet, "/api/knowledge/ds/m-pitfall", "", http.StatusOK)
	if doc.Category != "踩坑经验" || doc.LessonType != "pitfall" {
		t.Fatalf("GET /api/knowledge/ds/m-pitfall = %+v, want category=踩坑经验 lesson_type=pitfall", doc)
	}

	// Overview recent items also derive category from lesson_type / kind.
	var overview struct {
		RecentItems []catalogItem `json:"recent_items"`
	}
	overview = manageJSON[struct {
		RecentItems []catalogItem `json:"recent_items"`
	}](t, s, http.MethodGet, "/api/overview/bootstrap", "", http.StatusOK)
	foundPitfall := false
	for _, it := range overview.RecentItems {
		if it.DocID == "m-pitfall" {
			foundPitfall = true
			if it.Category != "踩坑经验" {
				t.Fatalf("overview recent item m-pitfall category = %q, want 踩坑经验", it.Category)
			}
		}
	}
	if !foundPitfall {
		t.Fatalf("m-pitfall missing from overview recent_items: %+v", overview.RecentItems)
	}

	// Catalog search matches derived Chinese category labels.
	search := manageJSON[struct {
		Items []catalogItem `json:"items"`
	}](t, s, http.MethodGet, "/api/search?filter=knowledge&q="+url.QueryEscape("踩坑经验"), "", http.StatusOK)
	if len(search.Items) != 1 || search.Items[0].DocID != "m-pitfall" {
		t.Fatalf("search by derived category = %+v, want m-pitfall", search.Items)
	}

	// Common memory endpoint continues using common_category buckets.
	common := manageJSON[knowledgeResp](t, s, http.MethodGet, "/api/common", "", http.StatusOK)
	if common.CategoryCounts["preference"] != 1 || common.CategoryCounts["experience"] != 0 {
		t.Fatalf("common category_counts = %+v, want preference=1 experience=0", common.CategoryCounts)
	}
}
