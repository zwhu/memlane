# 第三方开源组件许可声明

Memlane 基于多个开源项目构建。本文件按核心直接依赖清单列出关键组件、版本、许可协议及上游来源，Go 依赖版本见 [`go.mod`](go.mod)。

## 1. Go 与原生桌面依赖（`go.mod`）

| 组件 | 锁定版本 | 许可协议 | 用途说明 |
| --- | --- | --- | --- |
| `github.com/egoist/mygo` | `v0.11.1` | MIT | macOS 原生桌面界面与窗口/托盘运行时框架（主界面纯自绘，图谱画布使用沙箱官方 WebView） |
| `github.com/ebitengine/purego` | `v0.11.1` | Apache-2.0 | 免 CGO 调用 macOS 原生系统框架 |
| `github.com/go-text/typesetting` | `v0.3.5` | Unlicense / MIT / BSD | 原生文本排版与字体塑形引擎 |
| `golang.org/x/image` | `v0.46.0` | BSD-3-Clause | 图像解码与绘制原语 |
| `golang.org/x/net` | `v0.63.0` | BSD-3-Clause | HTTP / 网络协议辅助库 |
| `golang.org/x/text` | `v0.44.0` | BSD-3-Clause | Unicode 文本规范化与编码支持 |
| `modernc.org/sqlite` | `v1.61.1` | BSD-3-Clause | 嵌入式纯 Go SQLite |
| `modernc.org/sqlite/vec`（sqlite-vec） | `v0.1.9` | MIT | 嵌入式向量搜索扩展，Copyright (c) 2024 Alex Garcia |

### sqlite-vec MIT License

```text
MIT License

Copyright (c) 2024 Alex Garcia

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

### Go 原生记忆引擎的 Apache-2.0 修改声明

`core/engine/native/` 中的 `turns.go`、`extract.go`、`conflicts.go`、
`prompts/coding_distill_and_graph.txt`、`prompts/document_distill_and_graph.txt`
和 `prompts/conflict_review.txt` 源自并修改自 `topoteretes/cognee`
提交 `ec6f40859e5f2df9e7862dde27d580ac3268ed43`。
Copyright (c) 2024 Topoteretes UG (haftungsbeschraenkt)。
适用 Apache License, Version 2.0。改编细节见 [原生引擎 NOTICE](core/engine/native/prompts/NOTICE)。

## 2. 内嵌官方图谱前端依赖（`web/official-graph/`）

官方图谱局部资源随桌面端二进制嵌入（仅运行于无网络、无凭证的私有协议沙箱 WebView）。上游完整许可正文与全部传递前端依赖声明见 [`web/official-graph/dist/COGNEE-LICENSE`](web/official-graph/dist/COGNEE-LICENSE) 与 [`web/official-graph/dist/THIRD-PARTY-LICENSES.txt`](web/official-graph/dist/THIRD-PARTY-LICENSES.txt)，锁定版本见 [`web/official-graph/pnpm-lock.yaml`](web/official-graph/pnpm-lock.yaml)。

| 组件 | 锁定版本 | 许可协议 | 用途说明 |
| --- | --- | --- | --- |
| `cognee` 官方图谱前端模块（上游固定提交 `8853378eae5366addb064e758e560a456146ae1a`） | `8853378` | Apache-2.0 | 知识图谱 Canvas 渲染、力导向布局、命中测试与节点详情面板 |
| `react` / `react-dom` | `19.2.4` | MIT | 官方图谱局部前端组件运行时 |
| `@mantine/core` / `@mantine/hooks` | `8.3.14` | MIT | 官方图谱面板与交互控件基础组件库 |
| `d3`（含 `d3-array` `3.2.4`、`d3-color` `3.1.0`、`d3-force` `3.0.0`、`d3-polygon` `3.0.1`） | `7.9.0` | ISC | 图谱力导向模拟、缩放相机与几何计算 |
| `react-remove-scroll-bar`（传递依赖） | `2.3.8` | MIT | Mantine 浮层滚动锁定辅助（已随附上游 MIT 许可正文） |
| `use-composed-ref`（传递依赖） | `1.4.0` | MIT | Mantine Ref 组合辅助（已随附上游声明 MIT 许可正文） |
