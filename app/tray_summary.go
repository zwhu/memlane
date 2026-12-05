package app

import "time"

type trayTodayCacheKey struct {
	gen            uint64
	loaded         bool
	knowledgeCount int
	day            string
	monitorHas     bool
	monitorCount   int
	monitorAt      int64
	overviewAt     int64
}

type trayFlyoutCache struct {
	key               trayTodayCacheKey
	todayCount        int
	todayKnown        bool
	todayValid        bool
	todayComputations uint64
}

func (a *App) trayTodayMemoryCount(now time.Time) int {
	count, _ := a.trayTodayMemoryStatus(now)
	return count
}

func (a *App) trayTodayMemoryStatus(now time.Time) (int, bool) {
	v, day := &a.overviewState, now.Format("2006-01-02")
	var monitorHas bool
	var monitorCount int
	var monitorAt int64
	if snap := a.monitor.Snapshot; snap != nil && snap.Summary != nil && snap.Summary.TodayKnowledgeCount != nil && snap.Summary.TodayDay == day {
		monitorHas, monitorCount, monitorAt = true, max(0, *snap.Summary.TodayKnowledgeCount), a.monitor.LastCheckedAt.UnixNano()
	}
	overviewHas := v.Loaded || len(v.Snapshot.Knowledge) > 0 || len(v.V2DayBuckets) > 0
	if !monitorHas && !overviewHas {
		return 0, false
	}
	totalCount := v.V2TotalKnowledge
	if totalCount == 0 && len(v.Snapshot.Knowledge) > 0 {
		totalCount = len(v.Snapshot.Knowledge)
	}
	key := trayTodayCacheKey{
		gen: v.Generation, loaded: v.Loaded, knowledgeCount: totalCount, day: day,
		monitorHas: monitorHas, monitorCount: monitorCount, monitorAt: monitorAt, overviewAt: v.V2LoadedAt.UnixNano(),
	}
	tc := &a.trayCache
	if tc.todayValid && tc.key == key {
		return tc.todayCount, tc.todayKnown
	}
	count := monitorCount
	if !monitorHas || (overviewHas && v.Loaded && monitorAt < key.overviewAt) {
		count = a.overviewCachedBuckets(now)[day]
	}
	tc.key, tc.todayCount, tc.todayKnown, tc.todayValid = key, count, true, true
	tc.todayComputations++
	return count, true
}
