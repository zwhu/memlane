package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

func (e *Engine) v30Extract(ctx context.Context, req engine.ExtractRequest) (out engine.ExtractResult, err error) {
	if strings.TrimSpace(req.Scope.DatasetID) == "" || (req.Mode != engine.ExtractModeSessions && req.Mode != engine.ExtractModeDocuments) {
		return out, engine.ErrInvalidArgument
	}
	ctx, model, done, err := e.admitExtraction(ctx, req.ExpectedModelDigest)
	if err != nil {
		return out, err
	}
	defer done()
	if req.OutputLanguage != "" {
		model.OutputLanguage = req.OutputLanguage
	}
	if model.OutputLanguage == "" {
		model.OutputLanguage = "简体中文"
	}
	out.PipelineRunID = req.AttemptID
	if out.PipelineRunID == "" {
		out.PipelineRunID = uuid.NewString()
	}
	out.ModelDigest = model.ModelDigest
	if err := authorizeExtractWork(ctx, req); err != nil {
		return out, err
	}
	if req.OnDispatched != nil {
		if err := req.OnDispatched(); err != nil {
			return out, err
		}
	}
	if req.OnEnginePhase != nil {
		if err := req.OnEnginePhase("engine_started"); err != nil {
			return out, err
		}
	}
	run := structuredRun{engine: e, model: model, calls: &out.ModelCalls, beforeCall: func(ctx context.Context) error { return authorizeExtractWork(ctx, req) }}
	if req.Mode == engine.ExtractModeDocuments {
		err = e.v30ExtractDocuments(ctx, req, run, &out)
	} else {
		err = e.v30ExtractSessions(ctx, req, run, &out)
	}
	out.OK = err == nil
	return
}
func (e *Engine) v30Publish(ctx context.Context, req engine.ExtractRequest, fn func(*sql.Tx) error) error {
	if err := authorizeExtractResult(ctx, req); err != nil {
		return err
	}
	guard := req.GuardPublication
	if guard == nil {
		guard = req.GuardSessionPublication
	}
	write := func() error { return e.store.WithWriteTx(ctx, fn) }
	if guard != nil {
		return guard(ctx, write)
	}
	return write()
}
func (e *Engine) v30ReadSession(ctx context.Context, req engine.ExtractRequest) ([]RawEntryRow, error) {
	rows, err := e.store.Reader().QueryContext(ctx, `SELECT entry_id,dataset_id,session_id,`+v30MessageUser+`,agent_id,
 CASE kind WHEN 'capture_qa' THEN 'qa' ELSE 'trace' END,
 coalesce(json_extract(meta_json,'$.content_hash'),json_extract(meta_json,'$.payload_sha256'),''),`+v30MessageContent+`,
 coalesce(json_extract(meta_json,'$.context_date'),''),extract_phase,event_at
 FROM messages WHERE dataset_id=? AND (? OR session_id IN (SELECT value FROM json_each(?))) AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?) AND archive_state='available'
 AND capture_phase='saved' AND entry_id<>'' AND kind IN ('capture_qa','capture_trace')
AND (?='' OR (agent_id=? AND user_id=? AND extract_result_unknown=0
AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0
AND (entry_id IN (SELECT value FROM json_each(?)) OR extract_phase IN ('succeeded','reviewed_empty'))))
ORDER BY event_at,row_id`,
		req.Scope.DatasetID, len(req.SessionIDs) == 0, jsonList(req.SessionIDs), req.Scope.UserID, req.Scope.UserID,
		req.CaptureAgentID, req.CaptureAgentID, req.CaptureArchiveUserID, jsonList(req.ExpectedEntryIDs))
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scanRawEntry)
}

