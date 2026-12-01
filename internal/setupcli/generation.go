package setupcli

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

var (
	generationProfileID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	generationModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/ +@-]{0,127}$`)
)

type generationChoice struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision,omitempty"`
	Model    string `json:"model,omitempty"`
	Cost     string `json:"cost"`
}

func (s *session) configureGeneration() {
	ctx, cancel := context.WithTimeout(s.ctx, 8*time.Minute)
	defer cancel()
	configurator := generationConfigurator{session: s, ctx: ctx}
	if s.has("apply") && s.config.First != nil {
		pending, err := bootstrap.PendingFirstActivation(s.configPath)
		if err != nil {
			s.block(ExitNeedsReview, "generation_activation_unconfirmed")
			return
		}
		if pending != nil {
			configurator.resumeFirstActivation(*pending)
			return
		}
	}
	configurator.client = s.requireClient()
	if configurator.client == nil {
		return
	}
	if !configurator.read() {
		return
	}
	if s.config.First != nil {
		if complete, err := bootstrap.FirstInitializationComplete(s.configPath); err == nil {
			s.Generation.InitializationComplete = complete
		}
	}
	if !s.has("apply") {
		s.HumanSteps = append(s.HumanSteps, "新增直连 API 配置或录入凭据请在 Memlane 的「记忆提炼」设置中操作。")
		return
	}
	configurator.originalActive = configurator.directory.Active
	ref, ok := configurator.target()
	if !ok {
		return
	}
	row, ok := configurator.row(ref)
	if !ok || safeHash(row.Digest, false) == "" {
		s.block(ExitNeedsReview, "generation_profile_unconfirmed")
		return
	}
	initial := s.config.First != nil && s.config.First.Setup
	if !initial && configurator.reconcileHandoffs(ref, row.Digest) {
		return
	}
	if configurator.isActive(ref) {
		if s.Generation.InitializationComplete {
			if err := bootstrap.ClearFirstSetupDeferred(s.configPath); err != nil {
				s.block(ExitNeedsReview, "generation_deferred_receipt_cleanup_failed")
			}
		}
		return
	}
	if !configurator.selectionStillCurrent(ref) {
		return
	}
	alreadyValidated := false
	if initial {
		pendingNext, ok := configurator.pendingOperation("next", ref)
		if !ok {
			return
		}
		matchingNext := configurator.directory.Next != nil && *configurator.directory.Next == ref
		alreadyValidated = (matchingNext || pendingNext != "") && configurator.confirmValidation(ref, row)
		if pendingNext != "" && !alreadyValidated {
			s.block(ExitNeedsReview, "generation_validation_superseded")
			return
		}
	}
	if !alreadyValidated && !configurator.validate(ref, row.Digest) {
		return
	}
	if !configurator.selectionStillCurrent(ref) {
		return
	}
	if initial {
		configurator.activateFirst(ref, row.Digest)
	} else {
		configurator.activate(ref, row.Digest)
	}
}

type generationConfigurator struct {
	*session
	client         *controlplane.Client
	ctx            context.Context
	directory      controlplane.GenerationDirectory
	originalActive *controlplane.GenerationRef
}

func (g *generationConfigurator) read() bool {
	directory, err := g.client.GenerationState(g.ctx)
	if err != nil {
		g.block(ExitNeedsReview, "generation_directory_unavailable")
		return false
	}
	g.directory = directory
	g.Generation.Active = nil
	if directory.Active != nil {
		g.Generation.Active = &generationReference{ID: safeGenerationID(directory.Active.ID), Revision: directory.Active.Revision}
	}
	g.Generation.AvailableBridges = []string{}
	g.Generation.BridgeOptions = []generationChoice{}
	g.Generation.SavedProfiles = []generationChoice{}
	for kind, bridge := range directory.AgentBridges {
		if isAgent(kind) && bridge.Model != "" {
			g.Generation.AvailableBridges = append(g.Generation.AvailableBridges, kind)
			g.Generation.BridgeOptions = append(g.Generation.BridgeOptions, g.choice(kind, 0, bridge))
		}
	}
	for id := range directory.Profiles {
		if safeGenerationID(id) != "" {
			row, ok := latestGenerationProfile(directory.Profiles[id])
			if ok {
				g.Generation.SavedProfiles = append(g.Generation.SavedProfiles, g.choice(id, row.Revision, row.Profile))
			}
		}
	}
	slices.Sort(g.Generation.AvailableBridges)
	for _, choices := range [][]generationChoice{g.Generation.SavedProfiles, g.Generation.BridgeOptions} {
		slices.SortFunc(choices, func(a, b generationChoice) int { return strings.Compare(a.ID, b.ID) })
	}
	return true
}

