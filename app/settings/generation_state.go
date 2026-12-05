package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
)

type GenerationRef = controlplane.GenerationRef
type GenerationProfile = controlplane.GenerationProfile
type GenerationRow = controlplane.GenerationRow

type GenerationValidation struct {
	Phase              string              `json:"phase,omitempty"`
	FailedPhase        string              `json:"failed_phase,omitempty"`
	DiagnosticCode     string              `json:"diagnostic_code,omitempty"`
	DiagnosticStage    string              `json:"diagnostic_stage,omitempty"`
	NetworkError       string              `json:"network_error,omitempty"`
	BridgeErrorCode    string              `json:"bridge_error_code,omitempty"`
	HTTPStatus         int                 `json:"http_status,omitempty"`
	ProcessExitCode    *int                `json:"process_exit_code,omitempty"`
	ElapsedMs          float64             `json:"elapsed_ms,omitempty"`
	DeadlineSeconds    int                 `json:"deadline_seconds,omitempty"`
	StartedAt          float64             `json:"started_at,omitempty"`
	AgentDefaults      *AgentModelDefaults `json:"agent_defaults,omitempty"`
	Reference          *GenerationRef      `json:"reference,omitempty"`
	Status             string              `json:"status"`
	Digest             string              `json:"digest"`
	ErrorCode          string              `json:"error_code"`
	Plain              bool                `json:"plain_passed"`
	Schema             bool                `json:"schema_passed"`
	Quality            bool                `json:"quality_passed"`
	RegisteredRevision int64               `json:"registered_revision"`
	StructuredMode     string              `json:"structured_mode"`
	ModeEvidence       string              `json:"structured_mode_evidence"`
}

type AgentModelDefaults struct {
	Model               string `json:"model"`
	Provider            string `json:"provider"`
	Source              string `json:"source,omitempty"`
	ConfigurationSource string `json:"configuration_source,omitempty"`
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	ThinkingLevel       string `json:"thinking_level,omitempty"`
	ServiceTier         string `json:"service_tier,omitempty"`
}

type GenerationDirectory struct {
	OutputLanguage         string                          `json:"output_language"`
	ModelStatus            *api.ModelStatus                `json:"model_status"`
	AgentCatalogKinds      []string                        `json:"agent_catalog_kinds,omitempty"`
	DetectedProcessingCLIs []string                        `json:"detected_processing_clis,omitempty"`
	AgentDefaults          map[string]AgentModelDefaults   `json:"agent_defaults"`
	AgentBridges           map[string]GenerationProfile    `json:"agent_bridges"`
	HandoffAvailable       bool                            `json:"handoff_available"`
	ActiveHandoff          *GenerationHandoffReceipt       `json:"active_handoff,omitempty"`
	Revision               int64                           `json:"revision"`
	Active                 *GenerationRef                  `json:"active"`
	Next                   *GenerationRef                  `json:"next"`
	Profiles               map[string][]GenerationRow      `json:"profiles"`
	Validations            map[string]GenerationValidation `json:"validations"`
	NextError              string                          `json:"next_error"`
	StartupError           string                          `json:"startup_error"`
}

type GenerationHandoffReceipt struct {
	Operation string        `json:"operation_id"`
	Reference GenerationRef `json:"reference"`
	Status    string        `json:"status"`
	Reason    string        `json:"reason"`
	Cancelled int           `json:"cancelled_sessions"`
}

type GenerationHandoffDirectory struct {
	Handoff *GenerationHandoffReceipt `json:"handoff"`
	Pending int                       `json:"pending_sessions"`
	Running int                       `json:"running_sessions"`
	Unknown int                       `json:"unconfirmed_sessions"`
}

type generationDeletionReceipt struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

type generationProfileItem struct {
	ID, Title, Detail, Icon string
	Row                     GenerationRow
}

type generationProfileGroup struct {
	Key, Title string
	Items      []generationProfileItem
}

type generationEditorDraft struct {
	Profile                                                              GenerationProfile
	Model, Endpoint, ProviderLabel, APIKey, Temperature, MaxOutputTokens string
	Saved                                                                *GenerationRef
	SavedSignature, SaveOperation, ValidationOperation                   string
	CredentialConfigured                                                 bool
	ValidationStartedAt                                                  time.Time
	Validation                                                           GenerationValidation
	Error, Message                                                       string
}

type generationUIOperation = controlplane.UIOperation

var (
	providerToLabel = map[string]string{"openai": "OpenAI", "anthropic": "Anthropic", "gemini": "Gemini", "custom": "OpenAI 兼容", "ollama": "Ollama"}
	labelToProvider = map[string]string{"OpenAI": "openai", "Anthropic": "anthropic", "Gemini": "gemini", "OpenAI 兼容": "custom", "Ollama": "ollama"}

	generationValidationPollInterval     = 2 * time.Second
	errGenerationValidationExitUnconfirmed = errors.New("尚未确认验证进程已退出")
)

func (g *GenerationDirectory) UnmarshalJSON(data []byte) error {
	type desktopDirectory GenerationDirectory
	var result GenerationDirectory
	envelope := struct {
		*desktopDirectory
		Profiles json.RawMessage `json:"profiles"`
	}{desktopDirectory: (*desktopDirectory)(&result)}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	var dir controlplane.GenerationDirectory
	if err := json.Unmarshal(data, &dir); err != nil {
		return err
	}
	result.Revision, result.StartupError, result.Active, result.Next, result.Profiles = dir.Revision, dir.StartupError, dir.Active, dir.Next, dir.Profiles
	if result.OutputLanguage == "" && result.ModelStatus != nil {
		result.OutputLanguage = result.ModelStatus.OutputLanguage
	}
	*g = result
	return nil
}

func isProcessingCLIKind(kind string) bool {
	return kind == "codex" || kind == "pi" || kind == "traex" || kind == "antigravity"
}

