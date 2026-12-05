package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

type dayBucket struct {
	Day   string `json:"day"`
	Count int    `json:"count"`
}

type overviewSnapshot struct {
	Generation       int64                `json:"generation"`
	LocalTZName      string               `json:"local_tz_name"`
	FirstUseDays     int                  `json:"first_use_days"`
	TotalKnowledge   int                  `json:"total_knowledge_count"`
	TotalRaw         int                  `json:"total_raw_count"`
	DayBuckets       []dayBucket          `json:"day_buckets"`
	Projects         []projectSummary     `json:"projects"`
	Common           *projectSummary      `json:"common"`
	RecentItems      []catalogItem        `json:"recent_items"`
	RecallEvents     []overviewRecall     `json:"recall_events"`
	RecallStats      []overviewRecallStat `json:"recall_query_stats"`
	RecallEventsMore bool                 `json:"recall_events_more"`
	RecallStartedAt  string               `json:"recall_started_at"`
	Searches         []searchEntry        `json:"recent_searches"`
	Inbox            InboxSummary         `json:"inbox"`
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

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	days := parseLimit(q.Get("days"), 365, 3650)
	recent := parseLimit(q.Get("recent_limit"), 20, 50)
	recall := parseLimit(q.Get("recall_limit"), 20, 50)
	now := time.Now()
	out := overviewSnapshot{Generation: catalogGeneration, LocalTZName: localZone(now), Searches: s.searches.recent(parseLimit(q.Get("search_limit"), 20, 50))}
	err := snapshot(ctx, s.cfg.Store, func(tx *sql.Tx) error {
		refs, err := datasetRefs(ctx, tx)
		if err != nil {
			return err
		}
		if err := out.loadProjects(ctx, tx); err != nil {
			return err
		}
		out.Common, err = commonSummary(ctx, tx)
		if err != nil {
			return err
		}
		for _, p := range out.Projects {
			out.TotalKnowledge += p.KnowledgeCount
			out.TotalRaw += p.RawDocCount + p.SessionCount
		}
		if out.Common != nil {
			out.TotalKnowledge += out.Common.KnowledgeCount
			out.TotalRaw += out.Common.RawDocCount
		}
		out.DayBuckets, err = readRows(ctx, tx, `SELECT effective_date,count(*) FROM catalog_docs d WHERE d.is_knowledge=1
			AND d.effective_date<>'' AND d.effective_date BETWEEN ? AND ? AND d.dataset_id IN (
				SELECT dataset_id FROM registered_projects WHERE dataset_id<>'' UNION SELECT dataset_id FROM common_config WHERE dataset_id<>'')
			GROUP BY effective_date ORDER BY effective_date`,
			[]any{now.AddDate(0, 0, 1-days).Format(time.DateOnly), now.Format(time.DateOnly)}, func(row rowScanner) (dayBucket, error) {
				var bucket dayBucket
				err := row.Scan(&bucket.Day, &bucket.Count)
				return bucket, err
			})
		if err != nil {
			return err
		}
		var firstDay string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(d.effective_date),'') FROM catalog_docs d
			WHERE d.is_knowledge=1 AND d.effective_date<>'' AND d.effective_date=date(d.effective_date,'+0 days')
			AND d.dataset_id IN (SELECT dataset_id FROM registered_projects WHERE dataset_id<>''
				UNION SELECT dataset_id FROM common_config WHERE dataset_id<>'')`).Scan(&firstDay); err != nil {
			return err
		}
		if first, err := time.Parse(time.DateOnly, firstDay); err == nil {
			today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			out.FirstUseDays = max(1, int(today.Sub(first)/(24*time.Hour))+1)
		}
		out.RecentItems, err = recentKnowledge(ctx, tx, refs, recent)
		if err != nil {
			return err
		}
		if err := out.loadRecall(ctx, tx, recall); err != nil {
			return err
		}
		out.Inbox, err = s.inbox.summary(ctx, tx, "")
		return err
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (out *overviewSnapshot) loadProjects(ctx context.Context, tx *sql.Tx) error {
	var err error
	out.Projects, err = readRows(ctx, tx, `SELECT p.id,p.name,p.dataset_id,p.dataset_name,p.auto_capture,p.auto_capture_version,
		p.auto_capture_updated_at,p.auto_capture_reason,p.auto_capture_actor,
		(SELECT count(*) FROM capture_work_messages i WHERE i.project_id=p.id AND i.status='pending') +
		(SELECT count(*) FROM capture_work_messages f WHERE f.project_id=p.id AND f.extract_target IN ('session','session_end') AND f.extract_work_phase IN ('queued','debouncing')),
		(SELECT count(*) FROM capture_work_messages i WHERE i.project_id=p.id AND i.status='processing') +
		(SELECT count(*) FROM capture_work_messages f WHERE f.project_id=p.id AND f.extract_target IN ('session','session_end') AND f.extract_work_phase IN ('claimed','dispatched','engine_waiting','engine_started') AND f.extract_result_unknown=0),
		(SELECT count(*) FROM capture_work_messages i WHERE i.project_id=p.id AND i.status='failed' AND i.extract_result_unknown=0) +
		(SELECT count(*) FROM capture_work_messages f WHERE f.project_id=p.id AND f.extract_target IN ('session','session_end') AND f.extract_work_phase='failed'),
		COALESCE((SELECT last_error FROM (
			SELECT last_error,updated_at,id FROM capture_work_messages WHERE project_id=p.id AND status='failed' AND extract_result_unknown=0
			UNION ALL
			SELECT extract_error,extract_work_phase_at,id FROM capture_work_messages WHERE project_id=p.id AND extract_target IN ('session','session_end') AND extract_work_phase='failed'
		) ORDER BY updated_at DESC,id LIMIT 1),''),
		COALESCE((SELECT last_error_at FROM (
			SELECT last_error_at,updated_at,id FROM capture_work_messages WHERE project_id=p.id AND status='failed' AND extract_result_unknown=0
			UNION ALL
			SELECT extract_error_at,extract_work_phase_at,id FROM capture_work_messages WHERE project_id=p.id AND extract_target IN ('session','session_end') AND extract_work_phase='failed'
		) ORDER BY updated_at DESC,id LIMIT 1),''),
		(SELECT count(*) FROM conversation f WHERE f.record_kind='filter' AND f.project_id=p.id) FROM registered_projects p ORDER BY p.name,p.id`, nil, func(row rowScanner) (projectSummary, error) {
		var p projectSummary
		var datasetName string
		err := row.Scan(&p.ProjectID, &p.Name, &p.DatasetID, &datasetName, &p.AutoCapture, &p.AutoCaptureVersion,
			&p.AutoCaptureUpdatedAt, &p.AutoCaptureReason, &p.AutoCaptureActor, &p.InboxPending, &p.InboxProcessing, &p.InboxFailed, &p.LastError, &p.LastErrorAt, &p.FilteredCount)
		p.Protected = domain.IsProtectedProject(p.Name, datasetName) || domain.IsProtectedProject(p.ProjectID, p.DatasetID)
		if p.LastError != "" {
			p.LastError = sanitizeError(errors.New(p.LastError))
		}
		return p, err
	})
	if err != nil {
		return err
	}
	for i := range out.Projects {
		p := &out.Projects[i]
		if err := catalogCounts(ctx, tx, p.DatasetID, p); err != nil {
			return err
		}

	}
	return nil
}

func recentKnowledge(ctx context.Context, db sqlRead, refs []datasetRef, limit int) ([]catalogItem, error) {
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	query := "SELECT " + docFields + "," + projectField +
		` FROM json_each(?) ref JOIN memories d ON d.dataset_id=json_extract(ref.value,'$.id')
  WHERE json_extract(ref.value,'$.kind')<>'code' AND ` + visibleDocument + " AND " + knowledgeDocument +
		" ORDER BY " + documentDay + ",d.sort_ts_desc_key,d.dataset_id,d.id LIMIT ?"
	items, err := readRows(ctx, db, query, []any{string(raw), limit}, func(row rowScanner) (catalogItem, error) { return scanCatalog(row) })
	if err != nil {
		return nil, err
	}
	if err := backfillCatalogItemAgents(ctx, db, items); err != nil {
		return nil, err
	}
	return items, nil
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

type overviewRecallStat struct {
	Channel      string `json:"channel"`
	TotalQueries int    `json:"total_queries"`
	HitQueries   int    `json:"hit_queries"`
	EmptyQueries int    `json:"empty_queries"`
	TotalHits    int    `json:"total_hits"`
	LastQueryAt  string `json:"last_query_at"`
}

func (out *overviewSnapshot) loadRecall(ctx context.Context, db sqlRead, limit int) error {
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
	if err := enrichRecallHits(ctx, db, out.RecallEvents); err != nil {
		return err
	}
	err = db.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at),'') FROM ops_records WHERE kind='recall_event'`).Scan(&out.RecallStartedAt)
	if err != nil {
		return err
	}
	out.RecallStats, err = readRows(ctx, db, `SELECT ref_id,coalesce(json_extract(payload_json,'$.total_queries'),0),
			coalesce(json_extract(payload_json,'$.hit_queries'),0),coalesce(json_extract(payload_json,'$.empty_queries'),0),
			coalesce(json_extract(payload_json,'$.total_hits'),0),coalesce(json_extract(payload_json,'$.last_query_at'),'')
			FROM ops_records WHERE kind='recall_stat' AND scope_id='global' AND subject_id='channel' ORDER BY ref_id`, nil, func(row rowScanner) (overviewRecallStat, error) {
		var stat overviewRecallStat
		err := row.Scan(&stat.Channel, &stat.TotalQueries, &stat.HitQueries, &stat.EmptyQueries, &stat.TotalHits, &stat.LastQueryAt)
		return stat, err
	})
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
	knowledge, err := readRows(ctx, db, `WITH wanted AS (
		SELECT json_extract(value,'$[0]') identity,json_extract(value,'$[1]') entry_id FROM json_each(?)
	)
	SELECT w.identity,w.entry_id FROM wanted w JOIN memories m ON m.id='rawqa:'||w.entry_id
	WHERE memlane_catalog_identity(m.dataset_id)=w.identity AND m.kind IN ('memory','direct')
	AND m.lifecycle_state IN ('active','stale')`, []any{string(encoded)}, func(row rowScanner) ([2]string, error) {
		var key [2]string
		err := row.Scan(&key[0], &key[1])
		return key, err
	})
	if err != nil {
		return err
	}
	for _, key := range knowledge {
		for _, hit := range candidates[key] {
			hit.Kind = "knowledge"
		}
		delete(candidates, key)
	}
	if len(candidates) == 0 {
		return nil
	}
	if len(knowledge) > 0 {
		wanted = wanted[:0]
		for key := range candidates {
			wanted = append(wanted, key)
		}
		encoded, err = json.Marshal(wanted)
		if err != nil {
			return err
		}
	}
	type recallTarget struct {
		key                                              [2]string
		sessionID, messageID, userID, agentID, archiveID string
	}
	targets, err := readRows(ctx, db, `WITH wanted AS (
		SELECT json_extract(value,'$[0]') identity,json_extract(value,'$[1]') entry_id FROM json_each(?)
	), ranked AS (
		SELECT w.identity,w.entry_id,m.session_id,coalesce(nullif(json_extract(m.meta_json,'$.message_id'),''),m.entry_id) message_id,
			m.user_id,m.agent_id,cast(m.row_id AS TEXT) archive_id,
			row_number() OVER (PARTITION BY w.identity,w.entry_id ORDER BY m.updated_at DESC,m.row_id DESC) AS rank
		FROM wanted w JOIN messages m ON m.entry_id=w.entry_id AND memlane_catalog_identity(m.dataset_id)=w.identity
		JOIN projects p ON p.dataset_id=m.dataset_id AND p.status='active'
		WHERE m.kind='capture_qa' AND m.archive_state='available' AND m.session_id<>''
	)
	SELECT identity,entry_id,session_id,message_id,user_id,agent_id,archive_id FROM ranked WHERE rank=1`,
		[]any{string(encoded)}, func(row rowScanner) (recallTarget, error) {
			var target recallTarget
			err := row.Scan(&target.key[0], &target.key[1], &target.sessionID, &target.messageID, &target.userID, &target.agentID, &target.archiveID)
			return target, err
		})
	if err != nil {
		return err
	}
	for _, target := range targets {
		for _, hit := range candidates[target.key] {
			hit.SessionID, hit.MessageID, hit.UserID = target.sessionID, target.messageID, target.userID
			hit.AgentID, hit.ArchiveID = target.agentID, target.archiveID
		}
	}
	return nil
}

