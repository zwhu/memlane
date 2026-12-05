package app

import (
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/app/api"
	appgraph "github.com/zwhu/memlane/app/graph"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/app/shell"
)

type (
	GraphHost = appgraph.Host
	graphLoad = appgraph.LoadResult
)

func RegisterGraph(dir string) (*GraphHost, error)     { return appgraph.Register(dir) }
func RegisterGraphFS(assets fs.FS) (*GraphHost, error) { return appgraph.RegisterFS(assets) }

var embeddedGraph = sync.OnceValues(func() (fs.FS, error) {
	return fs.Sub(memlane.RuntimeAssets, "web/official-graph/dist")
})

func (a *App) initGraph(dir string) {
	adapter := appShellAdapter{a}
	assets, _ := embeddedGraph()
	a.graphController.Controller = appgraph.New(appgraph.Deps{
		Router: adapter, Fence: adapter, Theme: adapter, AssetsDir: dir, EmbeddedAssets: assets,
		CurrentProject:      func() (shell.ProjectRef, bool) { p, ok := a.current(); return projectRef(p), ok },
		IsSetupOnly:         a.isSetupOnlyRuntime,
		IsWindowHidden:      func() bool { return a.windowHidden || a.windowInactive },
		HasControl:          func() bool { return a.Config.ProjectControl != nil },
		ToolGraphSupported:  a.toolGraphSupported,
		CodeSearchSupported: a.codeSearchSupported,
		OnOpenSettings:      a.openSettingsFromDeferredBanner,
		OnPreviewToolGraph:  a.previewToolGraph,
		OnOpenNodeSource:    a.graphSource,
		OnLoadPending:       func(p shell.ProjectRef) { a.loadGraphPending(desktopProject(p)) },
		RenderPendingHint:   func(c *ui.Context, p shell.ProjectRef) { a.graphPendingHint(c, desktopProject(p)) },
		OnWindowClosed:      a.startupDeferred.stopAllTimers,
		OnRenderError: func(err error) {
			if a.page == "图谱" {
				a.graphController.Error = err.Error()
			}
		},
	})
}

func (a *App) configureGraphTransport() {
	g := &a.graphController.Controller
	g.ClientFactory, g.Dispatcher = nil, nil
	if a.Update == nil {
		return
	}
	g.Dispatcher = shell.DispatchFunc(a.Update)
	client := a.Client
	if control, ok := a.accessClient(); ok {
		g.ClientFactory = func() (*api.Client, error) {
			if _, err := readingIdentity(Client{Config: client.Config}); err != nil {
				return nil, err
			}
			return newAppAPIClient(control)
		}
	}
}

func (a *App) BindGraphWindow(win *mygo.Window) { a.graphController.BindWindow(win) }
func (a *App) verifyGraphAssetsAsync()          { a.configureGraphTransport(); a.graphController.VerifyAssetsAsync() }
func (a *App) EnsureGraphAttached()             { a.configureGraphTransport(); a.graphController.EnsureAttached() }
func (a *App) PrewarmGraph()                    { a.configureGraphTransport(); a.graphController.Prewarm() }
func (a *App) AttachGraph(win *mygo.Window) error {
	a.configureGraphTransport()
	return a.graphController.Attach(win)
}
func (a *App) loadGraph()                 { a.configureGraphTransport(); a.graphController.Load() }
func (a *App) graphView(c *ui.Context)    { a.graphController.RenderView(c) }
func (a *App) resetGraphView(mode string) { a.graphController.ResetView(mode) }
func (a *App) cancelGraphLoad()           { a.graphController.CancelLoad() }
func (a *App) reloadGraphAssetsAfterOwnerSwitch(dir string) {
	a.configureGraphTransport()
	a.graphController.ReloadAssets(dir, a.page == "图谱")
}

func (a *App) graphSource() {
	p, ok := a.current()
	if !ok || a.graphController.Selection == "" || a.Update == nil {
		return
	}
	a.graphController.SourceError = ""
	id := appgraph.SourceDocumentID(a.graphController.Selection)
	if id == "" {
		a.graphController.SourceError = "该节点为聚合概念，没有对应的单篇来源文档。"
		return
	}
	dataset, adapter, client, update := p.Dataset, appShellAdapter{a}, a.Client, a.Update
	fence := shell.CaptureFence(adapter)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		i, err := client.documentByID(ctx, dataset, id)
		update(func() {
			if !fence.Valid(adapter) {
				return
			}
			if err != nil {
				a.graphController.SourceError = "未能读取该节点的来源记忆文档，可能已被清理或尚未同步。"
				return
			}
			a.graphController.SourceError = ""
			a.navigate("知识", a.project)
			a.selectItem(a.state(), i)
		})
	}()
}

