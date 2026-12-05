package settings

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type ProjectControlConfig struct {
	URL                 string `json:"url"`
	RegistryFile        string `json:"registry_file"`
	ManagementTokenFile string `json:"management_token_file"`
	PluginDir           string `json:"plugin_dir"`
}

type ProjectPolicy struct {
	Access      string `json:"access"`
	Capture     bool   `json:"capture"`
	AutoProcess bool   `json:"auto_process"`
}

type ProjectOverride struct {
	Access      *string `json:"access,omitempty"`
	Capture     *bool   `json:"capture,omitempty"`
	AutoProcess *bool   `json:"auto_process,omitempty"`
}

func (o ProjectOverride) Effective(defaults ProjectPolicy) ProjectPolicy {
	return o.EffectiveForAgent(defaults, "")
}

func (o ProjectOverride) EffectiveForAgent(defaults ProjectPolicy, agentDefault string) ProjectPolicy {
	if o.Access != nil {
		defaults.Access = *o.Access
	} else if agentDefault == "none" {
		defaults.Access = "none"
	}
	if o.Capture != nil {
		defaults.Capture = *o.Capture
	}
	if o.AutoProcess != nil {
		defaults.AutoProcess = *o.AutoProcess
	}
	return defaults
}

type AccessApplied = api.AppliedACL

type AccessProject struct {
	AutoCaptureReason    string                     `json:"auto_capture_reason,omitempty"`
	AutoCaptureActor     string                     `json:"auto_capture_actor,omitempty"`
	LastErrorAt          string                     `json:"last_error_at,omitempty"`
	FilteredCount        int                        `json:"filtered_count,omitempty"`
	RecentFiltered       []api.CaptureFilterEvent   `json:"recent_filtered,omitempty"`
	AutoCapture          *bool                      `json:"auto_capture,omitempty"`
	AutoCaptureVersion   int64                      `json:"auto_capture_version,omitempty"`
	AutoCaptureUpdatedAt string                     `json:"auto_capture_updated_at,omitempty"`
	ToolGraph            ToolGraphSettings          `json:"tool_graph"`
	ID                   string                     `json:"id"`
	Name                 string                     `json:"name"`
	Aliases              []string                   `json:"aliases"`
	Dataset              string                     `json:"dataset_id"`
	DatasetName          string                     `json:"dataset_name,omitempty"`
	Protected            bool                       `json:"protected,omitempty"`
	Status               string                     `json:"status"`
	DesiredRevision      int64                      `json:"desired_revision"`
	Overrides            map[string]ProjectOverride `json:"overrides"`
	Applied              map[string]AccessApplied   `json:"applied"`
	CodeEnabled          bool                       `json:"code_enabled"`
	CodeConfigured       bool                       `json:"code_configured"`
	CodeDataset          string                     `json:"code_dataset_id"`
}

func (p AccessProject) IsProtected() bool {
	const profiles = "ml-user-profiles"
	return p.Protected || p.Name == profiles || p.DatasetName == profiles || p.ID == profiles || p.Dataset == profiles
}

func (p AccessProject) EffectivePolicy(defaults ProjectPolicy, agent AccessAgent) ProjectPolicy {
	if p.IsProtected() {
		defaults = ProjectPolicy{Access: "none"}
	}
	return p.Overrides[agent.ID].EffectiveForAgent(defaults, agent.DefaultAccess)
}

func (p AccessProject) SyncLabel(agents ...AccessAgent) string {
	if p.Status == "transition" {
		return "同步中"
	}
	if !p.PermissionsReady(agents...) {
		return "权限未确认，自动操作暂缓"
	}
	return "已生效"
}

func (p AccessProject) PermissionsReady(agents ...AccessAgent) bool {
	if p.Status != "verified" || p.Dataset == "" {
		return false
	}
	for _, ag := range agents {
		if applied, ok := p.Applied[ag.ID]; !ok || applied.Status != "verified" || applied.Revision != p.DesiredRevision {
			return false
		}
	}
	for _, applied := range p.Applied {
		if applied.Status != "verified" || applied.Revision != p.DesiredRevision {
			return false
		}
	}
	return true
}

func (p AccessProject) PolicySyncUnconfirmed() bool { return p.Status == "unconfirmed" || p.Status == "transition" }

func (p AccessProject) AgentPolicyUnconfirmed(agentID string) bool {
	if p.PolicySyncUnconfirmed() {
		return true
	}
	applied, ok := p.Applied[agentID]
	return ok && applied.Status != "" && applied.Status != "verified"
}

