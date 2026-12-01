package settings

import (
	"fmt"
	"slices"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/internal/bootstrap"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type onboardingPage uint8

const (
	onboardingWelcome onboardingPage = iota
	onboardingAgents
	onboardingEnv
	onboardingConnect
	onboardingProcess
	onboardingDone
)

const onboardingWidth = 600

var (
	onboardingTerminalIcon = kitui.IconSVG(`<rect x="2.5" y="4" width="15" height="12" rx="2"/><path d="m6 7 3 3-3 3m5 0h3"/>`)
	onboardingChatIcon     = kitui.IconSVG(`<path d="M3.5 4h13v9h-9l-4 3z"/>`)
	onboardingSparkIcon    = kitui.IconSVG(`<path d="M10 3v4m0 6v4M3 10h4m6 0h4M5 5l2 2m6 6 2 2m0-10-2 2m-6 6-2 2"/>`)
)

type onboardingState struct {
	page, lastPage     onboardingPage
	run                uint64
	support            bool
	toast, method      string
	toastUntil, doneAt time.Time
}

func (a *Controller) onboardingPage() onboardingPage {
	if a.onboarding.page != onboardingWelcome {
		return a.onboarding.page
	}
	if a.environment.InitialStep == 3 && a.environment.RuntimeStarted {
		return onboardingConnect
	}
	return onboardingEnv
}

func (a *Controller) skipsOnboardingConnections() bool {
	s := &a.environment
	return s.SelectedAgentsExplicit && len(s.SelectedAgents) == 0
}

func (a *Controller) onboardingBusy() bool {
	s := &a.environment
	return s.Busy || s.RestartingStaleDaemon || s.onboardingStartRequested || a.integrations.Busy
}

func (a *Controller) navigateOnboarding(page onboardingPage) {
	if a.onboardingBusy() || a.onboardingPage() == onboardingDone {
		return
	}
	switch page {
	case onboardingAgents, onboardingEnv, onboardingConnect:
		a.setInitialStep(int(page))
	case onboardingProcess:
		a.showOnboardingProcess()
	}
}

func (a *Controller) showOnboardingProcess() {
	if a.onboardingBusy() || a.environment.InitialStep != 3 || !a.environment.RuntimeStarted || a.environment.staleRuntimeOwner() {
		return
	}
	a.onboarding.page = onboardingProcess
}

func (a *Controller) showOnboardingDone(method string) {
	a.onboarding.page = onboardingDone
	a.onboarding.method = method
	a.onboarding.doneAt = time.Time{}
	a.onboarding.toast = ""
}

func (a *Controller) finishOnboarding() {
	a.initialSetup = false
	a.navigateOverview()
	a.Start()
}

func (a *Controller) showOnboardingToast(message string) {
	a.onboarding.toast = message
	a.onboarding.toastUntil = time.Now().Add(2200 * time.Millisecond)
}

func onboardingHeading(tok *kitui.Tokens, c *ui.Context, title, description string) {
	ui.Column(c).FillWidth().Gap(sp1).Children(func() {
		setupHeading(tok, c, title)
		setupDescription(tok, c, description)
	})
}

func onboardingPrimary(tok *kitui.Tokens, c *ui.Context, label string, disabled bool, run func()) ui.Element {
	caption := label
	if !disabled {
		caption += "  ↵"
	}
	return kitui.PrimaryButton(c, tok, caption, run).Label(label).Height(32).Padding(0, 16).Disabled(disabled)
}

func (a *Controller) initialSetupShell(c *ui.Context) {
	tok := a.tokens()
	s, o := &a.environment, &a.onboarding
	page := a.onboardingPage()
	centered := page == onboardingEnv || page == onboardingDone
	if o.run == 0 || o.lastPage != page {
		o.run++
		o.lastPage = page
	}
	if a.environment.RuntimeStarted && !a.windowIsHidden() && !a.windowIsInactive() && a.integrations.hasPendingAgentReceipts() {
		c.After(2 * time.Second)
		a.refreshAgentReceiptsIfDue(time.Now())
	}
	if page == onboardingProcess {
		a.prepareOnboardingProcessDraft()
	}
	ui.Column(c.Key("first-use-shell")).Fill().Background(tok.Bg).Children(func() {
		a.onboardingBar(c, page)
		if centered {
			label, disabled, run := a.onboardingPrimaryAction(page)
			disabled = disabled || a.onboardingBusy()
			ui.Scroll(c.Key("first-use-centered")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				container := ui.Column(c).FillWidth().AlignItems(ui.Center).Justify(ui.Center).Padding(sp8, sp6)
				_, height := c.Size()
				container.MinHeight(max(0, height-52))
				container.Children(func() {
					body := ui.Column(c.Key(o.run)).Width(onboardingWidth).Gap(sp5)
					body.Children(func() {
						if page == onboardingEnv {
							a.staleDaemonBanner(c)
							a.onboardingEnvironment(c)
						} else {
							a.onboardingDoneContent(c, label, disabled, run)
						}
					})
					a.onboardingPageEnter(c, body, o.run)
				})
			})
		} else {
			ui.Scroll(c.Key(fmt.Sprintf("first-use-body-%d", page))).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(40, 0, sp8, 0).Children(func() {
					pane := ui.Column(c.Key(o.run)).Width(onboardingWidth).Gap(sp5)
					pane.Children(func() {
						a.staleDaemonBanner(c)
						switch page {
						case onboardingAgents:
							a.initialSelectAgentStep(c)
						case onboardingConnect:
							if s.RuntimeStarted && !s.staleRuntimeOwner() {
								a.onboardingConnect(c)
							} else if !s.staleRuntimeOwner() {
								a.onboardingConnectionRuntime(c)
							}
						case onboardingProcess:
							a.onboardingProcess(c)
						}
					})
					a.onboardingPageEnter(c, pane, o.run)
				})
			})
			label, disabled, run := a.onboardingPrimaryAction(page)
			a.onboardingFooter(c, page, label, disabled || a.onboardingBusy(), run)
		}
		if o.toast != "" && time.Now().Before(o.toastUntil) {
			c.After(time.Second)
			ui.Row(c).Absolute().Bottom(76).Left(0).Right(0).Justify(ui.Center).PassThrough().Children(func() {
				ui.Text(c, o.toast).FontSize(fsFootnote).TextColor(tok.Text1).Padding(sp2, sp4).
					Background(tok.BgElevated).Border(1, tok.Border).Radius(radiusMenu)
			})
		}
	})
	a.initialEnvironmentDetails(c)
	a.onboardingSupportDialog(c)
}

