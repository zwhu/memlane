package app

import (
	"encoding/json"
	"testing"

	"github.com/zwhu/memlane/app/api"
)

const nativeFrozenGraphFixtureJSON = `{
  "ok": true,
  "dataset_id": "ds-native-demo",
  "nodes": [
    {
      "id": "ent:store-native",
      "label": "native.Store",
      "type": "Module",
      "properties": {
        "stage": "entity",
        "entity_type": "Module",
        "belongs_to_set": ["architecture"],
        "node_sets": ["architecture"],
        "summary": "原生 SQLite 存储层"
      }
    },
    {
      "id": "ent:vec0-index",
      "label": "chunks_vec_512",
      "type": "Index",
      "properties": {
        "stage": "entity",
        "entity_type": "Index",
        "belongs_to_set": ["architecture"],
        "node_sets": ["architecture"]
      }
    },
    {
      "id": "doc:mem-001",
      "label": "原生引擎采用 FTS5+vec0 双路检索",
      "type": "Document",
      "properties": {
        "stage": "document",
        "document_id": "mem-001",
        "kind": "knowledge",
        "belongs_to_set": ["architecture"],
        "node_sets": ["architecture"]
      }
    }
  ],
  "edges": [
    {
      "id": "edge:e-001",
      "source": "ent:store-native",
      "target": "ent:vec0-index",
      "label": "manages",
      "relationship": "manages",
      "properties": {
        "edge_class": "semantic",
        "fact_text": "native.Store 管理 vec0 向量索引",
        "source_date": "2026-12-01",
        "document_ids": ["mem-001"]
      }
    },
    {
      "id": "src:e-001:mem-001",
      "source": "ent:store-native",
      "target": "doc:mem-001",
      "label": "sourced_from",
      "relationship": "sourced_from",
      "properties": {
        "edge_class": "provenance",
        "document_id": "mem-001"
      }
    }
  ],
  "color_maps": {
    "node_set": {
      "architecture": "#4F86C6"
    }
  }
}`