type AccessAgent struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	Kind          string             `json:"kind"`
	DefaultAccess string             `json:"default_access,omitempty"`
	Installation  *AgentInstallation `json:"installation"`
}

type AgentInstallation struct {
	HostKind        string `json:"host_kind"`
	BindingFile     string `json:"binding_file"`
	BindingSHA      string `json:"binding_sha256"`
	NodeExecutable  string `json:"node_executable"`
	NodeSHA         string `json:"node_sha256"`
	PluginDir       string `json:"plugin_dir"`
	MarketplaceRoot string `json:"marketplace_root"`
	MarketplaceName string `json:"marketplace_name"`
	EnvFile         string `json:"env_file"`
	Home            string `json:"home"`
	HelperSHA       string `json:"helper_sha256"`
	ManifestSHA     string `json:"manifest_sha256"`
	Status          string `json:"status"`
}

type ProjectBinding struct {
	AgentID        string `json:"agent_id"`
	ProjectID      string `json:"project_id"`
	HostSessionKey string `json:"host_session_key"`
}

type AccessDirectory struct {
	ToolGraph       ToolGraphSettings `json:"tool_graph"`
	Revision        int64             `json:"revision"`
	Defaults        ProjectPolicy     `json:"defaults"`
	Agents          []AccessAgent     `json:"agents"`
	Projects        []AccessProject   `json:"projects"`
	Common          *AccessProject    `json:"common"`
	Bindings        []ProjectBinding  `json:"bindings"`
	CodexConnection *CodexConnection  `json:"codex_connection"`
}

func (d AccessDirectory) AgentByID(agentID string) AccessAgent {
	for _, ag := range d.Agents {
		if ag.ID == agentID {
			return ag
		}
	}
	return AccessAgent{ID: agentID}
}

type CodexConnection struct {
	InstanceID             string   `json:"instance_id"`
	Home                   string   `json:"codex_home"`
	Status                 string   `json:"status"`
	AgentRegistered        bool     `json:"agent_registered"`
	NewSessions            int      `json:"new_sessions"`
	ProjectConfigConflicts []string `json:"project_config_conflicts"`
	LegacyConsumers        []struct {
		PID    int    `json:"pid"`
		Script string `json:"script"`
	} `json:"legacy_consumers"`
	Preview *CodexConnectionPreview `json:"preview"`
}

type CodexConnectionPreview struct {
	BaselineSHA256  string   `json:"baseline_sha256,omitempty"`
	ProposedSHA     string   `json:"proposed_sha256"`
	DisabledPlugins []string `json:"disabled_plugins"`
	EnabledPlugin   string   `json:"enabled_plugin"`
}

type ProjectControlClient struct {
	Config ProjectControlConfig
	HTTP   *http.Client
}

func (c ProjectControlClient) controlPlaneClient() *controlplane.Client {
	return &controlplane.Client{Config: controlplane.Config{
		URL: c.Config.URL, RegistryFile: c.Config.RegistryFile,
		ManagementTokenFile: c.Config.ManagementTokenFile, PluginDir: c.Config.PluginDir,
	}, HTTP: c.HTTP}
}

type ProjectCheckboxPending struct {
	Project, Agent, Field string
	Value                 any
	Revision              int64
}

type ProjectAccessState struct {
	Directory                    AccessDirectory
	Loaded, Loading, Busy        bool
	Request                      uint64
	Next                         time.Time
	Message, DirectoryError      string
	Signature                    string
	Defaults                     ProjectPolicy
	DefaultsDirty                bool
	DefaultsRevision             int64
	OpenProject, SettingsSection string
	RevealQueueProject           string
	PermissionSaved              map[string]time.Time
	Queues                       map[string]*ProjectQueueState
	CheckboxPending              map[string]*ProjectCheckboxPending
	SidebarQueueIndex            int
	RemoveTarget                 *AccessProject
	RemoveOpen, RemoveBusy       bool
	RemoveError                  string
	RemoveSummaryLoading         bool
	RemoveSummaryLoaded          bool
	RemoveSummaryError           string
	RemoveSummaryRequest         uint64
	RemovePending                int
	RemoveProcessing             int
}

func (a *Controller) accessClient() (ProjectControlClient, bool) {
	if a.config.ProjectControl == nil || strings.TrimSpace(a.config.ProjectControl.URL) == "" {
		return ProjectControlClient{}, false
	}
	return ProjectControlClient{Config: *a.config.ProjectControl, HTTP: a.client.HTTP}, true
}

