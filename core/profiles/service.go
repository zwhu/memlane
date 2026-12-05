package profiles

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

const (
	ProtectedDatasetName = "ml-user-profiles"
	MaxDocumentBytes     = 256 * 1024
	defaultIdleThreshold = 5 * time.Second
)

var (
	ErrSaveUnconfirmed   = errors.New("profile_save_unconfirmed")
	ErrCancelUnavailable = errors.New("profile_cancel_unavailable")
	ErrImportUnavailable = errors.New("profile_automatic_unavailable")
	ErrInvalidDocument   = errors.New("invalid_profile_document")
	ErrOutputPipeOpen    = errors.New("output_pipe_open")
	errInterrupted       = errors.New("profile_interrupted")
)

// DefaultPrompt is the built-in profile export prompt.
var DefaultPrompt = func() string {
	raw, err := fs.ReadFile(memlane.RuntimeAssets, "engine/prompts/user-profile-export.md")
	if err != nil {
		panic(err)
	}
	return string(raw)
}()

type profileSource struct {
	id, name  string
	automatic bool
}

var sources = []profileSource{
	{"codex", "Codex", true},
	{"claude_code", "Claude Code", true},
	{"traex", "TraeX", true},
	{"antigravity", "Gemini App", true},
	{"pi", "pi", true},
	{"cursor", "Cursor", false},
	{"trae_ide", "TRAE IDE", false},
	{"opencode", "OpenCode", false},
	{"manual:chatgpt", "ChatGPT", false},
	{"manual:claude", "Claude", false},
	{"manual:gemini", "Gemini", false},
	{"manual:grok", "Grok", false},
	{"manual:deepseek", "DeepSeek", false},
}

func findSource(id string) profileSource {
	index := slices.IndexFunc(sources, func(source profileSource) bool { return source.id == id })
	if index < 0 {
		return profileSource{}
	}
	return sources[index]
}

func sourceID(source, method string) string {
	source = strings.ToLower(strings.TrimSpace(source))
	switch source {
	case "claude":
		if method != "manual" {
			return "claude_code"
		}
		return "manual:claude"
	case "chatgpt", "gemini", "grok", "deepseek":
		return "manual:" + source
	}
	return source
}

func sourceKind(source string) string {
	if strings.HasPrefix(source, "manual:") {
		return "manual"
	}
	return source
}

type ProfileStore interface {
	ListUserProfiles(context.Context) ([]domain.UserProfile, error)
	GetUserProfile(context.Context, string) (domain.UserProfile, error)
	GetUserProfileAttempt(context.Context, string) (domain.UserProfileAttempt, error)
	UpsertUserProfile(context.Context, domain.UserProfile) error
	UpsertUserProfileAttempt(context.Context, domain.UserProfileAttempt) error
	DeleteUserProfile(context.Context, string) error
}

type Config struct {
	Store           ProfileStore
	Engine          engine.MemoryEngine
	DatasetID       string
	DatasetResolver func(context.Context) (string, error)
	Prompt          string
	IdleThreshold   time.Duration
	Runner          Runner
}

type Service struct {
	cfg    Config
	mu     sync.Mutex
	active map[string]*operation
	slot   chan struct{}
	closed bool
}

