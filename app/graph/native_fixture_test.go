package graph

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
	if err != nil {
		t.Fatalf("NormalizeGraphResponse failed: %v", err)
	}
	decoded, err := DecodePayload(json.RawMessage(nativeFrozenGraphFixtureJSON))
	if err != nil {
		t.Fatalf("DecodePayload failed: %v", err)
	}

	for name, payload := range map[string]Payload{"normalized": normalized, "decoded": decoded} {
		raw, err := payload.MarshalJSON()
		if err != nil {
			t.Fatalf("%s MarshalJSON: %v", name, err)
		}
		var wire struct {
			Nodes     []map[string]any            `json:"nodes"`
			Links     []map[string]any            `json:"links"`
			ColorMaps map[string]map[string]any   `json:"color_maps"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("%s unmarshal normalized payload: %v", name, err)
		}
		if len(wire.Nodes) != 3 || len(wire.Links) != 2 {
			t.Fatalf("%s unexpected counts: nodes=%d links=%d", name, len(wire.Nodes), len(wire.Links))
		}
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
		if stages["entity"] != 2 || stages["document"] != 1 {
			t.Fatalf("%s unexpected stages: %+v", name, stages)
		}
		edgeClasses := map[string]int{}
		for _, l := range wire.Links {
			src, _ := l["source"].(string)
			dst, _ := l["target"].(string)
			if !nodeIDs[src] || !nodeIDs[dst] {
				t.Fatalf("%s dangling edge %s -> %s", name, src, dst)
			}
			ec, _ := l["edge_class"].(string)
			edgeClasses[ec]++
		}
		if edgeClasses["semantic"] != 1 || edgeClasses["provenance"] != 1 {
			t.Fatalf("%s unexpected edge classes: %+v", name, edgeClasses)
		}
		if wire.ColorMaps["node_set"]["architecture"] != "#4F86C6" {
			t.Fatalf("%s missing color_maps.node_set.architecture: %+v", name, wire.ColorMaps)
		}
	}
}