func (a *Controller) RefreshProjectDirectory() {
	if a.config.GenerationSetupOnly {
		return
	}
	client, ok := a.accessClient()
	if !ok || a.access.Loading || a.access.Busy || !a.canDispatch() {
		return
	}
	a.access.Loading, a.access.Next = true, time.Now().Add(15*time.Second)
	a.access.Request++
	req := a.access.Request
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		dir, err := client.directory(ctx)
		a.dispatch(func() {
			if req != a.access.Request {
				return
			}
			a.access.Loading = false
			if err != nil {
				a.access.DirectoryError = err.Error()
				if IsControlAuthDenied(err) || readingUnavailable(err) {
					a.invalidateReading("")
				}
				return
			}
			a.access.DirectoryError = ""
			a.ApplyAccessDirectory(dir)
		})
	}()
}

func (a *Controller) ApplyAccessDirectory(directory AccessDirectory) {
	if a.access.Loaded && directory.Revision < a.access.Directory.Revision {
		return
	}
	if directory.CodexConnection == nil {
		directory.CodexConnection = a.access.Directory.CodexConnection
	}
	directory.Projects = slices.DeleteFunc(slices.Clone(directory.Projects), AccessProject.IsProtected)
	data, _ := json.Marshal(directory)
	sig := fmt.Sprintf("%x", sha256.Sum256(data))
	changed := !a.access.Loaded || accessPolicyChanged(a.access.Directory, directory)
	a.confirmProjectCheckboxes(directory)
	a.access.Directory, a.access.Signature, a.access.Loaded = directory, sig, true
	if a.access.RemoveTarget != nil && !a.access.RemoveBusy && !directoryHasExactProject(directory.Projects, a.access.RemoveTarget.ID, a.access.RemoveTarget.Dataset) {
		a.clearProjectRemoveDialog()
	}
	if !a.access.DefaultsDirty {
		a.access.Defaults, a.access.DefaultsRevision = directory.Defaults, directory.Revision
	}
	previous := a.config
	registered := make(map[string]Project, len(directory.Projects))
	for _, r := range directory.Projects {
		p := Project{ID: r.ID, Name: r.Name, Dataset: r.Dataset, CodeEnabled: r.CodeEnabled, CodeDataset: r.CodeDataset}
		if len(r.Aliases) > 0 {
			p.Path = r.Aliases[0]
		}
		registered[p.ID] = p
	}
	projects := make([]Project, 0, len(registered))
	for _, old := range previous.Projects {
		if p, ok := registered[old.ID]; ok {
			projects = append(projects, p)
			delete(registered, old.ID)
		}
	}
	for _, r := range directory.Projects {
		if p, ok := registered[r.ID]; ok {
			projects = append(projects, p)
			delete(registered, r.ID)
		}
	}
	a.config.Projects, a.config.Common = projects, nil
	if directory.Common != nil && directory.Common.Dataset != "" {
		a.config.Common = []Project{{ID: directory.Common.ID, Name: "通用记忆", Dataset: directory.Common.Dataset}}
	}
	a.setConfig(a.config)
	if a.host.ProjectsChanged != nil {
		a.host.ProjectsChanged(previous, a.config)
	}
	if changed {
		a.setReadingPolicyRevision(sig)
	}
}

func accessPolicyChanged(before, after AccessDirectory) bool {
	encode := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	agentDefs := func(agents []AccessAgent) map[string]string {
		m := make(map[string]string, len(agents))
		for _, ag := range agents {
			m[ag.ID] = ag.DefaultAccess
		}
		return m
	}
	if before.Defaults != after.Defaults || encode(agentDefs(before.Agents)) != encode(agentDefs(after.Agents)) {
		return true
	}
	stripNonPolicy := func(p *AccessProject) {
		p.Name, p.Aliases, p.ToolGraph = "", nil, ToolGraphSettings{}
		p.AutoCapture, p.AutoCaptureVersion, p.AutoCaptureUpdatedAt, p.AutoCaptureActor, p.AutoCaptureReason = nil, 0, "", "", ""
		p.LastErrorAt, p.FilteredCount, p.RecentFiltered = "", 0, nil
	}
	for _, old := range before.Projects {
		for _, cur := range after.Projects {
			if old.ID != cur.ID {
				continue
			}
			stripNonPolicy(&old)
			stripNonPolicy(&cur)
			if encode(old) != encode(cur) {
				return true
			}
			break
		}
	}
	return before.Common != nil && encode(before.Common) != encode(after.Common)
}

