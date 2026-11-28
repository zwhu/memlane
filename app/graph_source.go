package app

import (
	"context"
	"time"

	appgraph "github.com/zwhu/memlane/app/graph"
	"github.com/zwhu/memlane/app/shell"
)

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
	dataset := p.Dataset
	if a.graphController.Mode == "代码结构" {
		dataset = p.CodeDataset
	}
	adapter := appShellAdapter{a}
	fence := shell.CaptureFence(adapter)
	client, update := a.Client, a.Update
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
