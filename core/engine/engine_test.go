package engine

import "testing"

type basicEngine struct{ MemoryEngine }

func TestBasicEngineOptionalCapabilities(t *testing.T) {
	eng := basicEngine{}
	if _, ok := AsModelController(eng); ok {
		t.Error("AsModelController returned true for basicEngine")
	}
}