func (a *Controller) isDetectedProcessingCLI(kind string) bool {
	if !isProcessingCLIKind(kind) {
		return false
	}
	s := &a.integrations
	if slices.Contains(s.Generation.DetectedProcessingCLIs, kind) {
		return true
	}
	if s.GenerationLoaded && s.GenerationError == "" && s.Generation.DetectedProcessingCLIs != nil {
		return false
	}
	return slices.ContainsFunc(s.Connections.Connections, func(r AgentConnection) bool { return r.Detected && r.Kind == kind }) ||
		slices.ContainsFunc(a.environment.Hosts, func(h bootstrap.DetectedHost) bool { return h.Detected && h.SupportsProcessingCLI && h.Executable != "" && h.Kind == kind })
}

func (a *Controller) hasDetectedProcessingCLI() bool {
	for _, kind := range []string{"codex", "pi", "traex", "antigravity"} {
		if a.isDetectedProcessingCLI(kind) {
			return true
		}
	}
	return false
}

func (a *Controller) detectedUnconfiguredProcessingCLIs() []bootstrap.RecommendedProcessingCLI {
	var out []bootstrap.RecommendedProcessingCLI
	for _, cli := range bootstrap.RecommendedProcessingCLIs() {
		if a.isDetectedProcessingCLI(cli.Kind) && !a.integrations.availableProcessingBridge(cli.Kind) {
			out = append(out, cli)
		}
	}
	return out
}

func (g GenerationDirectory) row(ref *GenerationRef) (GenerationRow, bool) {
	if ref == nil {
		return GenerationRow{}, false
	}
	for _, row := range g.Profiles[ref.ID] {
		if row.Revision == ref.Revision {
			return row, true
		}
	}
	return GenerationRow{}, false
}

func (g GenerationDirectory) validated(ref *GenerationRef) bool {
	row, ok := g.row(ref)
	if !ok {
		return false
	}
	var latest int64
	for _, v := range g.Validations {
		if v.Digest == row.Digest && v.RegisteredRevision > latest {
			latest = v.RegisteredRevision
		}
	}
	found := false
	for _, v := range g.Validations {
		if v.Digest != row.Digest || v.RegisteredRevision != latest {
			continue
		}
		found = true
		if v.Status != "passed" || !v.Plain || !v.Schema || !v.Quality {
			return false
		}
		if row.Profile.Mode == "agent_bridge" && row.Profile.AgentModelMode != "custom" {
			if actual, ok := g.AgentDefaults[row.Profile.BridgeKind]; ok && (v.AgentDefaults == nil || actual != *v.AgentDefaults) {
				return false
			}
		}
	}
	return found
}

func (g GenerationDirectory) latestValidation(digest string) (string, GenerationValidation) {
	if digest == "" {
		return "", GenerationValidation{}
	}
	var latest int64
	for _, v := range g.Validations {
		if v.Digest == digest && v.RegisteredRevision > latest {
			latest = v.RegisteredRevision
		}
	}
	op, res := "", GenerationValidation{}
	for id, v := range g.Validations {
		if v.Digest != digest || v.RegisteredRevision != latest {
			continue
		}
		if op != "" {
			return "", GenerationValidation{}
		}
		op, res = id, v
	}
	return op, res
}

func (g GenerationDirectory) handoffTarget(ref GenerationRef) string {
	if row, ok := g.row(&ref); ok {
		if row.Profile.Mode == "agent_bridge" {
			return generationBridgeLabel(row.Profile.BridgeKind)
		}
		if row.Profile.Model != "" {
			return row.Profile.Model
		}
	}
	return firstNonEmptyText(ref.ID, "新模型")
}

// --- Parameters & profile grouping ---

func generationParameters(temperature, output string) (*float64, *int, error) {
	var sampling *float64
	var tokens *int
	if text := strings.TrimSpace(temperature); text != "" {
		v, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 2 {
			return nil, nil, errors.New("采样温度须为 0 至 2 的数字")
		}
		sampling = &v
	}
	if text := strings.TrimSpace(output); text != "" {
		v, err := strconv.Atoi(text)
		if err != nil || v < 1 || v > 131072 {
			return nil, nil, errors.New("最大输出 Token 须为 1 至 131072 的整数")
		}
		tokens = &v
	}
	return sampling, tokens, nil
}

func (s *IntegrationState) generationParameterError() error {
	if s.DraftMode != "provider" {
		return nil
	}
	_, _, err := generationParameters(s.Temperature, s.MaxOutputTokens)
	return err
}

func generationProfileGroups(g GenerationDirectory) []generationProfileGroup {
	groups := map[string]*generationProfileGroup{}
	ids := make([]string, 0, len(g.Profiles))
	for id := range g.Profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		rows := g.Profiles[id]
		if len(rows) == 0 {
			continue
		}
		row := rows[len(rows)-1]
		key, title, item := "agent", "Agent CLI", generationProfileItem{ID: id, Row: row}
		if row.Profile.Mode == "agent_bridge" {
			item.Icon, item.Title, item.Detail = row.Profile.BridgeKind, generationBridgeLabel(row.Profile.BridgeKind), generationDefaultModel(g, row.Profile.BridgeKind)
		} else {
			key, title, item.Title = "provider:"+row.Profile.Provider+":"+row.Profile.Endpoint, firstNonEmptyText(providerToLabel[row.Profile.Provider], row.Profile.Provider), row.Profile.Model
		}
		if groups[key] == nil {
			groups[key] = &generationProfileGroup{Key: key, Title: title}
		}
		groups[key].Items = append(groups[key].Items, item)
	}
	counts, keys := map[string]int{}, make([]string, 0, len(groups))
	for k, grp := range groups {
		keys = append(keys, k)
		if k != "agent" {
			counts[grp.Title]++
		}
	}
	sort.Strings(keys)
	result := make([]generationProfileGroup, 0, len(keys))
	for _, k := range keys {
		grp := groups[k]
		if k != "agent" && counts[grp.Title] > 1 {
			grp.Title += " · " + grp.Items[0].Row.Profile.Endpoint
		}
		result = append(result, *grp)
	}
	return result
}

