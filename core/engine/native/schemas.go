package native

import "encoding/json"

const lessonSchema = `"lessons":{"type":"array","items":{
  "type":"object","additionalProperties":false,
  "required":["title","statement","why_learned","lesson_type","state_key","source_entry_ids","source_phrases"],
  "properties":{
    "title":{"type":"string"},"statement":{"type":"string"},"why_learned":{"type":"string"},
    "lesson_type":{"type":"string","enum":["pitfall","state","convention","location","change","constraint","other"]},
    "state_key":{"type":"string"},"source_entry_ids":{"type":"array","items":{"type":"string"}},
    "source_phrases":{"type":"array","items":{
      "type":"object","additionalProperties":false,
      "required":["entry_id","role","phrase"],
      "properties":{
        "entry_id":{"type":"string"},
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
  "type":"object","additionalProperties":false,"required":["lesson_index",` + edgeNames + `],
  "properties":{"lesson_index":{"type":"integer"},` + edgeFields + `}
}}`

const documentEdgesSchema = `"edges":{"type":"array","items":{
  "type":"object","additionalProperties":false,"required":[` + edgeNames + `],
  "properties":{` + edgeFields + `}
}}`

func extractionSchema(required, fields string) json.RawMessage {
	return json.RawMessage(`{"type":"object","additionalProperties":false,"required":[` + required + `],"properties":{` + fields + `}}`)
}

var (
	CodingDistillAndGraphSchema = extractionSchema(`"lessons","entities","edges"`, lessonSchema+","+entitiesSchema+","+sessionEdgesSchema)
	CodingDistillOnlySchema     = extractionSchema(`"lessons"`, lessonSchema)
	sessionGraphSchema          = extractionSchema(`"entities","edges"`, entitiesSchema+","+sessionEdgesSchema)
	GraphExtractionSchema       = extractionSchema(`"entities","edges"`, entitiesSchema+","+documentEdgesSchema)
	ConflictReviewSchema        = extractionSchema(`"reviewed_entity_ids","supersessions"`, `
  "reviewed_entity_ids":{"type":"array","items":{"type":"string"}},
  "supersessions":{"type":"array","items":{
    "type":"object","additionalProperties":false,"required":["old_edge_id","new_edge_id","evidence","confidence"],
    "properties":{
      "old_edge_id":{"type":"string"},"new_edge_id":{"type":"string"},
      "evidence":{"type":"string"},"confidence":{"type":"number"}
    }
  }}`)
)
