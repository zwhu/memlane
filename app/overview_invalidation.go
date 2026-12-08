package app

import (
	"slices"

	"github.com/zwhu/memlane/app/api"
)

func failureDetailMatchesDataset(detail *failureDetailModel, dataset string) (matched, known bool) {
	if detail == nil {
		return false, false
	}
	check := func(ds string) bool {
		if ds == "" {
			return false
		}
		known = true
		return api.SameDataset(ds, dataset)
	}
	for _, ds := range detail.Datasets {
		if check(ds) {
			return true, true
		}
	}
	for _, rec := range detail.TechRecords {
		if check(rec.Dataset) {
			return true, true
		}
	}
	return false, known
}

func overviewEventMatchesDataset(ev overviewEvent, dataset string) bool {
	if dataset == "" || api.SameDataset(ev.Record.Dataset, dataset) {
		return true
	}
	return slices.ContainsFunc(ev.Failures, func(f activityRow) bool { return api.SameDataset(f.Dataset, dataset) }) ||
		(ev.Recall != nil && slices.ContainsFunc(ev.Recall.Hits, func(h RecallHit) bool { return api.SameDataset(h.Dataset, dataset) }))
}

func filterEventsByDataset(events []overviewEvent, dataset string, onCheck func(overviewEvent)) []overviewEvent {
	if len(events) == 0 {
		return events
	}
	kept := make([]overviewEvent, 0, len(events))
	for _, ev := range events {
		if onCheck != nil {
			onCheck(ev)
		}
		if api.SameDataset(ev.Record.Dataset, dataset) {
			continue
		}
		if len(ev.Failures) > 0 {
			ev.Failures = slices.DeleteFunc(slices.Clone(ev.Failures), func(f activityRow) bool { return api.SameDataset(f.Dataset, dataset) })
			if len(ev.Failures) == 0 {
				continue
			}
		}
		if ev.Recall != nil {
			hits := slices.DeleteFunc(slices.Clone(ev.Recall.Hits), func(h RecallHit) bool { return api.SameDataset(h.Dataset, dataset) })
			if len(hits) == 0 {
				continue
			}
			rc := *ev.Recall
			rc.Hits = hits
			ev.Recall = &rc
		}
		kept = append(kept, ev)
	}
	return kept
}

func (a *overviewPage) Invalidate(dataset string) {
	v := a.State
	v.SnapshotVersion++
	a.CancelAll()
	v.GroupedEvents, v.Loaded, v.RawLoaded, v.V2DayBuckets, v.V2TotalKnowledge = nil, false, false, nil, 0
	if dataset == "" {
		v.ScopeKey, v.ExpandedEvent, v.ExpandedReport, v.ExpandedDetail, v.CopiedEvent = "", "", "", nil, ""
		v.Error, v.ActivityError, v.HistoryError, v.RecallError = "", "", "", ""
		v.Events, v.History, v.HistoryLoaded, v.ActivityLoaded, v.More = nil, nil, false, false, false
	} else {
		v.Snapshot.Raw, v.BucketCache, v.HeatmapCache = 0, nil, nil
		var expandedFound, expandedMatched bool
		v.Events = filterEventsByDataset(v.Events, dataset, func(ev overviewEvent) {
			if ev.Key != "" && ev.Key == v.ExpandedEvent {
				expandedFound = true
				expandedMatched = expandedMatched || overviewEventMatchesDataset(ev, dataset)
			}
		})
		detailMatched, detailKnown := failureDetailMatchesDataset(v.ExpandedDetail, dataset)
		if expandedMatched || detailMatched || (!detailKnown && !expandedFound && (v.ExpandedEvent != "" || v.ExpandedReport != "" || v.ExpandedDetail != nil)) {
			v.ExpandedEvent, v.ExpandedReport, v.ExpandedDetail, v.CopiedEvent = "", "", nil, ""
		}
		v.History = filterEventsByDataset(v.History, dataset, nil)
	}
	if a.WithdrawItem == nil {
		v.Snapshot.Knowledge = slices.DeleteFunc(slices.Clone(v.Snapshot.Knowledge), func(item Item) bool {
			return dataset == "" || api.SameDataset(item.Dataset, dataset)
		})
		return
	}
	for n, i := range v.Snapshot.Knowledge {
		if dataset == "" || api.SameDataset(i.Dataset, dataset) {
			a.WithdrawItem(&v.Snapshot.Knowledge[n])
		}
	}
}

func (a *overviewPage) CancelAll() {
	v := a.State
	if v.BootstrapCancel != nil {
		v.BootstrapCancel()
		v.BootstrapCancel = nil
	}
	if v.RecallCancel != nil {
		v.RecallCancel()
		v.RecallCancel = nil
	}
	v.Generation++
	v.Loading = false
	a.CancelActivity()
}
