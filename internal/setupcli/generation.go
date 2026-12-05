package setupcli

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

var generationID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var generationModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/ +@-]{0,127}$`)

type generationChoice struct {
	ID       string `json:"id"`
	Revision int    `json:"revision,omitempty"`
	Model    string `json:"model,omitempty"`
	Cost     string `json:"cost"`
}

type generationSnapshot struct {
	State struct {
		ActiveID       string `json:"active_profile_id"`
		ActiveRevision int64  `json:"active_revision"`
		Revision       int64  `json:"revision"`
		NextID         string `json:"next_profile_id"`
		NextRevision   int64  `json:"next_revision"`
	} `json:"state"`
	Bridges  map[string]domain.GenerationProfile `json:"agent_bridges"`
	Profiles []domain.GenerationProfile          `json:"profiles"`
}

func (s *session) readGeneration(client *controlplane.Client) (generationSnapshot, bool) {
	var snapshot generationSnapshot
	if !s.controlOK(client.Request(s.ctx, "GET", "/api/generation/snapshot", nil, &snapshot)) {
		return snapshot, false
	}
	g := &s.Generation
	g.Active, g.BridgeOptions, g.SavedProfiles = nil, nil, nil
	g.AvailableBridges = []string{}
	if id := snapshot.State.ActiveID; snapshot.State.ActiveRevision > 0 {
		g.Active = &generationReference{matchingValue(id, generationID.MatchString(id) && SanitizeString(id, "") == id), snapshot.State.ActiveRevision}
	}
	for kind, bridge := range snapshot.Bridges {
		if isProcessingCLI(kind) && bridge.Model != "" {
			g.AvailableBridges = append(g.AvailableBridges, kind)
		}
	}
	slices.Sort(g.AvailableBridges)
	for _, kind := range g.AvailableBridges {
		g.BridgeOptions = append(g.BridgeOptions, generationOption(kind, snapshot.Bridges[kind]))
	}
	latest := map[string]domain.GenerationProfile{}
	for _, p := range snapshot.Profiles {
		if !p.Removed && generationID.MatchString(p.ProfileID) && SanitizeString(p.ProfileID, "") == p.ProfileID && p.Revision > latest[p.ProfileID].Revision {
			latest[p.ProfileID] = p
		}
	}
	for id, p := range latest {
		g.SavedProfiles = append(g.SavedProfiles, generationOption(id, p))
	}
	slices.SortFunc(g.SavedProfiles, func(a, b generationChoice) int { return strings.Compare(a.ID, b.ID) })
	return snapshot, true
}

func generationOption(id string, p domain.GenerationProfile) generationChoice {
	cost := "按所选服务的 API 规则计费"
	switch {
	case p.Provider == "ollama" || p.BridgeProvider == "ollama":
		cost = "使用本机算力"
	case p.Mode == "agent_bridge":
		cost = "沿用 Agent 当前账号的额度或计费方式"
	}
	return generationChoice{id, p.Revision, matchingValue(p.Model, generationModel.MatchString(p.Model) && SanitizeString(p.Model, "") == p.Model), cost}
}

func (s *session) configureGeneration() {
	ctx, cancel := context.WithTimeout(s.ctx, 8*time.Minute)
	defer cancel()
	s.ctx = ctx
	id, kind := s.get("saved-profile"), s.get("bridge")
	if kind != "" {
		id = "agent-" + kind
	}
	if s.applying() && s.firstInstall() {
		pending, err := bootstrap.PendingFirstActivation(s.configPath)
		if s.reject(err != nil, ExitNeedsReview, "generation_activation_unconfirmed") {
			return
		}
		if pending != nil {
			if !s.reject(pending.Reference.ID != id, ExitNeedsReview, "generation_first_activation_pending") {
				s.activateFirst(pending.Reference, pending.Digest, pending.Revision)
			}
			return
		}
	}
	client := s.requireClient()
	if client == nil {
		return
	}
	snapshot, ok := s.readGeneration(client)
	if !ok {
		return
	}
	s.Generation.InitializationComplete, _ = bootstrap.FirstInitializationComplete(s.configPath)
	if !s.applying() {
		s.addHumanSteps("新增直连 API 配置或录入凭据请在 Memlane 的「记忆提炼」设置中操作。")
		return
	}
	var target domain.GenerationProfile
	for _, p := range snapshot.Profiles {
		if p.ProfileID == id && !p.Removed && p.Revision > target.Revision {
			target = p
		}
	}
	if kind != "" {
		bridge := snapshot.Bridges[kind]
		if s.reject(!isProcessingCLI(kind) || bridge.Model == "", ExitActionRequired, "generation_bridge_unavailable") {
			return
		}
		if target.Mode != "agent_bridge" || target.Model != bridge.Model || target.BridgeKind != kind || target.BridgeProvider != bridge.BridgeProvider || target.AgentModelMode != "" {
			bridge.ProfileID = id
			if !s.controlOK(client.Request(ctx, "POST", "/api/generation/profiles", map[string]any{"profile": bridge, "expected_revision": snapshot.State.Revision}, &target)) {
				return
			}
		}
	}
	if s.reject(!generationID.MatchString(id) || target.ProfileID != id || target.Revision <= 0 || SafeHash(target.Digest, false) == "", ExitActionRequired, "generation_profile_unavailable") {
		return
	}
	ref := bootstrap.FirstGenerationReference{ID: id, Revision: int64(target.Revision)}
	if !s.config.First.Setup && snapshot.State.ActiveID == id && snapshot.State.ActiveRevision == ref.Revision {
		return
	}
	selection := map[string]any{"profile_id": id, "revision": ref.Revision}
	var check struct {
		engine.ProbeResult
		OperationID string `json:"operation_id"`
	}
	probeClient := *client
	probeClient.Config.Timeout = 7 * time.Minute
	if !s.controlOK(probeClient.Request(ctx, "POST", "/api/generation/validate", selection, &check)) ||
		s.reject(check.Status != "passed" || !check.PlainPassed || !check.SchemaPassed || !check.QualityPassed, ExitActionRequired, "generation_validation_failed") {
		return
	}
	s.OperationID = SafeOperationID(check.OperationID)
	s.Artifacts.OperationID = s.OperationID
	current, ok := s.readGeneration(client)
	if !ok || s.reject(current.State.ActiveID != snapshot.State.ActiveID || current.State.ActiveRevision != snapshot.State.ActiveRevision ||
		!slices.ContainsFunc(current.Profiles, func(p domain.GenerationProfile) bool {
			return p.ProfileID == id && !p.Removed && p.Revision == target.Revision && p.Digest == target.Digest
		}) || slices.ContainsFunc(current.Profiles, func(p domain.GenerationProfile) bool {
		return p.ProfileID == id && !p.Removed && p.Revision > target.Revision
	}), ExitNeedsReview, "generation_selection_changed") {
		return
	}
	if s.config.First.Setup {
		next := map[string]any{"profile": ref, "expected_revision": current.State.Revision, "operation_id": controlplane.NewCLIOperationID()}
		if s.controlOK(client.Request(ctx, "PUT", "/api/generation/next", next, nil)) {
			if current, ok = s.readGeneration(client); ok &&
				!s.reject(current.State.NextID != id || current.State.NextRevision != ref.Revision, ExitNeedsReview, "generation_next_unconfirmed") {
				s.activateFirst(ref, target.Digest, current.State.Revision)
			}
		}
		return
	}
	selection["expected_revision"] = current.State.Revision
	var receipt struct {
		Applied bool `json:"active_committed"`
	}
	if s.controlOK(client.Request(ctx, "POST", "/api/generation/activate", selection, &receipt)) &&
		!s.reject(!receipt.Applied, ExitNeedsReview, "generation_activation_unconfirmed") {
		if current, ok := s.readGeneration(client); ok {
			s.reject(current.State.ActiveID != id || current.State.ActiveRevision != ref.Revision, ExitNeedsReview, "generation_activation_unconfirmed")
		}
	}
}

func (s *session) activateFirst(ref bootstrap.FirstGenerationReference, digest string, revision int64) {
	prepared, err := bootstrap.OpenLocalRuntime(s.configPath, s.Executable)
	if s.reject(err != nil, ExitNeedsReview, "generation_runtime_unavailable") {
		return
	}
	if err := bootstrap.ActivateFirstRuntime(s.ctx, prepared, ref, digest, revision); err != nil {
		if errors.Is(err, bootstrap.ErrFirstActivationRejected) {
			s.Block(ExitActionRequired, "generation_activation_rejected")
		} else {
			s.Block(ExitNeedsReview, "generation_activation_unconfirmed")
		}
		return
	}
	complete, err := bootstrap.FirstInitializationComplete(s.configPath)
	if s.reject(err != nil || !complete, ExitNeedsReview, "generation_activation_unconfirmed") || !s.loadPaths() {
		return
	}
	s.Generation.InitializationComplete = true
	client := s.requireClient()
	if client == nil {
		return
	}
	current, ok := s.readGeneration(client)
	if !ok || s.reject(current.State.ActiveID != ref.ID || current.State.ActiveRevision != ref.Revision, ExitNeedsReview, "generation_activation_unconfirmed") {
		return
	}
	s.reject(bootstrap.ClearFirstSetupDeferred(s.configPath) != nil, ExitNeedsReview, "generation_deferred_receipt_cleanup_failed")
}
