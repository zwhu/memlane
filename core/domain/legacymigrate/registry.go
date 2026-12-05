package legacymigrate

import (
	"strings"

	"github.com/google/uuid"
)

func CanonicalUUID(raw string) string {
	return CatalogIdentityKey(strings.TrimSpace(raw))
}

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

const aclColumns = "target_kind,target_id,agent_id,access,capture,auto_process"

const projectColumns = `id, name, dataset_id, dataset_name, code_dataset_id, code_enabled, code_configured,
		auto_capture, auto_capture_version, auto_capture_updated_at, auto_capture_reason, auto_capture_actor, source, status, desired_revision, operation_id,
		import_acl, tool_graph_json, applied_json, extra_json`

const agentColumns = `id, kind, name, principal_id, key_file, control_token_file, default_access,
		host_profile, host_profile_fingerprint, capabilities_json, entrypoints_json, installation_json, archived, retired_at,
		extra_json`

const registryDefaultsColumns = `access, capture, auto_process, revision, service_namespace, runtime_catalog_imported, reserved_datasets_json,
		tool_graph_json, host_targets_json, extra_json`

const commonConfigColumns = `id, name, kind, dataset_id, dataset_name, code_enabled, status,
		desired_revision, operation_id, applied_json, extra_json`