func (a *Controller) onboardingShortcuts(c *ui.Context) {
	page := a.onboardingPage()
	if a.environment.Details || a.onboarding.support || a.onboardingBusy() ||
		(page == onboardingProcess && a.onboardingGeneration.inputFocused) {
		return
	}
	if _, disabled, run := a.onboardingPrimaryAction(page); !disabled && run != nil {
		c.OnShortcut(0, ui.KeyEnter, run)
	}
}

func (a *Controller) onboardingPrimaryAction(page onboardingPage) (string, bool, func()) {
	s := &a.environment
	switch page {
	case onboardingAgents:
		selected := slices.DeleteFunc(slices.Clone(s.SelectedAgents), func(kind string) bool {
			return !slices.ContainsFunc(s.Hosts, func(host bootstrap.DetectedHost) bool {
				return host.Kind == kind && host.BetaPrimary && host.Detected
			})
		})
		label := "查看接入配置"
		if s.HostsLoaded && len(selected) == 0 {
			label = "返回首页"
		}
		return label, !s.HostsLoaded || !s.RuntimeStarted, func() {
			s.SelectedAgents = selected
			a.saveSelectedAgentsAsync()
			if len(selected) == 0 {
				a.navigateOnboarding(onboardingEnv)
			} else {
				a.navigateOnboarding(onboardingConnect)
			}
		}
	case onboardingConnect:
		if !s.RuntimeStarted || s.staleRuntimeOwner() {
			return "继续", true, nil
		}
		return a.onboardingConnectAction()
	case onboardingProcess:
		return a.onboardingProcessAction()
	case onboardingDone:
		return "进入 Memlane", false, a.finishOnboarding
	}
	return "", true, nil
}
