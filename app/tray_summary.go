package app

import (
	"time"
)

type trayFlyoutCache struct {
	todayGen            uint64
	todayLoaded         bool
	todayKnowledgeCount int
	todayDay            string
	todayMonitorHas     bool
	todayMonitorCount   int
	todayMonitorAt      int64
	todayOverviewAt     int64
	todayCount          int
	todayKnown          bool
	todayValid          bool
	todayComputations   uint64
}

func (a *App) trayTodayMemoryCount(now time.Time) int {
	count, _ := a.trayTodayMemoryStatus(now)
	return count
}

func (a *App) trayTodayMemoryStatus(now time.Time) (int, bool) {
	v := &a.overviewState
	day := now.Format("2006-01-02")
	var monitorHas bool
	var monitorCount int
	var monitorAt int64
	if snap := a.monitor.Snapshot; snap != nil && snap.Summary != nil && snap.Summary.TodayKnowledgeCount != nil && snap.Summary.TodayDay == day {
		monitorHas = true
		monitorCount = max(0, *snap.Summary.TodayKnowledgeCount)
		monitorAt = a.monitor.LastCheckedAt.UnixNano()
	}
	overviewHas := v.Loaded || len(v.Snapshot.Knowledge) > 0 || len(v.V2DayBuckets) > 0
	if !monitorHas && !overviewHas {
		return 0, false
	}
	tc := &a.trayCache
	totalCount := len(v.Snapshot.Knowledge)
	if v.V2Mode {
		totalCount = v.V2TotalKnowledge
	}
	overviewAt := v.V2LoadedAt.UnixNano()
	if tc.todayValid && tc.todayGen == v.Generation && tc.todayLoaded == v.Loaded &&
		tc.todayKnowledgeCount == totalCount && tc.todayDay == day &&
		tc.todayMonitorHas == monitorHas && tc.todayMonitorCount == monitorCount &&
		tc.todayMonitorAt == monitorAt && tc.todayOverviewAt == overviewAt {
		return tc.todayCount, tc.todayKnown
	}
	var count int
	if monitorHas && (!overviewHas || !v.Loaded || monitorAt >= overviewAt) {
		count = monitorCount
	} else {
		buckets := a.overviewCachedBuckets(now)
		count = buckets[day]
	}
	tc.todayGen = v.Generation
	tc.todayLoaded = v.Loaded
	tc.todayKnowledgeCount = totalCount
	tc.todayDay = day
	tc.todayMonitorHas = monitorHas
	tc.todayMonitorCount = monitorCount
	tc.todayMonitorAt = monitorAt
	tc.todayOverviewAt = overviewAt
	tc.todayCount = count
	tc.todayKnown = true
	tc.todayValid = true
	tc.todayComputations++
	return count, true
}