func safeGenerationID(value string) string {
	if generationProfileID.MatchString(value) {
		return value
	}
	return ""
}

func (g *generationConfigurator) choice(id string, revision int64, profile controlplane.GenerationProfile) generationChoice {
	cost := "按所选服务的 API 规则计费"
	switch {
	case profile.Provider == "ollama" || profile.BridgeProvider == "ollama":
		cost = "使用本机算力"
	case profile.Mode == "agent_bridge":
		cost = "沿用 Agent 当前账号的额度或计费方式"
	}
	model := SanitizeString(profile.Model, g.HomeDir)
	if !generationModelName.MatchString(model) || strings.Contains(model, "://") {
		model = ""
	}
	return generationChoice{ID: id, Revision: revision, Model: model, Cost: cost}
}

func latestGenerationProfile(rows []controlplane.GenerationRow) (controlplane.GenerationRow, bool) {
	var latest controlplane.GenerationRow
	for _, row := range rows {
		if row.Revision > latest.Revision {
			latest = row
		}
	}
	return latest, latest.Revision > 0
}

func (g *generationConfigurator) row(ref controlplane.GenerationRef) (controlplane.GenerationRow, bool) {
	for _, row := range g.directory.Profiles[ref.ID] {
		if row.Revision == ref.Revision {
			return row, true
		}
	}
	return controlplane.GenerationRow{}, false
}

func (g *generationConfigurator) isActive(ref controlplane.GenerationRef) bool {
	return g.directory.Active != nil && *g.directory.Active == ref
}

func (g *generationConfigurator) target() (controlplane.GenerationRef, bool) {
	if id := g.get("saved-profile"); id != "" {
		row, ok := latestGenerationProfile(g.directory.Profiles[id])
		if !ok || safeGenerationID(id) == "" {
			g.block(ExitActionRequired, "generation_saved_profile_unavailable")
			return controlplane.GenerationRef{}, false
		}
		return controlplane.GenerationRef{ID: id, Revision: row.Revision}, true
	}

	kind := g.get("bridge")
	profile, found := g.directory.AgentBridges[kind]
	if !isAgent(kind) || !found || profile.Model == "" {
		g.block(ExitActionRequired, "generation_bridge_unavailable")
		return controlplane.GenerationRef{}, false
	}
	id := "agent-" + kind
	if active := g.directory.Active; active != nil {
		if row, ok := g.row(*active); ok && sameAgentDefault(row.Profile, profile, kind) {
			return *active, g.reconcileSelection("save", *active, row.Digest)
		}
	}
	ref := controlplane.GenerationRef{ID: id}
	if row, ok := latestGenerationProfile(g.directory.Profiles[id]); ok && sameAgentDefault(row.Profile, profile, kind) {
		ref.Revision = row.Revision
		return ref, g.reconcileSelection("save", ref, row.Digest)
	}
	if !g.activeUnchanged() {
		g.block(ExitNeedsReview, "generation_active_changed")
		return controlplane.GenerationRef{}, false
	}
	payload := map[string]any{"profile": controlplane.GenerationProfile{
		Mode: "agent_bridge", BridgeKind: kind, Model: profile.Model, BridgeProvider: profile.BridgeProvider,
	}}
	var receipt struct {
		Result struct {
			controlplane.GenerationRef
			Digest string `json:"digest"`
		} `json:"result"`
	}
	pending, ok := g.unregisteredSelection("save", ref)
	if !ok {
		return controlplane.GenerationRef{}, false
	}
	op, ok := g.mutate("save", pending, http.MethodPut, "/v1/generation/profiles/"+url.PathEscape(id), ref, payload, &receipt)
	if !ok || !g.read() {
		return controlplane.GenerationRef{}, false
	}
	ref = receipt.Result.GenerationRef
	row, exists := g.row(ref)
	if ref.ID != id || !exists || row.Digest == "" || row.Digest != receipt.Result.Digest {
		g.block(ExitNeedsReview, "generation_save_receipt_unconfirmed")
		return controlplane.GenerationRef{}, false
	}
	return ref, g.finish(op)
}

func sameAgentDefault(saved, available controlplane.GenerationProfile, kind string) bool {
	return saved.Mode == "agent_bridge" && saved.BridgeKind == kind && saved.AgentModelMode == "" && saved.BridgeProvider == available.BridgeProvider &&
		saved.Model == available.Model
}

func (g *generationConfigurator) activeUnchanged() bool {
	current := g.directory.Active
	if current == nil || g.originalActive == nil {
		return current == g.originalActive
	}
	return *current == *g.originalActive
}

