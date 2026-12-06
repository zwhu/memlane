package overview

import (
	"context"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

type cacheStamp struct {
	version                uint64
	count                  int
	firstKey, lastKey, day string
}

type State struct {
	ExpandedEvent, ExpandedReport, CopiedEvent, Error, ActivityError, RecallError, HistoryError, Day, ScopeKey string
	ExpandedDetail                                                                                             *FailureDetail
	ExpandedTechOpen, RawLoaded, Loaded, Loading, ActivityLoaded, ActivityLoading, More, SearchHistory         bool
	HistoryLoaded, ShowAllForDay, AllProjects, ActivityExpanded, ColdStartMotion                               bool
	Snapshot                                                                                                   Snapshot
	Events, History, GroupedEvents                                                                             []Event
	ActivityLimit, Offset, cachedGroupedCount, V2TotalKnowledge                                                int
	Scroll, SidebarScroll, ActivityScroll, KnowledgeScroll                                                     ui.ScrollState
	Generation, ActivityGeneration, PageRun, KnowledgeRun, ActivityRun, SnapshotVersion, cachedGroupedGen      uint64
	BootstrapCancel, ActivityCancel, RecallCancel                                                              context.CancelFunc
	cachedBuckets, cachedHeatmap                                                                               cacheStamp
	cachedHeatmapLoaded, cachedGroupedHistory                                                                  bool
	cachedHeatmapWeeks                                                                                         int
	BucketCache, V2DayBuckets                                                                                  map[string]int
	HeatmapCache                                                                                               []HeatmapCell
	HeatmapGrowStart, heatmapTapStart, heatmapRingStart, activityFetchedAt, V2LoadedAt, LastBootstrapAttemptAt time.Time
	heatmapTapDay, heatmapRingPrevDay, V2RecallStartedAt                                                       string
	heatmapTapPending, heatmapRingPending                                                                      bool
	LastNavIndY                                                                                                float32
	V2Generation                                                                                               int64
}

type HeatmapCell struct {
	Week, Weekday, Level int
	Date                 string
}
type FirstUseKey struct{ clientState, config, day string }
type FirstUseState struct {
	FallbackDays, cachedFirstUseDays int
	CachedKey, LoadingKey            FirstUseKey
	Err                              error
	Request                          uint64
}
type Snapshot struct {
	Knowledge         []Item
	Raw, MissingDates int
	RawError          string
}
type FirstUseReceipt struct {
	Version   int    `json:"schema_version"`
	Completed string `json:"initialization_completed_at"`
	Date      string `json:"first_used_date"`
	Zone      string `json:"first_used_timezone"`
}

type (
	ActivityRow = api.ActivityRow
	Event       = api.ActivityEvent
	RecallHit   = api.ActivityRecallHit
	RecallEvent = api.ActivityRecallEvent
	Item        = api.Item
)

type FailureDetailItem struct {
	StageLabel, StageRaw, ErrorClass, ReasonLabel, LocalTime, Duration string
}

type FailureTechRecord struct {
	StageLabel, StageRaw, ErrorClass, ReasonLabel string
	IsParentWrapper                               bool
	ID, Run, Parent, Dataset, Origin              string
	CreatedUTC, StartedUTC, EndedUTC              string
}

type FailureDetail struct {
	EventKey, DialogTitle, OperationTitle, Project, ReasonLabel, ErrorClass, Summary, Hint string
	StageLabel, StageRaw, LocalTime, Duration, EventUTC                                    string
	ServiceEndpoint, ServiceCommit, LogDir, BoundaryNote                                   string
	Datasets                                                                               []string
	FailureCount                                                                           int
	Items                                                                                  []FailureDetailItem
	TechRecords                                                                            []FailureTechRecord
}

type Hydration struct {
	FirstUseDays, TotalKnowledge int
	Snapshot                     Snapshot
	Generation                   int64
	Buckets                      map[string]int
	RecallStartedAt              string
	Events, History              []Event
	More, HistoryLoaded          bool
	Projects                     []api.ProjectSummary
}

type RecallGroup struct {
	Dataset, Name, Kind string
	Count               int
}