func generationWorkspaceGroups(g GenerationDirectory, mode string, includeCatalog ...bool) []generationProfileGroup {
	groups, seen := []generationProfileGroup{}, map[string]bool{}
	for _, grp := range generationProfileGroups(g) {
		if (grp.Key == "agent") != (mode == "agent_bridge") {
			continue
		}
		for _, item := range grp.Items {
			seen[item.Row.Profile.BridgeKind] = true
		}
		groups = append(groups, grp)
	}
	if mode == "agent_bridge" {
		if len(groups) == 0 {
			groups = append(groups, generationProfileGroup{Key: "agent", Title: "Agent CLI"})
		}
		for _, kind := range []string{"codex", "traex", "pi", "antigravity"} {
			profile, ok := g.AgentBridges[kind]
			if !ok && len(includeCatalog) > 0 && includeCatalog[0] && g.hasAgentModelCatalog(kind) {
				profile, ok = GenerationProfile{Mode: "agent_bridge", BridgeKind: kind}, true
			}
			if !ok || seen[kind] {
				continue
			}
			groups[0].Items = append(groups[0].Items, generationProfileItem{
				ID: "agent-" + kind, Row: GenerationRow{Profile: profile}, Title: generationBridgeLabel(kind), Icon: kind, Detail: generationDefaultModel(g, kind),
			})
		}
		order := map[string]int{"codex": 0, "pi": 1, "traex": 2, "antigravity": 3}
		sort.SliceStable(groups[0].Items, func(i, j int) bool { return order[groups[0].Items[i].Icon] < order[groups[0].Items[j].Icon] })
	}
	return groups
}

// --- Operations journal helpers ---

func (s *IntegrationState) pendingConnection(id string) *generationUIOperation {
	for _, o := range s.PendingOperations {
		if o.IsConnection() && o.Profile == id {
			v := o
			return &v
		}
	}
	return nil
}

func (s *IntegrationState) hasPendingGeneration() bool {
	return slices.ContainsFunc(s.PendingOperations, func(o generationUIOperation) bool { return !o.IsConnection() })
}

func (s *IntegrationState) pendingGenerationProfile(id string) bool {
	return slices.ContainsFunc(s.PendingOperations, func(o generationUIOperation) bool { return !o.IsConnection() && o.Profile == id })
}

func (a *Controller) generationOperationsDir() string {
	tokenFile := ""
	if c := a.config.ProjectControl; c != nil {
		tokenFile = c.ManagementTokenFile
	}
	return controlplane.OperationsDir(a.config.GenerationFile, tokenFile)
}

func recordGenerationOperationAt(root string, o generationUIOperation) ([]generationUIOperation, error) {
	return controlplane.RecordUIOperation(root, o)
}

func loadGenerationOperationsFromDir(root string) ([]generationUIOperation, error) {
	return controlplane.LoadUIOperations(root)
}

func (a *Controller) recordGenerationOperation(o generationUIOperation) error {
	pending, err := recordGenerationOperationAt(a.generationOperationsDir(), o)
	if err == nil {
		a.integrations.PendingOperations = pending
	}
	return err
}

func (a *Controller) loadGenerationOperations() ([]generationUIOperation, error) {
	return loadGenerationOperationsFromDir(a.generationOperationsDir())
}

func (a *Controller) finishGenerationOperation(operation string) bool {
	s := &a.integrations
	for i, op := range s.PendingOperations {
		if op.Operation != operation {
			continue
		}
		if err := controlplane.FinishUIOperation(a.generationOperationsDir(), operation); err != nil {
			s.Error = "原回执已确认，但操作记录的清理尚未确认，请重新核对"
			return false
		}
		s.PendingOperations = append(s.PendingOperations[:i], s.PendingOperations[i+1:]...)
		break
	}
	return true
}

func (a *Controller) reviewPendingGeneration(o generationUIOperation) {
	s := &a.integrations
	if s.Busy {
		return
	}
	switch o.Kind {
	case "handoffs":
		if s.missingHandoff(o) {
			if client, ok := a.accessClient(); ok {
				a.sendGenerationHandoff(client, o)
			}
			return
		}
		s.HandoffOperation = o.Operation
		a.pollGenerationHandoff(o.Operation)
	case "delete":
		a.reviewGenerationDelete(o)
	case "save":
		s.SaveOperation = o.Operation
		a.reviewGenerationSave()
	case "next":
		s.NextOperation = o.Operation
		a.reviewGenerationNext()
	case "validations":
		if row, found := s.Generation.row(&GenerationRef{ID: o.Profile, Revision: o.Revision}); found {
			s.editProfile(o.Profile, row)
			if row.Profile.Mode == "provider" && !a.initialSetup && !a.config.GenerationSetupOnly {
				s.GenerationProviderDialog = true
			}
		}
		s.ValidationOperation = o.Operation
		a.pollGenerationValidation(o.Operation)
	}
}

// --- Draft, save, validate, next, delete ---

func (s *IntegrationState) draftProfile() GenerationProfile {
	p := GenerationProfile{Mode: s.DraftMode, Model: strings.TrimSpace(s.Model), MaxConcurrentRequests: s.MaxConcurrentRequests}
	if s.DraftMode == "agent_bridge" {
		p.BridgeKind = firstNonEmptyText(s.BridgeKind, "codex")
		if s.AgentModelMode == "custom" {
			p.AgentModelMode, p.BridgeProvider, p.ReasoningEffort = s.AgentModelMode, s.BridgeProvider, s.ReasoningEffort
			return p
		}
		if p.BridgeKind == "pi" {
			p.BridgeProvider = s.BridgeProvider
		}
		if defaults, ok := s.Generation.AgentBridges[p.BridgeKind]; ok {
			p.Model, p.BridgeProvider = defaults.Model, defaults.BridgeProvider
		}
		return p
	}
	p.Provider, p.Endpoint = labelToProvider[s.ProviderLabel], strings.TrimSpace(s.Endpoint)
	p.Temperature, p.MaxOutputTokens, _ = generationParameters(s.Temperature, s.MaxOutputTokens)
	if p.Provider != "ollama" {
		p.CredentialVersion = s.CredentialVersion
	}
	return p
}

func (s *IntegrationState) signature() string {
	p := s.draftProfile()
	base := fmt.Sprintf("%s|%s|%s|%s|%s", p.Mode, p.Provider, p.Model, p.Endpoint, p.CredentialVersion)
	if p.Mode == "provider" {
		return base + "|" + strings.TrimSpace(s.Temperature) + "|" + strings.TrimSpace(s.MaxOutputTokens)
	}
	return base + "|" + p.BridgeKind + "|" + p.BridgeProvider + "|" + p.AgentModelMode + "|" + p.ReasoningEffort
}

