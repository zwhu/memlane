package supervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"regexp"
	"time"

	"github.com/zwhu/memlane/kit/daemon"
)

var (
	ErrOwnerLocked              = daemon.ErrOwnerLocked
	ErrRecoveryRequired         = daemon.ErrRecoveryRequired
	ErrRecoveryRefused          = daemon.ErrRecoveryRefused
	ErrOwnerMismatch            = daemon.ErrOwnerMismatch
	ErrOwnerProcessChanged      = daemon.ErrOwnerProcessChanged
	ErrOwnerFingerprintMismatch = daemon.ErrOwnerFingerprintMismatch
	ErrOwnerBusy                = daemon.ErrOwnerBusy
	ErrUpgradeLocked            = daemon.ErrUpgradeLocked
)

type GenerationReference struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}

type OwnerRecord struct {
	PID                 int                  `json:"pid"`
	Started             string               `json:"started"`
	Phase               string               `json:"phase"`
	Config              string               `json:"config"`
	OfficialData        string               `json:"official_data"`
	ServiceURL          string               `json:"service_url,omitempty"`
	CompletionURL       string               `json:"completion_url,omitempty"`
	ProjectControlURL   string               `json:"project_control_url,omitempty"`
	ResourcesDir        string               `json:"resources_dir,omitempty"`
	ResourcesHash       string               `json:"resources_hash,omitempty"`
	RuntimeConfig       string               `json:"runtime_config,omitempty"`
	GenerationMode      string               `json:"generation_mode,omitempty"`
	GenerationReference *GenerationReference `json:"generation_reference,omitempty"`
	Children            []int                `json:"children"`
	ServiceChildren     map[string]int       `json:"service_children"`
}

type OwnerMetadata struct {
	ResourcesDir        string               `json:"resources_dir,omitempty"`
	ResourcesHash       string               `json:"resources_hash,omitempty"`
	RuntimeConfig       string               `json:"runtime_config,omitempty"`
	GenerationMode      string               `json:"generation_mode,omitempty"`
	GenerationReference *GenerationReference `json:"generation_reference,omitempty"`
}

func (meta OwnerMetadata) Encode() json.RawMessage {
	// All fields have fixed JSON-compatible types.
	raw, _ := json.Marshal(meta)
	return raw
}

func DecodeOwnerMetadata(raw json.RawMessage) (OwnerMetadata, error) {
	return decode[OwnerMetadata](raw)
}

func decode[T any](raw []byte) (record T, err error) {
	if len(raw) != 0 {
		err = json.Unmarshal(raw, &record)
	}
	return record, err
}

var ownerLocks = daemon.LockConfig{
	OwnerLockFilename: ".service-owner", OwnerReceiptFilename: ".memlane-dev-owner.json",
	UpgradeLockFilename: ".memlane-upgrade.lock", ActivationLockFilename: "first-install-activation.lock",
	Codec: OwnerCodec(),
}

func (r OwnerRecord) daemonRecord() daemon.OwnerRecord {
	meta, _ := json.Marshal(r)
	return daemon.OwnerRecord{PID: r.PID, Started: r.Started, Phase: r.Phase, ConfigPath: r.Config, StoreRoot: r.OfficialData,
		Endpoints: []string{r.ServiceURL, r.CompletionURL, r.ProjectControlURL}, Children: r.Children, Metadata: meta}
}

func OwnerCodec() daemon.ReceiptCodec {
	return daemon.ReceiptCodec{
		Marshal: func(r daemon.OwnerRecord) ([]byte, error) {
			record, err := fromDaemon(r)
			if err != nil {
				return nil, err
			}
			return json.Marshal(record)
		},
		Unmarshal: func(raw []byte) (daemon.OwnerRecord, error) {
			var record OwnerRecord
			err := json.Unmarshal(raw, &record)
			return record.daemonRecord(), err
		},
	}
}

func fromDaemon(r daemon.OwnerRecord) (OwnerRecord, error) {
	record, err := decode[OwnerRecord](r.Metadata)
	var endpoints [3]string
	copy(endpoints[:], r.Endpoints)
	record.PID, record.Started, record.Phase = r.PID, r.Started, r.Phase
	record.Config, record.OfficialData, record.Children = r.ConfigPath, r.StoreRoot, r.Children
	record.ServiceURL, record.CompletionURL, record.ProjectControlURL = endpoints[0], endpoints[1], endpoints[2]
	if record.ServiceChildren == nil {
		record.ServiceChildren = map[string]int{}
		if len(r.Children) == 1 {
			record.ServiceChildren["launcher"] = r.Children[0]
		}
	}
	return record, err
}

func FirstInstallLockConfig() daemon.LockConfig { return ownerLocks }

type OwnerLock struct{ *daemon.OwnerLock }
type (
	UpgradeLock            = daemon.UpgradeLock
	ProcessInfo            = daemon.ProcessInfo
	RecoverResult          = daemon.RecoverResult
	RecoverOptions         = daemon.RecoverOptions
	StopOwnerOptions       = daemon.StopOwnerOptions
	SupervisorSnapshot     = daemon.SupervisorSnapshot
	Supervisor             = daemon.Supervisor
	ServiceState           = daemon.ServiceState
	ServiceSpec            = daemon.ServiceSpec
	ManagedProcess         = daemon.ManagedProcess
	HTTPStatusError        = daemon.HTTPStatusError
	ExitedBeforeReadyError = daemon.ExitedBeforeReadyError
	ServiceStatus          = daemon.ServiceStatus
)
type OwnerInspection struct {
	StoreRoot          string
	Locked, HasReceipt bool
	Record             OwnerRecord
	ReceiptErr         error
}

