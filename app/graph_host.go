package app

import (
	"context"
	"io/fs"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/app/api"
	appgraph "github.com/zwhu/memlane/app/graph"
	"github.com/zwhu/memlane/app/shell"
)

type (
	GraphHost         = appgraph.Host
	graphLoad         = appgraph.LoadResult
	graphPendingState struct{}
)

func RegisterGraph(dir string) (*GraphHost, error)     { return appgraph.Register(dir) }
func RegisterGraphFS(assets fs.FS) (*GraphHost, error) { return appgraph.RegisterFS(assets) }

var embeddedGraph = sync.OnceValues(func() (fs.FS, error) {
	return fs.Sub(memlane.RuntimeAssets, "web/official-graph/dist")
})

func (a *App) initGraph(dir string) {
	assets, _ := embeddedGraph()
	a.graphController.Controller = appgraph.New(appgraph.Deps{
		Shell:            a.shellContext(),
		AssetsDir:        dir,
		EmbeddedAssets:   assets,
		HasControl:       func() bool { return a.Config.ProjectControl != nil },
		OnOpenNodeSource: a.graphSource,
		OnWindowClosed:   a.startupDeferred.stopAllTimers,
		OnRenderError: func(err error) {
			if a.page == "图谱" {
				a.graphController.Error = err.Error()
			}
		},
	})
}

func (a *App) configureGraphTransport() {
	g := &a.graphController.Controller
	g.ClientFactory = nil
	if a.Update == nil {
		return
	}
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
func (a *App) verifyGraphAssetsAsync() {
	a.configureGraphTransport()
	a.graphController.VerifyAssetsAsync()
}
func (a *App) EnsureGraphAttached() { a.configureGraphTransport(); a.graphController.EnsureAttached() }
func (a *App) PrewarmGraph()        { a.configureGraphTransport(); a.graphController.Prewarm() }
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