func (a *Controller) mutateAccess(operation func(context.Context, ProjectControlClient, int64) (AccessDirectory, error), onSuccess ...func()) {
	client, ok := a.accessClient()
	if !ok || !a.access.Loaded || a.access.Busy {
		return
	}
	a.access.Busy, a.access.Loading, a.access.Message = true, false, "正在保存并核对实际权限…"
	a.access.Request++
	req, rev := a.access.Request, a.access.Directory.Revision
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 125*time.Second)
		defer cancel()
		dir, err := operation(ctx, client, rev)
		a.dispatch(func() {
			if req != a.access.Request {
				return
			}
			a.access.Busy = false
			if err != nil {
				a.access.Message = err.Error()
				return
			}
			for _, fn := range onSuccess {
				fn()
			}
			a.ApplyAccessDirectory(dir)
			a.access.Message = "设置已保存；生效状态以官方核对结果为准"
		})
	}()
}

// --- Project & common agent access overrides ---

func (a *Controller) saveAccessOverride(projectID, agentID, field string, value any, clearOnClientErr bool) {
	client, ok := a.accessClient()
	key := projectID + "/" + agentID
	if !ok || projectID == "" || agentID == "" || !a.access.Loaded || a.access.Busy || a.access.CheckboxPending[key] != nil || !a.canDispatch() {
		return
	}
	if a.access.CheckboxPending == nil {
		a.access.CheckboxPending = map[string]*ProjectCheckboxPending{}
	}
	pending := &ProjectCheckboxPending{Project: projectID, Agent: agentID, Field: field, Value: value, Revision: a.access.Directory.Revision}
	a.access.CheckboxPending[key] = pending
	a.access.Busy, a.access.Loading, a.access.Message = true, false, ""
	a.access.Request++
	req := a.access.Request
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 125*time.Second)
		defer cancel()
		dir, err := client.overrides(ctx, pending.Revision, projectID, agentID, map[string]any{"access": value})
		a.dispatch(func() {
			if req != a.access.Request {
				return
			}
			a.access.Busy = false
			if err != nil {
				a.access.Message = "未能确认修改，请核对后再操作：" + err.Error()
				if status, ok := httpStatusCode(err); clearOnClientErr && ok {
					switch status {
					case 409:
						delete(a.access.CheckboxPending, key)
						a.RefreshProjectDirectory()
					case 400, 403, 404:
						delete(a.access.CheckboxPending, key)
					}
				} else if strings.Contains(err.Error(), "设置已变化") {
					delete(a.access.CheckboxPending, key)
					a.RefreshProjectDirectory()
				}
				return
			}
			a.ApplyAccessDirectory(dir)
		})
	}()
}

func (a *Controller) saveProjectCheckbox(project, agent, field string, value any) {
	if field == "access" {
		a.saveAccessOverride(project, agent, field, value, false)
	}
}

func (a *Controller) SaveCommonAgentAccess(commonID, agentID, access string) {
	if access == "none" || access == "read" {
		a.saveAccessOverride(commonID, agentID, "common_access", access, true)
	}
}

func (a *Controller) confirmProjectCheckboxes(directory AccessDirectory) {
	confirm := func(key string, pending *ProjectCheckboxPending, actual any) {
		delete(a.access.CheckboxPending, key)
		if actual != pending.Value {
			a.access.Message = "设置已由其他操作更新，已显示最新值。"
		} else if len(a.access.CheckboxPending) == 0 {
			a.access.Message = ""
			if a.access.PermissionSaved == nil {
				a.access.PermissionSaved = map[string]time.Time{}
			}
			a.access.PermissionSaved[key] = time.Now().Add(2 * time.Second)
		}
	}
	for key, pending := range a.access.CheckboxPending {
		if directory.Revision <= pending.Revision {
			continue
		}
		if pending.Field == "common_access" {
			if directory.Common != nil && directory.Common.ID == pending.Project && directory.Common.PermissionsReady(directory.Agents...) {
				confirm(key, pending, CommonAgentAccessForAgent(*directory.Common, directory.Defaults, directory.AgentByID(pending.Agent)))
			}
			continue
		}
		for _, p := range directory.Projects {
			if p.ID == pending.Project && p.PermissionsReady(directory.Agents...) {
				confirm(key, pending, p.EffectivePolicy(directory.Defaults, directory.AgentByID(pending.Agent)).Access)
			}
		}
	}
}