func (l *OwnerLock) WriteRecord(r OwnerRecord) error {
	return l.OwnerLock.WriteRecord(r.daemonRecord())
}
func AcquireOwner(root string) (*OwnerLock, error) {
	lock, err := ownerLocks.AcquireOwner(root)
	if err != nil {
		return nil, err
	}
	return &OwnerLock{lock}, nil
}
func OwnerFingerprint(r OwnerRecord) string { return daemon.OwnerFingerprint(r.daemonRecord()) }

func ReadOwnerRecord(root string) (OwnerRecord, []byte, error) {
	rec, raw, err := ownerLocks.ReadOwnerRecord(root)
	record, codecErr := fromDaemon(rec)
	return record, raw, cmp.Or(err, codecErr)
}

func InspectOwnerReadOnly(root string) (OwnerInspection, error) {
	in, err := ownerLocks.InspectOwnerReadOnly(root)
	record, codecErr := fromDaemon(in.Record)
	return OwnerInspection{in.StoreRoot, in.Locked, in.HasReceipt, record, cmp.Or(in.ReceiptErr, codecErr)}, err
}

func VerifyOwnerRecord(ctx context.Context, root, path string) (OwnerRecord, error) {
	rec, err := ownerLocks.VerifyOwnerRecord(ctx, root, path)
	record, codecErr := fromDaemon(rec)
	return record, cmp.Or(err, codecErr)
}

func RecoverStaleOwner(ctx context.Context, opts RecoverOptions) (RecoverResult, error) {
	opts.LockConfig = ownerLocks
	return daemon.RecoverStaleOwner(ctx, opts)
}
func StopVerifiedOwnerBound(ctx context.Context, opts StopOwnerOptions, pid int, start string) error {
	opts.LockConfig = ownerLocks
	return daemon.StopVerifiedOwnerBound(ctx, opts, pid, start)
}

type Config struct {
	StoreRoot, ConfigPath, PhaseOnReady                        string
	ServiceURL, CompletionURL, ControlURL                      string
	ResourcesDir, ResourcesHash, RuntimeConfig, GenerationMode string
	GenerationReference                                        *GenerationReference
	LogDir                                                     string
	LogLimitBytes                                              int64
	MonitorInterval, ReadyPollInterval, HealthTimeout          time.Duration
	ExternalOwner, KeepOnTimeout                               bool
}

func New(cfg Config) *Supervisor {
	return daemon.New(daemon.Config{
		OwnerSessionConfig: daemon.OwnerSessionConfig{
			StoreRoot: cfg.StoreRoot, ConfigPath: cfg.ConfigPath, PhaseOnReady: cfg.PhaseOnReady,
			Endpoints: []string{cfg.ServiceURL, cfg.CompletionURL, cfg.ControlURL}, LockConfig: ownerLocks,
			OwnerMetadata: (OwnerMetadata{cfg.ResourcesDir, cfg.ResourcesHash, cfg.RuntimeConfig, cfg.GenerationMode, cfg.GenerationReference}).Encode(),
			LogRedactor:   serviceLogRedactor, LogDir: cfg.LogDir, LogLimitBytes: cfg.LogLimitBytes, MonitorInterval: cfg.MonitorInterval,
		},
		ReadyPollInterval: cfg.ReadyPollInterval, HealthTimeout: cfg.HealthTimeout,
		ExternalOwner: cfg.ExternalOwner, KeepOnTimeout: cfg.KeepOnTimeout,
	})
}

const (
	DefaultLogLimitBytes = daemon.DefaultLogLimitBytes
	StatePending         = daemon.StatePending
	StateStarting        = daemon.StateStarting
	StateReady           = daemon.StateReady
	StateDegraded        = daemon.StateDegraded
	StateStopped         = daemon.StateStopped
	StateExited          = daemon.StateExited
)

var serviceLogRedactor = daemon.NewLogRedactor(daemon.RedactPattern{
	Pattern: regexp.MustCompile(`(?i)(X-Memlane-Management[ \t]*:[ \t]*)\S+`), Replacement: "${1}[REDACTED]",
})
var (
	AcquireUpgradeLock  = ownerLocks.AcquireUpgradeLock
	StopVerifiedOwner   = ownerLocks.StopVerifiedOwner
	InspectOwner        = InspectOwnerReadOnly
	ProcessStartTime    = daemon.ProcessStartTime
	ValidateLoopbackURL = daemon.ValidateLoopbackURL
	LoopbackGetJSON     = daemon.LoopbackGetJSON
	WaitReady           = daemon.WaitReady
	OpenPrivateLog      = daemon.OpenPrivateLog
	RedactLogLine       = serviceLogRedactor.RedactLine
	TrimServiceLog      = serviceLogRedactor.TrimServiceLog
	ReadLogTail         = serviceLogRedactor.ReadLogTail
)
