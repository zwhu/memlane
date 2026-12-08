package app

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
)

func ActivityName(name string) string             { return api.ActivityName(name) }
func ActivityState(row activityRow) string        { return api.ActivityState(row) }
func officialTime(value string) (time.Time, bool) { return api.OfficialTime(value) }

func AggregateActivity(rows []activityRow, projects []shell.ProjectRef) []overviewEvent {
	names := make(map[string]string, len(projects))
	for _, p := range projects {
		names[p.DatasetID] = p.Name
	}
	return api.AggregateActivity(rows, names)
}

var recallAgentLabels = map[string]string{
	"antigravity": "Gemini App", "agy": "Gemini App",
	"codex": "Codex", "pi": "pi", "traex": "TRAE CLI", "trae_ide": "TRAE CN",
	"claude_code": "Claude Code", "cursor": "Cursor", "opencode": "OpenCode",
}

func MergeRecallActivity(events []overviewEvent, recalls []RecallEvent, projects []shell.ProjectRef, want int) ([]overviewEvent, bool) {
	merged := []overviewEvent{}
	for _, event := range events {
		if event.Record.Operation != "recall" || event.State != "已完成" {
			merged = append(merged, event)
		}
	}
	for _, recall := range recalls {
		at, ok := officialTime(recall.Received)
		if len(recall.Hits) == 0 || !ok {
			continue
		}
		rawName := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(recall.AgentName, "本机 "), "本地 "))
		name := firstNonEmpty(recallAgentLabels[strings.ToLower(strings.TrimSpace(recall.AgentKind))], firstNonEmpty(recallAgentLabels[strings.ToLower(rawName)], rawName))
		knowledgeCount, qaCount := RecallHitCounts(recall.Hits)
		title := name + " 召回记忆"
		switch {
		case recall.Channel == "automatic":
			title = name + " 自动召回"
		case knowledgeCount == 0 && qaCount > 0:
			title = name + " 召回原始问答"
		case qaCount > 0:
			title = name + " 召回内容"
		}
		project := "多个记忆库"
		if first := recall.Hits[0].Dataset; first != "" {
			same := true
			for _, hit := range recall.Hits {
				if !api.SameDataset(hit.Dataset, first) {
					same = false
					break
				}
			}
			if same {
				for _, p := range projects {
					if p.Name != "" && api.SameDataset(first, p.DatasetID) {
						project = p.Name
						break
					}
				}
			}
		}
		rc := recall
		merged = append(merged, overviewEvent{Key: "recall/" + recall.AgentID + "/" + recall.ID, Title: title, State: "已完成", Project: project, At: at, Recall: &rc})
	}
	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].At.Equal(merged[j].At) {
			return merged[i].Key < merged[j].Key
		}
		return merged[i].At.After(merged[j].At)
	})
	return merged[:min(want, len(merged))], len(merged) > want
}

func GroupFailures(events []overviewEvent) []overviewEvent {
	result, groups, counts := make([]overviewEvent, 0, len(events)), map[string]int{}, map[int]int{}
	for _, event := range events {
		if event.State != "失败" {
			result = append(result, event)
			continue
		}
		if len(event.Failures) == 0 {
			event.Failures = []activityRow{event.Record}
		}
		reason := EventFailureReason(event)
		if reason == "未返回详细原因" {
			reason += "/" + event.Title
		}
		key := event.Project + "/" + event.Record.Dataset + "/" + event.At.In(time.Local).Format("2006-01-02") + "/" + reason
		if index, found := groups[key]; !found {
			groups[key], counts[len(result)], event.Failures = len(result), 1, append([]activityRow(nil), event.Failures...)
			result = append(result, event)
		} else {
			counts[index]++
			result[index].Title = fmt.Sprintf("%s 失败 ×%d", event.Project, counts[index])
			result[index].Failures = append(result[index].Failures, event.Failures...)
		}
	}
	return result
}

func EventDatasets(ev overviewEvent) []string {
	seen, datasets := map[string]bool{}, []string(nil)
	add := func(ds string) {
		if ds != "" && !seen[ds] {
			seen[ds] = true
			datasets = append(datasets, ds)
		}
	}
	add(ev.Record.Dataset)
	for _, f := range ev.Failures {
		add(f.Dataset)
	}
	if ev.Recall != nil {
		for _, hit := range ev.Recall.Hits {
			add(hit.Dataset)
		}
	}
	return datasets
}

func RecallHitCounts(hits []RecallHit) (int, int) {
	qaCount := 0
	for _, hit := range hits {
		if hit.IsQA() {
			qaCount++
		}
	}
	return len(hits) - qaCount, qaCount
}

func RecallSummary(event RecallEvent, project string) (string, string) {
	knowledgeCount, qaCount := RecallHitCounts(event.Hits)
	switch {
	case knowledgeCount > 0 && qaCount > 0:
		return fmt.Sprintf("%s · %d 条记忆 · %d 条原始问答", project, knowledgeCount, qaCount), "查看本次召回的内容"
	case qaCount > 0:
		return fmt.Sprintf("%s · %d 条原始问答", project, qaCount), "查看本次召回的原始问答"
	default:
		return fmt.Sprintf("%s · %d 条记忆", project, len(event.Hits)), "查看本次召回的记忆"
	}
}

func RecallGroupMenuLabel(g overviewRecallGroup) string {
	if g.Kind == "qa" {
		return fmt.Sprintf("%s · %d 条原始问答", g.Name, g.Count)
	}
	return fmt.Sprintf("%s · %d 条记忆", g.Name, g.Count)
}

func RecallGroups(event RecallEvent, projects []shell.ProjectRef) []overviewRecallGroup {
	var groups []overviewRecallGroup
	for _, p := range projects {
		var knowledgeCount, qaCount int
		for _, hit := range event.Hits {
			if api.SameDataset(hit.Dataset, p.DatasetID) {
				if hit.IsQA() {
					qaCount++
				} else {
					knowledgeCount++
				}
			}
		}
		if knowledgeCount > 0 {
			groups = append(groups, overviewRecallGroup{p.DatasetID, p.Name, "knowledge", knowledgeCount})
		}
		if qaCount > 0 && !p.Common {
			groups = append(groups, overviewRecallGroup{p.DatasetID, p.Name, "qa", qaCount})
		}
	}
	return groups
}