func (s *IntegrationState) cleanSaved() bool {
	return s.generationParameterError() == nil && s.Saved != nil && (s.APIKey == "" || s.draftProfile().Provider == "ollama") && s.signature() == s.SavedSignature && s.SaveOperation == ""
}

func (s *IntegrationState) editProfile(id string, row GenerationRow) {
	s.KeyEpoch++
	if s.ValidationCancel != nil {
		s.ValidationCancel()
		s.ValidationCancel = nil
	}
	s.Editor, s.ProfileID, s.DraftMode = true, id, row.Profile.Mode
	s.BridgeKind, s.BridgeProvider, s.Model, s.Endpoint = row.Profile.BridgeKind, row.Profile.BridgeProvider, row.Profile.Model, row.Profile.Endpoint
	s.MaxConcurrentRequests, s.AgentModelMode, s.ReasoningEffort = row.Profile.MaxConcurrentRequests, row.Profile.AgentModelMode, row.Profile.ReasoningEffort
	s.Temperature, s.MaxOutputTokens, s.APIKey = "", "", ""
	if row.Profile.Temperature != nil {
		s.Temperature = strconv.FormatFloat(*row.Profile.Temperature, 'g', -1, 64)
	}
	if row.Profile.MaxOutputTokens != nil {
		s.MaxOutputTokens = strconv.Itoa(*row.Profile.MaxOutputTokens)
	}
	s.CredentialVersion, s.CredentialConfigured, s.ProviderLabel = row.Profile.CredentialVersion, row.Profile.CredentialConfigured, providerToLabel[row.Profile.Provider]
	s.Saved, s.SavedSignature, s.SaveOperation = &GenerationRef{ID: id, Revision: row.Revision}, s.signature(), ""
	s.ValidationOperation, s.Validation = s.Generation.latestValidation(row.Digest)
	s.ValidationStartedAt = time.Time{}
}

func (a *Controller) saveGeneration() { a.saveGenerationCandidate(false) }

func (a *Controller) saveGenerationCandidate(agentApply bool) {
	client, ok := a.accessClient()
	s := &a.integrations
	s.GenerationAgentApply = false
	if !ok || s.Busy || s.SaveOperation != "" {
		return
	}
	profile := s.draftProfile()
	if profile.Mode == "agent_bridge" && profile.Model == "" {
		s.Error = "尚未读取到本机 CLI 的模型，请确认 CLI 已登录并重新检测。"
		return
	}
	if err := s.generationParameterError(); err != nil {
		s.Error = err.Error()
		return
	}
	if profile.Model == "" || (profile.Mode == "provider" && (profile.Endpoint == "" || (profile.Provider != "ollama" && s.APIKey == "" && !s.CredentialConfigured))) {
		s.Error = "请填写模型、API 地址和密钥"
		return
	}
	op := integrationOperation()
	if err := a.recordGenerationOperation(generationUIOperation{Operation: op, Kind: "save", Profile: s.ProfileID}); err != nil {
		s.Error = "无法保存操作回执位置，本次配置尚未发送"
		return
	}
	s.SaveOperation, s.Busy, s.Error = op, true, ""
	key := s.APIKey
	if profile.Provider == "ollama" {
		key = ""
	}
	s.APIKey = ""
	s.KeyEpoch++
	id, revision := s.ProfileID, s.Generation.Revision
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		payload := map[string]any{"expected_revision": revision, "operation_id": op, "profile": profile}
		if key != "" {
			payload["api_key"] = key
		}
		var response struct{ Result GenerationRef `json:"result"` }
		err := client.request(ctx, "PUT", "/v1/generation/profiles/"+url.PathEscape(id), payload, &response)
		submitted := err == nil
		key = ""
		delete(payload, "api_key")
		var directory GenerationDirectory
		if err == nil {
			err = client.request(ctx, "GET", "/v1/generation", nil, &directory)
		}
		a.dispatch(func() {
			s.Busy = false
			if err != nil {
				s.GenerationAgentApply = false
				var rejected *ControlResponseError
				if !submitted && errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 {
					if !a.finishGenerationOperation(op) {
						return
					}
					s.SaveOperation = ""
					if rejected.Status == http.StatusConflict || rejected.Code != "" {
						s.Error = "保存未通过：" + ControlUserError(err)
						if profile.Mode == "provider" {
							s.Error += "；新密钥需要重新填写。"
						}
					} else {
						s.Error = "保存未通过，请检查配置后再次保存。"
						if profile.Mode == "provider" {
							s.Error += "新密钥需要重新填写。"
						}
					}
					return
				}
				s.Error = "保存结果尚未确认，请核对原操作。"
				return
			}
			s.Generation = directory
			row, found := directory.row(&response.Result)
			if !found {
				s.GenerationAgentApply, s.Error = false, "尚未找到原保存回执"
				return
			}
			if !a.finishGenerationOperation(op) {
				s.GenerationAgentApply = false
				return
			}
			s.editProfile(id, row)
			s.Message, s.MessageScope = "配置已保存，当前使用未改变", "generation"
			if agentApply && s.AgentModelPicker.ID == id {
				a.validateAgentModelCandidate()
			}
		})
	}()
}

func (a *Controller) reviewGenerationSave() {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.SaveOperation == "" {
		return
	}
	s.Busy = true
	op := s.SaveOperation
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var receipt struct {
			Recorded bool          `json:"recorded"`
			Result   GenerationRef `json:"result"`
		}
		var dir GenerationDirectory
		err := client.request(ctx, "GET", "/v1/generation/operations/"+url.PathEscape(op), nil, &receipt)
		if err == nil && receipt.Recorded {
			err = client.request(ctx, "GET", "/v1/generation", nil, &dir)
		}
		a.dispatch(func() {
			s.Busy = false
			if err != nil || !receipt.Recorded {
				s.Error = "尚无可确认的原操作回执，不会重复提交"
				return
			}
			row, found := dir.row(&receipt.Result)
			if !found {
				s.Error = "原保存配置尚未找到"
				return
			}
			s.Generation = dir
			if !a.finishGenerationOperation(op) {
				return
			}
			s.editProfile(receipt.Result.ID, row)
			s.Error, s.Message, s.MessageScope = "", "原保存结果已核对，当前使用未改变", "generation"
		})
	}()
}

