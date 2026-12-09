package domain

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/wire"
)

type AccessLevel = wire.AccessLevel

const (
	AccessNone     = wire.AccessNone
	AccessRead     = wire.AccessRead
	AccessMaintain = wire.AccessMaintain
)

func ValidateAccessLevel(access AccessLevel) error {
	switch access {
	case AccessNone, AccessRead, AccessMaintain:
		return nil
	}
	return fmt.Errorf("invalid access level: %w", ErrInvalidArgument)
}

func IsProtectedProject(name, datasetName string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "ml-user-profiles") ||
		strings.EqualFold(strings.TrimSpace(datasetName), "ml-user-profiles")
}

func isProtectedProject(p Project) bool {
	return IsProtectedProject(p.Name, p.DatasetName) || IsProtectedProject(p.ID, p.DatasetID)
}

type Project struct {
	ID, Name, DatasetID, DatasetName, CodeDatasetID string
	CodeEnabled, CodeConfigured, AutoCapture        bool
	AutoCaptureVersion                              int
	AutoCaptureUpdatedAt, Source, Status            string
	DesiredRevision                                 int
	OperationID                                     string
	ImportACL                                       bool
	ToolEvidenceJSON, AppliedJSON, ExtraJSON        string
	Aliases                                         []string

	AutoCaptureReason, AutoCaptureActor string
}

type Agent struct {
	ID, Kind, Name, PrincipalID, KeyFile, ControlTokenFile                                   string
	DefaultAccess                                                                            AccessLevel
	HostProfile, HostProfileFingerprint, CapabilitiesJSON, EntrypointsJSON, InstallationJSON string
	Archived                                                                                 bool
	RetiredAt, ExtraJSON                                                                     string
}

type ACLOverride struct {
	TargetKind, TargetID, AgentID string
	Access                        *AccessLevel
	Capture, AutoProcess          *bool
}

type RegistryDefaults struct {
	Access                                                          AccessLevel
	Capture, AutoProcess                                            bool
	Revision                                                        int
	ServiceNamespace                                                string
	RuntimeCatalogImported                                          bool
	ReservedDatasetsJSON, ToolEvidenceJSON, HostTargetsJSON, ExtraJSON string
}

const (
	DefaultCommonID         = "memlane-common"
	DefaultCommonName       = "通用记忆"
	DefaultCommonDatasetID  = "common"
	DefaultProfileID        = "ml-user-profiles"
	DefaultProfileName      = "ml-user-profiles"
	DefaultProfileDatasetID = "ml-user-profiles"
)

type CommonConfig struct {
	ID, Name, Kind, DatasetID, DatasetName string
	CodeEnabled                            bool
	Status                                 string
	DesiredRevision                        int
	OperationID, AppliedJSON, ExtraJSON    string
}

// DefaultCommonConfig returns the canonical native single-store common
// knowledge dataset binding. Its DatasetID matches the native engine's reserved
// common dataset so documents ingested there are stored as kind='common'.
func DefaultCommonConfig() CommonConfig {
	return CommonConfig{
		ID:          DefaultCommonID,
		Name:        DefaultCommonName,
		Kind:        "common",
		DatasetID:   DefaultCommonDatasetID,
		DatasetName: DefaultCommonName,
	}
}

type SessionBinding struct {
	SessionKey, ProjectID string
	UpdatedAt             float64
}

type EffectiveACL struct {
	Access               AccessLevel
	Capture, AutoProcess bool
	Permissions          []string
	CanCapture           bool
	CaptureScope         string
	ProjectAutoCapture   bool
	AutoCaptureVersion   int
	AutoCaptureUpdatedAt string
	CanAutoProcess       bool

	AutoCaptureReason, AutoCaptureActor string
}

func SessionIDForBindingKey(key string) string {
	var tuple []string
	if json.Unmarshal([]byte(key), &tuple) == nil && len(tuple) == 2 {
		return tuple[1]
	}
	return key
}
func CanonicalUUID(raw string) string {
	return CatalogIdentityKey(strings.TrimSpace(raw))
}

// CatalogIdentityKey equates valid UUID spellings and preserves every other identifier exactly.
func CatalogIdentityKey(raw string) string {
	if id, err := parseIdentityUUID(raw); err == nil {
		return id.String()
	}
	return raw
}

func parseIdentityUUID(raw string) (uuid.UUID, error) {
	value := strings.TrimSpace(raw)
	// uuid.Parse accepts any outer characters for 38-byte input.
	if len(value) == 38 && (value[0] != '{' || value[37] != '}') {
		return uuid.Nil, ErrInvalidArgument
	}
	return uuid.Parse(value)
}
