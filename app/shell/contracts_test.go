package shell

import "testing"

var _ Dispatcher = DispatchFunc(nil)
var _ SessionFence = (*testFence)(nil)

type testFence struct{ FenceSnapshot }

func (f *testFence) Epoch() uint64           { return f.FenceSnapshot.Epoch }
func (f *testFence) AuthEpoch() uint64       { return f.FenceSnapshot.AuthEpoch }
func (f *testFence) ReadingIdentity() string { return f.FenceSnapshot.ReadingIdentity }
func (f *testFence) InvalidateReading()      { f.FenceSnapshot.AuthEpoch++ }

func TestDispatcher(t *testing.T) {
	var f DispatchFunc
	f.Dispatch(func() { t.Fatal("nil dispatcher called callback") })
	called := false
	f = func(fn func()) { fn() }
	f.Dispatch(nil)
	f.Dispatch(func() { called = true })
	if !called {
		t.Fatal("callback was not dispatched")
	}
}

func TestFence(t *testing.T) {
	f := &testFence{FenceSnapshot{1, 2, "reading"}}
	s := CaptureFence(f)
	if !s.Valid(f) || s.Valid(nil) || CaptureFence(nil) != (FenceSnapshot{}) {
		t.Fatal("initial fence mismatch")
	}
	for _, next := range []FenceSnapshot{{2, 2, "reading"}, {1, 3, "reading"}, {1, 2, "other"}} {
		f.FenceSnapshot = next
		if s.Valid(f) {
			t.Fatalf("accepted changed fence %+v", next)
		}
	}
}

type testWindow struct{ dispatch, hidden, inactive, setupOnly bool }

func (w testWindow) CanDispatch() bool { return w.dispatch }
func (w testWindow) Hidden() bool      { return w.hidden }
func (w testWindow) Inactive() bool    { return w.inactive }
func (w testWindow) SetupOnly() bool   { return w.setupOnly }

func TestContextHelpers(t *testing.T) {
	var zero Context
	if zero.CanDispatch() || zero.WindowHidden() || zero.WindowInactive() || zero.SetupOnly() || zero.ReduceMotion() || zero.Tokens() != nil {
		t.Fatal("zero context should return false/nil for all helpers")
	}
	if _, ok := zero.ActiveProject(); ok {
		t.Fatal("zero context should not report an active project")
	}
	ctx := Context{
		Dispatcher:     DispatchFunc(func(fn func()) { fn() }),
		Window:         testWindow{dispatch: true, hidden: true, inactive: true, setupOnly: true},
		CurrentProject: func() (ProjectRef, bool) { return ProjectRef{ID: "p1"}, true },
	}
	if !ctx.CanDispatch() || !ctx.WindowHidden() || !ctx.WindowInactive() || !ctx.SetupOnly() {
		t.Fatal("context did not forward window state")
	}
	if p, ok := ctx.ActiveProject(); !ok || p.ID != "p1" {
		t.Fatalf("ActiveProject() = (%+v, %v), want p1", p, ok)
	}
	ctx.Window = testWindow{dispatch: false}
	if ctx.CanDispatch() {
		t.Fatal("CanDispatch should respect Window.CanDispatch() == false")
	}
}
