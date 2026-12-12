package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
)

const overviewActivityLimit = 50

func FirstUseDays(clientStateFile, configFile string, now time.Time) (int, error) {
	if configFile == "" && clientStateFile == "" {
		return 0, fmt.Errorf("尚未完成初始化")
	}
	path := firstNonEmpty(clientStateFile, filepath.Join(filepath.Dir(configFile), "client-state.json"))
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("初始化记录不可用")
	}
	var state firstUseState
	if json.Unmarshal(b, &state) != nil || state.Version != 1 || state.Zone == "" {
		return 0, fmt.Errorf("初始化记录无效")
	}
	if state.Completed != "" {
		if _, err := time.Parse(time.RFC3339Nano, state.Completed); err != nil {
			return 0, fmt.Errorf("初始化记录无效")
		}
	}
	first, err := time.Parse("2006-01-02", state.Date)
	if err != nil {
		return 0, fmt.Errorf("初始化日期无效")
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return max(1, int(today.Sub(first)/(24*time.Hour))+1), nil
}

func SearchEvents(rows []api.SearchHistoryEntry) []overviewEvent {
	events := make([]overviewEvent, 0, len(rows))
	for n, row := range rows {
		at, _ := officialTime(row.SearchedAt)
		events = append(events, overviewEvent{Key: fmt.Sprint("manual-search/", n), Title: row.Query, State: "搜索记录", Project: "手动搜索", At: at, Record: activityRow{Dataset: row.DatasetID}})
	}
	return events
}

func FromBootstrap(source api.OverviewSnapshot, projects []shell.ProjectRef) overviewHydration {
	buckets := make(map[string]int, len(source.DayBuckets))
	for _, b := range source.DayBuckets {
		if b.Day != "" && b.Count > 0 {
			buckets[b.Day] = b.Count
		}
	}
	items := make([]Item, 0, len(source.RecentItems))
	for _, row := range source.RecentItems {
		if id := firstNonEmpty(row.DocID, row.DocumentID); id != "" {
			items = append(items, Item{ID: id, Dataset: row.DatasetID, Kind: row.Kind, Title: row.Title, Date: row.EffectiveDate, SourceDocument: row.DocName})
		}
	}
	recalls := make([]RecallEvent, 0, len(source.RecallEvents))
	for _, event := range source.RecallEvents {
		recall := RecallEvent{ID: event.EventID, AgentID: event.AgentID, AgentName: event.AgentName, AgentKind: event.AgentKind, Channel: event.Channel, Received: event.ReceivedAt}
		for _, hit := range event.Hits {
			recall.Hits = append(recall.Hits, RecallHit{Dataset: hit.DatasetID, Document: hit.DocumentID, Kind: hit.Kind, SessionID: hit.SessionID, MessageID: hit.MessageID, UserID: hit.UserID, AgentID: hit.AgentID, ArchiveID: hit.ArchiveID})
		}
		recalls = append(recalls, recall)
	}
	activity := AggregateActivity(source.PipelineRuns, projects)
	activityMore := len(activity) > overviewActivityLimit || source.PipelineRunsMore
	events, more := MergeRecallActivity(activity[:min(len(activity), overviewActivityLimit)], recalls, projects, overviewActivityLimit)
	var activeExtraction string
	if source.ActiveExtraction != nil {
		activeExtraction = formatExtractionMethod(source.ActiveExtraction.BridgeKind, source.ActiveExtraction.Provider, source.ActiveExtraction.Model)
	}
	return overviewHydration{
		Snapshot: overviewSnapshot{Knowledge: items, Raw: source.TotalRaw}, TotalKnowledge: source.TotalKnowledge,
		Buckets: buckets, RecallStartedAt: source.RecallStartedAt, ActiveExtraction: activeExtraction, Projects: source.Projects,
		Events: events, More: more || activityMore || source.RecallEventsMore, History: SearchEvents(source.Searches), HistoryLoaded: true,
	}
}

func (a *overviewPage) fetchBootstrap(projects []shell.ProjectRef) func(context.Context) (overviewHydration, error) {
	if a.app != nil {
		control, ok := a.app.accessClient()
		return a.app.overviewBootstrap(control, ok)
	}
	factory := a.clientFactory()
	return func(ctx context.Context) (overviewHydration, error) {
		client, err := factory()
		if err != nil {
			return overviewHydration{}, err
		}
		source, err := client.OverviewBootstrap(ctx, api.OverviewOptions{Days: 365, RecentLimit: 20, RecallLimit: 50, SearchLimit: 50})
		if err != nil {
			return overviewHydration{}, err
		}
		return FromBootstrap(source, projects), nil
	}
}

func (a *overviewPage) fetchHistory() func(context.Context) ([]overviewEvent, error) {
	if a.app != nil {
		return a.app.Client.overviewSearchHistory
	}
	factory := a.clientFactory()
	return func(ctx context.Context) ([]overviewEvent, error) {
		client, err := factory()
		if err != nil {
			return nil, err
		}
		history, err := client.RecentSearch(ctx, 50)
		return SearchEvents(history.RecentSearches), err
	}
}
