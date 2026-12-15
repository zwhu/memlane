package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/wire"
)

type dayBucket = wire.DayBucket

type overviewSnapshot struct {
	Generation       int64                    `json:"generation"`
	LocalTZName      string                   `json:"local_tz_name"`
	FirstUseDays     int                      `json:"first_use_days"`
	TotalKnowledge   int                      `json:"total_knowledge_count"`
	TotalRaw         int                      `json:"total_raw_count"`
	DayBuckets       []dayBucket              `json:"day_buckets"`
	Projects         []wire.ProjectSummary    `json:"projects"`
	Common           *wire.ProjectSummary     `json:"common"`
	RecentItems      []catalogItem            `json:"recent_items"`
	RecallEvents     []overviewRecall         `json:"recall_events"`
	RecallStats      []domain.RecallQueryStat `json:"recall_query_stats"`
	RecallEventsMore bool                     `json:"recall_events_more"`
	RecallStartedAt  string                   `json:"recall_started_at"`
	PipelineRuns     []activityRun            `json:"pipeline_runs"`
	PipelineRunsMore bool                     `json:"pipeline_runs_more"`
	Searches         []searchEntry           `json:"recent_searches"`
	Inbox            InboxSummary            `json:"inbox"`
	ActiveExtraction *wire.ExtractionSummary `json:"active_extraction,omitempty"`
}

func localZone(now time.Time) string {
	if name := now.Location().String(); name != "Local" {
		return name
	}
	if zone := os.Getenv("TZ"); zone != "" {
		return strings.TrimPrefix(zone, ":")
	}
	if path, err := os.Readlink("/etc/localtime"); err == nil {
		if _, name, ok := strings.Cut(path, "/zoneinfo/"); ok {
			return name
		}
	}
	name, _ := now.Zone()
	return name
}

func recentKnowledge(ctx context.Context, db sqlRead, refs []datasetRef, limit int) ([]catalogItem, error) {
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	query := "SELECT " + docFields + "," + projectField + catalogDatasetSource + " AND " + knowledgeDocument + " ORDER BY " + documentDay + ",d.sort_ts_desc_key,d.dataset_id,d.id LIMIT ?"
	return readCatalogItems(ctx, db, query, []any{string(raw), limit})
}

type overviewRecallHit struct {
	DatasetID  string `json:"dataset_id"`
	DocumentID string `json:"document_id"`
	Kind       string `json:"kind,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	UserID     string `json:"user_id,omitempty"`
	AgentID    string `json:"agent_id,omitempty"`
	ArchiveID  string `json:"archive_id,omitempty"`
}

type overviewRecall struct {
	AgentName  string              `json:"agent_name"`
	AgentKind  string              `json:"agent_kind"`
	AgentID    string              `json:"agent_id"`
	EventID    string              `json:"event_id"`
	Channel    string              `json:"channel"`
	ReceivedAt string              `json:"received_at"`
	Hits       []overviewRecallHit `json:"hits"`
}

func (out *overviewSnapshot) loadRecallEvents(ctx context.Context, db sqlRead, limit int) error {
	var err error
	out.RecallEvents, err = readRows(ctx, db, `SELECT e.subject_id,e.ref_id,
		coalesce(json_extract(e.payload_json,'$.channel'),''),e.created_at,coalesce(a.name,''),coalesce(a.kind,''),
		coalesce(json_extract(e.payload_json,'$.hits'),'[]')
		FROM ops_records e LEFT JOIN agents a ON a.id=e.subject_id
		WHERE e.kind='recall_event' AND json_array_length(e.payload_json,'$.hits')>0
		ORDER BY e.created_at DESC,e.subject_id,e.ref_id LIMIT ?`,
		[]any{limit + 1},
		func(row rowScanner) (overviewRecall, error) {
			var e overviewRecall
			var hits string
			if err := row.Scan(&e.AgentID, &e.EventID, &e.Channel, &e.ReceivedAt, &e.AgentName, &e.AgentKind, &hits); err != nil {
				return e, err
			}
			err := json.Unmarshal([]byte(hits), &e.Hits)
			return e, err
		})
	if err != nil {
		return err
	}
	out.RecallEventsMore = len(out.RecallEvents) > limit
	out.RecallEvents = out.RecallEvents[:min(limit, len(out.RecallEvents))]
	return enrichRecallHits(ctx, db, out.RecallEvents)
}

func (out *overviewSnapshot) loadRecall(ctx context.Context, db sqlRead, limit int) error {
	if err := out.loadRecallEvents(ctx, db, limit); err != nil {
		return err
	}
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at),'') FROM ops_records WHERE kind='recall_event'`).Scan(&out.RecallStartedAt)
	if err != nil {
		return err
	}
	out.RecallStats, err = domain.ReadRecallQueryStats(ctx, db)
	return err
}

