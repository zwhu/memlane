package gateway

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func (s *Server) listForgotten(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.cfg.Unified.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	query := r.URL.Query()
	binding := cursorBinding{Endpoint: "forgotten", Dataset: p.DatasetID, Sort: "updated"}
	var cursor *domain.ForgottenCursor
	if encoded := query.Get("cursor"); encoded != "" {
		values, err := s.cursors.decode(binding, encoded, 2)
		if err != nil {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		sortKey, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil || values[1] == "" {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
		cursor = &domain.ForgottenCursor{SortKey: sortKey, ID: values[1]}
	}
	limit := parseLimit(query.Get("limit"), 30, 100)
	items, err := s.cfg.Unified.ListForgottenMemories(ctx, p.DatasetID, limit+1, cursor)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = s.cursors.encode(binding, []string{strconv.FormatInt(last.SortKey, 10), last.ID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

func (s *Server) restoreForgotten(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := s.cfg.Unified.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	index, ok := s.cfg.Engine.(interface {
		SyncForgottenIndex(context.Context, *sql.Tx, string, string, []string) error
	})
	if !ok {
		writeEngineError(w, engine.ErrUnsupportedCapability)
		return
	}
	id := r.PathValue("memory_id")
	err = s.cfg.Unified.RestoreForgottenMemory(ctx, p.DatasetID, id, index.SyncForgottenIndex)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.PublishEvent("forgotten_updated", p.ID, p.DatasetID)
	s.PublishEvent("memory_updated", p.ID, p.DatasetID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "memory_id": id})
}
