package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func (s *Server) commonDocument(w http.ResponseWriter, r *http.Request) {
	common, err := s.commonConfig(r.Context())
	if writeDomainError(w, err) {
		return
	}
	doc := r.PathValue("doc")
	if writeDomainError(w, s.requireCommonDocument(r.Context(), common.DatasetID, doc)) {
		return
	}
	s.serveDocument(w, r, common.DatasetID, doc)
}

type commonInput struct {
	Category         *string `json:"common_category"`
	Title            *string `json:"title"`
	Label            *string `json:"label"`
	Content          *string `json:"content"`
	ExpectedRevision *int    `json:"expected_revision"`
}

// prepareOnly reports a control-plane "prepare/verify common dataset" request
// (only expected_revision, no document fields) sent to POST /api/common.
func (in commonInput) prepareOnly() bool {
	return in.ExpectedRevision != nil && in.Category == nil && in.Title == nil && in.Label == nil && in.Content == nil
}

const (
	defaultCommonID   = "memlane-common"
	defaultCommonName = "通用记忆"
	// defaultCommonDataset is the native engine's reserved common dataset
	// (core/engine/native.ReservedCommonDatasetID): documents ingested there
	// are stored as kind='common' memories, which the 通用记忆 APIs require.
	defaultCommonDataset = "common"
)

// ensureDefaultCommon binds a default common-knowledge dataset in the unified
// store when none is bound, so native single-store installs (whose runtime.json
// starts with "common_datasets": []) expose a usable 通用记忆 out of the box.
func (s *Server) ensureDefaultCommon(ctx context.Context) (domain.CommonConfig, error) {
	s.commonMu.Lock()
	defer s.commonMu.Unlock()
	if common, err := s.commonConfig(ctx); !errors.Is(err, domain.ErrNotFound) {
		return common, err
	}
	common, created, err := s.store.EnsureCommonConfig(ctx, domain.CommonConfig{
		ID: defaultCommonID, Name: defaultCommonName, DatasetID: defaultCommonDataset, DatasetName: defaultCommonName})
	if err == nil && created {
		s.PublishEvent("project_updated", common.ID, common.DatasetID)
	}
	return common, err
}

// prepareCommon serves the settings 「准备／核对通用记忆」 action: it ensures the
// default binding exists and answers with the refreshed project directory.
func (s *Server) prepareCommon(w http.ResponseWriter, r *http.Request, expected *int) {
	ctx := r.Context()
	if writeDomainError(w, s.checkRegistryRevision(ctx, expected)) {
		return
	}
	if _, err := s.ensureDefaultCommon(ctx); writeDomainError(w, err) {
		return
	}
	s.listProjects(w, r)
}

func (s *Server) reconcileCommon(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ExpectedRevision *int `json:"expected_revision"`
	}
	if !s.decodeBody(w, r, &in) {
		return
	}
	s.prepareCommon(w, r, in.ExpectedRevision)
}

