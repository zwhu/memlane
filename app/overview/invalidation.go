package overview

import "github.com/zwhu/memlane/app/api"

func failureDetailMatchesDataset(detail *FailureDetail, dataset string) (matched, known bool) {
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

func overviewEventMatchesDataset(ev Event, dataset string) bool {
	if dataset == "" || api.SameDataset(ev.Record.Dataset, dataset) {
		return true
	}
	for _, f := range ev.Failures {
		if api.SameDataset(f.Dataset, dataset) {
			return true
		}
	}
	if ev.Recall != nil {
		for _, hit := range ev.Recall.Hits {
			if api.SameDataset(hit.Dataset, dataset) {
				return true
			}
		}
	}
	return false
}

func filterEventsByDataset(events []Event, dataset string, onCheck func(Event)) []Event {
	if len(events) == 0 {
		return events
	}
	kept := make([]Event, 0, len(events))
	for _, ev := range events {
		if onCheck != nil {
			onCheck(ev)
		}
		if api.SameDataset(ev.Record.Dataset, dataset) {
			continue
		}
		if len(ev.Failures) > 0 {
			var fs []ActivityRow
			for _, f := range ev.Failures {
				if !api.SameDataset(f.Dataset, dataset) {
					fs = append(fs, f)
				}
			}
			if len(fs) == 0 {
				continue
			}
			ev.Failures = fs
		}
		if ev.Recall != nil {
			var hits []RecallHit
			for _, h := range ev.Recall.Hits {
				if !api.SameDataset(h.Dataset, dataset) {
					hits = append(hits, h)
				}
			}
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

func (a *Controller) Invalidate(dataset string) {
	v := a.State
	v.SnapshotVersion++
	a.CancelAll()
	v.GroupedEvents = nil
	v.Loaded, v.RawLoaded, v.V2DayBuckets, v.V2TotalKnowledge = false, false, nil, 0
	if dataset == "" {
		v.ScopeKey, v.ExpandedEvent, v.ExpandedReport, v.ExpandedDetail, v.CopiedEvent = "", "", "", nil, ""
		v.Error, v.ActivityError, v.HistoryError, v.RecallError = "", "", "", ""
		v.Events, v.History, v.HistoryLoaded, v.ActivityLoaded, v.More = nil, nil, false, false, false
	} else {
		v.Snapshot.Raw, v.BucketCache, v.HeatmapCache = 0, nil, nil
		var expandedFound, expandedMatched bool
		v.Events = filterEventsByDataset(v.Events, dataset, func(ev Event) {
			if ev.Key != "" && ev.Key == v.ExpandedEvent {
				expandedFound = true
				if overviewEventMatchesDataset(ev, dataset) {
					expandedMatched = true
				}
			}
		})
		detailMatched, detailKnown := failureDetailMatchesDataset(v.ExpandedDetail, dataset)
		if expandedMatched || detailMatched || (!detailKnown && !expandedFound && (v.ExpandedEvent != "" || v.ExpandedReport != "" || v.ExpandedDetail != nil)) {
			v.ExpandedEvent, v.ExpandedReport, v.ExpandedDetail, v.CopiedEvent = "", "", nil, ""
		}
		v.History = filterEventsByDataset(v.History, dataset, nil)
	}
	if a.WithdrawItem == nil {
		var kept []Item
		for _, item := range v.Snapshot.Knowledge {
			if dataset != "" && !api.SameDataset(item.Dataset, dataset) {
				kept = append(kept, item)
			}
		}
		v.Snapshot.Knowledge = kept
		return
	}
	for n, i := range v.Snapshot.Knowledge {
		if dataset == "" || api.SameDataset(i.Dataset, dataset) {
			a.WithdrawItem(&v.Snapshot.Knowledge[n])
		}
	}
}

func (a *Controller) CancelAll() {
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
