package profiles

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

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

func (s *Service) finish(op *operation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, op.row.InstanceID)
	close(op.done)
}

var exportStates = map[string]string{"waiting": "running", "activity": "running", "exited": "exited"}

func (s *Service) run(base context.Context, op *operation, body string) error {
	source := op.row.InstanceID
	defer s.finish(op)
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	s.mu.Lock()
	op.cancel = cancel
	if op.cancelRequested {
		cancel()
	}
	s.mu.Unlock()

	persistCtx := context.WithoutCancel(base)
	var progressErr error
	var last Progress
	report := func(p Progress) {
		s.mu.Lock()
		defer s.mu.Unlock()
		processState := exportStates[p.State]
		if op.cancelRequested || progressErr != nil || op.row.Status == "exited" || processState == "" {
			return
		}
		p.ProcessState = processState
		last = p
		op.row.ProgressJSON = marshalJSON(p)
		op.row.Status = p.State
		progressErr = s.persist(persistCtx, op.row, nil)
		if progressErr != nil {
			cancel()
		}
	}

	var err error
	if op.row.Method == "agent" {
		body, err = s.export(ctx, source, report)
		if err = cmp.Or(progressErr, err); err == nil {
			last.State, last.ExitCode = "exited", new(0)
			report(last)
			err = cmp.Or(progressErr, validateBody(body))
		}
	}
	if err == nil && ctx.Err() == nil {
		op.row.DatasetID, err = s.dataset(ctx)
	}

	s.mu.Lock()
	if op.cancelRequested || base.Err() != nil {
		err = context.Canceled
	}
	status := "saving"
	switch {
	case errors.Is(err, context.Canceled):
		status = "cancelled"
	case err != nil:
		status = "failed"
	}
	err = s.transition(persistCtx, op, status, err)
	s.mu.Unlock()
	if err != nil {
		return err
	}

	doc, digest, err := s.save(persistCtx, op.row, body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		return s.transition(persistCtx, op, "failed", err)
	}
	op.row.Document, op.row.ContentHash = doc, digest
	return s.transition(persistCtx, op, "saved", nil)
}

func (s *Service) transition(ctx context.Context, op *operation, status string, failure error) error {
	op.row.Status = status
	err := s.persist(ctx, op.row, failure)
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

func (s *Service) dataset(ctx context.Context) (string, error) {
	if s.cfg.DatasetResolver == nil {
		return s.cfg.DatasetID, nil
	}
	id, err := s.cfg.DatasetResolver(ctx)
	if err == nil && strings.TrimSpace(id) == "" {
		err = domain.ErrInvalidArgument
	}
	return id, err
}