func (a *Controller) generationAction(action string) {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || !s.cleanSaved() || (action != "validations" && action != "next") ||
		(s.DraftMode == "agent_bridge" && !s.Generation.agentProfileAvailable(s.draftProfile())) ||
		(action == "next" && !a.generationCanUse(s.Saved)) {
		return
	}
	ref, revision, op := *s.Saved, s.Generation.Revision, integrationOperation()
	if err := a.recordGenerationOperation(generationUIOperation{Operation: op, Kind: action, Profile: ref.ID, Revision: ref.Revision}); err != nil {
		s.Error = "无法保存操作回执位置，本次请求尚未发送"
		return
	}
	s.Busy, s.Error = true, ""
	if action == "validations" {
		s.ValidationOperation, s.Validation, s.ValidationStartedAt = op, GenerationValidation{Status: "queued", Phase: "queued"}, time.Now()
	} else {
		s.NextOperation = op
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		method, varReceipt, varResult := "POST", GenerationValidation{}, any(nil)
		var target any = &varReceipt
		if action == "next" {
			method, target = "PUT", &varResult
		}
		err := client.request(ctx, method, "/v1/generation/"+action, map[string]any{"expected_revision": revision, "operation_id": op, "profile": ref}, target)
		var dir GenerationDirectory
		readErr := client.request(ctx, "GET", "/v1/generation", nil, &dir)
		a.dispatch(func() {
			s.Busy = false
			if readErr == nil {
				s.Generation = dir
			}
			if err != nil {
				s.Error = err.Error()
				var rejected *ControlResponseError
				if action == "next" && errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 {
					if a.finishGenerationOperation(op) {
						s.NextOperation = ""
					}
					return
				}
			} else if action == "next" {
				if a.finishGenerationOperation(op) {
					s.NextOperation, s.Message, s.MessageScope = "", "已设为下次启动使用", "generation"
				}
				return
			} else if varReceipt.Status == "passed" || varReceipt.Status == "failed" || varReceipt.Status == "result_unknown" {
				s.Validation, s.Message, s.MessageScope = varReceipt, "", ""
				if generationValidationCanFinish(varReceipt) && a.finishGenerationOperation(op) {
					a.finishAgentModelValidation(op, varReceipt)
				} else {
					s.GenerationAgentApply = false
				}
				return
			} else {
				if generationValidationActive(varReceipt) {
					s.Validation = varReceipt
				}
				s.Message, s.MessageScope = "正在验证…", "generation"
			}
			if action == "validations" {
				var rejected *ControlResponseError
				if errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 && rejected.Code != "operation_id_conflict" {
					if a.finishGenerationOperation(op) {
						s.Validation, s.GenerationAgentApply = GenerationValidation{Status: "failed"}, false
					}
					return
				}
				a.pollGenerationValidation(op)
			}
		})
	}()
}

func (a *Controller) reviewGenerationNext() {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.NextOperation == "" {
		return
	}
	s.Busy = true
	op := s.NextOperation
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var receipt struct {
			Recorded bool `json:"recorded"`
			Result   struct{ Next *GenerationRef `json:"next"` } `json:"result"`
		}
		var dir GenerationDirectory
		err := client.request(ctx, "GET", "/v1/generation/operations/"+url.PathEscape(op), nil, &receipt)
		if err == nil && receipt.Recorded {
			err = client.request(ctx, "GET", "/v1/generation", nil, &dir)
		}
		a.dispatch(func() {
			s.Busy = false
			if err != nil || !receipt.Recorded || receipt.Result.Next == nil {
				s.Error = "待应用设置尚无确认回执，不会重复提交"
				return
			}
			s.Generation = dir
			if a.finishGenerationOperation(op) {
				s.NextOperation, s.Error, s.Message, s.MessageScope = "", "", "原待应用设置已核对", "generation"
			}
		})
	}()
}

// --- Validation polling & cancellation ---

func generationValidationPath(operation string) string {
	return "/v1/generation/validations/" + url.PathEscape(operation)
}

func (c ProjectControlClient) readGenerationValidation(parent context.Context, operation string, out *GenerationValidation) error {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	return c.request(ctx, http.MethodGet, generationValidationPath(operation), nil, out)
}

func (c ProjectControlClient) stopGenerationValidation(operation string, revision int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	var receipt struct {
		Result struct {
			Operation string `json:"operation_id"`
			Exited    bool   `json:"local_process_exited"`
		} `json:"result"`
	}
	if err := c.request(ctx, http.MethodDelete, generationValidationPath(operation), map[string]any{"expected_revision": revision, "operation_id": integrationOperation()}, &receipt); err != nil {
		return err
	}
	if receipt.Result.Operation != operation || !receipt.Result.Exited {
		return errGenerationValidationExitUnconfirmed
	}
	return nil
}

func (a *Controller) pollGenerationValidation(operation string) {
	a.pollGenerationValidationWithTiming(operation, generationValidationPollInterval, 7*time.Minute)
}

