package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/daemon"
)

func writeJSON(w http.ResponseWriter, status int, body any) {
	encoded, err := json.Marshal(body)
	if err != nil {
		log.Print("gateway response encoding failed")
		status, encoded = 500, []byte(`{"error":"internal_error","message":"response encoding failed"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(encoded); err != nil {
		log.Print("gateway response write failed")
	}
}

func writeStoreResult(w http.ResponseWriter, status int, body any, err error) {
	if !writeDomainError(w, err) {
		writeJSON(w, status, body)
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

func writeDomainError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		writeError(w, 404, "not_found", "record not found")
	case errors.Is(err, domain.ErrConflict):
		writeError(w, 409, "conflict", "record conflicts with existing state")
	case errors.Is(err, domain.ErrInvalidArgument):
		writeError(w, 400, "invalid_argument", "invalid request")
	case errors.Is(err, domain.ErrProjectProtected):
		writeError(w, 403, "project_protected", "protected projects cannot grant agent access")
	case errors.Is(err, domain.ErrForbidden):
		writeError(w, 403, "forbidden", "operation forbidden")
	default:
		log.Printf("gateway store: %s", sanitizeError(err))
		writeError(w, 500, "internal_error", "store operation failed")
	}
	return true
}

func writeEngineError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, engine.ErrNotFound):
		writeError(w, 404, "not_found", "engine item not found")
	case errors.Is(err, engine.ErrUnauthorized), errors.Is(err, engine.ErrForbidden), errors.Is(err, engine.ErrPathDenied):
		writeError(w, 403, "forbidden", "engine access denied")
	case errors.Is(err, engine.ErrConflict), errors.Is(err, engine.ErrModelDigestMismatch):
		writeError(w, 409, "conflict", "engine state conflict")
	case errors.Is(err, engine.ErrInvalidArgument), errors.Is(err, engine.ErrNotUTF8Text):
		writeError(w, 400, "invalid_argument", "engine rejected the request")
	case errors.Is(err, engine.ErrContentTooLarge):
		writeError(w, 413, "content_too_large", "engine content exceeds the limit")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, 504, "engine_timeout", "engine request timed out")
	case errors.Is(err, engine.ErrUnsupportedCapability):
		writeError(w, http.StatusNotImplemented, "unsupported_capability", "engine does not support this capability")
	case errors.Is(err, engine.ErrUnavailable):
		writeError(w, 503, "engine_unavailable", "engine unavailable")
	default:
		writeError(w, 502, "engine_error", "engine operation failed")
	}
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	return decodeJSONObject(w, r, maxBytes, dst, json.Unmarshal)
}

func (s *Server) decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeJSON(w, r, s.cfg.MaxBodyBytes, dst)
}

func decodeJSONObject(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any, unmarshal func([]byte, any) error) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeError(w, 415, "unsupported_media_type", "application/json required")
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		writeError(w, 413, "request_body_too_large", "request exceeds the body limit")
		return false
	}
	raw = bytes.TrimSpace(raw)
	if err != nil || len(raw) == 0 || raw[0] != '{' || unmarshal(raw, dst) != nil {
		writeError(w, 400, "invalid_json", "valid JSON object required")
		return false
	}
	return true
}

func parseLimit(raw string, def, maxVal int) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	return min(n, maxVal)
}
func parseNonNegativeInt(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, domain.ErrInvalidArgument
	}
	return n, nil
}

func parseBool(raw string) bool {
	b, err := strconv.ParseBool(raw)
	return err == nil && b
}
func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	safe := daemon.RedactLogLine(err.Error())
	if len(safe) > 512 {
		safe = safe[:512]
		for !utf8.ValidString(safe) && len(safe) > 0 {
			safe = safe[:len(safe)-1]
		}
	}
	return safe
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type cursorCodec struct{ secret []byte }
type cursorBinding struct{ Endpoint, Dataset, Sort, Filter string }

func (c cursorCodec) encode(binding cursorBinding, values []string) string {
	raw, _ := json.Marshal(values)
	return base64.RawURLEncoding.EncodeToString(append(c.sign(binding, raw), raw...))
}

func (c cursorCodec) sign(binding cursorBinding, payload []byte) []byte {
	mac := hmac.New(sha256.New, c.secret)
	scope, _ := json.Marshal(binding)
	mac.Write(scope)
	mac.Write([]byte{0})
	mac.Write(payload)
	return mac.Sum(nil)
}

func (c cursorCodec) decode(binding cursorBinding, cursor string, count int) ([]string, error) {
	if len(cursor) > 16384 {
		return nil, domain.ErrInvalidArgument
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil || len(raw) <= sha256.Size || !hmac.Equal(raw[:sha256.Size], c.sign(binding, raw[sha256.Size:])) {
		return nil, domain.ErrInvalidArgument
	}
	var values []string
	if err := json.Unmarshal(raw[sha256.Size:], &values); err != nil || len(values) != count {
		return nil, domain.ErrInvalidArgument
	}
	return values, nil
}

type searchEntry struct {
	Query      string `json:"query"`
	Filter     string `json:"filter"`
	ProjectID  string `json:"project_id,omitempty"`
	DatasetID  string `json:"dataset_id,omitempty"`
	HitCount   int    `json:"hit_count"`
	SearchedAt string `json:"searched_at"`
}

type userSearchHistory struct {
	mu         sync.Mutex
	entries    [100]searchEntry
	next, size int
}

func (h *userSearchHistory) add(entry searchEntry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries[h.next] = entry
	h.next = (h.next + 1) % len(h.entries)
	h.size = min(h.size+1, len(h.entries))
}

func (h *userSearchHistory) recent(limit int) []searchEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := min(limit, h.size)
	result := make([]searchEntry, n)
	for i := range result {
		result[i] = h.entries[(h.next-1-i+len(h.entries))%len(h.entries)]
	}
	return result
}

type sqlRead interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type rowScanner interface{ Scan(...any) error }

func scanString(row rowScanner) (string, error) {
	var value string
	err := row.Scan(&value)
	return value, err
}

func readRows[T any](ctx context.Context, db sqlRead, query string, args []any, scan func(rowScanner) (T, error)) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]T, 0)
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func manualCapture(r *http.Request, mode string) bool {
	return mode == "manual" || strings.EqualFold(r.Header.Get("X-Memlane-Capture-Mode"), "manual")
}

func (s *Server) requireHookMaintainAccess(w http.ResponseWriter, r *http.Request, project domain.Project, agent domain.Agent, script string) (domain.EffectiveACL, bool) {
	acl, _, err := s.store.GatewayAccess(r.Context(), project.ID, project.DatasetID, agent.ID)
	if errors.Is(err, domain.ErrForbidden) || err == nil && acl.Access != domain.AccessMaintain {
		s.recordHookError(agent.ID, script, "project_write_denied", "dataset_write_denied", project.ID)
		writeError(w, http.StatusForbidden, "dataset_write_denied", "project maintain access required")
		return acl, false
	}
	return acl, !writeDomainError(w, err)
}

func snapshot(ctx context.Context, store *domain.Store, read func(*sql.Tx) error) error {
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := read(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type pageOptions struct {
	binding        cursorBinding
	cursor, anchor string
	previous       bool
	limit          int
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func projectParam(r *http.Request, q url.Values) string {
	return cmp.Or(r.PathValue("id"), q.Get("project_id"))
}

func newPageOptions(q url.Values, binding cursorBinding) (pageOptions, error) {
	direction := q.Get("direction")
	if direction != "" && direction != "next" && direction != "prev" {
		return pageOptions{}, domain.ErrInvalidArgument
	}
	p := pageOptions{binding: binding, cursor: q.Get("cursor"), anchor: q.Get("anchor_doc_id"),
		previous: direction == "prev", limit: parseLimit(q.Get("limit"), 30, 50)}
	if p.anchor != "" && p.cursor != "" {
		return p, domain.ErrInvalidArgument
	}
	return p, nil
}

type pageKey struct {
	first, second int64
	dataset, id   string
}

const keyColumns = "k1,k2,k3,k4"

func (k pageKey) args() []any { return []any{k.first, k.second, k.dataset, k.id} }

func (k pageKey) strings() []string {
	return []string{strconv.FormatInt(k.first, 10), strconv.FormatInt(k.second, 10), k.dataset, k.id}
}
func (k *pageKey) scan(row rowScanner) error { return row.Scan(&k.first, &k.second, &k.dataset, &k.id) }

type pageRow[T any] struct {
	item T
	key  pageKey
}
type pageResult[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
	PrevCursor string `json:"prev_cursor"`
	HasMore    bool   `json:"has_more"`
	HasPrev    bool   `json:"has_prev"`
}

func pageWindow[T any](rows []T, limit int) ([]T, bool) {
	return rows[:min(len(rows), limit)], len(rows) > limit
}

func page[T any](ctx context.Context, db sqlRead, codec cursorCodec, options pageOptions,
	source string, args []any, scan func(rowScanner) (pageRow[T], error)) (pageResult[T], error) {
	out := pageResult[T]{Items: []T{}}
	var boundary pageKey
	comparison := ">"
	if options.previous {
		comparison = "<"
	}
	op := ""
	switch {
	case options.cursor != "":
		values, err := codec.decode(options.binding, options.cursor, 4)
		if err != nil {
			return out, err
		}
		first, e1 := strconv.ParseInt(values[0], 10, 64)
		second, e2 := strconv.ParseInt(values[1], 10, 64)
		if errors.Join(e1, e2) != nil {
			return out, domain.ErrInvalidArgument
		}
		boundary = pageKey{first, second, values[2], values[3]}
		op = comparison
	case options.anchor != "":
		err := boundary.scan(db.QueryRowContext(ctx, "SELECT "+keyColumns+" FROM ("+source+") WHERE k4=? ORDER BY "+keyColumns+" LIMIT 1",
			append(slices.Clone(args), options.anchor)...))
		if err != nil {
			return out, err
		}
		op = comparison + "="
	}
	query := "SELECT * FROM (" + source + ")"
	pageArgs := slices.Clone(args)
	if op != "" {
		query += " WHERE (" + keyColumns + ") " + op + " (?,?,?,?)"
		pageArgs = append(pageArgs, boundary.args()...)
	}
	order := keyColumns
	if options.previous {
		order = "k1 DESC,k2 DESC,k3 DESC,k4 DESC"
	}
	rows, err := readRows(ctx, db, query+" ORDER BY "+order+" LIMIT ?", append(pageArgs, options.limit+1), scan)
	if err != nil || len(rows) == 0 {
		return out, err
	}
	rows, more := pageWindow(rows, options.limit)
	if options.previous {
		slices.Reverse(rows)
	}
	first, last := rows[0].key, rows[len(rows)-1].key
	out.HasMore = more
	if options.previous {
		out.HasPrev, out.HasMore = more, false
	}
	if op != "" || options.previous {
		probe, cmp, dst := first, "<", &out.HasPrev
		if options.previous {
			probe, cmp, dst = last, ">", &out.HasMore
		}
		err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ("+source+") WHERE ("+keyColumns+") "+cmp+" (?,?,?,?))",
			append(slices.Clone(args), probe.args()...)...).Scan(dst)
		if err != nil {
			return out, err
		}
	}
	if out.HasMore {
		out.NextCursor = codec.encode(options.binding, last.strings())
	}
	if out.HasPrev {
		out.PrevCursor = codec.encode(options.binding, first.strings())
	}
	for _, row := range rows {
		out.Items = append(out.Items, row.item)
	}
	return out, nil
}