func (s *Server) overviewDay(w http.ResponseWriter, r *http.Request) {
	day := r.URL.Query().Get("day")
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		writeError(w, 400, "invalid_day_parameter", "day must use YYYY-MM-DD")
		return
	}
	s.knowledgePage(w, r, "knowledge", day)
}

func (s *Server) recallEvents(w http.ResponseWriter, r *http.Request) {
	var out overviewSnapshot
	ctx := r.Context()
	err := snapshot(ctx, s.cfg.Store, func(tx *sql.Tx) error {
		return out.loadRecall(ctx, tx, parseLimit(r.URL.Query().Get("limit"), 20, 100))
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": out.RecallEvents, "more": out.RecallEventsMore})
}

func (s *Server) knowledgeRecalls(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	dataset, doc := q.Get("dataset_id"), q.Get("document_id")
	if err := s.managedDataset(ctx, dataset); err != nil {
		writeDomainError(w, err)
		return
	}
	type count struct {
		DocumentID string `json:"document_id"`
		Count      int64  `json:"count"`
		Last       string `json:"last_recalled_at"`
	}
	var since string
	var items []count
	err := snapshot(ctx, s.cfg.Store, func(tx *sql.Tx) error {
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
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if r.Pattern == "GET /v1/knowledge/recall-counts" {
		writeJSON(w, 200, map[string]any{"started_at": since, "items": items})
		return
	}
	result := count{DocumentID: doc}
	if len(items) == 1 {
		result = items[0]
	}
	writeJSON(w, 200, struct {
		count
		StartedAt string `json:"started_at"`
	}{result, since})
}