func (a *Controller) pollGenerationValidationWithTiming(operation string, interval, budget time.Duration) {
	client, ok := a.accessClient()
	if !ok || operation == "" {
		return
	}
	if a.integrations.ValidationCancel != nil {
		a.integrations.ValidationCancel()
	}
	parent, stop := context.WithTimeout(context.Background(), budget)
	a.integrations.ValidationCancel = stop
	agentApply := a.integrations.GenerationAgentApply
	go func() {
		defer stop()
		defer func() {
			if errors.Is(parent.Err(), context.DeadlineExceeded) {
				a.dispatch(func() {
					if s := &a.integrations; s.ValidationOperation == operation && generationValidationActive(s.Validation) {
						s.GenerationAgentApply, s.Error = false, "等待验证回执超时，请核对原验证；不会重新发起验证。"
					}
				})
			}
		}()
		for {
			var receipt GenerationValidation
			err := client.readGenerationValidation(parent, operation, &receipt)
			if parent.Err() != nil {
				return
			}
			var refreshed *GenerationDirectory
			if agentApply && err == nil && receipt.Status == "passed" {
				ctx, cancel := context.WithTimeout(parent, 15*time.Second)
				var dir GenerationDirectory
				if client.request(ctx, "GET", "/v1/generation", nil, &dir) == nil {
					refreshed = &dir
				}
				cancel()
			}
			terminal := err != nil || !generationValidationActive(receipt)
			a.dispatch(func() {
				s := &a.integrations
				if s.ValidationOperation != operation {
					return
				}
				if terminal {
					s.Message = ""
				}
				if err != nil {
					s.GenerationAgentApply = false
					var rejected *ControlResponseError
					if errors.As(err, &rejected) && rejected.Status == 404 {
						s.Validation = GenerationValidation{Status: "result_unknown", ErrorCode: "validation_not_recorded"}
						s.Error = "未找到该次验证记录，可能尚未成功提交，可点击「重新验证」重新发起。"
						if rejected.Code == "generation_validation_not_found" && a.finishGenerationOperation(operation) &&
							a.initialSetup && a.onboardingPage() == onboardingProcess {
							a.onboardingGeneration.phase, a.onboardingGeneration.failure = onboardingValidating, "服务端未登记这次验证，可以重新验证或修改配置。"
						}
					} else {
						s.Error = "验证回执暂时不可用，请核对原验证"
					}
				} else {
					s.Validation = receipt
					if generationValidationCanFinish(receipt) && a.finishGenerationOperation(operation) {
						if refreshed != nil {
							s.Generation = *refreshed
						}
						a.finishAgentModelValidation(operation, receipt)
					} else if terminal {
						s.GenerationAgentApply = false
					}
				}
				if terminal && refreshed == nil {
					a.RefreshIntegrations()
				}
			})
			if terminal {
				return
			}
			select {
			case <-time.After(interval):
			case <-parent.Done():
				return
			}
		}
	}()
}

func (a *Controller) cancelGenerationValidation() {
	client, ok := a.accessClient()
	s := &a.integrations
	if !ok || s.Busy || s.ValidationOperation == "" {
		return
	}
	s.GenerationAgentApply = false
	if s.ValidationCancel != nil {
		s.ValidationCancel()
		s.ValidationCancel = nil
	}
	s.Busy, s.Error = true, ""
	op, revision := s.ValidationOperation, s.Generation.Revision
	go func() {
		err := client.stopGenerationValidation(op, revision)
		a.dispatch(func() {
			s.Busy = false
			switch {
			case IsControlErrorCode(err, http.StatusNotFound, "generation_validation_not_found"):
				s.Validation, s.Message = GenerationValidation{Status: "result_unknown", ErrorCode: "validation_not_recorded"}, ""
				s.Error = "未找到该次验证记录，可能尚未成功提交，可点击「重新验证」重新发起。"
				a.finishGenerationOperation(op)
				a.RefreshIntegrations()
				return
			case errors.Is(err, errGenerationValidationExitUnconfirmed):
				s.Error = "尚未确认验证进程已退出，请核对原验证"
			case err != nil:
				s.Error = "停止验证的结果未确认，请核对原验证"
			default:
				s.Error, s.Message, s.MessageScope = "", "已请求停止验证；远端请求结果仍以回执为准", "generation"
			}
			a.pollGenerationValidation(op)
		})
	}()
}

// --- Delete ---

func (s *IntegrationState) generationDeleteBlock(id string) string {
	if s.Generation.Active != nil && s.Generation.Active.ID == id {
		return "当前正在使用，切换模型后再删除"
	}
	if s.Generation.Next != nil && s.Generation.Next.ID == id {
		return "请先改选下次启动使用的模型"
	}
	if s.pendingGenerationProfile(id) {
		return "请先核对这个配置的未完成操作"
	}
	for _, v := range s.Generation.Validations {
		if v.Status != "queued" && v.Status != "running" && v.Status != "result_unknown" {
			continue
		}
		matches := v.Reference != nil && v.Reference.ID == id
		for _, row := range s.Generation.Profiles[id] {
			matches = matches || (v.Digest != "" && v.Digest == row.Digest)
		}
		if matches {
			return "请先停止或核对这个模型的验证"
		}
	}
	return ""
}

func (a *Controller) deleteGeneration() {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || s.DeleteProfile == nil || !a.canDispatch() {
		return
	}
	ref := *s.DeleteProfile
	pending, err := a.loadGenerationOperations()
	if err != nil {
		s.DeleteError = "无法读取未完成操作，请稍后再试"
		return
	}
	s.PendingOperations = pending
	if reason := s.generationDeleteBlock(ref.ID); reason != "" {
		s.DeleteError = reason
		return
	}
	op := generationUIOperation{Operation: integrationOperation(), Kind: "delete", Profile: ref.ID, Revision: ref.Revision}
	if err := a.recordGenerationOperation(op); err != nil {
		s.DeleteError = "无法记录删除操作，尚未发送请求"
		return
	}
	s.Busy, s.DeleteError = true, ""
	revision := s.Generation.Revision
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var reply struct{ Result generationDeletionReceipt `json:"result"` }
		err := client.request(ctx, "POST", "/v1/generation/profiles/"+url.PathEscape(ref.ID)+"/delete",
			map[string]any{"expected_revision": revision, "operation_id": op.Operation, "profile_revision": ref.Revision}, &reply)
		var dir GenerationDirectory
		readErr := client.request(ctx, "GET", "/v1/generation", nil, &dir)
		a.dispatch(func() {
			s.Busy = false
			if readErr == nil {
				s.Generation = dir
			}
			var rejection *ControlResponseError
			if errors.As(err, &rejection) && slices.Contains([]int{400, 401, 403, 404, 409}, rejection.Status) {
				a.finishGenerationOperation(op.Operation)
				s.DeleteError = "配置已变化或仍在使用，请重新读取后再删除。"
				return
			}
			if err != nil || reply.Result.ID != ref.ID || !reply.Result.Deleted {
				s.DeleteError = "删除结果暂时无法确认，请核对原操作。"
				return
			}
			a.applyGenerationDeletion(op)
		})
	}()
}

