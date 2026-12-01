package settings

import (
	"encoding/hex"
	"os"
	"strings"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (s *EnvironmentSetupState) recoverableLockedRuntime() bool {
	owner := s.OwnerStatus
	if !s.lockedRuntimeFailure || !s.OwnerStatusChecked || owner == nil || !owner.OwnerLocked || owner.State != "ready" ||
		owner.OwnerPhase == "starting" || owner.DeveloperCheckout || s.staleRuntimeOwner() || len(owner.OwnerFingerprint) != 64 {
		return false
	}
	_, err := hex.DecodeString(owner.OwnerFingerprint)
	return err == nil
}

func (a *Controller) runtimeRecoveryPrompt() string {
	s := &a.environment
	if !s.recoverableLockedRuntime() {
		return ""
	}
	executable, err := os.Executable()
	if err != nil {
		executable = "/Applications/Memlane.app/Contents/MacOS/Memlane"
	}
	flags := ""
	if a.config.ConfigFile != "" {
		flags += " --config " + recoveryShellArg(a.config.ConfigFile)
	}
	if root := os.Getenv("MEMLANE_BOOTSTRAP_ROOT"); root != "" {
		flags += " --component-root " + recoveryShellArg(root)
	}
	command := recoveryShellArg(executable)
	fingerprint := s.OwnerStatus.OwnerFingerprint
	return "请帮我恢复本机 Memlane。记忆服务未通过健康检查，但仍有已核对的后台进程持有库锁。保留已有记忆库、配置、凭据和 Agent 连接。\n\n" +
		"先只读执行，核对将停止的进程和返回的 owner_fingerprint。\n" +
		command + " stop --dry-run --json" + flags + "\n\n" +
		"将预览和影响告诉我，等我确认。仅当预览允许停止且返回的指纹仍为 " + fingerprint + " 时执行。指纹有变化就重新检查。\n" +
		command + " stop --apply --owner-fingerprint " + fingerprint + " --json" + flags + "\n\n" +
		"只有 stop 的退出码为 0 且确认旧进程已停止时才启动。\n" +
		command + " start --json" + flags + "\n\n" +
		"启动后检查接入网关和记忆引擎。若有错误，报告脱敏结果。\n" +
		command + " doctor --json" + flags
}

func recoveryShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (a *Controller) copyRuntimeRecoveryAction(c *ui.Context) {
	s := &a.environment
	kitui.SmallButton(c, a.tokens(), "复制恢复步骤", kitui.IconCopy, func() {
		if prompt := a.runtimeRecoveryPrompt(); prompt != "" {
			c.WriteClipboard(prompt)
			s.Message = "已复制恢复步骤"
			if a.initialSetup {
				a.showOnboardingToast(s.Message)
			}
		}
	}).Disabled(s.Loading || s.Busy || s.ownerInspecting || s.RestartingStaleDaemon)
}