func (g *generationConfigurator) selectionStillCurrent(ref controlplane.GenerationRef) bool {
	latest, ok := latestGenerationProfile(g.directory.Profiles[ref.ID])
	if !ok || latest.Revision != ref.Revision || !g.activeUnchanged() {
		g.block(ExitNeedsReview, "generation_selection_changed")
		return false
	}
	return true
}

func (g *generationConfigurator) confirmValidation(ref controlplane.GenerationRef, row controlplane.GenerationRow) bool {
	var mostRecent controlplane.GenerationValidation
	for _, validation := range g.directory.Validations {
		if validation.Reference != nil && *validation.Reference == ref && validation.Digest == row.Digest &&
			validation.RegisteredRevision > mostRecent.RegisteredRevision {
			mostRecent = validation
		}
	}
	if actual, found := g.directory.AgentDefaults[row.Profile.BridgeKind]; found &&
		row.Profile.Mode == "agent_bridge" && row.Profile.AgentModelMode == "" &&
		(mostRecent.AgentDefaults == nil || *mostRecent.AgentDefaults != actual) {
		return false
	}
	return mostRecent.Status == "passed" && mostRecent.Plain && mostRecent.Schema && mostRecent.Quality
}

func (g *generationConfigurator) mutate(kind, op, method, path string, ref controlplane.GenerationRef, payload map[string]any, result any) (string, bool) {
	newOperation := op == ""
	if newOperation {
		op = controlplane.NewCLIOperationID()
		if _, err := controlplane.RecordUIOperation(g.opsDir, controlplane.UIOperation{
			Operation: op, Kind: kind, Profile: ref.ID, Revision: ref.Revision,
		}); err != nil {
			g.block(ExitNeedsReview, "generation_operation_record_failed")
			return "", false
		}
	}
	g.operation(op)
	payload["operation_id"], payload["expected_revision"] = op, g.directory.Revision
	err := g.client.Request(g.ctx, method, path, payload, result)
	if err != nil {
		var rejected *controlplane.ControlError
		if newOperation && errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 &&
			rejected.Phase != "post_mutation" && rejected.Code != "operation_id_conflict" {
			g.finish(op)
			g.block(ExitActionRequired, "generation_operation_rejected")
		} else {
			g.block(ExitNeedsReview, "generation_operation_unconfirmed")
		}
	}
	return op, err == nil
}

func (g *generationConfigurator) finish(op string) bool {
	if err := controlplane.FinishUIOperation(g.opsDir, op); err != nil {
		g.block(ExitNeedsReview, "generation_operation_cleanup_failed")
		return false
	}
	return true
}

func (g *generationConfigurator) validate(ref controlplane.GenerationRef, digest string) bool {
	pending, ok := g.pendingOperation("validations", ref)
	if !ok {
		return false
	}
	if pending != "" {
		g.operation(pending)
		var validation controlplane.GenerationValidation
		err := g.client.Request(g.ctx, http.MethodGet, "/v1/generation/validations/"+pending, nil, &validation)
		var response *controlplane.ControlError
		switch {
		case err == nil:
			return g.confirmValidationOperation(ref, digest, pending)
		case errors.As(err, &response) && response.IsCode(http.StatusNotFound, "generation_validation_not_found"):
			// Reuse the persisted ID so a delayed original request cannot register a second validation.
		default:
			g.block(ExitNeedsReview, "generation_validation_unconfirmed")
			return false
		}
	}
	var receipt struct {
		Result struct {
			Operation string `json:"operation_id"`
		} `json:"result"`
	}
	op, ok := g.mutate("validations", pending, http.MethodPost, "/v1/generation/validations", ref, map[string]any{"profile": ref}, &receipt)
	if !ok {
		return false
	}
	if receipt.Result.Operation != op {
		g.block(ExitNeedsReview, "generation_validation_unconfirmed")
		return false
	}
	return g.confirmValidationOperation(ref, digest, op)
}