func CommonAgentAccess(common AccessProject, agentID string) string {
	return CommonAgentAccessForAgent(common, ProjectPolicy{Access: "maintain"}, AccessAgent{ID: agentID})
}

func CommonAgentAccessForAgent(common AccessProject, defaults ProjectPolicy, agent AccessAgent) string {
	if eff := common.Overrides[agent.ID].EffectiveForAgent(defaults, agent.DefaultAccess); eff.Access == "read" || eff.Access == "maintain" {
		return "read"
	}
	return "none"
}

func (a *Controller) CommonAccessLabel() string {
	dir := a.access.Directory
	if dir.Common == nil || len(dir.Agents) == 0 {
		return ""
	}
	readable := 0
	for _, ag := range dir.Agents {
		if CommonAgentAccessForAgent(*dir.Common, dir.Defaults, ag) == "read" {
			readable++
		}
	}
	return fmt.Sprintf("Agent 权限 · %d/%d 只读", readable, len(dir.Agents))
}

func AgentDisplayName(name string) string {
	name = strings.TrimPrefix(strings.TrimPrefix(name, "本机 "), "本地 ")
	switch name {
	case "TraeX":
		return "TRAE CLI"
	case "TRAE IDE":
		return "TRAE CN"
	}
	return name
}

func accessTierDesc(access string) string {
	switch access {
	case "maintain":
		return "读取、写入并维护该项目记忆"
	case "read":
		return "仅允许检索与读取已有记忆，不可写入"
	default:
		return "禁止访问此项目的记忆与原始记录"
	}
}

var v4TriAccessOptions = []kitui.SelectOption{{Value: "none", Label: "不可访问"}, {Value: "read", Label: "只读"}, {Value: "maintain", Label: "读写"}}

func (a *Controller) agentPolicyEditor(c *ui.Context, p AccessProject, agent AccessAgent) {
	tok := a.tokens()
	actual := p.EffectivePolicy(a.access.Directory.Defaults, agent)
	currentVal := actual.Access
	if currentVal != "read" && currentVal != "maintain" {
		currentVal = "none"
	}
	key := p.ID + "/" + agent.ID
	pending := a.access.CheckboxPending[key]
	saving, errText, displayVal := pending != nil && a.access.Busy, "", currentVal
	if saving {
		if pv, ok := pending.Value.(string); ok {
			displayVal = pv
		}
	} else if pending != nil {
		errText = "尚未确认保存，已保留原权限"
		if a.access.Message != "" {
			errText = "尚未确认保存：" + a.access.Message
		}
	}
	agentName := AgentDisplayName(agent.Name)
	ui.Row(c.Key("agent-policy-" + key)).AlignItems(ui.Center).Gap(sp2).Children(func() {
		ui.Column(c.Key("project-access-"+key+"-wrap")).AlignItems(ui.End).Gap(4).Shrink(0).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(sp2).Shrink(0).Children(func() {
				if saving {
					ui.Row(c).AlignItems(ui.Center).Gap(4).Shrink(0).Children(func() {
						kitui.Spinner(c, tok)
						ui.Text(c, "保存中…").Font(kitui.FontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text3).SingleLine()
					})
				}
				label := "访问权限"
				if agentName != "" {
					label = agentName + " 访问权限"
				}
				kitui.Select(c, tok, "project-access-"+key, label, displayVal, v4TriAccessOptions, a.access.Busy || pending != nil || saving, errText != "", func(next string) {
					a.saveProjectCheckbox(p.ID, agent.ID, "access", next)
				})
			})
			if errText != "" {
				ui.Text(c, errText).Font(kitui.FontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Danger).LineHeight(1.35)
			}
		})
		if pending != nil && !a.access.Busy {
			kitui.SmallButton(c, tok, "重新核对", kitui.IconRefresh, a.RefreshProjectDirectory).Disabled(a.access.Loading).Tooltip(a.access.Message)
		}
	})
}

