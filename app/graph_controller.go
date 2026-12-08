package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/egoist/mygo"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
)

const graphModeEntity = "实体关系"

type graphDeps struct {
	app            *App
	Shell          shell.Context
	Client         *api.Client
	AssetsDir      string
	EmbeddedAssets fs.FS

	OnOpenNodeSource func()
}

type graphController struct {
	graphDeps
	Mode                       string
	Host                       *GraphHost
	Window                     *mygo.Window
	WindowClosed               bool
	Selection, Error           string
	SourceError                string
	Loading                    bool

	Assets                         map[string][]byte
	AssetsCheck                    *assetCheck
	AssetsChecked, AttachRequested bool
	AssetsErr, AttachErr           error
	AttachHost                     func(*GraphHost) error
	PendingLoad                    *graphLoad
	LoadRequest                    uint64
	cancelLoad                     context.CancelFunc
}

type assetCheck struct {
	done   chan struct{}
	assets map[string][]byte
	err    error
}

type graphLoad struct {
	fence   shell.FenceSnapshot
	request uint64
	project shell.ProjectRef
	dataset string
	data    graphPayload
}

func newGraphController(deps graphDeps) graphController {
	ensureGraphProtocolAndBridge()
	return graphController{graphDeps: deps, Mode: graphModeEntity}
}

func (g *graphController) BindWindow(win *mygo.Window) {
	if win == nil || g.Window != nil {
		return
	}
	g.Window = win
	g.WindowClosed = win.IsDestroyed()
	if g.WindowClosed {
		return
	}
	win.OnClosed(func() {
		g.WindowClosed = true
		g.CancelLoad()
		if g.Host != nil {
			g.Host.Close()
		}
		if g.app != nil {
			g.app.startupDeferred.stopAllTimers()
		}
	})
}

func verifyAssets(dir string, embedded fs.FS) (map[string][]byte, error) {
	if dir != "" {
		return validateDirGraphAssets(dir)
	}
	return validateFSGraphAssets(embedded)
}

func (g *graphController) VerifyAssetsAsync() {
	if g.WindowClosed || g.Host != nil || g.AttachErr != nil || g.AssetsChecked ||
		g.AssetsCheck != nil || !g.Shell.CanDispatch() || (g.Window == nil && g.AttachHost == nil) {
		return
	}
	check := &assetCheck{done: make(chan struct{})}
	g.AssetsCheck = check
	dir, embedded, dispatcher := g.AssetsDir, g.EmbeddedAssets, g.Shell.Dispatcher
	go func() {
		check.assets, check.err = verifyAssets(dir, embedded)
		close(check.done)
		dispatcher.Dispatch(func() {
			if g.AssetsCheck != check {
				return
			}
			g.applyAssetCheck(check.assets, check.err)
			if g.AttachRequested {
				_ = g.attachVerified()
			}
		})
	}()
}

func (g *graphController) EnsureAttached() {
	if g.Shell.SetupOnly() || g.WindowClosed || g.Host != nil || g.AttachErr != nil || (g.Window == nil && g.AttachHost == nil) {
		return
	}
	g.AttachRequested = true
	if g.AssetsChecked {
		_ = g.attachVerified()
		return
	}
	g.VerifyAssetsAsync()
}

func (g *graphController) Prewarm() {
	if !g.Shell.WindowHidden() && !g.Shell.WindowInactive() {
		g.EnsureAttached()
	}
}

func (g *graphController) Attach(win *mygo.Window) error {
	g.BindWindow(win)
	if g.WindowClosed {
		return nil
	}
	if !g.AssetsChecked {
		if check := g.AssetsCheck; check != nil {
			<-check.done
			g.applyAssetCheck(check.assets, check.err)
		} else {
			g.applyAssetCheck(verifyAssets(g.AssetsDir, g.EmbeddedAssets))
		}
	}
	return g.attachVerified()
}

func (g *graphController) applyAssetCheck(assets map[string][]byte, err error) {
	g.AssetsCheck = nil
	g.Assets, g.AssetsErr, g.AssetsChecked = assets, err, true
	if err != nil {
		g.CancelLoad()
		g.Error = err.Error()
	}
}

func (g *graphController) attachVerified() error {
	if g.AssetsErr != nil {
		return g.AssetsErr
	}
	if g.AttachErr != nil {
		return g.AttachErr
	}
	if g.WindowClosed || g.Host != nil || (g.Window == nil && g.AttachHost == nil) {
		return nil
	}
	h := registerGraphFromAssets(g.Assets)
	h.SetOnRenderError(func(err error) {
		if g.app == nil || g.app.page == "图谱" {
			g.Error = err.Error()
		}
	})
	attach := g.AttachHost
	if attach == nil {
		attach = func(h *GraphHost) error {
			return h.Attach(g.Window, func(raw json.RawMessage) {
				g.Selection = string(raw)
				g.SourceError = ""
			})
		}
	}
	if err := attach(h); err != nil {
		h.Close()
		g.CancelLoad()
		g.AttachErr, g.Error = err, err.Error()
		return err
	}
	g.Host = h
	if pending := g.PendingLoad; pending != nil {
		g.PendingLoad, g.Loading = nil, false
		if g.currentLoad(*pending) {
			g.applyLoad(*pending, nil)
		}
	}
	return nil
}