func (g *generationConfigurator) confirmValidationOperation(ref controlplane.GenerationRef, digest, op string) bool {
	var validation controlplane.GenerationValidation
	for {
		if err := g.client.Request(g.ctx, http.MethodGet, "/v1/generation/validations/"+op, nil, &validation); err != nil {
			g.block(ExitNeedsReview, "generation_validation_unconfirmed")
			return false
		}
		if !oneOf(validation.Status, "running", "queued") {
			break
		}
		if g.SleepFn(g.ctx, time.Second) != nil {
			g.busy("generation_validation_in_progress")
			return false
		}
	}
	if !g.read() {
		return false
	}
	recorded, persisted := g.directory.Validations[op]
	if validation.Reference == nil || *validation.Reference != ref || validation.Digest != digest ||
		!persisted || recorded.Digest != digest || recorded.Status != validation.Status {
		g.block(ExitNeedsReview, "generation_validation_unconfirmed")
		return false
	}
	if !oneOf(validation.Status, "passed", "failed") {
		g.block(ExitNeedsReview, "generation_validation_unconfirmed")
		return false
	}
	if !g.finish(op) {
		return false
	}
	if validation.Status != "passed" || !validation.Plain || !validation.Schema || !validation.Quality ||
		!recorded.Plain || !recorded.Schema || !recorded.Quality {
		g.block(ExitActionRequired, "generation_validation_failed")
		return false
	}
	row, ok := g.row(ref)
	if !ok || !g.confirmValidation(ref, row) {
		g.block(ExitNeedsReview, "generation_validation_superseded")
		return false
	}
	return true
}

func (g *generationConfigurator) pendingOperation(kind string, ref controlplane.GenerationRef) (string, bool) {
	operations, err := controlplane.LoadUIOperations(g.opsDir)
	if err != nil {
		g.block(ExitNeedsReview, "generation_operation_journal_unavailable")
		return "", false
	}
	for _, op := range operations {
		if op.Kind == kind && op.Profile == ref.ID && (kind == "save" || op.Revision == ref.Revision) {
			return op.Operation, true
		}
	}
	return "", true
}

type generationSelectionReceipt struct {
	Recorded bool `json:"recorded"`
	Result   struct {
		controlplane.GenerationRef
		Digest string                      `json:"digest"`
		Next   *controlplane.GenerationRef `json:"next"`
	} `json:"result"`
}

func (g *generationConfigurator) readSelectionReceipt(op string) (generationSelectionReceipt, bool) {
	g.operation(op)
	var receipt generationSelectionReceipt
	if err := g.client.Request(g.ctx, http.MethodGet, "/v1/generation/operations/"+op, nil, &receipt); err != nil {
		g.block(ExitNeedsReview, "generation_operation_unconfirmed")
		return receipt, false
	}
	return receipt, true
}

func (g *generationConfigurator) unregisteredSelection(kind string, ref controlplane.GenerationRef) (string, bool) {
	op, ok := g.pendingOperation(kind, ref)
	if !ok || op == "" {
		return op, ok
	}
	receipt, ok := g.readSelectionReceipt(op)
	if !ok {
		return "", false
	}
	if receipt.Recorded {
		g.block(ExitNeedsReview, "generation_selection_changed")
		return "", false
	}
	return op, true
}

func (g *generationConfigurator) reconcileSelection(kind string, ref controlplane.GenerationRef, digest string) bool {
	op, ok := g.pendingOperation(kind, ref)
	if !ok || op == "" {
		return ok
	}
	receipt, ok := g.readSelectionReceipt(op)
	if !ok {
		return false
	}
	confirmed := kind == "save" && receipt.Result.GenerationRef == ref && receipt.Result.Digest == digest ||
		kind == "next" && receipt.Result.Next != nil && *receipt.Result.Next == ref
	if receipt.Recorded && !confirmed {
		g.block(ExitNeedsReview, "generation_operation_unconfirmed")
		return false
	}
	return g.finish(op)
}

func (g *generationConfigurator) resumeFirstActivation(request bootstrap.FirstActivationRequest) {
	ref := controlplane.GenerationRef(request.Reference)
	if g.get("saved-profile") != ref.ID && ("agent-"+g.get("bridge") != ref.ID || !isAgent(g.get("bridge"))) {
		g.block(ExitNeedsReview, "generation_first_activation_pending")
		return
	}
	g.finishFirstActivation(ref, request.Digest, request.Revision)
}

func (g *generationConfigurator) activateFirst(ref controlplane.GenerationRef, digest string) {
	if g.directory.Next == nil || *g.directory.Next != ref {
		var receipt struct {
			Result struct {
				Next *controlplane.GenerationRef `json:"next"`
			} `json:"result"`
		}
		pending, ok := g.unregisteredSelection("next", ref)
		if !ok {
			return
		}
		op, ok := g.mutate("next", pending, http.MethodPut, "/v1/generation/next", ref, map[string]any{"profile": ref}, &receipt)
		if !ok || !g.read() {
			return
		}
		if receipt.Result.Next == nil || *receipt.Result.Next != ref || g.directory.Next == nil || *g.directory.Next != ref {
			g.block(ExitNeedsReview, "generation_next_unconfirmed")
			return
		}
		if !g.finish(op) {
			return
		}
	} else if !g.reconcileSelection("next", ref, digest) {
		return
	}
	g.finishFirstActivation(ref, digest, g.directory.Revision)
}

