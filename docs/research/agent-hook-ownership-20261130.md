# 宿主 Hook 的安装、共存与卸载

2026-11-30。Memlane 要解决的是共享配置中两条命令的归属。例如，Codex 在一次工具调用结束后既运行 Memlane 采集，也运行用户自己的代码检查。卸载 Memlane 后，代码检查仍应触发。Entire CLI 和 wtx 的回归覆盖了这种同组共存的情况。

## 第三方工具如何处理共享配置

下面三个项目都实际编辑编码宿主的 Hook 配置。调研核对了所链接提交的安装、卸载实现及上游测试断言。没有在用户宿主上运行这些安装器。

### Entire CLI 在 Codex 的同一组中追加和删除自己的命令

Entire 安装时会查找已有的无条件匹配组，将自己的命令追加在该组现有命令之后；找不到这样的组时才建组。卸载时则遍历所管理事件下的组，逐条判断命令归属，有剩余命令就保留该组。它集中维护现版和旧版生成过的命令前缀，以及自家包装命令的格式。前缀匹配仍是特征识别，无法证明一条长得完全一样的命令由谁写入。[安装和逐条删除](https://github.com/entireio/cli/blob/213022d589b7a7352c54cbd159c3cdd2cda6dcb4/cmd/entire/cli/agent/codex/hooks.go#L733-L782) · [现版及历史识别规则](https://github.com/entireio/cli/blob/213022d589b7a7352c54cbd159c3cdd2cda6dcb4/cmd/entire/cli/agent/hook_command.go#L427-L474)

上游回归先在 Codex 的 `Stop` 组放入用户的打印命令，其文本含英文单词 `entire`。测试再调用安装和卸载，最后核对用户命令仍在、Entire 的 `Stop` 命令已移除。这个例子覆盖了同一个事件、同一个组中两条命令共存的情形。[Codex 安装、卸载回归](https://github.com/entireio/cli/blob/213022d589b7a7352c54cbd159c3cdd2cda6dcb4/cmd/entire/cli/agent/codex/hooks_test.go#L327-L358)

### wtx 在 Claude Code 中保留用户改过的匹配组

wtx 遍历两个工作树事件。安装时，在原位置更新已识别条目的命令，缺少时才追加；卸载时，逐条保留其余条目。它只清理本次移除后变空的组，原本就空的组仍保留。识别时会核对命令类型、对应事件的子命令和程序名，普通打印命令即使提到 wtx 也能保留。按程序名识别仍有同名程序的边界。[安装](https://github.com/bkildow/wtx/blob/4647ab431e1aec83b12365457aed3eb869935775/internal/claude/claude.go#L40-L64) · [卸载及归属判断](https://github.com/bkildow/wtx/blob/4647ab431e1aec83b12365457aed3eb869935775/internal/claude/claude.go#L126-L200)

上游测试把 wtx 命令和用户命令放进同一自定义匹配组，连续安装两次后比较整个配置，再卸载。剩余用户条目的所有字段与原值相等，另一个事件也保留，安装状态检查随后返回未配置。[混合组、重复安装与卸载回归](https://github.com/bkildow/wtx/blob/4647ab431e1aec83b12365457aed3eb869935775/internal/claude/claude_test.go#L223-L259)

### Git AI 的例子说明识别条件同样要核对

Git AI 对 Claude Code 也逐条卸载，并有同组保留用户命令的回归。不过这版 Claude 适配器用两个关键词在命令文本中同时出现来判断归属。因此，从代码可以推断，单纯提及这两个词的用户命令也可能被选中。本次没有观察到用户误删案例。此例能支持逐条处理的做法，也表明这一做法的正确性取决于怎样认出自己的命令。[Claude 卸载](https://github.com/git-ai-project/git-ai/blob/5420ab9081d2cd57ffdafced09a8028d6dabf4bd/src/mdm/agents/claude_code.rs#L257-L285) · [命令识别条件](https://github.com/git-ai-project/git-ai/blob/5420ab9081d2cd57ffdafced09a8028d6dabf4bd/src/mdm/utils.rs#L518-L522) · [混合组回归](https://github.com/git-ai-project/git-ai/blob/5420ab9081d2cd57ffdafced09a8028d6dabf4bd/src/mdm/agents/claude_code.rs#L1007-L1053)

## 宿主文档怎样定义一组 Hook

TRAE CN 把 `matcher` 定义为“哪些工具触发这一组”，把组内的 `hooks` 定义为要执行的命令列表。Claude Code 的官方卸载说明指向定义该条 Hook 的配置文件，移除对应条目。Antigravity 同样允许一个命名组下面有多个事件和命令。由此可见，在用户的共享配置中，组名和匹配器可以用来找到位置，归属仍要看具体命令。[TRAE CN 配置格式](https://docs.trae.cn/ide_hook-configuration-reference) · [Claude Code 删除 Hook](https://code.claude.com/docs/en/hooks#disable-or-remove-hooks) · [Antigravity 配置格式](https://antigravity.google/docs/hooks?tab=ide)

还有一种独立分发方式。Codex 可以从启用的插件目录加载 Hook，Cognee 1.8.0 就在插件清单中引用了自己的 `./hooks.json`。这说明专属文件可以界定来源；Memlane 当前的 Go 接入写入宿主共享配置，直接对应的是上面的 Entire 和 wtx。[Codex 插件文档](https://developers.openai.com/plugins/build/plugins) · [Cognee 固定版本的插件清单](https://github.com/topoteretes/cognee-integrations/blob/a176248914fdb32a78354854b300174203b15a5c/integrations/codex/plugins/cognee/.codex-plugin/plugin.json#L18-L21) · [Memlane 配置写入](../../core/hooks/install.go)

## Memlane 卸载时的处理建议

1. **确认是自己的就删除。** 对每一条命令，用 Memlane 实际生成的命令格式核对目标程序和对应宿主、事件，已有的条目标记可辅助判断。移除后组里还有其他命令，就把原组和顺序保留下来。只清理由本次删除变空的 Memlane 组。[现有组清理与命令生成](../../core/hooks/install.go)
2. **确认是别人的就直接保留。** 自定义脚本打印了“memlane”，或者与 Memlane 同组，都无需打扰用户。[wtx 的同组用例](https://github.com/bkildow/wtx/blob/4647ab431e1aec83b12365457aed3eb869935775/internal/claude/claude_test.go#L223-L259)
3. **疑似 Memlane 又认不准的，卸载时提示，默认保留。** 例如旧版命令被手工改过，仍有 Memlane 特征，却与已知写法对不上。提示点明宿主、事件与配置文件，并说明“已保留，可查看”；其他已确认条目照常移除。这是本次讨论确定的交互方向。相关先例是 Git LFS 对 Git 的独立 Hook 脚本使用已知模板匹配，读取到陌生的非空内容时返回错误并保留文件。[Git LFS v3.6.1 匹配与卸载](https://github.com/git-lfs/git-lfs/blob/v3.6.1/lfs/hook.go#L125-L174)