func (g *graphController) ReloadAssets(dir string, graphVisible bool) {
	changed := dir != g.AssetsDir
	g.AssetsDir = dir
	if !changed && g.Host != nil && g.AttachErr == nil {
		return
	}
	closed := changed && g.Host != nil
	if closed {
		g.CancelLoad()
		g.Host.Close()
		g.Host, g.Selection, g.SourceError = nil, "", ""
	}
	if changed || (g.AssetsErr != nil && g.Error == g.AssetsErr.Error()) ||
		(g.AttachErr != nil && g.Error == g.AttachErr.Error()) {
		g.Error = ""
	}
	g.AttachErr, g.AssetsErr, g.Assets, g.AssetsCheck, g.AssetsChecked = nil, nil, nil, nil, false
	g.VerifyAssetsAsync()
	if g.AttachRequested || graphVisible {
		g.EnsureAttached()
	}
	if closed && graphVisible {
		g.Load()
	}
}

func (g *graphController) Load() {
	if g.Shell.SetupOnly() {
		g.CancelLoad()
		g.Error = ""
		return
	}
	g.EnsureAttached()
	if g.AssetsErr != nil || g.AttachErr != nil || g.WindowClosed || !g.Shell.CanDispatch() {
		return
	}
	project, ok := g.currentProject()
	if !ok {
		g.Error = "请先关联项目"
		return
	}
	dataset := project.DatasetID
	g.CancelLoad()
	if dataset == "" {
		g.Error = "尚未配置项目数据组"
		return
	}
	g.Error, g.SourceError, g.Loading = "", "", true
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	g.cancelLoad = cancel
	result := graphLoad{fence: shell.CaptureFence(g.Shell.Fence), request: g.LoadRequest, project: project, dataset: dataset}
	client, dispatch := g.Client, g.Shell.Dispatcher
	var makeClient func() (*api.Client, error)
	if client == nil && g.app != nil {
		makeClient = g.app.readingClientFactory("本地网关尚未配置，图谱服务不可用")
	}
	var ticket *uint64
	if g.Host != nil {
		epoch := g.Host.Epoch()
		ticket = &epoch
	}
	go func() {
		defer cancel()
		var data graphPayload
		var err error
		if client == nil && makeClient != nil {
			client, err = makeClient()
		}
		if err == nil {
			data, err = loadPayload(ctx, client, project, dataset)
		}
		result.data = data
		dispatch.Dispatch(func() {
			if result.request != g.LoadRequest {
				return
			}
			g.Loading = false
			if !g.currentLoad(result) {
				return
			}
			if err != nil {
				g.Error = err.Error()
				var apiErr *api.APIError
				if g.Shell.Fence != nil && errors.As(err, &apiErr) && (apiErr.IsUnauthorized() || apiErr.IsForbidden()) {
					g.Shell.Fence.InvalidateReading()
				}
				return
			}
			if g.AssetsCheck != nil && g.Host == nil {
				g.PendingLoad, g.Loading = &result, true
				return
			}
			g.applyLoad(result, ticket)
		})
	}()
}

func loadPayload(ctx context.Context, client *api.Client, p shell.ProjectRef, dataset string) (graphPayload, error) {
	if client == nil {
		return graphPayload{}, fmt.Errorf("本地网关尚未配置，图谱服务不可用")
	}
	resp, err := client.Graph(ctx, p.ID, dataset, "")
	if err != nil {
		return graphPayload{}, err
	}
	if resp.Nodes == nil || resp.Edges == nil {
		return graphPayload{}, fmt.Errorf("图谱数据结构不匹配")
	}
	if resp.DatasetID != "" && resp.DatasetID != dataset {
		return graphPayload{}, fmt.Errorf("图谱数据集身份不匹配")
	}
	return NormalizeGraphResponse(resp)
}

func (g *graphController) currentLoad(result graphLoad) bool {
	return result.request == g.LoadRequest && (g.Shell.Fence == nil || result.fence.Valid(g.Shell.Fence))
}

func (g *graphController) applyLoad(result graphLoad, ticket *uint64) {
	if g.Host == nil {
		g.Error = "图谱组件不可用"
		return
	}
	if err := g.Host.ApplyParsed(result.project, result.dataset, result.data, ticket); err != nil {
		g.Error = err.Error()
		return
	}
	if g.Selection != "" {
		var selected struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(g.Selection), &selected)
		g.Selection = string(g.Host.Node(selected.ID))
	}
}

func (g *graphController) ResetView(mode string) {
	g.Mode = mode
	g.Host.Clear()
	g.Selection, g.Error, g.SourceError = "", "", ""
	g.CancelLoad()
}

func (g *graphController) CancelLoad() {
	g.LoadRequest++
	g.PendingLoad, g.Loading = nil, false
	if g.cancelLoad != nil {
		g.cancelLoad()
		g.cancelLoad = nil
	}
}

func (g *graphController) InvalidateReading(dataset string) {
	g.CancelLoad()
	if dataset == "" || g.Host == nil || g.Host.Dataset() == "" || api.SameDataset(g.Host.Dataset(), dataset) {
		g.Host.Clear()
		g.Selection, g.SourceError = "", ""
	}
}

func (g *graphController) currentProject() (shell.ProjectRef, bool) {
	return g.Shell.ActiveProject()
}

func (g *graphController) invalidateReading(dataset string) { g.InvalidateReading(dataset) }