func enrichRecallHits(ctx context.Context, db sqlRead, events []overviewRecall) error {
	candidates := map[[2]string][]*overviewRecallHit{}
	var wanted [][2]string
	for _, event := range events {
		for i := range event.Hits {
			hit := &event.Hits[i]
			hit.Kind = "knowledge"
			entryID, candidate := strings.CutPrefix(hit.DocumentID, "rawqa:")
			if !candidate || entryID == "" {
				continue
			}
			hit.Kind = "qa"
			key := [2]string{domain.CatalogIdentityKey(hit.DatasetID), entryID}
			if len(candidates[key]) == 0 {
				wanted = append(wanted, key)
			}
			candidates[key] = append(candidates[key], hit)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	encoded, err := json.Marshal(wanted)
	if err != nil {
		return err
	}
	type recallTarget struct {
		key                                              [2]string
		sessionID, messageID, userID, agentID, archiveID string
		knowledge                                        bool
	}
	targets, err := readRows(ctx, db, `WITH wanted AS (
		SELECT json_extract(value,'$[0]') identity,json_extract(value,'$[1]') entry_id FROM json_each(?)
	), knowledge AS MATERIALIZED (
		SELECT DISTINCT w.identity,w.entry_id FROM wanted w JOIN memories m ON m.id='rawqa:'||w.entry_id
		WHERE memlane_catalog_identity(m.dataset_id)=w.identity AND m.kind IN ('memory','direct')
		AND m.lifecycle_state IN ('active','stale')
	), ranked AS (
		SELECT w.identity,w.entry_id,m.session_id,coalesce(nullif(json_extract(m.meta_json,'$.message_id'),''),m.entry_id) message_id,
			m.user_id,m.agent_id,cast(m.row_id AS TEXT) archive_id,
			row_number() OVER (PARTITION BY w.identity,w.entry_id ORDER BY m.updated_at DESC,m.row_id DESC) AS rank
		FROM wanted w JOIN messages m ON m.entry_id=w.entry_id AND memlane_catalog_identity(m.dataset_id)=w.identity
		JOIN projects p ON p.dataset_id=m.dataset_id AND p.status='active'
		WHERE m.kind='capture_qa' AND m.archive_state='available' AND m.session_id<>''
		AND NOT EXISTS (SELECT 1 FROM knowledge k WHERE k.identity=w.identity AND k.entry_id=w.entry_id)
	)
	SELECT identity,entry_id,session_id,message_id,user_id,agent_id,archive_id,0 FROM ranked WHERE rank=1
	UNION ALL SELECT identity,entry_id,'','','','','',1 FROM knowledge`,
		[]any{string(encoded)}, func(row rowScanner) (recallTarget, error) {
			var target recallTarget
			err := row.Scan(&target.key[0], &target.key[1], &target.sessionID, &target.messageID, &target.userID, &target.agentID, &target.archiveID, &target.knowledge)
			return target, err
		})
	if err != nil {
		return err
	}
	for _, target := range targets {
		for _, hit := range candidates[target.key] {
			if target.knowledge {
				hit.Kind = "knowledge"
				continue
			}
			hit.SessionID, hit.MessageID, hit.UserID = target.sessionID, target.messageID, target.userID
			hit.AgentID, hit.ArchiveID = target.agentID, target.archiveID
		}
	}
	return nil
}

func (s *Server) recallEvents(w http.ResponseWriter, r *http.Request) {
	var out overviewSnapshot
	ctx := r.Context()
	err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
		if err := out.loadRecallEvents(ctx, tx, parseLimit(r.URL.Query().Get("limit"), 20, 100)); err != nil {
			return err
		}
		return out.loadActivityRuns(ctx, tx, parseLimit(r.URL.Query().Get("activity_limit"), 50, 100))
	})
	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, 200, map[string]any{"items": out.RecallEvents, "more": out.RecallEventsMore,
		"pipeline_runs": out.PipelineRuns, "pipeline_runs_more": out.PipelineRunsMore})
}