func (s *Server) saveCommon(w http.ResponseWriter, r *http.Request) {
	var in commonInput
	if !s.decodeBody(w, r, &in) {
		return
	}
	if r.PathValue("doc") == "" && in.prepareOnly() {
		s.prepareCommon(w, r, in.ExpectedRevision)
		return
	}
	s.commonMu.Lock()
	defer s.commonMu.Unlock()
	ctx := r.Context()
	common, err := s.commonConfig(ctx)
	if writeDomainError(w, err) {
		return
	}
	ds, old := common.DatasetID, r.PathValue("doc")
	var category, title, content string
	if old != "" {
		if writeDomainError(w, s.requireCommonDocument(ctx, ds, old)) {
			return
		}
		record, body, _, err := s.loadDocument(ctx, ds, old)
		if writeEngineError(w, err) {
			return
		}
		category, title, content = record.CommonCategory, record.Title, body
	}
	if in.Category != nil {
		category = *in.Category
	}
	if in.Label != nil {
		title = *in.Label
	}
	if in.Title != nil {
		title = *in.Title
	}
	if in.Content != nil {
		content = *in.Content
	}
	title = strings.TrimSpace(title)
	if !validCommonCategory(category) || title == "" || strings.TrimSpace(content) == "" || len(content) > maxDocumentBody {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}

	scope := engine.Scope{DatasetID: ds}
	key := rand.Text()
	if old != "" {
		key = tupleDigest("common-replacement", ds, old, category, title, content)
	}
	doc, err := s.ingestCommonDoc(ctx, scope, key, category, title, content)
	if writeEngineError(w, err) {
		return
	}
	if old != "" && old != doc {
		// A deduplicated replacement may have been removed by an earlier rollback.
		if _, err = s.cfg.Engine.GetItem(ctx, scope, doc); errors.Is(err, engine.ErrNotFound) {
			doc, err = s.ingestCommonDoc(ctx, scope, rand.Text(), category, title, content)
			if err == nil {
				_, err = s.cfg.Engine.GetItem(ctx, scope, doc)
			}
		}
		if writeEngineError(w, err) {
			return
		}
	}
	if writeDomainError(w, s.ensureCommonRecord(ctx, ds, doc, category, title)) {
		return
	}
	if old != "" && old != doc {
		if !s.deleteCommonReplacement(w, ctx, scope, old, doc) {
			return
		}
	}
	status := http.StatusCreated
	if old != "" {
		status = http.StatusOK
	}
	s.PublishEvent("memory_updated", common.ID, ds)
	writeJSON(w, status, map[string]any{"ok": true, "dataset_id": ds, "document_id": doc, "doc_id": doc,
		"common_category": category, "title": title, "content": content})
}

func (s *Server) deleteCommonReplacement(w http.ResponseWriter, ctx context.Context, scope engine.Scope, old, doc string) bool {
	err := s.cfg.Engine.DeleteItem(ctx, scope, old)
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err == nil || errors.Is(err, engine.ErrNotFound) {
		return !writeDomainError(w, s.retireCommonRecord(checkCtx, scope.DatasetID, old))
	}
	code := "common_update_outcome_unknown"
	message := "更新通用记忆结果未确认：旧版本删除结果未知，已保留新版本以避免数据丢失，请刷新核对"
	if isExplicitDeleteRejection(err) {
		// Roll back only when the engine confirms it refused to delete the old document.
		rollbackErr := s.cfg.Engine.DeleteItem(checkCtx, scope, doc)
		if rollbackErr == nil || errors.Is(rollbackErr, engine.ErrNotFound) {
			if rollbackErr = s.retireCommonRecord(checkCtx, scope.DatasetID, doc); rollbackErr == nil {
				writeEngineError(w, err)
				return false
			}
		}
		code = "common_update_partial_failure"
		message = "更新通用记忆失败：旧版本删除失败且新版本回滚未成功，请刷新核对是否存在重复条目"
	} else if _, checkErr := s.cfg.Engine.GetItem(checkCtx, scope, old); errors.Is(checkErr, engine.ErrNotFound) {
		return !writeDomainError(w, s.retireCommonRecord(checkCtx, scope.DatasetID, old))
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"error": code, "message": message,
		"new_document_id": doc, "old_document_id": old})
	return false
}

// Native ingestion publishes the memory in the unified store. A separate engine
// implementation may supply only the body, so seed its catalog-only row on demand.
func (s *Server) ensureCommonRecord(ctx context.Context, ds, doc, category, title string) error {
	err := s.requireCommonDocument(ctx, ds, doc)
	if !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	return s.store.UpsertCatalogDoc(ctx, domain.CatalogDoc{DatasetID: ds, DocID: doc, Kind: "common",
		IsKnowledge: true, CommonCategory: category, DocLabel: title, EffectiveDate: time.Now().Format(time.DateOnly)})
}

