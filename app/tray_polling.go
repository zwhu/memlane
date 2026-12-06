package app

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/app/settings"
)

const (
	defaultTrayBackgroundPollInterval = 60 * time.Second
	defaultForegroundPollInterval     = 5 * time.Second
)

var (
	trayPollMu             sync.Mutex
	trayPollInterval       atomic.Int64
	foregroundPollMu       sync.Mutex
	foregroundPollInterval atomic.Int64
)

type tickerPoller struct {
	stop chan struct{}
	done chan struct{}
}

type (
	trayBackgroundPoller = tickerPoller
	foregroundPoller     = tickerPoller
)

func setTrayBackgroundPollInterval(d time.Duration) { trayPollInterval.Store(int64(d)) }
func setForegroundPollInterval(d time.Duration)     { foregroundPollInterval.Store(int64(d)) }

func startTickerPoller(mu *sync.Mutex, slot **tickerPoller, intervalStore *atomic.Int64, defaultInterval time.Duration, update func(func()), skip func() bool, tick func()) {
	mu.Lock()
	defer mu.Unlock()
	if *slot == nil {
		*slot = &tickerPoller{}
	}
	if (*slot).stop != nil {
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	(*slot).stop, (*slot).done = stop, done
	interval := time.Duration(intervalStore.Load())
	if interval <= 0 {
		interval = defaultInterval
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				select {
				case <-stop:
					return
				default:
				}
				if skip != nil && skip() {
					continue
				}
				update(func() {
					select {
					case <-stop:
						return
					default:
					}
					tick()
				})
			}
		}
	}()
}

func stopTickerPoller(mu *sync.Mutex, poll *tickerPoller) {
	mu.Lock()
	defer mu.Unlock()
	if poll != nil && poll.stop != nil {
		close(poll.stop)
		poll.stop = nil
	}
}

// RefreshForTrayClick reads the tray's status even during a hidden cold start.
func (a *App) RefreshForTrayClick() {
	now := time.Now()
	a.refreshServiceMonitorForTray()
	a.refreshSidebarQueueForTray(now)
	if a.Config.ProjectControl != nil && !a.access.Loading && !a.access.Busy &&
		(!a.access.Loaded || a.access.Next.IsZero() || !now.Before(a.access.Next)) {
		a.RefreshProjectDirectory()
	}
}

func (a *App) refreshServiceMonitorForTray() {
	if settings.HasServiceMonitorEndpoint(a.Config) {
		a.pollServiceMonitor(false)
	}
}

// StartTrayBackgroundPolling is called on the UI thread after app startup.
func (a *App) StartTrayBackgroundPolling() {
	if a.Update == nil {
		return
	}
	startTickerPoller(&trayPollMu, &a.trayPoll, &trayPollInterval, defaultTrayBackgroundPollInterval, a.Update, nil, func() {
		if a.windowHidden && !a.settingsController.InitialSetup() && !a.Config.GenerationSetupOnly {
			a.RefreshForTrayClick()
		}
	})
	a.StartForegroundPolling()
}

// StopTrayBackgroundPolling can run on the UI thread or in the shutdown worker.
func (a *App) StopTrayBackgroundPolling() {
	trayPollMu.Lock()
	defer trayPollMu.Unlock()
	a.StopForegroundPolling()
	if poll := a.trayPoll; poll != nil && poll.stop != nil {
		close(poll.stop)
		poll.stop = nil
	}
}

// StartForegroundPolling starts the lightweight foreground status refresh ticker
// when the desktop window is visible and active.
func (a *App) StartForegroundPolling() {
	if a.Update == nil {
		return
	}
	a.foregroundSilent.Store(a.windowHidden || a.windowInactive)
	startTickerPoller(&foregroundPollMu, &a.foregroundPoll, &foregroundPollInterval, defaultForegroundPollInterval, a.Update, a.foregroundSilent.Load, func() {
		if !a.windowHidden && !a.windowInactive && !a.settingsController.InitialSetup() && !a.Config.GenerationSetupOnly {
			a.RefreshVisibleStatus(time.Now())
		}
	})
	a.StartEventStream()
}

// StopForegroundPolling stops the foreground refresh ticker without blocking on UI updates.
func (a *App) StopForegroundPolling() {
	a.StopEventStream()
	stopTickerPoller(&foregroundPollMu, a.foregroundPoll)
}