func (s *Server) knowledgeRecalls(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	dataset, doc := q.Get("dataset_id"), q.Get("document_id")
	if err := s.managedDataset(ctx, dataset); err != nil {
		common, cErr := s.store.GetCommonConfig(ctx)
		if cErr != nil || common.DatasetID == "" || domain.CatalogIdentityKey(common.DatasetID) != domain.CatalogIdentityKey(dataset) {
			writeDomainError(w, err)
			return
		}
	}
	if strings.HasSuffix(r.Pattern, "/recall-counts") {
		type count struct {
			DocumentID string `json:"document_id"`
			Count      int64  `json:"count"`
			Last       string `json:"last_recalled_at"`
		}
		var since string
		var items []count
		err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at),'') FROM ops_records WHERE kind='recall_event'`).Scan(&since); err != nil {
				return err
			}
			var err error
			items, err = readRows(ctx, tx, `SELECT id,recall_total,coalesce(json_extract(meta_json,'$.last_recalled_at'),'')
				FROM memories WHERE dataset_id=?1 AND (?2='' OR id=?2) AND lifecycle_state<>'deleted'
				UNION ALL
				SELECT subject_id,coalesce(json_extract(payload_json,'$.total_hits'),0),coalesce(json_extract(payload_json,'$.last_recalled_at'),'')
				FROM ops_records o WHERE kind='recall_count' AND scope_id=?1 AND (?2='' OR subject_id=?2)
				AND NOT EXISTS(SELECT 1 FROM memories WHERE dataset_id=o.scope_id AND id=o.subject_id)
				ORDER BY 1`, []any{dataset, doc}, func(row rowScanner) (count, error) {
				var c count
				err := row.Scan(&c.DocumentID, &c.Count, &c.Last)
				return c, err
			})
			return err
		})
		if writeDomainError(w, err) {
			return
		}
		writeJSON(w, 200, map[string]any{"started_at": since, "items": items})
		return
	}
	type detailCount struct {
		DocumentID      string `json:"document_id"`
		Count           int64  `json:"count"`
		AutoCount       int64  `json:"auto_count"`
		ExplicitCount   int64  `json:"explicit_count"`
		Last            string `json:"last_recalled_at"`
		HasFileAnchors  bool   `json:"has_file_anchors"`
		AdoptedSessions int64  `json:"adopted_sessions"`
		AdoptedReads    int64  `json:"adopted_reads"`
		AdoptedEdits    int64  `json:"adopted_edits"`
		LastAdoptedAt   string `json:"last_adopted_at"`
		StartedAt       string `json:"started_at"`
	}
	result := detailCount{DocumentID: doc}
	err := snapshot(ctx, s.store, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at),'') FROM ops_records WHERE kind='recall_event'`).Scan(&result.StartedAt); err != nil {
			return err
		}
		if doc == "" {
			return nil
		}
		var kind, title, content, anchorsJSON string
		err := tx.QueryRowContext(ctx, `SELECT id,kind,title,content,coalesce(code_anchors_json,'[]'),
			recall_total,
			coalesce(json_extract(meta_json,'$.recall_auto'),0),
			coalesce(json_extract(meta_json,'$.recall_explicit'),0),
			coalesce(json_extract(meta_json,'$.last_recalled_at'),''),
			coalesce(json_extract(meta_json,'$.recall_adopted_sessions'),0),
			coalesce(json_extract(meta_json,'$.recall_adopted_reads'),0),
			coalesce(json_extract(meta_json,'$.recall_adopted_edits'),0),
			coalesce(json_extract(meta_json,'$.last_adopted_at'),'')
			FROM memories WHERE dataset_id=?1 AND id=?2 AND lifecycle_state<>'deleted'`, dataset, doc).Scan(
			&result.DocumentID, &kind, &title, &content, &anchorsJSON,
			&result.Count, &result.AutoCount, &result.ExplicitCount, &result.Last,
			&result.AdoptedSessions, &result.AdoptedReads, &result.AdoptedEdits, &result.LastAdoptedAt,
		)
		if err == nil {
			result.HasFileAnchors = memoryHasFileAnchors(kind, title, content, anchorsJSON, result.AdoptedSessions)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT subject_id,
			coalesce(json_extract(payload_json,'$.total_hits'),0),
			coalesce(json_extract(payload_json,'$.auto_hits'),0),
			coalesce(json_extract(payload_json,'$.explicit_hits'),0),
			coalesce(json_extract(payload_json,'$.last_recalled_at'),'')
			FROM ops_records WHERE kind='recall_count' AND scope_id=?1 AND subject_id=?2 AND ref_id='count'
			AND NOT EXISTS(SELECT 1 FROM memories WHERE dataset_id=?1 AND id=?2)`, dataset, doc).Scan(
			&result.DocumentID, &result.Count, &result.AutoCount, &result.ExplicitCount, &result.Last,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, 200, result)
}

func memoryHasFileAnchors(kind, title, content, anchorsJSON string, adoptedSessions int64) bool {
	if kind == "common" {
		return false
	}
	if adoptedSessions > 0 {
		return true
	}
	var anchors []codeAnchor
	if strings.TrimSpace(anchorsJSON) != "" && json.Unmarshal([]byte(anchorsJSON), &anchors) == nil {
		for _, anchor := range anchors {
			if validAnchorPath(anchor.Path) {
				return true
			}
		}
	}
	return len(anchorPathTokens(title+"\n"+content, nil)) > 0
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projects, err := s.store.ListProjects(ctx)
	if writeDomainError(w, err) {
		return
	}
	out := overviewSnapshot{Generation: catalogGeneration, LocalTZName: localZone(time.Now()), Projects: make([]wire.ProjectSummary, 0, len(projects)),
		DayBuckets: []dayBucket{}, RecentItems: []catalogItem{}, RecallEvents: []overviewRecall{}, RecallStats: []domain.RecallQueryStat{},
		Searches: s.searches.recent(20)}
	projectByDataset := make(map[string]string, len(projects)+1)
	for _, project := range projects {
		summary, _, err := s.summarizeProject(ctx, project)
		if writeDomainError(w, err) {
			return
		}
		out.Projects = append(out.Projects, summary)
		out.TotalKnowledge += summary.KnowledgeCount
		out.TotalRaw += summary.RawDocCount + summary.SessionCount
		projectByDataset[summary.DatasetID] = summary.ProjectID
	}
	if common, err := s.store.GetCommonConfig(ctx); err == nil {
		out.Common = &wire.ProjectSummary{ProjectID: common.ID, Name: common.Name, DatasetID: common.DatasetID}
		if writeDomainError(w, catalogCounts(ctx, s.store.Reader(), common.DatasetID, out.Common)) {
			return
		}
		projectByDataset[out.Common.DatasetID] = out.Common.ProjectID
		out.TotalKnowledge += out.Common.KnowledgeCount
		out.TotalRaw += out.Common.RawDocCount
	} else if !errors.Is(err, domain.ErrNotFound) {
		writeDomainError(w, err)
		return
	}
	now := time.Now()
	days := parseLimit(r.URL.Query().Get("days"), 365, 3650)
	heatmap, err := s.store.MemoryHeatmap(ctx, now.AddDate(0, 0, 1-days).Format(time.DateOnly), now.AddDate(0, 0, 1).Format(time.DateOnly))
	if writeDomainError(w, err) {
		return
	}
	for day, count := range heatmap {
		out.DayBuckets = append(out.DayBuckets, dayBucket{Day: day, Count: count})
	}
	var firstDay string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT coalesce(min(m.effective_date),'') FROM memories m
  WHERE m.kind IN ('memory','direct','common') AND m.lifecycle_state IN ('active','stale')
  AND m.effective_date=date(m.effective_date,'+0 days') AND EXISTS (
   SELECT 1 FROM projects p WHERE p.dataset_id=m.dataset_id AND p.status='active' AND p.kind IN ('project','common')
  )`).Scan(&firstDay); err != nil {
		writeDomainError(w, err)
		return
	}
	if first, err := time.Parse(time.DateOnly, firstDay); err == nil {
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		out.FirstUseDays = max(1, int(today.Sub(first)/(24*time.Hour))+1)
	}
	sort.Slice(out.DayBuckets, func(i, j int) bool { return out.DayBuckets[i].Day < out.DayBuckets[j].Day })
	recent, err := s.store.ListMemoryPage(ctx, "recent", "", nil, parseLimit(r.URL.Query().Get("recent_limit"), 20, 50))
	if writeDomainError(w, err) {
		return
	}
	for _, row := range recent {
		if project := projectByDataset[row.DatasetID]; project != "" {
			out.RecentItems = append(out.RecentItems, catalogItemFromMemory(project, row))
		}
	}
	err = snapshot(ctx, s.store, func(tx *sql.Tx) error {
		if err := backfillCatalogItemAgents(ctx, tx, out.RecentItems); err != nil {
			return err
		}
		if err := out.loadActivityRuns(ctx, tx, parseLimit(r.URL.Query().Get("activity_limit"), 50, 100)); err != nil {
			return err
		}
		return out.loadRecall(ctx, tx, parseLimit(r.URL.Query().Get("recall_limit"), 20, 50))
	})
	if writeDomainError(w, err) {
		return
	}
	out.Inbox, err = s.inbox.Summary(ctx, "")
	if writeDomainError(w, err) {
		return
	}
	if prof, perr := s.store.ActiveGenerationProfile(ctx); perr == nil {
		if bk, pv, m := strings.TrimSpace(prof.BridgeKind), strings.TrimSpace(prof.Provider), strings.TrimSpace(prof.Model); bk != "" || pv != "" || m != "" {
			out.ActiveExtraction = &wire.ExtractionSummary{BridgeKind: bk, Provider: pv, Model: m}
		}
	}
	writeJSON(w, 200, out)
}

