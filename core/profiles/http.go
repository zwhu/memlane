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
	"github.com/zwhu/memlane/kit/agents"
)

type documentView struct {
	DatasetID string `json:"dataset_id"`
	DataID    string `json:"data_id"`
}

func document(ref domain.DocumentRef) *documentView {
	if ref.DataID == "" {
		return nil
	}
	return new(documentView(ref))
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

func (source profileSource) view(row domain.UserProfile, body string) profileView {
	p := profileView{Source: row.InstanceID, InstanceID: row.InstanceID, Name: source.name, Kind: row.Kind, Status: row.Status,
		CanGenerate: source.canGenerate(), OperationID: row.OperationID, Method: row.Method, ContentHash: row.ContentHash,
		StartedAt: row.StartedAt, UpdatedAt: row.UpdatedAt, Progress: json.RawMessage(row.ProgressJSON), Extra: json.RawMessage(row.ExtraJSON), Body: body,
		Document: document(row.Document), Previous: document(row.Previous)}
	for _, raw := range []*json.RawMessage{&p.Progress, &p.Extra} {
		if !json.Valid(*raw) {
			*raw = json.RawMessage("{}")
		}
	}
	var extra struct {
		ErrorCode string `json:"error_code"`
	}
	if json.Unmarshal(p.Extra, &extra) == nil {
		p.ErrorCode = extra.ErrorCode
	}
	return p
}

func (s *Service) directory(ctx context.Context) (any, error) {
	rows, err := s.cfg.Store.ListUserProfiles(ctx)
	if err != nil {
		return nil, err
	}
	bySource := make(map[string]domain.UserProfile, len(rows))
	for _, row := range rows {
		bySource[row.InstanceID] = row
	}
	var detectedByKind map[string]agents.DetectedHost
	if s.cfg.FilterDetectedHosts {
		hosts := agents.DetectHosts(s.cfg.Discovery)
		detectedByKind = make(map[string]agents.DetectedHost, len(hosts))
		for _, host := range hosts {
			detectedByKind[host.Kind] = host
		}
	}
	list := make([]profileView, 0, len(sources))
	for _, source := range sources {
		row, ok := bySource[source.id]
		if !ok {
			row = domain.UserProfile{InstanceID: source.id, Kind: sourceKind(source.id), Status: "manual"}
		}
		hasSavedOrActive := ok && (row.Document.DataID != "" || canCancel(row.Status) || row.Status == "saving")
		if s.cfg.FilterDetectedHosts {
			host, isHost := detectedByKind[source.id]
			if (!isHost || !host.Detected) && !hasSavedOrActive {
				continue
			}
		}
		view := source.view(row, "")
		if s.cfg.FilterDetectedHosts && view.CanGenerate {
			host := detectedByKind[source.id]
			view.CanGenerate = host.Detected && host.Executable != ""
		}
		list = append(list, view)
	}
	return map[string]any{"profiles": list, "prompt": s.cfg.Prompt}, nil
}

func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, data, err := s.response(w, r)
		if err != nil {
			code, errorStatus := profileError(err)
			status, data = errorStatus, map[string]string{"error_code": code}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(data)
	})
}

func (s *Service) response(w http.ResponseWriter, r *http.Request) (int, any, error) {
	ctx, path := r.Context(), r.URL.Path
	if rest, ok := strings.CutPrefix(path, "/api/profiles"); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		path = rest
	}
	source, action, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	var allow string
	switch {
	case path == "", path == "/":
		allow = "GET"
	case findSource(sourceID(source, "agent")).id == "":
		return 0, nil, domain.ErrNotFound
	case action == "":
		allow = "GET, DELETE"
	case action == "import", action == "manual", action == "cancel":
		allow = "POST"
	default:
		return 0, nil, domain.ErrNotFound
	}
	switch {
	case r.Method == "GET" && allow == "GET":
		list, err := s.directory(ctx)
		return http.StatusOK, list, err
	case r.Method == "GET" && allow == "GET, DELETE":
		return s.read(ctx, source)
	case r.Method == "DELETE" && allow == "GET, DELETE":
		return http.StatusOK, map[string]bool{"deleted": true}, s.Delete(ctx, source)
	case r.Method == "POST" && allow == "POST":
		return s.submit(w, r, source, action)
	}
	w.Header().Set("Allow", allow)
	return http.StatusMethodNotAllowed, map[string]string{"error_code": "method_not_allowed"}, nil
}

func (s *Service) submit(w http.ResponseWriter, r *http.Request, source, action string) (int, any, error) {
	var in struct {
		OperationID string  `json:"operation_id"`
		Body        *string `json:"body"`
		Content     *string `json:"content"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 6*MaxDocumentBytes+4096))
	input := bytes.TrimSpace(raw)
	switch {
	case err != nil:
		return 0, nil, domain.ErrInvalidArgument
	case len(input) == 0 && action != "manual":
		// Import and cancellation can omit the operation ID and the request body.
	case len(input) == 0 || input[0] != '{' || !utf8.Valid(raw) || json.Unmarshal(raw, &in) != nil:
		return 0, nil, domain.ErrInvalidArgument
	}
	ctx := r.Context()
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
	return s.read(context.WithoutCancel(ctx), sourceID(source, "manual"))
}

func (s *Service) read(ctx context.Context, source string) (int, any, error) {
	row, content, err := s.Get(ctx, source)
	return http.StatusOK, findSource(row.InstanceID).view(row, content), err
}

func marshalJSON(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}
