# Memlane 桌面 UI 与渲染护栏（`app/` & `kit/ui/`）

本文件为改动 `app/` 与 `kit/ui/` 时的常驻护栏；完整交互细节、色值表与原型以 [V4 视觉与交互规范](../docs/design/visual-standards-v4-20261120.md) 和 [MyGo 动效契约](../docs/design/motion-implementation.md) 为唯一事实源。

## 1. 架构边界与状态不变量

- **无环子包隔离**：`app/shell` 禁止导入 `app` 根包；5 个页面子包（`overview`/`reading`/`search`/`graph`/`settings`）禁止互相导入或反向导入 `app` 根包；`app/settings` 仅允许白名单依赖（`arch_guard_test.go` 强制拦截）。
- **只经网关、不落盘正文**：桌面端统一经 `app/api` 访问本地网关单一 `/api/*` 控制面，严禁直连底层记忆引擎，也不在本地落盘缓存记忆正文副本；首装向导收敛为两步（`app/settings/onboarding.go`：1. 记忆加工引擎 → 2. 接入 AI 工具），直接复用设置页统一面板。
- **官方成品组件优先**：弹框、菜单与表单优先复用固定 MyGo SDK 成品组件；确需基于 Base 封装时须明确缺口并经真实 Native 视觉核对。
- **异步状态与后台刷新不变量**：
  - 组件保持稳定 Key，异步回调须校验项目/配置代次与当前操作，防串页或旧回执覆盖新态。
  - 已有同范围、同来源的已核验数据时，后台轮询不得卸载正文、清空计数或切回整块加载页。
  - 收到权限撤销、版本变化、来源缺失或读取失败回执后，必须立即撤下失效正文与复制入口，严禁借「防闪烁」保留失效内容。

## 2. 布局与信息降噪

- **窗口骨架**：原生 macOS 工具感（Things 3 / Linear / Raycast），默认与最小尺寸 `1200×820`；标题栏（`52px`）与内容区融为一体，不加额外灰色底壳或浮起面板。
- **禁止大框套小框与嵌套卡片**：阅读类页面（首页、三栏页）只用 `1px` 发丝线与留白分区；配置型分组列表（设置、项目「管理」、服务）统一用 `kit/ui.Group` 单层 `Fill1` 圆角容器（仅相邻行间 `1px` 分隔线，无首顶线、无末底线）。
- **统一三栏几何**：项目、通用记忆、用户画像共享 `SidebarW=220`、`ListPaneW=360`（顶栏 `36px` / 底栏 `48px`）、阅读栏正文最大宽 `680px`（顶部留白 `24px`）。
- **信息降噪**：靠对齐、字级对比与留白区分层级，能自解释时不堆标语或解释性文案；原始记录展示可读会话主题，不暴露裸 UUID。

## 3. 令牌、排版、栅格与图标

- **唯一色彩令牌源**：严禁在 `app/` 直接写 `ui.Hex` / `ui.RGBA`（`brand_icons/` 除外），全部复用 `kit/ui.Tokens`（浅/深双外观具体色值见 `kit/ui` 与 V4 规范）。
- **颜色只承载含义**：中性灰阶为主 + 单一 `Accent`（选中态、主按钮、链接、进行中状态、热力图阶梯）；分类标签一律中性灰（`Fill2 + Text2`）；状态色（`OK`/`Warning`/`Danger`）只表状态；仅 Agent 品牌图标保留品牌色；禁高饱和霓虹与装饰性重阴影。
- **字体与字重**：UI 用 `kit/ui.FontUI`（SF Pro + 苹方，不内嵌第三方字体），代码/指标用 `kit/ui.FontMono`（SF Mono + `tnum`）。字重显式指定 `400 / 500 / 600`（CoreText 标题可用 `550` 对齐视觉 `600`），**禁止调用 `.Bold()`（700）**。
- **六级字号常量**：禁止魔法字号，统一用 `FSCaption=11`、`FSFootnote=12`、`FSBody=13`、`FSReading=14`（行高 `1.8`）、`FSHeading=16`、`FSTitle=22`。
- **4px 间距栅格与留白**：所有 `Padding`/`Gap`/`Margin` 使用 `kit/ui` 4px 倍数令牌（`Sp1=4`–`Sp10=40`）及层级留白令牌（`PageInset`、`PaneInset`、`SectionGap` 等），确保区块间留白大于区块内间距；仅两类例外：`1px` 分隔线槽（`.Gap(1).Dividers(1, tok.Border)`）与热力图 `3px` 格距。
- **圆角与图标**：小元素/标签 `RadiusSmall=4`（热力格 `2`），常规控件/行 `Radius=6`，菜单/分组/浮层/弹窗 `RadiusMenu`/`Card`/`Popover`/`Dialog=8`。内置 SVG 统一经 `kit/ui` `24×24` 外框（`IconBox=24`）与 `1.5px` 线性描边绘制，常规 `16–18px`，侧栏选中态切实心 `Accent`。

## 4. 交互与动效

- **按意图显隐次要控件**：行内复制等次要操作默认透明隐藏（`kit/ui.HoverCopyAction` / `kit/ui.IntentReveal`），悬停或键盘聚焦时原位显现，保持布局稳定不抖动。
- **悬停浮层与多级菜单**：必须使用 `kit/ui.HoverIntent`（开启 `300ms` / 关闭 `200ms` + 安全三角区 + 键盘聚焦），禁止手写裸轮询定时器。
- **弹窗与危险操作**：统一使用 `kit/ui.Dialog`（`480` 确认 / `640` 表单）；删除类危险弹窗主按钮用 `Danger` 底色并写明具体动作，**禁止绑定 `Enter` 确认且必须拦截回车防击穿**。
- **真实状态驱动动效**：仅用四档预设（`Smooth`/`Snappy`/`Bouncy`/`Fast`），动效只反映真实状态，不以动画结束宣告任务完成；必须遵循 `c.Preferences().ReduceMotion` 直接到终态。

## 5. 强制渲染验收

- **以真实渲染画面为准**：禁止仅凭代码或单测通过宣布 UI 改动完成。每次 UI 改动必须生成浅/深 `@2x` 真实截图并亲自读图检查：**① 对齐与基线、② 意外换行与截断、③ 留白节奏与层级、④ 遮挡与双外观对比度（WCAG AA）**。
- 截图输出到本机忽略目录 `docs/process/`（严禁入库或被正式 `docs/` 引用）：

```sh
MEMLANE_CAPTURE_UI_DIR=/绝对路径/docs/process/ui-check \
  sh scripts/go.sh test -v -run TestCaptureVisualCompareScreenshots ./app
```