type graphPendingState struct {
	Project, Dataset, Identity string
	Revision                   int64
	Request                    uint64
	Busy                       bool
	Error                      string
	Preview                    *settings.ToolGraphPreview
}

func (a *App) toolGraphSupported() bool {
	if client, ok := a.accessClient(); ok {
		if caps, ok := settings.ProjectControlClient(client).CachedCapabilities(); ok && caps.EngineReady {
			if caps.ToolGraphSupported() {
				if a.graphPending.Preview != nil && !a.graphPending.Preview.IsSupported() {
					a.graphPending.Preview = nil
				}
				return true
			}
			return false
		}
	}
	return a.graphPending.Preview == nil || a.graphPending.Preview.IsSupported()
}

func (a *App) codeSearchSupported() bool {
	if client, ok := a.accessClient(); ok {
		if caps, ok := settings.ProjectControlClient(client).CachedCapabilities(); ok {
			return caps.CodeSearchSupported()
		}
	}
	return true
}

func (a *App) loadGraphPending(p Project) {
	client, ok := a.accessClient()
	if !ok || a.Update == nil {
		return
	}
	revision, identity, epoch := a.access.Directory.Revision, a.readingIdentity, a.epoch
	if !a.toolGraphSupported() {
		unsupported := false
		a.graphPending = graphPendingState{
			Project: p.ID, Dataset: p.Dataset, Identity: identity, Revision: revision,
			Request: a.graphPending.Request + 1, Preview: &settings.ToolGraphPreview{Supported: &unsupported},
		}
		return
	}
	request := a.graphPending.Request + 1
	a.graphPending = graphPendingState{Project: p.ID, Dataset: p.Dataset, Identity: identity, Revision: revision, Request: request, Busy: true}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		var preview settings.ToolGraphPreview
		err := client.request(ctx, "GET", "/v1/projects/"+url.PathEscape(p.ID)+"/tool-graph/preview", nil, &preview)
		a.Update(func() {
			s := &a.graphPending
			if request != s.Request || epoch != a.epoch || identity != a.readingIdentity || revision != a.access.Directory.Revision {
				return
			}
			s.Busy = false
			if err != nil {
				if settings.IsUnsupportedCapabilityError(err) {
					unsupported := false
					s.Preview, s.Error = &settings.ToolGraphPreview{Supported: &unsupported}, ""
					return
				}
				s.Error = "暂无法核对可建图的工具记录"
				return
			}
			if !preview.IsSupported() {
				s.Preview, s.Error = &preview, ""
				return
			}
			if preview.Sessions < 0 || preview.Steps < 0 {
				s.Error = "暂无法核对可建图的工具记录"
				return
			}
			s.Preview = &preview
		})
	}()
}

func (a *App) graphPendingHint(c *ui.Context, p Project) {
	s := a.graphPending
	if s.Project != p.ID || s.Dataset != p.Dataset || s.Identity != a.readingIdentity || s.Revision != a.access.Directory.Revision {
		return
	}
	if s.Preview != nil && !s.Preview.IsSupported() {
		return
	}
	label, dotState := s.Error, "fail"
	if s.Busy {
		label, dotState = "正在核对可建图的工具记录…", "run"
	}
	if s.Preview != nil && s.Preview.Steps > 0 {
		label, dotState = fmt.Sprintf("当前可建图：缓存中的 %d 个会话 · %d 条工具记录 · 建图消耗较多 LLM Token", s.Preview.Sessions, s.Preview.Steps), "idle"
	}
	if s.Preview != nil && settings.ToolGraphActive(s.Preview.Job) {
		if label == "" {
			label = "已有建图任务进行中"
		} else {
			label += "（已有建图任务进行中）"
		}
		dotState = "run"
	}
	if label == "" {
		return
	}
	ui.Row(c).Shrink(0).MinHeight(32).Padding(sp1, sp4).Gap(sp2).AlignItems(ui.Center).
		Background(tok.Fill1).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
		v4StatusDot(c, dotState)
		ui.Text(c, label).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text2).Grow(1).MinWidth(0).MaxLines(2)
	})
}

func (a *App) previewToolGraph(project string) {
	a.syncSettingsTransport()
	a.settingsController.PreviewToolGraph(project)
}
