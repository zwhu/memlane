package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type OwnerSessionConfig struct {
	StoreRoot, ConfigPath, PhaseOnReady string
	Endpoints                           []string
	OwnerMetadata                       json.RawMessage
	LogDir                              string
	LogLimitBytes                       int64
	LogRedactor                         *LogRedactor
	MonitorInterval                     time.Duration
}

// ServiceStatus is the gateway monitor wire format.
type ServiceStatus struct {
	Role      string       `json:"role"`
	PID       int          `json:"pid"`
	State     ServiceState `json:"state"`
	StartedAt time.Time    `json:"started_at"`
	ExitedAt  *time.Time   `json:"exited_at,omitempty"`
	ExitCode  *int         `json:"exit_code,omitempty"`
	Signal    string       `json:"signal,omitempty"`
	TailLines []string     `json:"tail_lines,omitempty"`
	LastError string       `json:"last_error,omitempty"`
}

type OwnerSnapshot struct {
	State    ServiceState `json:"state"`
	OwnerPID int          `json:"owner_pid"`
	Phase    string       `json:"phase"`
}

type OwnerSession struct {
	mu     sync.Mutex
	lock   *OwnerLock
	record OwnerRecord
	phase  string
	state  ServiceState
	cancel context.CancelFunc
	done   <-chan struct{}
}

func AcquireOwnerSession(ctx context.Context, cfg OwnerSessionConfig) (*OwnerSession, error) {
	for _, endpoint := range cfg.Endpoints {
		if _, err := ValidateLoopbackURL(endpoint); err != nil {
			return nil, err
		}
	}
	path, err := canonicalPath(cfg.ConfigPath, true)
	if err != nil {
		return nil, err
	}
	started, err := ProcessStartTime(ctx, os.Getpid())
	if err != nil {
		return nil, err
	}
	lock, err := AcquireOwner(cfg.StoreRoot)
	if err != nil {
		return nil, err
	}
	rec := OwnerRecord{PID: os.Getpid(), Started: started, Phase: "starting", ConfigPath: path, StoreRoot: lock.StoreRoot(),
		Endpoints: slices.Clone(cfg.Endpoints), Metadata: slices.Clone(cfg.OwnerMetadata)}
	if err := lock.WriteRecord(rec); err != nil {
		return nil, errors.Join(err, lock.Release())
	}
	logCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go watchLogs(logCtx, done, cfg)
	return &OwnerSession{
		lock: lock, record: rec, phase: cmp.Or(cfg.PhaseOnReady, "ready"),
		state: StateStarting, cancel: cancel, done: done,
	}, nil
}

func (s *OwnerSession) MarkReady() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.record
	rec.Phase = s.phase
	if err := s.lock.WriteRecord(rec); err != nil {
		return err
	}
	s.record, s.state = rec, StateReady
	return nil
}

func (s *OwnerSession) Snapshot() OwnerSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return OwnerSnapshot{State: s.state, Phase: s.record.Phase, OwnerPID: s.record.PID}
}

func (s *OwnerSession) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == StateStopped {
		return nil
	}
	s.cancel()
	<-s.done
	s.record, s.state = OwnerRecord{}, StateStopped
	return errors.Join(s.lock.RemoveRecord(), s.lock.Release())
}

func watchLogs(ctx context.Context, done chan<- struct{}, cfg OwnerSessionConfig) {
	defer close(done)
	dirs := slices.Compact([]string{filepath.Clean(cfg.LogDir), filepath.Join(cfg.StoreRoot, "logs")})
	ticker := time.NewTicker(positiveOr(cfg.MonitorInterval, time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, dir := range dirs {
				if filepath.IsAbs(dir) {
					_ = cfg.LogRedactor.TrimServiceLogDir(dir, cfg.LogLimitBytes)
				}
			}
		}
	}
}
