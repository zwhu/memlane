package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/zwhu/memlane/app/api"
)

// graphPayload holds a validated visualizer frame and its node index.
type graphPayload struct {
	raw   json.RawMessage
	nodes map[string]json.RawMessage
}

func (p graphPayload) MarshalJSON() ([]byte, error) { return bytes.Clone(p.raw), nil }

const maxNodes, maxEdges = 1000, 50000

func NormalizeGraphResponse(resp api.GraphResponse) (graphPayload, error) {
	if len(resp.Nodes) > maxNodes || len(resp.Edges) > maxEdges {
		return graphPayload{}, fmt.Errorf("图谱数据超出数量限制")
	}
	degree := make(map[string]int, len(resp.Nodes))
	for _, edge := range resp.Edges {
		if edge.Source != "" {
			degree[edge.Source]++
		}
		if edge.Target != "" {
			degree[edge.Target]++
		}
	}
	nodeStage := make(map[string]string, len(resp.Nodes))
	nodes := make([]map[string]any, 0, len(resp.Nodes))
	for _, node := range resp.Nodes {
		value := copyProperties(node.Properties)
		value["id"] = node.ID
		if node.Type != "" {
			value["type"] = node.Type
		}
		if node.Label != "" {
			value["name"] = node.Label
		}
		if _, ok := value["name"]; !ok {
			value["name"] = node.ID
		}
		stage := trimmedString(value["stage"])
		if stage == "" {
			stage = inferNodeStage(node.Type)
			if stage != "" {
				value["stage"] = stage
			}
		}
		nodeStage[node.ID] = stage
		if stage == "entity" {
			nodeType := strings.TrimSpace(node.Type)
			if trimmedString(value["entity_type"]) == "" && nodeType != "" && !strings.EqualFold(nodeType, "Entity") {
				value["entity_type"] = nodeType
			}
			if !hasNodeSetMembership(value) && nodeType != "" && !strings.EqualFold(nodeType, "Entity") {
				value["belongs_to_set"] = []string{nodeType}
			}
			if _, ok := value["importance"]; !ok && degree[node.ID] > 0 {
				value["importance"] = degree[node.ID]
			}
		}
		nodes = append(nodes, value)
	}
	links := make([]map[string]any, 0, len(resp.Edges))
	for _, edge := range resp.Edges {
		value := copyProperties(edge.Properties)
		value["source"], value["target"] = edge.Source, edge.Target
		if edge.ID != "" {
			value["id"] = edge.ID
		}
		if edge.Label != "" {
			value["label"] = edge.Label
		}
		if edge.Relationship != "" {
			value["relation"] = edge.Relationship
		} else if _, ok := value["relation"]; !ok && edge.Label != "" {
			value["relation"] = edge.Label
		}
		if trimmedString(value["edge_class"]) == "" {
			srcStage, dstStage := nodeStage[edge.Source], nodeStage[edge.Target]
			switch {
			case srcStage == "entity" && dstStage == "entity":
				value["edge_class"] = "semantic"
			case srcStage == "document" || dstStage == "document" || srcStage == "chunk" || dstStage == "chunk":
				value["edge_class"] = "provenance"
			default:
				value["edge_class"] = "structural"
			}
		}
		links = append(links, value)
	}
	colorMaps := map[string]any{"node_set": map[string]string{}}
	if len(resp.ColorMaps) > 0 {
		for k, v := range resp.ColorMaps {
			if v != nil {
				colorMaps[k] = v
			}
		}
	}
	raw, err := json.Marshal(map[string]any{"nodes": nodes, "links": links, "color_maps": colorMaps})
	if err != nil {
		return graphPayload{}, err
	}
	return decodeGraphPayload(raw)
}

func inferNodeStage(nodeType string) string {
	switch strings.ToLower(strings.TrimSpace(nodeType)) {
	case "textdocument", "document":
		return "document"
	case "documentchunk", "chunk":
		return "chunk"
	case "entitytype":
		return "type"
	case "nodeset":
		return ""
	default:
		return "entity"
	}
}

func trimmedString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func hasNodeSetMembership(props map[string]any) bool {
	if trimmedString(props["source_node_set"]) != "" {
		return true
	}
	switch v := props["belongs_to_set"].(type) {
	case []string:
		for _, item := range v {
			if strings.TrimSpace(item) != "" {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if trimmedString(item) != "" {
				return true
			}
		}
	}
	return false
}

func copyProperties(props map[string]any) map[string]any {
	result := make(map[string]any, len(props)+3)
	for key, value := range props {
		result[key] = value
	}
	return result
}

func decodeGraphPayload(raw json.RawMessage) (graphPayload, error) {
	var wire struct {
		Nodes []json.RawMessage `json:"nodes"`
		Edges []json.RawMessage `json:"edges"`
		Links []struct {
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"links"`
		Colors map[string]any `json:"color_maps"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || wire.Nodes == nil || len(wire.Nodes) > maxNodes {
		return graphPayload{}, fmt.Errorf("图谱数据结构不匹配")
	}
	if wire.Edges != nil && wire.Links == nil && len(wire.Edges) <= maxEdges {
		var standard api.GraphResponse
		if err := json.Unmarshal(raw, &standard); err != nil {
			return graphPayload{}, fmt.Errorf("图谱数据结构不匹配: %w", err)
		}
		return NormalizeGraphResponse(standard)
	}
	if wire.Edges != nil || wire.Links == nil || wire.Colors == nil || len(wire.Links) > maxEdges {
		return graphPayload{}, fmt.Errorf("图谱数据结构不匹配")
	}
	nodes := make(map[string]json.RawMessage, len(wire.Nodes))
	for _, node := range wire.Nodes {
		var n struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(node, &n) != nil || strings.TrimSpace(n.ID) == "" || nodes[n.ID] != nil {
			return graphPayload{}, fmt.Errorf("图谱节点身份不匹配")
		}
		nodes[n.ID] = node
	}
	for _, link := range wire.Links {
		if nodes[link.Source] == nil || nodes[link.Target] == nil {
			return graphPayload{}, fmt.Errorf("图谱边身份不匹配")
		}
	}
	return graphPayload{bytes.Clone(raw), nodes}, nil
}