type operation struct {
	row    domain.UserProfile
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func NewService(cfg Config) (*Service, error) {
	if cfg.Store == nil || cfg.Engine == nil {
		return nil, domain.ErrInvalidArgument
	}
	cfg.Prompt = cmp.Or(cfg.Prompt, strings.TrimSpace(DefaultPrompt))
	cfg.DatasetID = cmp.Or(cfg.DatasetID, ProtectedDatasetName)
	cfg.Runner = cmp.Or(cfg.Runner, Runner(CLIRunner{}))
	if cfg.IdleThreshold <= 0 {
		cfg.IdleThreshold = defaultIdleThreshold
	}
	s := &Service{cfg: cfg, active: make(map[string]*operation), slot: make(chan struct{}, 1)}
	ctx := context.Background()
	rows, err := cfg.Store.ListUserProfiles(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if strings.TrimSpace(row.InstanceID) == "" || (row.Status != "saving" && !canCancel(row.Status)) {
			continue
		}
		row.Status = "unknown"
		if err := s.persist(ctx, row, errInterrupted); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func canCancel(status string) bool {
	switch status {
	case "queued", "waiting", "activity", "exited":
		return true
	}
	return false
}

func timestamp() float64 { return float64(time.Now().UnixNano()) / float64(time.Second) }

func (s *Service) persist(ctx context.Context, row domain.UserProfile, failure error) error {
	row.UpdatedAt = timestamp()
	var extra map[string]any
	if json.Unmarshal([]byte(row.ExtraJSON), &extra) != nil || extra == nil {
		extra = make(map[string]any)
	}
	for _, key := range []string{"error_code", "failure_reason", "failure_detail", "exit_code"} {
		delete(extra, key)
	}
	a := domain.UserProfileAttempt{
		OperationID: row.OperationID, InstanceID: row.InstanceID, Kind: row.Kind, Method: row.Method,
		Status: row.Status, DatasetID: row.DatasetID, Document: row.Document, Previous: row.Previous,
		ContentHash: row.ContentHash, StartedAt: row.StartedAt, UpdatedAt: row.UpdatedAt,
		ProgressJSON: row.ProgressJSON,
	}
	var progress Progress
	if json.Unmarshal([]byte(row.ProgressJSON), &progress) == nil {
		a.ExitCode = progress.ExitCode
	}
	if failure != nil {
		a.ErrorCode, _ = profileError(failure)
		extra["error_code"] = a.ErrorCode
	}
	if agent, ok := errors.AsType[*AgentFailure](failure); ok {
		if agent.ExitCode != nil {
			a.ExitCode = agent.ExitCode
		}
		a.FailureReason = agent.Reason
		extra["exit_code"], extra["failure_reason"] = a.ExitCode, a.FailureReason
		if detail := SanitizeFailureDetail(agent.Detail); detail != "" {
			extra["failure_detail"] = detail
		}
	}
	a.ExtraJSON = marshalJSON(extra)
	row.ExtraJSON = a.ExtraJSON
	if strings.TrimSpace(row.OperationID) != "" {
		if err := s.cfg.Store.UpsertUserProfileAttempt(ctx, a); err != nil {
			return err
		}
	}
	return s.cfg.Store.UpsertUserProfile(ctx, row)
}

var operationPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

func (s *Service) begin(ctx context.Context, source, opID, method string) (*operation, bool, error) {
	entry := findSource(source)
	if entry.id == "" {
		return nil, false, domain.ErrNotFound
	}
	if opID == "" {
		var random [16]byte
		rand.Read(random[:])
		opID = fmt.Sprintf("profile:%x", random)
	}
	if !operationPattern.MatchString(opID) {
		return nil, false, domain.ErrInvalidArgument
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false, engine.ErrUnavailable
	}
	attempt, err := s.cfg.Store.GetUserProfileAttempt(ctx, opID)
	switch {
	case err == nil:
		if attempt.InstanceID != source || attempt.Method != method {
			return nil, false, domain.ErrConflict
		}
		return nil, true, replayError(method, attempt.Status, attempt.ErrorCode)
	case !errors.Is(err, domain.ErrNotFound):
		return nil, false, err
	}
	if s.active[source] != nil {
		return nil, false, domain.ErrConflict
	}
	if method == "agent" && !entry.automatic {
		return nil, false, ErrImportUnavailable
	}
	old, err := s.cfg.Store.GetUserProfile(ctx, source)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, false, err
	}
	if old.OperationID == opID {
		if old.Method != method {
			return nil, false, domain.ErrConflict
		}
		return nil, true, replayError(method, old.Status, "")
	}
	op := &operation{done: make(chan struct{}), row: domain.UserProfile{
		InstanceID: source, Kind: sourceKind(source), OperationID: opID, Method: method, Status: "queued",
		StartedAt: timestamp(), Document: old.Document, Previous: old.Document, ContentHash: old.ContentHash,
	}}
	if op.row.Previous.DataID == "" {
		op.row.Previous = old.Previous
	}
	if err := s.persist(ctx, op.row, nil); err != nil {
		return nil, false, err
	}
	base := ctx
	if method == "agent" {
		base = context.WithoutCancel(ctx)
	}
	op.ctx, op.cancel = context.WithCancel(base)
	s.active[source] = op
	return op, false, nil
}

func replayError(method, status, code string) error {
	if method != "manual" || status == "saved" {
		return nil
	}
	if code == ErrSaveUnconfirmed.Error() || status == "failed" || status == "unknown" {
		return ErrSaveUnconfirmed
	}
	return domain.ErrConflict
}

// Import starts an explicitly requested export and returns its operation ID.
func (s *Service) Import(ctx context.Context, source, opID string) (string, bool, error) {
	source = sourceID(source, "agent")
	op, replay, err := s.begin(ctx, source, opID, "agent")
	if err != nil || replay {
		return opID, replay, err
	}
	id := op.row.OperationID
	go s.run(op, "")
	return id, false, nil
}

// Manual saves a pasted document, preserving its exact bytes.
func (s *Service) Manual(ctx context.Context, source, opID, body string) error {
	if err := validateBody(body); err != nil {
		return err
	}
	op, replay, err := s.begin(ctx, sourceID(source, "manual"), opID, "manual")
	if err != nil || replay {
		return err
	}
	return s.run(op, body)
}

func (s *Service) Cancel(_ context.Context, source, opID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.active[sourceID(source, "agent")]
	if op == nil || !canCancel(op.row.Status) || (opID != "" && opID != op.row.OperationID) {
		return ErrCancelUnavailable
	}
	op.cancel()
	return nil
}

func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	var pending []chan struct{}
	for _, op := range s.active {
		if canCancel(op.row.Status) {
			op.cancel()
		}
		pending = append(pending, op.done)
	}
	s.mu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
