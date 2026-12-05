package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/hooks"
)

func (m unifiedRememberService) rememberMemory(ctx context.Context, in mcp.RememberRequest) (mcp.RememberResult, error) {
	var out mcp.RememberResult
	memory, ok := in.Content.(engine.SessionMemory)
	if !ok || strings.TrimSpace(in.SessionID) == "" || len(in.IdempotencyKey) > 256 {
		return out, domain.ErrInvalidArgument
	}
	if in.Project.ID == "common" || in.Automatic {
		return out, domain.ErrForbidden
	}
	publisher, ok := m.server.cfg.Engine.(engine.SessionMemoryPublisher)
	if !ok {
		return out, engine.ErrUnsupportedCapability
	}
	raw, err := json.Marshal([]any{in.SessionID, memory, in.ContextDate, in.Metadata, in.MessageID})
	if err != nil {
		return out, domain.ErrInvalidArgument
	}
	safe := func(content any) bool {
		return !hooks.EvaluateCaptureFilter(hooks.CaptureFilterInput{Host: in.Agent.Kind, Kind: string(engine.IngestKindCaptureQA), Content: content}).Blocked
	}
	status, document, replay, err := m.server.cfg.Unified.CommitSessionMemory(ctx, in.Project, in.Agent, in.SessionID,
		in.IdempotencyKey, digest(raw), memory.SourceMessageIDs, func() bool {
			var incoming any
			return json.Unmarshal(raw, &incoming) == nil && safe([]any{incoming, in.IdempotencyKey})
		}, func(payload string) bool {
			var source any
			return json.Unmarshal([]byte(payload), &source) == nil && safe(source)
		}, func(tx *sql.Tx, entries []string) (string, error) {
			memory.SourceMessageIDs = entries
			return publisher.PublishSessionMemoryTx(ctx, tx, in.Project.DatasetID, in.SessionID, in.Agent.ID, memory)
		})
	if err != nil {
		return out, err
	}
	saved := status == "committed"
	replyStatus := "already_processed"
	if saved {
		replyStatus = "saved"
	}
	return mcp.RememberResult{OK: true, Saved: saved, Status: replyStatus, DocumentID: document, DatasetID: in.Project.DatasetID,
		IdempotencyKey: in.IdempotencyKey, Deduplicated: replay}, nil
}
