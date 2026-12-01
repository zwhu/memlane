package settings

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	onboardingLogMaxLines = 500
	onboardingLogMaxBytes = 2048
)

type onboardingLogLine struct {
	text   string
	failed bool
}

// Call from the startup worker, before handing data to the UI.
func makeOnboardingLogLines(message string, failed bool) []onboardingLogLine {
	timestamp := time.Now().Format("15:04:05")
	lines := strings.Split(strings.ToValidUTF8(bootstrap.RedactInstallerText(message), "�"), "\n")
	lines = lines[max(0, len(lines)-onboardingLogMaxLines):]
	out := make([]onboardingLogLine, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > onboardingLogMaxBytes {
			end := onboardingLogMaxBytes
			for !utf8.RuneStart(line[end]) {
				end--
			}
			line = line[:end] + "…"
		}
		out = append(out, onboardingLogLine{timestamp + "  " + line, failed})
	}
	return out
}

func (s *EnvironmentSetupState) appendOnboardingLog(lines []onboardingLogLine) {
	if len(lines) == 0 {
		return
	}
	excess := len(s.OnboardingLog) + len(lines) - onboardingLogMaxLines
	if excess > 0 {
		copy(s.OnboardingLog, s.OnboardingLog[excess:])
		s.OnboardingLog = s.OnboardingLog[:len(s.OnboardingLog)-excess]
	}
	s.OnboardingLog = append(s.OnboardingLog, lines...)
	for _, line := range lines {
		if line.failed {
			s.OnboardingLogOpen = true
			break
		}
	}
	s.onboardingLogScroll.Y = math.MaxFloat32
}

func (s *EnvironmentSetupState) onboardingLogText() string {
	lines := make([]string, 0, len(s.OnboardingLog))
	for _, line := range s.OnboardingLog {
		lines = append(lines, line.text)
	}
	return strings.Join(lines, "\n")
}

func (a *Controller) onboardingInstallLog(c *ui.Context) {
	tok := a.tokens()
	s := &a.environment
	icon := kitui.IconChev
	if s.OnboardingLogOpen {
		icon = kitui.IconDown
	}
	kitui.GhostButton(c, tok, fmt.Sprintf("服务日志（%d 行）", len(s.OnboardingLog)), icon, func() {
		s.OnboardingLogOpen = !s.OnboardingLogOpen
		if s.OnboardingLogOpen {
			s.onboardingLogScroll.Y = math.MaxFloat32
		}
	}).AlignSelf(ui.Start)
	if !s.OnboardingLogOpen {
		return
	}
	ui.Scroll(c.Key("onboarding-install-log")).FillWidth().Height(min(180, float32(len(s.OnboardingLog))*17+16)).
		Radius(8).Background(tok.Fill1).TrackScroll(&s.onboardingLogScroll).Children(func() {
		ui.Column(c).FillWidth().Padding(sp2).Children(func() {
			for _, entry := range s.OnboardingLog {
				color := tok.Text2
				if entry.failed {
					color = tok.Danger
				}
				ui.Text(c, entry.text).Font("SF Mono").FontSize(fsCaption).LineHeight(1.65).TextColor(color)
			}
		})
	})
	ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
		kitui.SmallButton(c, tok, "复制日志", kitui.IconCopy, func() {
			c.WriteClipboard(s.onboardingLogText())
			a.showOnboardingToast("已复制服务日志")
		})
		ui.Text(c, "已脱敏，不含密钥或聊天内容").FontSize(fsCaption).TextColor(tok.Text3)
	})
}