func (a *Controller) commonDatasetSettings(c *ui.Context) {
	tok, dir := a.tokens(), a.access.Directory
	ui.Text(c, "通用记忆数据组").Font(kitui.FontUI).FontSize(fsBody).FontWeight(600).TextColor(tok.Text1)
	switch {
	case !a.access.Loaded:
		ui.Text(c, "正在读取通用记忆权限配置…").Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text3)
	case dir.Common != nil:
		ui.Text(c, dir.Common.SyncLabel(dir.Agents...)).Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text2)
	default:
		ui.Text(c, "尚未准备通用记忆数据组，准备后可按 Agent 开启只读权限。").Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text3).LineHeight(1.5)
	}
	kitui.TextButton(c, tok, "准备／核对通用记忆", nil).Disabled(!a.access.Loaded || a.access.Busy).OnClick(func() {
		a.mutateAccess(func(ctx context.Context, client ProjectControlClient, revision int64) (AccessDirectory, error) {
			var result AccessDirectory
			path := "/v1/common"
			if dir.Common != nil {
				path += "/reconcile"
			}
			return result, client.request(ctx, "POST", path, map[string]any{"expected_revision": revision}, &result)
		})
	})
	if !a.access.Loaded || dir.Common == nil {
		return
	}
	common := *dir.Common
	ui.Column(c).FillWidth().Padding(sp3, 0, 0, 0).Gap(sp2).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		ui.Text(c, "Agent 访问权限").Font(kitui.FontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Text1)
		ui.Text(c, "新接入的 Agent 默认不可访问；可按需开启只读权限（通用记忆不支持 Agent 写入）。").Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text3).LineHeight(1.45)
		if len(dir.Agents) == 0 {
			ui.Text(c, "尚未连接任何 Agent").Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text3)
			return
		}
		renderRows := func() {
			for _, ag := range dir.Agents {
				agent, current, key := ag, CommonAgentAccessForAgent(common, dir.Defaults, ag), common.ID+"/"+ag.ID
				pending := a.access.CheckboxPending[key]
				saving, savedRecently, displayVal := pending != nil && a.access.Busy, pending == nil && time.Now().Before(a.access.PermissionSaved[key]), current
				if saving {
					if pv, ok := pending.Value.(string); ok {
						displayVal = pv
					}
				}
				selected, disabled := 0, a.access.Busy || pending != nil
				if displayVal == "read" {
					selected = 1
				}
				ui.Column(c.Key("common-access-row-" + key)).FillWidth().Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
						agentLogo(tok, c, accessAgentIcon(agent), 18)
						ui.Column(c).Grow(1).MinWidth(0).Gap(0).Children(func() {
							ui.Text(c, AgentDisplayName(agent.Name)).Font(kitui.FontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Text1).SingleLine().MaxLines(1)
							switch {
							case saving:
								ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
									kitui.Spinner(c, tok)
									ui.Text(c, "保存中…").Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text3).SingleLine()
								})
							case savedRecently:
								ui.Text(c, "已保存").Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.OK).SingleLine()
							case pending != nil:
								ui.Text(c, "待核对").Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Danger).SingleLine()
							case common.AgentPolicyUnconfirmed(agent.ID):
								ui.Text(c, "权限未确认").Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Danger).SingleLine()
							}
						})
						seg := kitui.Segmented(c, tok, "common-access-seg-"+key, AgentDisplayName(agent.Name)+" 通用记忆访问权限", &selected, []string{"不可访问", "只读"}, func() {
							if disabled {
								return
							}
							next := "none"
							if selected == 1 {
								next = "read"
							}
							if next != current {
								a.SaveCommonAgentAccess(common.ID, agent.ID, next)
							}
						})
						if disabled {
							seg.Disabled(true).Opacity(0.55)
						}
					})
					if pending != nil && !a.access.Busy {
						errText := "尚未确认保存，已保留原权限"
						if a.access.Message != "" {
							errText = "尚未确认保存：" + a.access.Message
						}
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Children(func() {
							ui.Text(c, errText).Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Danger).Grow(1).MinWidth(0).MaxLines(2)
							kitui.SmallButton(c, tok, "重新核对", kitui.IconRefresh, a.RefreshProjectDirectory).Disabled(a.access.Loading)
						})
					}
				})
			}
		}
		if len(dir.Agents) > 6 {
			ui.Scroll(c.Key("common-access-scroll")).FillWidth().MaxHeight(260).TrackScroll(&a.commonAccessScroll).Gap(sp2).Children(renderRows)
		} else {
			ui.Column(c).FillWidth().Gap(sp2).Children(renderRows)
		}
		if a.access.Message != "" && len(a.access.CheckboxPending) == 0 {
			ui.Text(c, a.access.Message).Font(kitui.FontUI).FontSize(fsCaption).TextColor(tok.Text3).LineHeight(1.45)
		}
	})
}

// --- Project remove dialog & flow ---

func directoryHasExactProject(projects []AccessProject, id, dataset string) bool {
	return slices.ContainsFunc(projects, func(p AccessProject) bool { return p.ID == id && api.SameDataset(p.Dataset, dataset) })
}