func TestNativeFrozenGraphFixturePayloadParity(t *testing.T) {
	var resp api.GraphResponse
	if err := json.Unmarshal([]byte(nativeFrozenGraphFixtureJSON), &resp); err != nil {
		t.Fatalf("unmarshal api.GraphResponse: %v", err)
	}

	normalized, err := NormalizeGraphResponse(resp)
	requiref(t, err == nil, "NormalizeGraphResponse failed: %v", err)
	decoded, err := decodeGraphPayload(json.RawMessage(nativeFrozenGraphFixtureJSON))
	requiref(t, err == nil, "decodeGraphPayload failed: %v", err)

	for name, payload := range map[string]graphPayload{"normalized": normalized, "decoded": decoded} {
		raw, err := payload.MarshalJSON()
		requiref(t, err == nil, "%s MarshalJSON: %v", name, err)
		var wire struct {
			Nodes     []map[string]any          `json:"nodes"`
			Links     []map[string]any          `json:"links"`
			ColorMaps map[string]map[string]any `json:"color_maps"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("%s unmarshal normalized payload: %v", name, err)
		}
		requiref(t, !(len(wire.Nodes) != 3 || len(wire.Links) != 2), "%s unexpected counts: nodes=%d links=%d", name, len(wire.Nodes), len(wire.Links))
		nodeIDs := map[string]bool{}
		stages := map[string]int{}
		for _, n := range wire.Nodes {
			id, _ := n["id"].(string)
			nodeIDs[id] = true
			stage, _ := n["stage"].(string)
			stages[stage]++
			if _, ok := n["belongs_to_set"].([]any); !ok {
				t.Fatalf("%s node %q missing belongs_to_set", name, id)
			}
			if _, ok := n["node_sets"].([]any); !ok {
				t.Fatalf("%s node %q missing node_sets", name, id)
			}
		}
		requiref(t, !(stages["entity"] != 2 || stages["document"] != 1), "%s unexpected stages: %+v", name, stages)
		edgeClasses := map[string]int{}
		for _, l := range wire.Links {
			src, _ := l["source"].(string)
			dst, _ := l["target"].(string)
			requiref(t, !(!nodeIDs[src] || !nodeIDs[dst]), "%s dangling edge %s -> %s", name, src, dst)
			ec, _ := l["edge_class"].(string)
			edgeClasses[ec]++
		}
		requiref(t, !(edgeClasses["semantic"] != 1 || edgeClasses["provenance"] != 1), "%s unexpected edge classes: %+v", name, edgeClasses)
		requiref(t, wire.ColorMaps["node_set"]["architecture"] == "#4F86C6", "%s missing color_maps.node_set.architecture: %+v", name, wire.ColorMaps)
	}
}

func TestNativeEngineMinimalPayloadNormalization(t *testing.T) {
	// Matches core/engine/native/v30_search.go wire output: Properties and ColorMaps are nil.
	resp := api.GraphResponse{
		OK:        true,
		DatasetID: "ds-native-real",
		Nodes: []api.GraphNode{
			{ID: "n1", Label: "memlane", Type: "project"},
			{ID: "n2", Label: "MyGo", Type: "technology"},
			{ID: "n3", Label: "本地网关", Type: "component"},
			{ID: "doc1", Label: "设计文档", Type: "Document"},
			{ID: "ns1", Label: "custom-set", Type: "NodeSet"},
		},
		Edges: []api.GraphEdge{
			{ID: "e1", Source: "n1", Target: "n2", Relationship: "uses_native_ui", Label: "使用 MyGo"},
			{ID: "e2", Source: "n1", Target: "n3", Relationship: "accesses_via", Label: "经由本地网关"},
			{ID: "e3", Source: "n1", Target: "doc1", Relationship: "sourced_from", Label: "来自文档"},
		},
	}

	payload, err := NormalizeGraphResponse(resp)
	requiref(t, err == nil, "NormalizeGraphResponse minimal native failed: %v", err)

	raw, err := payload.MarshalJSON()
	requiref(t, err == nil, "MarshalJSON failed: %v", err)

	var wire struct {
		Nodes     []map[string]any          `json:"nodes"`
		Links     []map[string]any          `json:"links"`
		ColorMaps map[string]map[string]any `json:"color_maps"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal normalized wire: %v", err)
	}

	byID := map[string]map[string]any{}
	for _, n := range wire.Nodes {
		byID[n["id"].(string)] = n
	}

	// Native entities get stage="entity", entity_type, belongs_to_set, and degree importance.
	for _, tc := range []struct {
		id         string
		wantType   string
		wantDegree float64
	}{
		{"n1", "project", 3},
		{"n2", "technology", 1},
		{"n3", "component", 1},
	} {
		n := byID[tc.id]
		requiref(t, n["stage"] == "entity", "node %s stage=%v want entity", tc.id, n["stage"])
		requiref(t, n["entity_type"] == tc.wantType, "node %s entity_type=%v want %s", tc.id, n["entity_type"], tc.wantType)
		sets, ok := n["belongs_to_set"].([]any)
		requiref(t, ok && len(sets) == 1 && sets[0] == tc.wantType, "node %s belongs_to_set=%v want [%s]", tc.id, n["belongs_to_set"], tc.wantType)
		requiref(t, n["importance"] == tc.wantDegree, "node %s importance=%v want %v", tc.id, n["importance"], tc.wantDegree)
	}

	// Document & NodeSet retain non-entity stage classification.
	requiref(t, byID["doc1"]["stage"] == "document", "doc1 stage=%v want document", byID["doc1"]["stage"])
	if _, hasStage := byID["ns1"]["stage"]; hasStage {
		t.Fatalf("NodeSet unexpectedly got stage=%v", byID["ns1"]["stage"])
	}

	// Entity-entity edges get edge_class="semantic"; entity-document edges get "provenance".
	edgeClassByID := map[string]any{}
	for _, l := range wire.Links {
		edgeClassByID[l["id"].(string)] = l["edge_class"]
	}
	requiref(t, edgeClassByID["e1"] == "semantic", "e1 edge_class=%v want semantic", edgeClassByID["e1"])
	requiref(t, edgeClassByID["e2"] == "semantic", "e2 edge_class=%v want semantic", edgeClassByID["e2"])
	requiref(t, edgeClassByID["e3"] == "provenance", "e3 edge_class=%v want provenance", edgeClassByID["e3"])

	// Selection bar parses normalized native node cleanly including summary fallback.
	info := parseSelectedNode(`{"id":"n1","name":"memlane","stage":"entity","entity_type":"project","summary":"原生记忆客户端"}`)
	requiref(t, info.Title == "memlane" && info.TypeTag == "project" && info.Desc == "原生记忆客户端", "unexpected selected node info: %+v", info)
}
