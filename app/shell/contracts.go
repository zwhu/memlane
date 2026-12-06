package shell

import kitui "github.com/zwhu/memlane/kit/ui"

type Dispatcher interface {
	Dispatch(fn func())
}

type DispatchFunc func(fn func())

func (f DispatchFunc) Dispatch(fn func()) {
	if f != nil && fn != nil {
		f(fn)
	}
}

type ProjectRef struct {
	ID, Name, DatasetID string
	Path                string
	Hidden, Common      bool
}

type ItemTarget struct {
	ProjectID, DatasetID, ItemID, Kind   string
	SourceDocument, Title, Date, Preview string
	ArchiveSession, FromOverview         bool
	AgentID, UserID                      string
}

type Router interface {
	NavigateOverview()
	NavigateProject(projectID string)
	NavigateCommon()
	NavigateProfiles()
	NavigateSettings(section string)
	OpenItem(target ItemTarget) error
}

type SessionFence interface {
	Epoch() uint64
	AuthEpoch() uint64
	ReadingIdentity() string
	InvalidateReading()
}

type FenceSnapshot struct {
	Epoch, AuthEpoch uint64
	ReadingIdentity  string
}

func CaptureFence(f SessionFence) FenceSnapshot {
	if f == nil {
		return FenceSnapshot{}
	}
	return FenceSnapshot{f.Epoch(), f.AuthEpoch(), f.ReadingIdentity()}
}

func (s FenceSnapshot) Valid(f SessionFence) bool {
	return f != nil && s == CaptureFence(f)
}

type ThemeProvider interface {
	Tokens() *kitui.Tokens
	ReduceMotion() bool
}

// WindowState exposes read-only window lifecycle and runtime-mode predicates
// shared across feature controllers.
type WindowState interface {
	CanDispatch() bool
	Hidden() bool
	Inactive() bool
	SetupOnly() bool
}

// DesktopPreferences exposes desktop-level user preferences managed by the host.
type DesktopPreferences interface {
	Appearance() string
	SetAppearance(mode string)
	KeepAliveOnQuit() bool
	SetKeepAliveOnQuit(keep bool)
	OpenAtLogin() bool
	ToggleOpenAtLogin(open bool)
	OpenAtLoginError() string
}

// Context bundles the shared shell capabilities passed to feature packages.
type Context struct {
	Router         Router
	Dispatcher     Dispatcher
	Fence          SessionFence
	Theme          ThemeProvider
	Window         WindowState
	CurrentProject func() (ProjectRef, bool)
	Notify         func(tone, message string)
}

func (c Context) CanDispatch() bool {
	return c.Dispatcher != nil && (c.Window == nil || c.Window.CanDispatch())
}

func (c Context) WindowHidden() bool {
	return c.Window != nil && c.Window.Hidden()
}

func (c Context) WindowInactive() bool {
	return c.Window != nil && c.Window.Inactive()
}

func (c Context) SetupOnly() bool {
	return c.Window != nil && c.Window.SetupOnly()
}

func (c Context) Tokens() *kitui.Tokens {
	if c.Theme != nil {
		return c.Theme.Tokens()
	}
	return nil
}

func (c Context) ReduceMotion() bool {
	return c.Theme != nil && c.Theme.ReduceMotion()
}

func (c Context) ActiveProject() (ProjectRef, bool) {
	if c.CurrentProject != nil {
		return c.CurrentProject()
	}
	return ProjectRef{}, false
}
