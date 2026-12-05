package profiles

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

const markerPrefix = "<!-- memlane-user-profile "
const markerEnd = " -->\n\n"

type markerFields struct {
	Source    string `json:"source"`
	Operation string `json:"operation"`
}

func validateBody(body string) error {
	if len(body) > MaxDocumentBytes || !utf8.ValidString(body) || strings.TrimSpace(body) == "" || strings.ContainsRune(body, 0) {
		return ErrInvalidDocument
	}
	return nil
}

func (s *Service) save(ctx context.Context, row domain.UserProfile, body string) (domain.DocumentRef, string, error) {
	fail := func(err error) (domain.DocumentRef, string, error) {
		return domain.DocumentRef{}, "", errors.Join(ErrSaveUnconfirmed, err)
	}
	meta := map[string]any{"memlane_kind": "user_profile", "profile_source": row.InstanceID, "profile_operation": row.OperationID,
		"profile_method": row.Method, "generated_at": row.StartedAt}
	marked := markerPrefix + marshalJSON(markerFields{row.InstanceID, row.OperationID}) + markerEnd + body
	sha, md := sha256.Sum256([]byte(marked)), md5.Sum([]byte(marked))
	digest, legacyDigest := hex.EncodeToString(sha[:]), hex.EncodeToString(md[:])
	matches := func(hash string) bool {
		return hash == "" || strings.EqualFold(hash, digest) || strings.EqualFold(hash, legacyDigest)
	}
	scope := engine.Scope{DatasetID: row.DatasetID}
	receipt, err := s.cfg.Engine.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument,
		IdempotencyKey: row.OperationID, Content: marked, SourceMeta: engine.SourceMeta{ExternalMetadata: meta}})
	if err != nil || !receipt.OK || strings.TrimSpace(receipt.DocumentID) == "" || !matches(receipt.ContentHash) {
		return fail(err)
	}
	item, err := s.cfg.Engine.GetItem(ctx, scope, receipt.DocumentID)
	if err != nil || item.ID != "" && item.ID != receipt.DocumentID || item.DatasetID != "" && item.DatasetID != scope.DatasetID ||
		!matches(item.ContentHash) {
		return fail(err)
	}
	if body := item.Content; body != "" && body != marked ||
		body == "" && item.ContentHash == "" && (receipt.Deduplicated || receipt.ContentHash == "") {
		return fail(nil)
	}
	return domain.DocumentRef{DatasetID: scope.DatasetID, DataID: receipt.DocumentID}, digest, nil
}

func stripMarker(body string) string {
	if rest, ok := strings.CutPrefix(body, markerPrefix); ok {
		metadata, markdown, found := strings.Cut(rest, markerEnd)
		var marker markerFields
		if found && json.Unmarshal([]byte(metadata), &marker) == nil && marker.Source != "" && marker.Operation != "" {
			return markdown
		}
	}
	return body
}

func (s *Service) profile(ctx context.Context, source string) (domain.UserProfile, error) {
	id := sourceID(source, "agent")
	if !knownSource(id) {
		return domain.UserProfile{}, domain.ErrNotFound
	}
	row, err := s.cfg.Store.GetUserProfile(ctx, id)
	if errors.Is(err, domain.ErrNotFound) && strings.EqualFold(strings.TrimSpace(source), "claude") {
		return s.cfg.Store.GetUserProfile(ctx, "manual:claude")
	}
	return row, err
}

func (s *Service) Get(ctx context.Context, source string) (domain.UserProfile, string, error) {
	row, err := s.profile(ctx, source)
	if err == nil && row.Document.DataID == "" {
		err = domain.ErrNotFound
	}
	if err != nil {
		return row, "", err
	}
	scope := engine.Scope{DatasetID: row.Document.DatasetID}
	item, err := s.cfg.Engine.GetItem(ctx, scope, row.Document.DataID)
	if err != nil {
		return row, "", err
	}
	body := stripMarker(item.Content)
	return row, body, validateBody(body)
}

func (s *Service) Delete(ctx context.Context, source string) error {
	op, err := s.beginDelete(ctx, source)
	if err != nil {
		return err
	}
	defer s.finish(op)
	ctx = context.WithoutCancel(ctx)
	row := op.row
	if ref := row.Document; ref.DataID != "" {
		err = s.cfg.Engine.DeleteItem(ctx, engine.Scope{DatasetID: ref.DatasetID}, ref.DataID)
		if err != nil && !errors.Is(err, engine.ErrNotFound) {
			return err
		}
	}
	return s.cfg.Store.DeleteUserProfile(ctx, row.InstanceID)
}

func (s *Service) beginDelete(ctx context.Context, source string) (*operation, error) {
	id := sourceID(source, "agent")
	if !knownSource(id) {
		return nil, domain.ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, engine.ErrUnavailable
	}
	if s.active[id] != nil {
		return nil, domain.ErrConflict
	}
	row, err := s.profile(ctx, source)
	if err != nil {
		return nil, err
	}
	if s.active[row.InstanceID] != nil {
		return nil, domain.ErrConflict
	}
	row.Status = "saving"
	op := &operation{row: row, done: make(chan struct{})}
	s.active[row.InstanceID] = op
	return op, nil
}