func v30GroupReceipt(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ds, key string) ([]string, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT coalesce(json_extract(payload_json,'$.document_ids'),'[]') FROM ops_records
 WHERE kind='extract_group_run' AND status='committed' AND scope_id=? AND ref_id=?`, ds, key).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var docs []string
	err = json.Unmarshal([]byte(raw), &docs)
	return docs, err
}

func (e *Engine) v30ExtractSessions(ctx context.Context, req engine.ExtractRequest, run structuredRun, out *engine.ExtractResult) error {
	ds := req.Scope.DatasetID
	all, err := e.v30ReadSession(ctx, req)
	if err != nil {
		return err
	}
	sessions := map[string][]RawEntryRow{}
	available := map[string]bool{}
	for _, entry := range all {
		sessions[entry.SessionID] = append(sessions[entry.SessionID], entry)
		available[entry.ID] = true
	}
	for _, id := range req.ExpectedEntryIDs {
		if !available[id] {
			return engine.ErrNotFound
		}
	}
	order := uniqueStrings(req.SessionIDs)
	if len(order) == 0 {
		for session := range sessions {
			order = append(order, session)
		}
		slices.Sort(order)
	}
	for _, session := range order {
		entries := sessions[session]
		var expected []string
		for _, entry := range entries {
			if len(req.ExpectedEntryIDs) == 0 || slices.Contains(req.ExpectedEntryIDs, entry.ID) {
				expected = append(expected, entry.ID)
			}
		}

		windows, pending := PackBudgetWindows(BuildTurns(entries), expected, maxWindowsPerRun)
		if len(pending) > 0 {
			out.PendingGroups++
		}
		texts := buildSourceEntryTexts(entries)
		hashes := map[string]string{}
		for _, entry := range entries {
			hashes[entry.ID] = entry.ContentHash
		}
		for _, window := range windows {
			key := contentHash(jsonList([]any{ds, session, window.ClaimedEntryIDs}))
			inputHashes := make([]string, 0, len(window.ClaimedEntryIDs))
			for _, id := range window.ClaimedEntryIDs {
				inputHashes = append(inputHashes, hashes[id])
			}
			digest := contentHash(jsonList([]any{key, window.FormattedText, window.LeadInContext, inputHashes}))
			docs, err := v30GroupReceipt(ctx, e.store.Reader(), ds, key)
			if err == nil {
				out.ReusedGroups++
				out.TouchedDocIDs = append(out.TouchedDocIDs, docs...)
				out.CoveredEntryIDs = append(out.CoveredEntryIDs, window.ClaimedEntryIDs...)
				continue
			}
			if !isMissing(err) {
				return err
			}
			result, discoveredSplit, err := e.distillWindow(ctx, run, ds, "", "", window, texts, "", &out.Diagnostics, nil, nil)
			if err != nil {
				if completionErrorCode(err) == "evidence_rejected" {
					detail := sessionErrorDiagnostic(err)
					out.Failure = &detail
					persist := context.WithoutCancel(ctx)
					if recordErr := e.store.WithWriteTx(persist, func(tx *sql.Tx) error {
						stamp := nowText()
						_, recordErr := tx.ExecContext(persist, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,payload_json,created_at,updated_at)
                         VALUES(?,'extract_group_run',?,?,?,'failed','evidence_rejected',?,?,?)`, uuid.NewString(), ds, out.PipelineRunID, key, jsonList(map[string]any{"discovered_split": discoveredSplit, "diagnostic": detail, "terminated_at": stamp}), stamp, stamp)
						return recordErr
					}); recordErr != nil {
						return errors.Join(err, recordErr)
					}
				}
				return err
			}
			if req.PrepareGroupCommit != nil {
				if err := req.PrepareGroupCommit(key, window.ClaimedEntryIDs); err != nil {
					return err
				}
			}
			reused := false
			err = e.v30Publish(ctx, req, func(tx *sql.Tx) error {
				docs, err = v30GroupReceipt(ctx, tx, ds, key)
				if err == nil {
					reused = true
					return nil
				}
				if !isMissing(err) {
					return err
				}
				if req.OnGroupCommitTx != nil {
					if err := req.OnGroupCommitTx(ctx, tx, key, digest); err != nil {
						return err
					}
				}
				date := window.SessionDate
				if _, err := time.Parse(time.DateOnly, date); err != nil {
					date = time.Now().In(e.location).Format(time.DateOnly)
				}
				accepted := map[string]bool{}
				for i, lesson := range result.Lessons {
					id, err := v30PublishLesson(ctx, tx, ds, session, date, lesson, result.graphOutput, i)
					if err != nil {
						return err
					}
					docs = append(docs, id)
					for _, source := range lesson.Sources {
						accepted[source] = true
					}
				}
				stamp := nowText()
				payload := jsonList(map[string]any{"document_ids": docs, "entry_ids": window.ClaimedEntryIDs, "group_input_digest": digest})
				receipt, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
 VALUES(?,'extract_group_run',?,?,?,'committed',?,?,?)
 ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>''
 DO UPDATE SET payload_json=excluded.payload_json,status=excluded.status,error_code='',updated_at=excluded.updated_at
 WHERE ops_records.status IN ('running','failed') OR (
  json_extract(ops_records.payload_json,'$.group_input_digest')=json_extract(excluded.payload_json,'$.group_input_digest')
  AND json_array_length(ops_records.payload_json,'$.entry_ids')=json_array_length(excluded.payload_json,'$.entry_ids')
  AND NOT EXISTS(SELECT value FROM json_each(excluded.payload_json,'$.entry_ids')
   EXCEPT SELECT value FROM json_each(ops_records.payload_json,'$.entry_ids')))`,
					uuid.NewString(), ds, out.PipelineRunID, key, payload, stamp, stamp)
				if err != nil {
					return err
				}
				if n, err := receipt.RowsAffected(); err != nil {
					return err
				} else if n != 1 {
					return engine.ErrConflict
				}
				for _, entry := range window.ClaimedEntryIDs {
					phase := "reviewed_empty"
					if accepted[entry] {
						phase = "succeeded"
					}
					res, err := tx.ExecContext(ctx, `UPDATE messages SET extract_phase=?,extract_result_unknown=0,updated_at=?
 WHERE dataset_id=? AND session_id=? AND entry_id=? AND archive_state='available' AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?) AND coalesce(json_extract(meta_json,'$.content_hash'),json_extract(meta_json,'$.payload_sha256'),'')=?`, phase, stamp, ds, session, entry, req.Scope.UserID, req.Scope.UserID, hashes[entry])
					if err != nil {
						return err
					}
					if n, err := res.RowsAffected(); err != nil {
						return err
					} else if n != 1 {
						return engine.ErrConflict
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if reused {
				out.ReusedGroups++
			}
			out.TouchedDocIDs = append(out.TouchedDocIDs, docs...)
			out.CoveredEntryIDs = append(out.CoveredEntryIDs, window.ClaimedEntryIDs...)
		}
	}
	return nil
}

func v30PublishLesson(ctx context.Context, tx *sql.Tx, ds, session, date string, lesson lessonOutput, graph graphOutput, index int) (string, error) {
	hash, stamp, id := contentHash(lesson.Statement), nowText(), uuid.NewString()
	sources := jsonList(lesson.Sources)
	var existing string
	err := tx.QueryRowContext(ctx, `SELECT id FROM memories WHERE dataset_id=? AND kind='memory' AND content_hash=?
 AND lesson_type=? AND state_key=? AND lifecycle_state IN ('active','stale')
 AND (?='' OR (agent_id=? AND session_id=? AND source_message_ids_json=?)) ORDER BY effective_date DESC,id LIMIT 1`,
		ds, hash, lesson.Type, lesson.StateKey, lesson.AgentID, lesson.AgentID, session, sources).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !isMissing(err) {
		return "", err
	}
	meta := jsonList(map[string]any{"extract_state": "extracted", "why_learned": lesson.WhyLearned, "node_set": []string{"session_learnings"}, "source_entry_ids": lesson.Sources})
	_, err = tx.ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,session_id,agent_id,lesson_type,state_key,effective_date,
 source_message_ids_json,source_phrases_json,search_terms_json,meta_json,created_at,updated_at,sort_ts_desc_key)
 VALUES(?,?,'memory',?,?,?,?,?,?,?,?,coalesce(nullif(?,'null'),'[]'),coalesce(nullif(?,'null'),'[]'),coalesce(nullif(?,'null'),'[]'),?,?,?,?)`,
		id, ds, lesson.Title, lesson.Statement, hash, session, lesson.AgentID, lesson.Type, lesson.StateKey, date, sources, jsonList(lesson.SourcePhrases), jsonList(lesson.SearchTerms), meta, stamp, stamp, v30SortTSDescKey(stamp))
	if err != nil {
		return "", err
	}
	if err := v30IndexMemory(ctx, tx, ds, id, "memory", lesson.Title, lesson.Statement, lesson.SearchTerms, extractPhraseStrings(lesson.SourcePhrases)); err != nil {
		return "", err
	}
	if err := v30StoreGraph(ctx, tx, ds, id, hash, date, graph, index); err != nil {
		return "", err
	}
	if lesson.StateKey == "" {
		return id, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM memories WHERE dataset_id=? AND kind='memory' AND lesson_type=? AND state_key=? AND lifecycle_state IN ('active','stale')
 ORDER BY effective_date DESC,(id=?) DESC,id`, ds, lesson.Type, lesson.StateKey, id)
	if err != nil {
		return "", err
	}
	ids, err := collectRows(rows, func(r *sql.Rows) (id string, err error) { err = r.Scan(&id); return })
	if err != nil {
		return "", err
	}
	for _, loser := range ids[1:] {
		if err := v30ForgetMemoryIndexes(ctx, tx, ds, []string{loser}); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE memories SET lifecycle_state='superseded',superseded_by_id=?,updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", ids[0], stamp, v30SortTSDescKey(stamp), ds, loser); err != nil {
			return "", err
		}
	}
	return ids[0], nil
}

func (e *Engine) v30ExtractDocuments(ctx context.Context, req engine.ExtractRequest, run structuredRun, out *engine.ExtractResult) error {
	ds := req.Scope.DatasetID
	for _, id := range uniqueStrings(req.DocIDs) {
		item, err := e.GetItem(ctx, req.Scope, id)
		if err != nil {
			return err
		}
		var graphs []graphOutput
		body := item.Content
		for {
			count := min(len(body), DefaultWindowMaxChars)
			for count < len(body) && !utf8.RuneStart(body[count]) {
				count--
			}
			var graph graphOutput
			input := "DOC_ID: " + id + "\nTITLE: " + item.Label + "\nCONTENT\n" + body[:count]
			if err := run.call(ctx, getPrompt("document_distill_and_graph"), input, "GraphExtraction", GraphExtractionSchema, &graph); err != nil {
				return err
			}
			if err := e.filterSessionGraph(ctx, ds, &graph, nil, 1, &out.Diagnostics); err != nil {
				return err
			}
			graphs = append(graphs, graph)
			body = body[count:]
			if body == "" {
				break
			}
		}
		err = e.v30Publish(ctx, req, func(tx *sql.Tx) error {
			current, err := v30GetItem(ctx, tx, req.Scope, id)
			if err != nil {
				return err
			}
			if current.ContentHash != item.ContentHash {
				return engine.ErrConflict
			}
			if req.OnDocCommitTx != nil {
				if err := req.OnDocCommitTx(ctx, tx, id, item.ContentHash); err != nil {
					return err
				}
			}
			if err := (GraphEdgeRepo{}).PruneDocumentTx(ctx, tx, ds, id); err != nil {
				return err
			}
			for _, graph := range graphs {
				if err := v30StoreGraph(ctx, tx, ds, id, item.ContentHash, "", graph, 0); err != nil {
					return err
				}
			}
			stamp := nowText()
			_, err = tx.ExecContext(ctx, "UPDATE memories SET meta_json=json_set(meta_json,'$.extract_state','extracted'),updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", stamp, v30SortTSDescKey(stamp), ds, id)
			return err
		})
		if err != nil {
			return err
		}
		out.TouchedDocIDs = append(out.TouchedDocIDs, id)
	}
	return nil
}

func v30StoreGraph(ctx context.Context, tx *sql.Tx, ds, doc, hash, date string, g graphOutput, index int) error {
	entities := map[[2]string]entityOutput{}
	for _, entity := range g.Entities {
		entities[entityKey(entity.Name, entity.Type)] = entity
	}
	repo := GraphEdgeRepo{}
	for _, edge := range g.Edges {
		if edge.LessonIndex != index {
			continue
		}
		ids := [2]string{}
		for i, key := range [][2]string{entityKey(edge.SrcName, edge.SrcType), entityKey(edge.DstName, edge.DstType)} {
			entity, ok := entities[key]
			if ok {
				id, err := repo.upsertEntityTx(ctx, tx, ds, entity)
				if err != nil {
					return err
				}
				ids[i] = id
			} else {
				err := tx.QueryRowContext(ctx, "SELECT id FROM graph_entities WHERE dataset_id=? AND norm_name=? AND entity_type=?", ds, key[0], key[1]).Scan(&ids[i])
				if err != nil {
					return err
				}
			}
		}
		if ids[0] == ids[1] {
			continue
		}
		record := GraphEdgeRecord{ID: uuid.NewString(), DatasetID: ds, SourceID: ids[0], TargetID: ids[1], Relation: edge.Rel, Fact: edge.Fact, SourceDate: date}
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT id,sources_json FROM graph_edges WHERE dataset_id=? AND src_id=? AND dst_id=? AND rel=? AND fact_text=? AND superseded_by IS NULL`,
			ds, ids[0], ids[1], edge.Rel, edge.Fact).Scan(&record.ID, &raw)
		if err == nil {
			if err := json.Unmarshal([]byte(raw), &record.Sources); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		source := GraphSource{DocumentID: doc, ContentHash: hash}
		if !slices.Contains(record.Sources, source) {
			record.Sources = append(record.Sources, source)
		}
		if err := repo.UpsertEdgeSourcesTx(ctx, tx, record); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) PublishSessionMemoryTx(ctx context.Context, tx *sql.Tx, dataset, session, agent string, input engine.SessionMemory) (string, error) {
	if !e.unified {
		return "", engine.ErrUnsupportedCapability
	}
	end, err := e.begin()
	if err != nil {
		return "", err
	}
	defer end()
	lesson := lessonOutput{
		AgentID: agent,
		Title:   strings.TrimSpace(input.Title), Statement: strings.TrimSpace(input.Statement), WhyLearned: strings.TrimSpace(input.WhyLearned),
		Type: input.LessonType, StateKey: strings.ToLower(strings.TrimSpace(input.StateKey)),
		Sources: input.SourceMessageIDs, SearchTerms: normalizedSearchTerms(input.SearchTerms),
	}
	if lesson.Title == "" || lesson.Statement == "" || lesson.WhyLearned == "" || len(lesson.Sources) == 0 {
		return "", engine.ErrInvalidArgument
	}
	switch lesson.Type {
	case "state":
		if lesson.StateKey == "" {
			return "", engine.ErrInvalidArgument
		}
	case "pitfall":
	case "convention", "location", "change", "constraint", "other":
		lesson.StateKey = ""
	default:
		return "", engine.ErrInvalidArgument
	}
	return v30PublishLesson(ctx, tx, dataset, session, time.Now().In(e.location).Format(time.DateOnly), lesson, graphOutput{}, 0)
}
