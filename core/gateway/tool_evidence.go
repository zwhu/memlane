package gateway

import (
	"net/http"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

type toolEvidenceSettingsView struct {
	GlobalEnabled bool   `json:"global_enabled"`
	Override      *bool  `json:"override"`
	Effective     bool   `json:"effective"`
	Source        string `json:"source"`
	ChangedAt     string `json:"changed_at,omitempty"`
}

func computeToolEvidenceSettings(defaultsJSON string, projectJSON *string) toolEvidenceSettingsView {
	defCfg := domain.ParseToolEvidenceConfig(defaultsJSON)
	globalEnabled := domain.ToolEvidenceEffective(defaultsJSON, "")
	view := toolEvidenceSettingsView{
		GlobalEnabled: globalEnabled,
		Effective:     globalEnabled,
		Source:        "global",
		ChangedAt:     defCfg.ChangedAt,
	}
	if projectJSON == nil {
		return view
	}
	projCfg := domain.ParseToolEvidenceConfig(*projectJSON)
	view.Override = projCfg.Enabled
	view.Effective = domain.ToolEvidenceEffective(defaultsJSON, *projectJSON)
	if projCfg.Enabled != nil {
		view.Source, view.ChangedAt = "project", projCfg.ChangedAt
	} else {
		view.ChangedAt = max(view.ChangedAt, projCfg.ChangedAt)
	}
	return view
}

func toolEvidenceNowUTC() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func (s *Server) updateToolEvidenceSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID := strings.TrimSpace(r.PathValue("id"))
	var in struct {
		ExpectedRevision *int  `json:"expected_revision"`
		Enabled          *bool `json:"enabled"`
	}
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	if projectID == "" && in.Enabled == nil {
		writeError(w, http.StatusBadRequest, "invalid_tool_evidence_enabled", "enabled must be a boolean")
		return
	}

	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	if writeDomainError(w, s.checkRegistryRevision(ctx, in.ExpectedRevision)) {
		return
	}
	if writeDomainError(w, s.store.UpdateToolEvidenceSettings(ctx, projectID, in.Enabled, toolEvidenceNowUTC())) {
		return
	}
	s.listProjects(w, r)
}
