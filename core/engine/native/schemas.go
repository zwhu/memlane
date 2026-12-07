package native

import (
	"encoding/json"
	"maps"
	"slices"
)

const lessonSchema = `"lessons":{"type":"array","items":{
  "type":"object","additionalProperties":false,
  "properties":{
    "title":{"type":"string"},"statement":{"type":"string"},"why_learned":{"type":"string"},
    "lesson_type":{"type":"string","enum":["pitfall","state","convention","location","change","constraint","other"]},
    "state_key":{"type":"string"},"source_indices":{"type":"array","items":{"type":"integer"}},
    "search_terms":{"type":"array","items":{"type":"string"}},
    "source_phrases":{"type":"array","items":{
      "type":"object","additionalProperties":false,
      "properties":{
        "source_index":{"type":"integer"},
        "role":{"type":"string","enum":["user","assistant","tool"]},
        "phrase":{"type":"string"}
      }
    }}
  }
}}`

const entitiesSchema = `"entities":{"type":"array","items":{
  "type":"object","additionalProperties":false,"required":["name","entity_type","summary","aliases"],
  "properties":{
    "name":{"type":"string"},"entity_type":{"type":"string"},"summary":{"type":"string"},
    "aliases":{"type":"array","items":{"type":"string"}}
  }
}}`

const edgeFields = `"src_name":{"type":"string"},"src_type":{"type":"string"},
"dst_name":{"type":"string"},"dst_type":{"type":"string"},
"rel":{"type":"string"},"fact_text":{"type":"string"}`

const edgeNames = `"src_name","src_type","dst_name","dst_type","rel","fact_text"`

const sessionEdgesSchema = `"edges":{"type":"array","items":{
  "type":"object","additionalProperties":false,
  "properties":{"lesson_index":{"type":"integer"},` + edgeFields + `}
}}`

const documentEdgesSchema = `"edges":{"type":"array","items":{
  "type":"object","additionalProperties":false,"required":[` + edgeNames + `],
  "properties":{` + edgeFields + `}
}}`

const adjudicationDecisionSchema = `"decisions":{"type":"array","items":{
  "type":"object","additionalProperties":false,
  "required":["draft_index","action","reuse_state_key","supersede_ids"],
  "properties":{
    "draft_index":{"type":"integer"},
    "action":{"type":"string","enum":["keep","drop_duplicate","supersede"]},
    "reuse_state_key":{"type":"string"},
    "supersede_ids":{"type":"array","items":{"type":"string"}}
  }
}}`

func extractionSchema(required, fields string) json.RawMessage {
	return json.RawMessage(`{"type":"object","additionalProperties":false,"required":[` + required + `],"properties":{` + fields + `}}`)
}

var (
	CodingDistillAndGraphSchema = extractionSchema(`"lessons","entities","edges"`, lessonSchema+","+entitiesSchema+","+sessionEdgesSchema)
	CodingDistillOnlySchema     = extractionSchema(`"lessons"`, lessonSchema)
	sessionGraphSchema          = extractionSchema(`"entities","edges"`, entitiesSchema+","+sessionEdgesSchema)
	GraphExtractionSchema       = extractionSchema(`"entities","edges"`, entitiesSchema+","+documentEdgesSchema)
	LessonAdjudicationSchema    = extractionSchema(`"decisions"`, adjudicationDecisionSchema)
)

// Direct strict providers require all declared properties on the wire. The
// session decoder still accepts omissions from non-strict providers.
func strictSessionSchema(raw json.RawMessage) json.RawMessage {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return raw
	}
	requireSchemaProperties(root)
	return json.RawMessage(jsonList(root))
}

func requireSchemaProperties(node map[string]any) {
	if properties, ok := node["properties"].(map[string]any); ok {
		node["required"] = slices.Sorted(maps.Keys(properties))
		for _, field := range properties {
			child, _ := field.(map[string]any)
			requireSchemaProperties(child)
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		requireSchemaProperties(items)
	}
}