func (a *Controller) projectRemoveSection(c *ui.Context, p AccessProject) {
	tok := a.tokens()
	kitui.Group(c.Key("project-danger-section-"+p.ID), tok, "危险操作", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key: "proj-remove-row-" + p.ID, Title: "解除项目托管",
			Desc: "仅解除 Memlane 托管，引擎中已有记忆与已留存原始会话会保留，后续可在「新建项目」中选择已有数据组重新接回。",
			Control: func() {
				kitui.SmallButton(c, tok, "移除项目", nil, func() { a.openProjectRemoveDialog(p) }).
					TextColor(tok.Danger).Disabled(a.access.Busy || a.access.RemoveBusy || a.config.ProjectControl == nil || !a.canDispatch())
			},
		})
	})
}

func (a *Controller) clearProjectRemoveDialog() {
	s := &a.access
	s.RemoveTarget, s.RemoveOpen, s.RemoveError = nil, false, ""
	s.RemoveSummaryLoading, s.RemoveSummaryLoaded, s.RemoveSummaryError, s.RemovePending, s.RemoveProcessing = false, false, "", 0, 0
	s.RemoveSummaryRequest++
}

func (a *Controller) openProjectRemoveDialog(p AccessProject) {
	if p.IsProtected() || a.access.RemoveBusy {
		return
	}
	target := p
	s := &a.access
	s.RemoveTarget, s.RemoveOpen, s.RemoveError = &target, true, ""
	s.RemoveSummaryLoading, s.RemoveSummaryLoaded, s.RemoveSummaryError, s.RemovePending, s.RemoveProcessing = false, false, "", 0, 0
	a.loadProjectRemoveSummary(target)
}

func (a *Controller) loadProjectRemoveSummary(target AccessProject) {
	s := &a.access
	if !a.canDispatch() {
		s.RemoveSummaryLoading, s.RemoveSummaryLoaded, s.RemoveSummaryError = false, false, "当前窗口未就绪，无法读取待处理任务数"
		return
	}
	client, ok := a.accessClient()
	if !ok {
		s.RemoveSummaryLoading, s.RemoveSummaryLoaded, s.RemoveSummaryError = false, false, "项目管理服务不可用，无法读取待处理任务数"
		return
	}
	s.RemoveSummaryRequest++
	reqID := s.RemoveSummaryRequest
	s.RemoveSummaryLoading, s.RemoveSummaryLoaded, s.RemoveSummaryError = true, false, ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var view api.ProjectView
		err := client.request(ctx, "GET", "/v1/projects/"+url.PathEscape(target.ID), nil, &view)
		a.dispatch(func() {
			if reqID != s.RemoveSummaryRequest || s.RemoveTarget == nil || s.RemoveTarget.ID != target.ID {
				return
			}
			s.RemoveSummaryLoading = false
			if err != nil {
				s.RemoveSummaryError, s.RemoveSummaryLoaded = firstNonEmptyText(ControlUserError(err), err.Error()), false
				return
			}
			if view.ID != target.ID || !api.SameDataset(view.DatasetID, target.Dataset) {
				a.clearProjectRemoveDialog()
				return
			}
			s.RemoveSummaryLoaded, s.RemoveSummaryError = true, ""
			s.RemovePending, s.RemoveProcessing = max(0, max(view.InboxPending, view.Inbox.Pending)), max(0, max(view.InboxProcessing, view.Inbox.Processing))
		})
	}()
}

