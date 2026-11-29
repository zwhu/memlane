package engine

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type basicEngine struct{ MemoryEngine }

func TestRegistry(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Engine: "test-engine", StorePath: "test-store"}
	want := &basicEngine{}
	factory := func(actualCtx context.Context, actual Config) (MemoryEngine, error) {
		if actualCtx != ctx || actual.Engine != cfg.Engine || actual.StorePath != cfg.StorePath {
			t.Fatalf("factory received unexpected context or config %+v", actual)
		}
		// Calling Registered here also checks that Open releases its registry lock.
		if !slices.Contains(Registered(), cfg.Engine) {
			t.Fatal("factory missing from registry")
		}
		return want, nil
	}
	if _, err := Open(ctx, cfg); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("Open unknown engine error = %v", err)
	}
	if err := Register(cfg.Engine, factory); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		registry.Lock()
		delete(registry.factories, cfg.Engine)
		registry.Unlock()
	})
	if err := Register(cfg.Engine, factory); !errors.Is(err, ErrConflict) {
		t.Fatalf("Register duplicate error = %v", err)
	}
	if err := Register("different", nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Register nil factory error = %v", err)
	}
	got, err := Open(ctx, cfg)
	if err != nil || got != want {
		t.Fatalf("Open = %v, %v", got, err)
	}
	if _, ok := AsModelController(got); ok {
		t.Fatal("basic engine appeared to support model control")
	}
	if _, ok := AsCatalogProjector(got); ok {
		t.Fatal("basic engine appeared to support catalog projection")
	}
	if names := Registered(); !slices.IsSorted(names) || !slices.Contains(names, cfg.Engine) {
		t.Fatalf("Registered = %v", names)
	}
}
