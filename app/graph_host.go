package app

import (
	"context"
	"io/fs"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/shell"
	officialgraph "github.com/zwhu/memlane/web/official-graph"
)

var embeddedGraph = sync.OnceValues(func() (fs.FS, error) {
	return officialgraph.DistFS()
})

func (a *App) initGraph(dir string) {
	assets, _ := embeddedGraph()
	a.graphController = newGraphController(graphDeps{app: a, Shell: a.shellContext(), AssetsDir: dir, EmbeddedAssets: assets})
}

func (a *App) BindGraphWindow(win *mygo.Window)   { a.graphController.BindWindow(win) }
func (a *App) verifyGraphAssetsAsync()             { a.graphController.VerifyAssetsAsync() }
func (a *App) EnsureGraphAttached()                { a.graphController.EnsureAttached() }
func (a *App) PrewarmGraph()                       { a.graphController.Prewarm() }
func (a *App) AttachGraph(win *mygo.Window) error  { return a.graphController.Attach(win) }
func (a *App) loadGraph()                          { a.graphController.Load() }
func (a *App) graphView(c *ui.Context)             { a.graphController.RenderView(c) }
func (a *App) resetGraphView(mode string)          { a.graphController.ResetView(mode) }
func (a *App) cancelGraphLoad()                    { a.graphController.CancelLoad() }
func (a *App) reloadGraphAssetsAfterOwnerSwitch(dir string) {
	a.graphController.ReloadAssets(dir, a.page == "图谱")
}

func (a *App) graphSource() {
	p, ok := a.current()
	if !ok || a.graphController.Selection == "" || a.Update == nil {
		return
	}
	a.graphController.SourceError = ""
	id := graphSourceDocumentID(a.graphController.Selection)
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
