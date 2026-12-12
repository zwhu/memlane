package app

import (
	"context"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

type overviewCacheStamp struct {
	version                uint64
	count                  int
	firstKey, lastKey, day string
}

type overviewViewState struct {
	ExpandedEvent, ExpandedReport, CopiedEvent, Error, ActivityError, RecallError, HistoryError, Day, ScopeKey string
	ExpandedDetail                                                                                             *failureDetailModel
	ExpandedTechOpen, RawLoaded, Loaded, Loading, ActivityLoaded, ActivityLoading, More, SearchHistory         bool
	HistoryLoaded, ShowAllForDay, AllProjects, ActivityExpanded, ColdStartMotion                               bool
	Snapshot                                                                                                   overviewSnapshot
	Events, History, GroupedEvents                                                                             []overviewEvent
	ActivityLimit, Offset, cachedGroupedCount, V2TotalKnowledge                                                int
	Scroll, SidebarScroll, ActivityScroll, KnowledgeScroll                                                     ui.ScrollState
	Generation, ActivityGeneration, PageRun, KnowledgeRun, ActivityRun, SnapshotVersion, cachedGroupedGen      uint64
	BootstrapCancel, ActivityCancel, RecallCancel                                                              context.CancelFunc
	cachedBuckets, cachedHeatmap                                                                               overviewCacheStamp
	cachedHeatmapLoaded, cachedGroupedHistory                                                                  bool
	cachedHeatmapWeeks                                                                                         int
	BucketCache, V2DayBuckets                                                                                  map[string]int
	HeatmapCache                                                                                               []overviewHeatmapCell
	HeatmapGrowStart, heatmapTapStart, heatmapRingStart, activityFetchedAt, V2LoadedAt, LastBootstrapAttemptAt time.Time
	heatmapTapDay, heatmapRingPrevDay, V2RecallStartedAt, ActiveExtraction                                     string
	heatmapTapPending, heatmapRingPending                                                                      bool
	LastNavIndY                                                                                                float32
	V2Generation                                                                                               int64
}

type overviewHeatmapCell struct {
	Week, Weekday, Level int
	Date                 string
}
type overviewFirstUseKey struct{ clientState, config, day string }
type overviewFirstUseState struct {
	FallbackDays, cachedFirstUseDays int
	CachedKey, LoadingKey            overviewFirstUseKey
	Err                              error
	Request                          uint64
}
type overviewSnapshot struct {
	Knowledge         []Item
	Raw, MissingDates int
	RawError          string
}
type firstUseState struct {
	Version   int    `json:"schema_version"`
	Completed string `json:"initialization_completed_at"`
	Date      string `json:"first_used_date"`
	Zone      string `json:"first_used_timezone"`
}

type (
	activityRow   = api.ActivityRow
	overviewEvent = api.ActivityEvent
)

type overviewFailureDetailItem struct {
	StageLabel, StageRaw, ErrorClass, ReasonLabel, LocalTime, Duration string
}

type overviewFailureTechRecord struct {
	StageLabel, StageRaw, ErrorClass, ReasonLabel string
	IsParentWrapper                               bool
	ID, Run, Parent, Dataset, Origin              string
	ExtractMethod                                 string
	CreatedUTC, StartedUTC, EndedUTC              string
}

type failureDetailModel struct {
	EventKey, DialogTitle, OperationTitle, Project, ReasonLabel, ErrorClass, Summary, Hint string
	ExtractMethod, ActiveExtraction, ConversationOrigin                                    string
	StageLabel, StageRaw, LocalTime, Duration, EventUTC                                    string
	ServiceEndpoint, ServiceCommit, LogDir                                                 string
	Datasets                                                                               []string
	FailureCount                                                                           int
	Items                                                                                  []overviewFailureDetailItem
	TechRecords                                                                            []overviewFailureTechRecord
}

type overviewHydration struct {
	FirstUseDays, TotalKnowledge      int
	Snapshot                          overviewSnapshot
	Generation                        int64
	Buckets                           map[string]int
	RecallStartedAt, ActiveExtraction string
	Events, History                   []overviewEvent
	More, HistoryLoaded               bool
	Projects                          []api.ProjectSummary
}

type overviewRecallGroup struct {
	Dataset, Name, Kind string
	Count               int
}