func (s *Server) requireCommonDocument(ctx context.Context, ds, doc string) error {
	var id string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id FROM memories WHERE dataset_id=? AND id=? AND kind='common'
		AND lifecycle_state IN ('active','stale')`, ds, doc).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

func (s *Server) retireCommonRecord(ctx context.Context, ds, doc string) error {
	// Native DeleteItem already retires the shared memory and removes its indexes.
	return s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE memories SET lifecycle_state='deleted',updated_at=?
			WHERE dataset_id=? AND id=? AND kind='common' AND lifecycle_state IN ('active','stale')
			AND json_extract(meta_json,'$.catalog_only')=1`, domain.NowUTCMicro(), ds, doc)
		return err
	})
}

func (s *Server) deleteCommon(w http.ResponseWriter, r *http.Request) {
	s.commonMu.Lock()
	defer s.commonMu.Unlock()
	ctx := r.Context()
	common, err := s.commonConfig(ctx)
	if writeDomainError(w, err) {
		return
	}
	ds, doc := common.DatasetID, r.PathValue("doc")
	if writeDomainError(w, s.requireCommonDocument(ctx, ds, doc)) {
		return
	}
	if err := s.cfg.Engine.DeleteItem(ctx, engine.Scope{DatasetID: ds}, doc); err != nil && !errors.Is(err, engine.ErrNotFound) {
		writeEngineError(w, err)
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if !writeDomainError(w, s.retireCommonRecord(cleanupCtx, ds, doc)) {
		s.PublishEvent("memory_updated", common.ID, ds)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) ingestCommonDoc(ctx context.Context, scope engine.Scope, key, category, title, content string) (string, error) {
	result, err := s.cfg.Engine.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, IdempotencyKey: key,
		Content: content, SourceMeta: engine.SourceMeta{NodeSet: []string{"memlane_common"}, ContextDate: time.Now().Format(time.DateOnly),
			ExternalMetadata: map[string]any{"memlane_kind": "common_knowledge", "category": category, "common_category": category, "title": title, "label": title}}})
	if err != nil {
		return "", err
	}
	doc := cmp.Or(result.DocumentID, result.EntryID)
	if !result.OK || doc == "" {
		return "", errors.New("common ingest was not accepted")
	}
	return doc, nil
}

func isExplicitDeleteRejection(err error) bool {
	if err == nil || errors.Is(err, engine.ErrNotFound) {
		return false
	}
	var ee *engine.EngineError
	if errors.As(err, &ee) && ee.StatusCode != 0 {
		return ee.StatusCode >= 400 && ee.StatusCode < 500 &&
			ee.StatusCode != http.StatusNotFound &&
			ee.StatusCode != http.StatusRequestTimeout &&
			ee.StatusCode != http.StatusTooManyRequests
	}
	return errors.Is(err, engine.ErrInvalidArgument) ||
		errors.Is(err, engine.ErrUnauthorized) ||
		errors.Is(err, engine.ErrForbidden) ||
		errors.Is(err, engine.ErrConflict) ||
		errors.Is(err, engine.ErrPathDenied) ||
		errors.Is(err, engine.ErrContentTooLarge)
}

func (s *Server) commonACL(w http.ResponseWriter, r *http.Request) {
	var in aclBody
	if !s.decodeBody(w, r, &in) {
		return
	}
	if in.Access == nil || *in.Access != domain.AccessRead && *in.Access != domain.AccessNone || in.Capture != nil || in.AutoProcess != nil {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	ctx := r.Context()
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	in.AgentID = r.PathValue("agent_id")
	if writeDomainError(w, s.activeAgent(ctx, in.AgentID)) {
		return
	}
	common, err := s.commonConfig(ctx)
	if writeDomainError(w, err) {
		return
	}
	err = s.store.SetACLOverride(ctx, in.override("common", common.ID))
	writeStoreResult(w, http.StatusOK, in, err)
}
