package app

import "time"

func (a *overviewPage) currentStamp(now time.Time) overviewCacheStamp {
	items := a.State.Snapshot.Knowledge
	first, last := "", ""
	if len(items) > 0 {
		first, last = items[0].Key(), items[len(items)-1].Key()
	}
	return overviewCacheStamp{a.State.SnapshotVersion, len(items), first, last, now.Format("2006-01-02")}
}

func (a *overviewPage) CachedBuckets(now time.Time) map[string]int {
	v := a.State
	if v.V2DayBuckets != nil {
		return v.V2DayBuckets
	}
	stamp := a.currentStamp(now)
	if v.BucketCache != nil && v.cachedBuckets == stamp {
		return v.BucketCache
	}
	v.BucketCache = Buckets(v.Snapshot.Knowledge, func(item Item) (string, bool) { return a.date(item, now.Location()) })
	v.cachedBuckets = stamp
	return v.BucketCache
}

func (a *overviewPage) CachedHeatmapCells(now, today, start, gridStart time.Time, weeks int, buckets map[string]int) []overviewHeatmapCell {
	v, stamp := a.State, a.currentStamp(now)
	if v.HeatmapCache != nil && v.cachedHeatmap == stamp && v.cachedHeatmapLoaded == v.Loaded && v.cachedHeatmapWeeks == weeks {
		return v.HeatmapCache
	}
	cells := make([]overviewHeatmapCell, 0, weeks*7)
	for w := 0; w < weeks; w++ {
		for wd := 0; wd < 7; wd++ {
			d := gridStart.AddDate(0, 0, w*7+wd)
			if d.Before(start) || d.After(today) {
				continue
			}
			date, level := d.Format("2006-01-02"), 0
			if v.Loaded {
				level = heatmapLevel(buckets[date])
			}
			cells = append(cells, overviewHeatmapCell{Week: w, Weekday: wd, Date: date, Level: level})
		}
	}
	v.HeatmapCache, v.cachedHeatmap, v.cachedHeatmapLoaded, v.cachedHeatmapWeeks = cells, stamp, v.Loaded, weeks
	return v.HeatmapCache
}

func heatmapLevel(count int) int {
	switch {
	case count >= 250:
		return 4
	case count >= 100:
		return 3
	case count >= 30:
		return 2
	case count > 0:
		return 1
	default:
		return 0
	}
}

func Buckets(items []Item, date func(Item) (string, bool)) map[string]int {
	days := make(map[string]int)
	for _, item := range items {
		if day, ok := date(item); ok {
			days[day]++
		}
	}
	return days
}