func (a *Controller) applyGenerationDeletion(o generationUIOperation) {
	s := &a.integrations
	delete(s.Generation.Profiles, o.Profile)
	if s.ProviderChoiceID == o.Profile {
		s.ProviderChoiceID = ""
	}
	delete(s.GenerationDrafts, o.Profile)
	for mode, id := range s.GenerationModeSelection {
		if id == o.Profile {
			delete(s.GenerationModeSelection, mode)
		}
	}
	if s.ProfileID == o.Profile {
		s.Editor, s.APIKey = false, ""
		s.KeyEpoch++
	}
	s.DeleteProfile, s.DeleteError, s.DeleteOpen = nil, "", false
	a.finishGenerationOperation(o.Operation)
}

func (a *Controller) reviewGenerationDelete(o generationUIOperation) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || !a.canDispatch() {
		return
	}
	s.Busy = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var receipt struct {
			Recorded bool                      `json:"recorded"`
			Result   generationDeletionReceipt `json:"result"`
		}
		err := client.request(ctx, "GET", "/v1/generation/operations/"+url.PathEscape(o.Operation), nil, &receipt)
		a.dispatch(func() {
			s.Busy = false
			if err != nil || !receipt.Recorded || !receipt.Result.Deleted || receipt.Result.ID != o.Profile {
				s.Error = "删除结果仍未确认，保留原操作；未重新发送。"
				return
			}
			a.applyGenerationDeletion(o)
			s.Message, s.MessageScope = "模型配置已删除", "generation"
		})
	}()
}

// --- Handoff state & polling ---

func isConfirmingHandoffStatus(status string) bool {
	switch status {
	case "queued", "preparing", "stopping", "applying", "reconciling", "unknown", "result_unknown":
		return true
	}
	return false
}

func (s *IntegrationState) activeHandoffReceipt() *GenerationHandoffReceipt {
	local := s.Handoff.Handoff
	if remote := s.Generation.ActiveHandoff; remote != nil && (isConfirmingHandoffStatus(remote.Status) || local == nil || remote.Operation != local.Operation) {
		return remote
	}
	for _, op := range s.PendingOperations {
		if op.Kind == "handoffs" && (local == nil || local.Operation != op.Operation) {
			return &GenerationHandoffReceipt{Operation: op.Operation, Reference: GenerationRef{ID: op.Profile, Revision: op.Revision}, Status: "unknown"}
		}
	}
	return local
}

func (a *Controller) inlineAgentHandoff() *GenerationHandoffReceipt {
	s := &a.integrations
	row := s.activeHandoffReceipt()
	if row == nil || s.DraftMode != "agent_bridge" || a.initialSetup || a.canActivateFirstRuntimeFromSettings() ||
		(!s.hasAvailableProcessingBridge() && len(s.Generation.AgentCatalogKinds) == 0) {
		return nil
	}
	target, ok := s.Generation.row(&row.Reference)
	if !ok || target.Profile.Mode != "agent_bridge" || !supportsAgentModelPicker(target.Profile.BridgeKind) {
		return nil
	}
	return row
}

func agentSwitchModel(g GenerationDirectory, profile GenerationProfile) string {
	return strings.ReplaceAll(generationAgentModelLabel(g, profile), " / ", " · ")
}

func (a *Controller) agentSwitchDetail(receipt *GenerationHandoffReceipt) string {
	g := a.integrations.Generation
	row, _ := g.row(&receipt.Reference)
	model := agentSwitchModel(g, row.Profile)
	switch receipt.Status {
	case "queued", "preparing", "stopping", "applying", "unknown", "result_unknown":
		return "正在切换到 " + model + "，可离开此页"
	case "reconciling":
		return "已切换到 " + model + "，正在恢复提炼"
	case "not_registered":
		return "服务尚未收到切换到 " + model + " 的请求"
	case "not_applied":
		if g.Active != nil && *g.Active == receipt.Reference {
			return ""
		}
		detail := "本次未切换"
		if receipt.Reason == "generation_stop_unconfirmed" {
			detail = "旧任务尚未确认结束，本次未切换"
		}
		if active, ok := g.row(g.Active); ok {
			name := g.handoffTarget(*g.Active)
			if active.Profile.BridgeKind == row.Profile.BridgeKind && active.Profile.Mode == "agent_bridge" {
				name = agentSwitchModel(g, active.Profile)
			}
			detail += "，仍使用 " + name
		}
		return detail
	}
	return ""
}

func (s *IntegrationState) missingHandoff(op generationUIOperation) bool {
	row := s.Handoff.Handoff
	return op.Kind == "handoffs" && s.HandoffOperation == op.Operation && row != nil &&
		row.Operation == op.Operation && row.Reference == (GenerationRef{ID: op.Profile, Revision: op.Revision}) && row.Status == "not_registered"
}

func (s *IntegrationState) pendingActionLabel(op generationUIOperation) string {
	if s.missingHandoff(op) {
		return "重试原切换"
	}
	return "核对原操作"
}

func (a *Controller) openGenerationHandoff(ref *GenerationRef) {
	s := &a.integrations
	if !s.Generation.HandoffAvailable || s.Busy || s.HandoffOperation != "" {
		return
	}
	s.HandoffOpen, s.HandoffLoading, s.HandoffReady, s.HandoffRef = true, true, false, nil
	s.HandoffRequest++
	req := s.HandoffRequest
	if ref != nil {
		chosen := *ref
		s.HandoffRef = &chosen
	}
	client, ok := a.accessClient()
	if !ok {
		s.HandoffLoading = false
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var value GenerationHandoffDirectory
		err := client.request(ctx, "GET", "/v1/generation/handoffs", nil, &value)
		a.dispatch(func() {
			if req != s.HandoffRequest || !s.HandoffOpen {
				return
			}
			s.HandoffLoading = false
			if err != nil {
				s.Error = "无法读取待提炼数量"
				return
			}
			s.Handoff, s.HandoffReady, s.Error = value, true, ""
		})
	}()
}

