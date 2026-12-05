package profiles

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
)

type documentView struct {
	DatasetID string `json:"dataset_id"`
	DataID    string `json:"data_id"`
}

func document(ref domain.DocumentRef) *documentView {
	if ref.DataID == "" {
		return nil
	}
	return &documentView{ref.DatasetID, ref.DataID}
}

type profileView struct {
	Source      string          `json:"source"`
	InstanceID  string          `json:"instance_id"`
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	Status      string          `json:"status"`
	CanGenerate bool            `json:"can_generate"`
	OperationID string          `json:"operation_id,omitempty"`
	Method      string          `json:"method,omitempty"`
	Document    *documentView   `json:"document,omitempty"`
	Previous    *documentView   `json:"previous,omitempty"`
	ContentHash string          `json:"content_hash,omitempty"`
	StartedAt   float64         `json:"started_at,omitempty"`
	UpdatedAt   float64         `json:"updated_at,omitempty"`
	Progress    json.RawMessage `json:"progress"`
	Extra       json.RawMessage `json:"extra"`
	ErrorCode   string          `json:"error_code,omitempty"`
	Body        string          `json:"body,omitempty"`
}

func validJSON(raw string) json.RawMessage {
	if json.Valid([]byte(raw)) {
		return json.RawMessage(raw)
	}
	return json.RawMessage("{}")
}

func (source profileSource) view(row domain.UserProfile, body string) profileView {
	p := profileView{Source: row.InstanceID, InstanceID: row.InstanceID, Name: source.name,
		Kind: row.Kind, Status: row.Status, CanGenerate: source.automatic,
		OperationID: row.OperationID, Method: row.Method, Document: document(row.Document),
		Previous: document(row.Previous), ContentHash: row.ContentHash, StartedAt: row.StartedAt, UpdatedAt: row.UpdatedAt,
		Progress: validJSON(row.ProgressJSON), Extra: validJSON(row.ExtraJSON), Body: body}
	var extra struct {
		ErrorCode string `json:"error_code"`
	}
	if json.Unmarshal(p.Extra, &extra) == nil {
		p.ErrorCode = extra.ErrorCode
	}
	return p
}

func (s *Service) list(ctx context.Context) ([]profileView, error) {
	rows, err := s.cfg.Store.ListUserProfiles(ctx)
	if err != nil {
		return nil, err
	}
	bySource := make(map[string]domain.UserProfile, len(rows))
	for _, row := range rows {
		bySource[row.InstanceID] = row
	}
	list := make([]profileView, 0, len(sources))
	for _, source := range sources {
		row, ok := bySource[source.id]
		if !ok {
			row = domain.UserProfile{InstanceID: source.id, Kind: sourceKind(source.id), Status: "manual"}
		}
		list = append(list, source.view(row, ""))
	}
	return list, nil
}

type profileInput struct {
	OperationID string  `json:"operation_id"`
	Body        *string `json:"body"`
	Content     *string `json:"content"`
}

func readInput(w http.ResponseWriter, r *http.Request, optional bool) (profileInput, error) {
	var in profileInput
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 6*MaxDocumentBytes+4096))
	if err != nil {
		return in, domain.ErrInvalidArgument
	}
	input := bytes.TrimSpace(body)
	if optional && len(input) == 0 {
		return in, nil
	}
	if !utf8.Valid(body) || len(input) == 0 || input[0] != '{' || json.Unmarshal(body, &in) != nil {
		return in, domain.ErrInvalidArgument
	}
	return in, nil
}

func (s *Service) Handler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request) {
	status, body, err := s.response(w, r)
	writeResult(w, status, body, err)
}

func (s *Service) response(w http.ResponseWriter, r *http.Request) (int, any, error) {
	path := r.URL.Path
	if rest, ok := strings.CutPrefix(path, "/api/profiles"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		path = rest
	}
	ctx := r.Context()
	source, action, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if path == "" || path == "/" {
		if r.Method != http.MethodGet {
			return methodNotAllowed(w, "GET")
		}
		list, err := s.list(ctx)
		return http.StatusOK, map[string]any{"profiles": list, "prompt": s.cfg.Prompt}, err
	}
	if findSource(sourceID(source, "agent")).id == "" {
		return 0, nil, domain.ErrNotFound
	}
	switch action {
	case "":
		switch r.Method {
		case http.MethodGet:
			row, body, err := s.Get(ctx, source)
			return http.StatusOK, findSource(row.InstanceID).view(row, body), err
		case http.MethodDelete:
			return http.StatusOK, map[string]bool{"deleted": true}, s.Delete(ctx, source)
		}
		return methodNotAllowed(w, "GET, DELETE")
	case "import", "manual", "cancel":
		if r.Method != http.MethodPost {
			return methodNotAllowed(w, "POST")
		}
	default:
		return 0, nil, domain.ErrNotFound
	}

	in, err := readInput(w, r, action != "manual")
	if err != nil {
		return 0, nil, err
	}
	switch action {
	case "import":
		id, replay, err := s.Import(ctx, source, in.OperationID)
		status := http.StatusAccepted
		if replay {
			status = http.StatusOK
		}
		return status, map[string]any{"operation_id": id, "replayed": replay}, err
	case "cancel":
		return http.StatusOK, map[string]bool{"cancel_requested": true}, s.Cancel(ctx, source, in.OperationID)
	}
	body := cmp.Or(in.Body, in.Content)
	if body == nil {
		return 0, nil, ErrInvalidDocument
	}
	if err := s.Manual(ctx, source, in.OperationID, *body); err != nil {
		return 0, nil, err
	}
	row, text, err := s.Get(context.WithoutCancel(ctx), sourceID(source, "manual"))
	return http.StatusOK, findSource(row.InstanceID).view(row, text), err
}

type errorResponse struct {
	Code string `json:"error_code"`
}

func methodNotAllowed(w http.ResponseWriter, allow string) (int, any, error) {
	w.Header().Set("Allow", allow)
	return http.StatusMethodNotAllowed, errorResponse{Code: "method_not_allowed"}, nil
}

func writeResult(w http.ResponseWriter, status int, data any, err error) {
	if err != nil {
		code, errorStatus := profileError(err)
		status, data = errorStatus, errorResponse{Code: code}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func marshalJSON(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}