type firstMemoryProgress struct {
	State              string `json:"state"`
	ProjectID          string `json:"project_id,omitempty"`
	DatasetID          string `json:"dataset_id,omitempty"`
	SessionID          string `json:"session_id,omitempty"`
	UserID             string `json:"user_id,omitempty"`
	AgentID            string `json:"agent_id,omitempty"`
	AgentKind          string `json:"agent_kind,omitempty"`
	DocID              string `json:"doc_id,omitempty"`
	DocTitle           string `json:"doc_title,omitempty"`
	DocPreview         string `json:"doc_preview,omitempty"`
	DocCategory        string `json:"doc_category,omitempty"`
	Recalled           bool   `json:"recalled,omitempty"`
	CrossAgentRecalled bool   `json:"cross_agent_recalled,omitempty"`
	RecallCount        int    `json:"recall_count,omitempty"`
	RecallAgentID      string `json:"recall_agent_id,omitempty"`
	RecallAgentKind    string `json:"recall_agent_kind,omitempty"`
	RecallQuery        string `json:"recall_query,omitempty"`
}

func (s *Server) firstMemory(w http.ResponseWriter, r *http.Request) {
	since, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("since"))
	if err != nil || since.IsZero() {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	var progress firstMemoryProgress
	err = snapshot(r.Context(), s.store, func(tx *sql.Tx) error {
		return progress.read(r.Context(), tx, since)
	})
	if writeDomainError(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, progress)
}