func (a *Controller) retryAgentHandoff(receipt *GenerationHandoffReceipt) {
	s := &a.integrations
	current := a.inlineAgentHandoff()
	client, ok := a.accessClient()
	if !ok || s.Busy || current == nil || *current != *receipt {
		return
	}
	if receipt.Status == "not_registered" {
		for _, op := range s.PendingOperations {
			if s.missingHandoff(op) {
				a.reviewPendingGeneration(op)
				return
			}
		}
	}
	if receipt.Status == "not_applied" && s.HandoffOperation == "" && s.Generation.HandoffAvailable &&
		!s.hasPendingGeneration() && a.generationCanUse(&receipt.Reference) && (s.Generation.Active == nil || *s.Generation.Active != receipt.Reference) {
		a.recordAndSendGenerationHandoff(client, receipt.Reference)
	}
}

func (a *Controller) startGenerationHandoff() {
	s := &a.integrations
	client, ok := a.accessClient()
	if ok && !s.Busy && s.HandoffReady && !s.HandoffLoading && s.HandoffOperation == "" && s.HandoffRef != nil && a.generationCanUse(s.HandoffRef) {
		a.recordAndSendGenerationHandoff(client, *s.HandoffRef)
	}
}

func (a *Controller) recordAndSendGenerationHandoff(client ProjectControlClient, ref GenerationRef) {
	s := &a.integrations
	op := generationUIOperation{Operation: integrationOperation(), Kind: "handoffs", Profile: ref.ID, Revision: ref.Revision}
	if err := a.recordGenerationOperation(op); err != nil {
		s.Error = "无法记录切换操作，尚未发送"
		return
	}
	s.AgentChoiceID, s.ProviderChoiceID = "", ""
	a.sendGenerationHandoff(client, op)
}

func (a *Controller) sendGenerationHandoff(client ProjectControlClient, op generationUIOperation) {
	s := &a.integrations
	ref := GenerationRef{ID: op.Profile, Revision: op.Revision}
	s.Busy, s.HandoffOpen, s.HandoffReady, s.HandoffOperation = true, false, false, op.Operation
	s.Handoff.Handoff = &GenerationHandoffReceipt{Operation: op.Operation, Reference: ref, Status: "applying"}
	revision := s.Generation.Revision
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var value GenerationHandoffDirectory
		err := client.request(ctx, "POST", "/v1/generation/handoffs", map[string]any{"profile": ref, "expected_revision": revision, "operation_id": op.Operation}, &value)
		a.dispatch(func() {
			s.Busy = false
			if err != nil {
				var rejected *ControlResponseError
				if errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 {
					s.Error = err.Error()
					s.Handoff.Handoff = &GenerationHandoffReceipt{Operation: op.Operation, Reference: ref, Status: "not_applied", Reason: rejected.Code}
					if a.finishGenerationOperation(op.Operation) {
						s.HandoffOperation = ""
					}
					return
				}
				s.Error = ""
				s.Handoff.Handoff = &GenerationHandoffReceipt{Operation: op.Operation, Reference: ref, Status: "unknown"}
			} else {
				s.Handoff, s.HandoffOpen, s.Error = value, false, ""
			}
			a.pollGenerationHandoff(op.Operation)
		})
	}()
}

func (a *Controller) refreshGenerationHandoffIfDue(now time.Time) {
	s := &a.integrations
	if s.Busy || s.Loading || now.Before(s.NextHandoffCheck) || !a.canDispatch() {
		return
	}
	op := s.HandoffOperation
	if op == "" {
		if receipt := s.activeHandoffReceipt(); receipt != nil && isConfirmingHandoffStatus(receipt.Status) {
			op = receipt.Operation
		}
	}
	if op == "" {
		for _, pending := range s.PendingOperations {
			if pending.Kind == "handoffs" {
				op = pending.Operation
				break
			}
		}
	}
	if op != "" {
		a.pollGenerationHandoff(op)
	}
}

func (a *Controller) pollGenerationHandoff(operation string) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy {
		return
	}
	s.Busy, s.HandoffOperation, s.NextHandoffCheck = true, operation, time.Now().Add(10*time.Second)
	go func() {
		var value GenerationHandoffDirectory
		var dir GenerationDirectory
		var err error
		for range 180 {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			err = client.request(ctx, "GET", "/v1/generation/handoffs/"+url.PathEscape(operation), nil, &value)
			cancel()
			if err != nil || value.Handoff == nil {
				break
			}
			snap := value
			a.dispatch(func() { s.Handoff = snap })
			if st := value.Handoff.Status; st == "applied" || st == "not_applied" || st == "unknown" || st == "result_unknown" {
				break
			}
			time.Sleep(time.Second)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		readErr := client.request(ctx, "GET", "/v1/generation", nil, &dir)
		a.dispatch(func() {
			s.Busy = false
			if readErr == nil {
				s.Generation = dir
			}
			if err != nil || value.Handoff == nil {
				var missing *ControlResponseError
				if readErr == nil && errors.As(err, &missing) && missing.Status == http.StatusNotFound && missing.Code == "not_found" {
					for _, op := range s.PendingOperations {
						if op.Kind == "handoffs" && op.Operation == operation {
							s.Handoff.Handoff, s.Error = &GenerationHandoffReceipt{Operation: operation, Reference: GenerationRef{ID: op.Profile, Revision: op.Revision}, Status: "not_registered"}, ""
							return
						}
					}
				}
				s.Error = "暂时无法读取切换结果，服务恢复后会自动核对"
				return
			}
			s.Handoff = value
			if readErr != nil {
				s.Error = "暂时无法读取当前模型，将继续核对切换结果"
				return
			}
			terminal := value.Handoff.Status == "applied" || value.Handoff.Status == "not_applied"
			if !terminal {
				if dir.ActiveHandoff != nil || dir.Active == nil || *dir.Active != value.Handoff.Reference {
					return
				}
				s.Handoff = GenerationHandoffDirectory{}
			}
			if !a.finishGenerationOperation(operation) {
				return
			}
			s.HandoffOperation, s.HandoffOpen, s.Error = "", false, ""
			if s.AgentModelPicker.ID == value.Handoff.Reference.ID && (terminal || (dir.Active != nil && *dir.Active == value.Handoff.Reference)) {
				a.closeAgentModelPicker()
			}
			if s.MessageScope == "generation" {
				s.Message, s.MessageScope = "", ""
			}
		})
	}()
}