func (a *Controller) projectRemoveModal(c *ui.Context) {
	tok, s := a.tokens(), &a.access
	if s.RemoveTarget == nil || !s.RemoveOpen {
		return
	}
	target := *s.RemoveTarget
	displayName := firstNonEmptyText(target.Name, target.ID)
	kitui.Dialog(c, tok, &s.RemoveOpen, kitui.DialogOptions{
		Key: "project-remove-dialog-" + target.ID, Title: fmt.Sprintf("移除项目『%s』？", displayName),
		Width: kitui.DialogSmall, Danger: true, CancelText: "取消", ConfirmText: "确认移除", ConfirmLabel: "确认移除项目：" + displayName,
		Hint: "移除后不会删除已有记忆（确认按钮不绑定回车键）", CancelDisabled: s.RemoveBusy,
		ConfirmDisabled: s.RemoveBusy || s.RemoveSummaryLoading || !s.RemoveSummaryLoaded || s.RemoveSummaryError != "",
		OnCancel:        func() { if !s.RemoveBusy { a.clearProjectRemoveDialog() } },
		OnConfirm:       a.confirmRemoveProject,
		Body: func() {
			kitui.Text(c, tok, "移除项目仅解除 Memlane 托管，引擎中已有记忆与已留存原始会话会保留；后续可在「新建项目」中选择已有数据组重新接回。", kitui.RoleBody).FontSize(fsBody).TextColor(tok.Text1).LineHeight(1.6)
			switch {
			case s.RemoveSummaryLoading:
				kitui.Text(c, tok, "正在获取当前待处理任务数…", kitui.RoleMeta).LineHeight(1.5)
			case s.RemoveSummaryError != "":
				ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
					kitui.Text(c, tok, "无法获取待处理任务数："+s.RemoveSummaryError, kitui.RoleMeta).TextColor(tok.Danger).LineHeight(1.5).Grow(1)
					kitui.SmallButton(c, tok, "重试", kitui.IconRefresh, func() { a.loadProjectRemoveSummary(target) }).Disabled(s.RemoveSummaryLoading || s.RemoveBusy)
				})
			case s.RemoveSummaryLoaded:
				if s.RemovePending == 0 && s.RemoveProcessing == 0 {
					kitui.Text(c, tok, "当前无待提炼或进行中的任务。", kitui.RoleMeta).LineHeight(1.5)
				}
				if s.RemovePending > 0 {
					kitui.Text(c, tok, fmt.Sprintf("待提炼 %d 条：移除后将取消，不再启动提炼。", s.RemovePending), kitui.RoleMeta).TextColor(tok.Warning).LineHeight(1.5)
				}
				if s.RemoveProcessing > 0 {
					kitui.Text(c, tok, fmt.Sprintf("正在提炼 %d 条：已发出给模型的在途请求会自然结束，不会再写入当前项目目录。", s.RemoveProcessing), kitui.RoleMeta).TextColor(tok.Warning).LineHeight(1.5)
				}
			}
			if s.RemoveError != "" {
				kitui.Text(c, tok, s.RemoveError, kitui.RoleMeta).TextColor(tok.Danger).LineHeight(1.5)
			}
		},
	})
	if !s.RemoveOpen && !s.RemoveBusy {
		a.clearProjectRemoveDialog()
	}
}

func (a *Controller) confirmRemoveProject() {
	s := &a.access
	if s.RemoveBusy || s.RemoveTarget == nil || !s.RemoveSummaryLoaded || s.RemoveSummaryLoading || s.RemoveSummaryError != "" || !a.canDispatch() {
		return
	}
	client, ok := a.accessClient()
	if !ok {
		s.RemoveError = "项目管理服务不可用，无法移除项目"
		return
	}
	target := *s.RemoveTarget
	if target.IsProtected() {
		s.RemoveError = "受保护项目不可移除"
		return
	}
	s.RemoveBusy, s.RemoveError = true, ""
	authEpoch := a.authEpoch()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := client.deleteProject(ctx, target.ID, target.Dataset)
		var dir AccessDirectory
		var dirErr error
		if err == nil {
			dir, dirErr = client.directory(ctx)
		}
		a.dispatch(func() {
			s.RemoveBusy = false
			if authEpoch != a.authEpoch() {
				if !directoryHasExactProject(s.Directory.Projects, target.ID, target.Dataset) ||
					(err == nil && dirErr == nil && !directoryHasExactProject(dir.Projects, target.ID, target.Dataset)) {
					a.clearProjectRemoveDialog()
					if s.OpenProject == target.ID && !directoryHasExactProject(s.Directory.Projects, target.ID, target.Dataset) {
						s.OpenProject = ""
					}
					if err == nil && dirErr == nil {
						a.ApplyAccessDirectory(dir)
					}
				}
				return
			}
			if err != nil {
				s.RemoveError = firstNonEmptyText(ControlUserError(err), err.Error())
				return
			}
			a.clearProjectRemoveDialog()
			a.invalidateReading(target.Dataset)
			if s.OpenProject == target.ID {
				s.OpenProject = ""
			}
			if dirErr == nil {
				a.ApplyAccessDirectory(dir)
			} else {
				updated := s.Directory
				updated.Projects = slices.DeleteFunc(slices.Clone(updated.Projects), func(p AccessProject) bool { return p.ID == target.ID })
				a.ApplyAccessDirectory(updated)
				a.RefreshProjectDirectory()
			}
			a.navigateOverview()
		})
	}()
}
