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
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	profileprompts "github.com/zwhu/memlane/core/profiles/prompts"
	"github.com/zwhu/memlane/kit/agents"
)

const (
	ProtectedDatasetName = "ml-user-profiles"
	MaxDocumentBytes     = 256 * 1024
	defaultIdleThreshold = 5 * time.Second
)

// DefaultPrompt is the built-in profile export prompt.
var DefaultPrompt = func() string {
	raw, err := fs.ReadFile(profileprompts.Assets, "user-profile-export.md")
	if err != nil {
		panic(err)
	}
	return string(raw)
}()

type profileSource struct {
	id, name string
}

var sources = []profileSource{
	{"codex", "Codex"},
	{"claude_code", "Claude Code"},
	{"traex", "TraeX"},
	{"antigravity", "Gemini App"},
	{"pi", "pi"},
	{"cursor", "Cursor"},
	{"trae_ide", "TRAE IDE"},
	{"opencode", "OpenCode"},
	{"manual:chatgpt", "ChatGPT"},
	{"manual:claude", "Claude"},
	{"manual:gemini", "Gemini"},
	{"manual:grok", "Grok"},
	{"manual:deepseek", "DeepSeek"},
}

func (source profileSource) canGenerate() bool {
	_, ok := commands[source.id]
	return ok
}

func findSource(id string) profileSource {
	for _, source := range sources {
		if source.id == id {
			return source
		}
	}
	return profileSource{}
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
	Store               ProfileStore
	Engine              engine.MemoryEngine
	DatasetID           string
	DatasetResolver     func(context.Context) (string, error)
	Prompt              string
	IdleThreshold       time.Duration
	Runner              Runner
	Discovery           agents.DiscoveryOptions
	FilterDetectedHosts bool
}

type protectedProfileDatasetEnsurer interface {
	EnsureProtectedProfileDataset(context.Context) (string, error)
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
	if cfg.DatasetResolver == nil && strings.TrimSpace(cfg.DatasetID) == "" {
		if ensurer, ok := cfg.Store.(protectedProfileDatasetEnsurer); ok {
			cfg.DatasetResolver = ensurer.EnsureProtectedProfileDataset
		}
	}
	cfg.DatasetID = cmp.Or(cfg.DatasetID, ProtectedDatasetName)
	cfg.Runner = cmp.Or(cfg.Runner, Runner(CLIRunner{Discovery: cfg.Discovery}))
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
	return status == "queued" || status == "waiting" || status == "activity" || status == "exited"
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
		a.ExitCode = cmp.Or(agent.ExitCode, a.ExitCode)
		a.FailureReason = agent.Reason
		extra["exit_code"], extra["failure_reason"] = a.ExitCode, a.FailureReason
		if detail := SanitizeFailureDetail(agent.Detail); detail != "" {
			extra["failure_detail"] = detail
		}
	}
	row.ExtraJSON = marshalJSON(extra)
	a.ExtraJSON = row.ExtraJSON
	if strings.TrimSpace(row.OperationID) != "" {
		if err := s.cfg.Store.UpsertUserProfileAttempt(ctx, a); err != nil {
			return err
		}
	}
	return s.cfg.Store.UpsertUserProfile(ctx, row)
}

var operationPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// begin reserves a source. A nil operation with no error means a successful replay.
func (s *Service) begin(ctx context.Context, source, id, method string) (*operation, error) {
	entry := findSource(sourceID(source, method))
	if entry.id == "" {
		return nil, domain.ErrNotFound
	}
	if method != "delete" {
		if id == "" {
			var random [16]byte
			rand.Read(random[:])
			id = fmt.Sprintf("profile:%x", random)
		}
		if !operationPattern.MatchString(id) {
			return nil, domain.ErrInvalidArgument
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, engine.ErrUnavailable
	}
	if method != "delete" {
		attempt, err := s.cfg.Store.GetUserProfileAttempt(ctx, id)
		switch {
		case err == nil && attempt.InstanceID != entry.id:
			return nil, domain.ErrConflict
		case err == nil:
			return nil, replayError(method, attempt.Method, attempt.Status, attempt.ErrorCode)
		case !errors.Is(err, domain.ErrNotFound):
			return nil, err
		}
	}
	switch {
	case s.active[entry.id] != nil:
		return nil, domain.ErrConflict
	case method == "agent" && !entry.canGenerate():
		return nil, ErrImportUnavailable
	case method == "delete":
		row, err := s.profile(ctx, source, entry.id)
		if err != nil {
			return nil, err
		}
		if s.active[row.InstanceID] != nil {
			return nil, domain.ErrConflict
		}
		row.Status = "saving"
		return s.track(row, nil, nil), nil
	}

	old, err := s.cfg.Store.GetUserProfile(ctx, entry.id)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	if old.OperationID == id {
		return nil, replayError(method, old.Method, old.Status, "")
	}
	row := domain.UserProfile{
		InstanceID: entry.id, Kind: sourceKind(entry.id), OperationID: id, Method: method, Status: "queued",
		StartedAt: timestamp(), Document: old.Document, Previous: old.Document, ContentHash: old.ContentHash,
	}
	if row.Previous.DataID == "" {
		row.Previous = old.Previous
	}
	if err := s.persist(ctx, row, nil); err != nil {
		return nil, err
	}
	if method == "agent" {
		ctx = context.WithoutCancel(ctx)
	}
	opCtx, cancel := context.WithCancel(ctx)
	return s.track(row, opCtx, cancel), nil
}

func replayError(method, storedMethod, status, code string) error {
	switch {
	case method != storedMethod:
		return domain.ErrConflict
	case method != "manual", status == "saved":
		return nil
	case code == ErrSaveUnconfirmed.Error(), status == "failed", status == "unknown":
		return ErrSaveUnconfirmed
	default:
		return domain.ErrConflict
	}
}

// Import starts an explicitly requested export and returns its operation ID.
func (s *Service) Import(ctx context.Context, source, opID string) (string, bool, error) {
	op, err := s.begin(ctx, source, opID, "agent")
	if op == nil {
		return opID, err == nil, err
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
	op, err := s.begin(ctx, source, opID, "manual")
	if op == nil {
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

type Progress struct {
	ExitCode       *int    `json:"exit_code,omitempty"`
	State          string  `json:"-"`
	LastActivityAt float64 `json:"last_activity_at,omitempty"`
	ElapsedSeconds float64 `json:"elapsed_seconds"`
	IdleSeconds    float64 `json:"idle_seconds"`
	ProcessState   string  `json:"process_state"`
}

type RunRequest struct {
	Source        string
	Prompt        string
	IdleThreshold time.Duration
}

// Runner reports progress synchronously during Run and stops when ctx is cancelled.
// Report callbacks must complete before Run returns.
type Runner interface {
	Run(ctx context.Context, req RunRequest, report func(Progress)) (string, error)
}

// track is called with mu held. Delete operations have no cancel function.
func (s *Service) track(row domain.UserProfile, ctx context.Context, cancel context.CancelFunc) *operation {
	op := &operation{row: row, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	s.active[row.InstanceID] = op
	return op
}

func (s *Service) finish(op *operation) {
	s.mu.Lock()
	delete(s.active, op.row.InstanceID)
	close(op.done)
	s.mu.Unlock()
}

func (s *Service) run(op *operation, body string) error {
	defer s.finish(op)
	defer op.cancel()
	ctx, stop := context.WithCancel(op.ctx)
	defer stop()
	persistCtx := context.WithoutCancel(ctx)
	var progressErr error
	var last Progress
	report := func(p Progress) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if op.ctx.Err() != nil || progressErr != nil || op.row.Status == "exited" {
			return
		}
		switch p.State {
		case "waiting", "activity":
			p.ProcessState = "running"
		case "exited":
			p.ProcessState = "exited"
		default:
			return
		}
		last = p
		op.row.ProgressJSON = marshalJSON(p)
		op.row.Status = p.State
		progressErr = s.persist(persistCtx, op.row, nil)
		if progressErr != nil {
			stop()
		}
	}

	var err error
	if op.row.Method == "agent" {
		body, err = s.export(ctx, op.row.InstanceID, report)
		if err = cmp.Or(progressErr, err); err == nil {
			last.State, last.ExitCode = "exited", new(0)
			report(last)
			err = cmp.Or(progressErr, validateBody(body))
		}
	}
	if err == nil && ctx.Err() == nil {
		if resolve := s.cfg.DatasetResolver; resolve == nil {
			op.row.DatasetID = s.cfg.DatasetID
		} else if op.row.DatasetID, err = resolve(ctx); err == nil && strings.TrimSpace(op.row.DatasetID) == "" {
			err = domain.ErrInvalidArgument
		}
	}

	s.mu.Lock()
	if op.ctx.Err() != nil {
		err = context.Canceled
	}
	switch {
	case err == nil:
		op.row.Status = "saving"
	case errors.Is(err, context.Canceled):
		op.row.Status = "cancelled"
	default:
		op.row.Status = "failed"
	}
	err = s.persistResult(persistCtx, op.row, err)
	s.mu.Unlock()
	if err != nil {
		return err
	}

	doc, digest, err := s.save(persistCtx, op.row, body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		op.row.Status, op.row.Document, op.row.ContentHash = "saved", doc, digest
	} else {
		op.row.Status = "failed"
	}
	return s.persistResult(persistCtx, op.row, err)
}

func (s *Service) persistResult(ctx context.Context, row domain.UserProfile, failure error) error {
	err := s.persist(ctx, row, failure)
	if failure != nil {
		return errors.Join(failure, err)
	}
	return err
}

func (s *Service) export(ctx context.Context, source string, report func(Progress)) (string, error) {
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.cfg.Runner.Run(ctx, RunRequest{Source: source, Prompt: s.cfg.Prompt, IdleThreshold: s.cfg.IdleThreshold}, report)
}