const onboardingQA = `m.kind='capture_qa' AND m.archive_state='available'
AND coalesce(json_extract(m.meta_json,'$.capture_origin'),'')<>'history_import'
AND m.auxiliary_kind='' AND coalesce(json_extract(m.meta_json,'$.archive_subagent_role'),'')=''
AND coalesce(json_extract(m.meta_json,'$.archive_parent_id'),'')=''
AND m.agent_id<>'' AND m.user_id<>'' AND m.session_id<>''`

const captureAdmissionAt = `coalesce(nullif(json_extract(m.meta_json,'$.capture_created_at'),''),m.event_at)`

func (p *firstMemoryProgress) read(ctx context.Context, tx *sql.Tx, since time.Time) error {
	// The claim index narrows each status to the onboarding time window. Use
	// admission time, not the host-supplied event timestamp or the last retry.
	var created string
	err := tx.QueryRowContext(ctx, `SELECT project.id,project.dataset_id,m.session_id,m.user_id,m.agent_id,coalesce(a.kind,''),`+captureAdmissionAt+`
		FROM messages m JOIN projects project ON project.id=m.project_id AND project.dataset_id=m.dataset_id
		LEFT JOIN agents a ON a.id=m.agent_id
		WHERE `+onboardingQA+` AND project.kind='project' AND project.status='active' AND project.is_protected=0
		AND m.capture_phase<>'cancelled_project_removed' AND memlane_v30_sort(`+captureAdmissionAt+`)<=?
		ORDER BY memlane_v30_sort(`+captureAdmissionAt+`) DESC,m.row_id LIMIT 1`, -since.UnixNano()).
		Scan(&p.ProjectID, &p.DatasetID, &p.SessionID, &p.UserID, &p.AgentID, &p.AgentKind, &created)
	if errors.Is(err, sql.ErrNoRows) {
		p.State = "waiting_session"
		return nil
	}
	if err != nil {
		return err
	}

	// An earlier session can finish without producing knowledge. Look for the
	// earliest published, readable lesson across all new captures before
	// falling back to the first session's own extraction receipts.
	err = p.readFirstLesson(ctx, tx, since)
	if err == nil {
		p.State = "ready"
		if err := p.readRecallStatus(ctx, tx, since); err != nil {
			return err
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A session's work can span several batches. Retain the exact archive
	// identity when checking activity, including after a second host connects.
	err = tx.QueryRowContext(ctx, `SELECT CASE
	WHEN MAX(extract_result_unknown OR capture_phase='historical_unknown') THEN 'unknown'
	WHEN MAX(extract_phase IN ('claimed','dispatched','engine_waiting','engine_started')) THEN 'processing'
	WHEN MAX(extract_phase IN ('queued','debouncing','retry_backoff')) THEN 'queued'
	WHEN MAX(extract_phase IN ('failed_permanent','paused_config_error','evidence_rejected')) THEN 'failed'
	WHEN MAX(capture_phase='failed') THEN 'capture_failed'
	WHEN MAX(extract_phase IN ('succeeded','reviewed_empty')) THEN 'no_memory'
	ELSE 'captured' END
	FROM messages m WHERE `+onboardingQA+` AND m.session_id=? AND m.user_id=? AND m.agent_id=?
	AND m.project_id=? AND memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(?) AND memlane_v30_sort(`+captureAdmissionAt+`)<=memlane_v30_sort(?)`,
		p.SessionID, p.UserID, p.AgentID, p.ProjectID, p.DatasetID, created).Scan(&p.State)
	return err
}

func (p *firstMemoryProgress) readFirstLesson(ctx context.Context, tx *sql.Tx, since time.Time) error {
	var body string
	err := tx.QueryRowContext(ctx, `SELECT project.id,d.dataset_id,d.session_id,qa.user_id,qa.agent_id,coalesce(a.kind,''),d.id,d.title,d.content,d.category
	FROM projects project JOIN memories d ON d.dataset_id=project.dataset_id
	JOIN messages qa ON qa.row_id=(
		SELECT m.row_id FROM messages m WHERE `+onboardingQA+`
		AND m.project_id=project.id AND m.dataset_id=d.dataset_id AND m.session_id=d.session_id
		AND m.capture_phase='saved' AND m.entry_id<>''
		AND memlane_v30_sort(`+captureAdmissionAt+`)<=?1
		AND memlane_v30_sort(`+captureAdmissionAt+`)>=memlane_v30_sort(d.created_at)
		AND (json_array_length(d.source_message_ids_json)=0 OR EXISTS (
			SELECT 1 FROM json_each(d.source_message_ids_json) WHERE value=m.entry_id))
		ORDER BY m.row_id LIMIT 1)
	LEFT JOIN agents a ON a.id=qa.agent_id
	WHERE project.kind='project' AND project.status='active' AND project.is_protected=0
	AND d.kind IN ('memory','direct') AND d.lifecycle_state IN ('active','stale')
	AND memlane_v30_sort(d.created_at)<=?1 AND d.session_id<>''
	AND NOT EXISTS (SELECT 1 FROM messages other WHERE other.dataset_id=d.dataset_id AND other.session_id=d.session_id
		AND other.kind IN ('capture_qa','capture_trace') AND other.agent_id<>'' AND other.user_id<>''
		AND (other.agent_id<>qa.agent_id OR other.user_id<>qa.user_id))
	ORDER BY memlane_v30_sort(d.created_at) DESC,d.id LIMIT 1`, -since.UnixNano()).
		Scan(&p.ProjectID, &p.DatasetID, &p.SessionID, &p.UserID, &p.AgentID, &p.AgentKind, &p.DocID, &p.DocTitle, &body, &p.DocCategory)
	if err != nil {
		return err
	}
	p.DocPreview = compactFirstMemoryPreview(body)
	return nil
}

func compactFirstMemoryPreview(raw string) string {
	clean := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if clean == "" {
		return ""
	}
	var lines []string
	for _, line := range strings.Split(clean, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			lines = append(lines, t)
			if len(lines) >= 2 {
				break
			}
		}
	}
	joined := strings.Join(lines, " ")
	runes := []rune(joined)
	if len(runes) > 140 {
		return string(runes[:140]) + "…"
	}
	return joined
}

func (p *firstMemoryProgress) readRecallStatus(ctx context.Context, tx *sql.Tx, since time.Time) error {
	if p.DocID == "" || p.DatasetID == "" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.subject_id,coalesce(a.kind,''),coalesce(json_extract(e.payload_json,'$.queries[0]'),'')
		FROM ops_records e LEFT JOIN agents a ON a.id=e.subject_id
		WHERE e.kind='recall_event' AND memlane_v30_sort(e.created_at)<=?1
		AND EXISTS (
			SELECT 1 FROM json_each(coalesce(json_extract(e.payload_json,'$.hits'),'[]')) h
			WHERE json_extract(h.value,'$.document_id')=?2
			AND memlane_catalog_identity(coalesce(json_extract(h.value,'$.dataset_id'),''))=memlane_catalog_identity(?3)
		)
		ORDER BY e.created_at DESC,e.subject_id,e.ref_id`, -since.UnixNano(), p.DocID, p.DatasetID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var agentID, agentKind, query string
		if err := rows.Scan(&agentID, &agentKind, &query); err != nil {
			return err
		}
		p.RecallCount++
		p.Recalled = true
		isCross := isCrossAgentRecall(p.AgentID, p.AgentKind, agentID, agentKind)
		if isCross && !p.CrossAgentRecalled {
			p.CrossAgentRecalled = true
			p.RecallAgentID = agentID
			p.RecallAgentKind = agentKind
			p.RecallQuery = query
		} else if p.RecallAgentID == "" {
			p.RecallAgentID = agentID
			p.RecallAgentKind = agentKind
			p.RecallQuery = query
		}
	}
	return rows.Err()
}

func isCrossAgentRecall(sourceAgentID, sourceKind, recallAgentID, recallKind string) bool {
	if recallAgentID == "" {
		return false
	}
	if sourceKind != "" && recallKind != "" {
		return sourceKind != recallKind
	}
	return sourceAgentID != "" && recallAgentID != sourceAgentID
}