func (g *generationConfigurator) finishFirstActivation(ref controlplane.GenerationRef, digest string, revision int64) {
	prepared, err := bootstrap.OpenLocalRuntime(g.configPath, g.Executable)
	if err != nil {
		g.block(ExitNeedsReview, "generation_runtime_unavailable")
		return
	}
	if err := bootstrap.ActivateFirstRuntime(g.ctx, prepared, bootstrap.FirstGenerationReference(ref), digest, revision); err != nil {
		if errors.Is(err, bootstrap.ErrFirstActivationRejected) {
			g.block(ExitActionRequired, "generation_activation_rejected")
			g.HumanSteps = append(g.HumanSteps, "请用 doctor --json 检查服务和现有配置。若服务已停止，请先运行 start --json，服务就绪后再核对提炼配置。")
			return
		}
		g.block(ExitNeedsReview, "generation_activation_unconfirmed")
		return
	}
	complete, err := bootstrap.FirstInitializationComplete(g.configPath)
	if err != nil || !complete || !g.loadPaths() {
		g.block(ExitNeedsReview, "generation_activation_unconfirmed")
		return
	}
	client := g.requireClient()
	if client == nil {
		return
	}
	g.client = client
	if g.confirmActive(ref, digest) {
		g.Generation.InitializationComplete = true
		if err := bootstrap.ClearFirstSetupDeferred(g.configPath); err != nil {
			g.block(ExitNeedsReview, "generation_deferred_receipt_cleanup_failed")
		}
	}
}

type generationHandoffResponse struct {
	Handoff *struct {
		Operation string                     `json:"operation_id"`
		Reference controlplane.GenerationRef `json:"reference"`
		Status    string                     `json:"status"`
	} `json:"handoff"`
}

func (g *generationConfigurator) activate(ref controlplane.GenerationRef, digest string) {
	var receipt generationHandoffResponse
	op, ok := g.mutate("handoffs", "", http.MethodPost, "/v1/generation/handoffs", ref, map[string]any{"profile": ref}, &receipt)
	if ok {
		g.confirmHandoff(receipt, op, ref, digest)
	}
}

func (g *generationConfigurator) reconcileHandoffs(ref controlplane.GenerationRef, digest string) (handled bool) {
	operations, err := controlplane.LoadUIOperations(g.opsDir)
	if err != nil {
		g.block(ExitNeedsReview, "generation_operation_journal_unavailable")
		return true
	}
	for _, pending := range operations {
		if pending.Kind != "handoffs" || pending.Profile != ref.ID || pending.Revision != ref.Revision {
			continue
		}
		g.operation(pending.Operation)
		var receipt generationHandoffResponse
		err := g.client.Request(g.ctx, http.MethodGet, "/v1/generation/handoffs/"+pending.Operation, nil, &receipt)
		var response *controlplane.ControlError
		if errors.As(err, &response) && response.IsCode(http.StatusNotFound, "not_found") {
			if !g.finish(pending.Operation) {
				return true
			}
			continue
		}
		if err != nil {
			g.block(ExitNeedsReview, "generation_activation_unconfirmed")
			return true
		}
		g.confirmHandoff(receipt, pending.Operation, ref, digest)
		return true
	}
	return false
}

func (g *generationConfigurator) confirmHandoff(receipt generationHandoffResponse, op string, ref controlplane.GenerationRef, digest string) {
	if receipt.Handoff == nil || receipt.Handoff.Operation != op || receipt.Handoff.Reference != ref {
		g.block(ExitNeedsReview, "generation_activation_unconfirmed")
		return
	}
	switch receipt.Handoff.Status {
	case "applied":
		if g.confirmActive(ref, digest) {
			g.finish(op)
		}
	case "not_applied":
		if g.finish(op) {
			g.block(ExitActionRequired, "generation_activation_rejected")
		}
	case "applying":
		g.busy("generation_activation_in_progress")
	default:
		g.block(ExitNeedsReview, "generation_activation_unconfirmed")
	}
}

func (g *generationConfigurator) confirmActive(ref controlplane.GenerationRef, digest string) bool {
	if !g.read() {
		return false
	}
	row, ok := g.row(ref)
	if !ok || row.Digest != digest || !g.isActive(ref) {
		g.block(ExitNeedsReview, "generation_activation_unconfirmed")
		return false
	}
	return true
}
