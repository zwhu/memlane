package engine

import "testing"

type basicEngine struct{ MemoryEngine }

func TestBasicEngineOptionalCapabilities(t *testing.T) {
	eng := basicEngine{}
	if _, ok := AsModelController(eng); ok {
		t.Error("AsModelController returned true for basicEngine")
	}
	if _, ok := AsCatalogProjector(eng); ok {
		t.Error("AsCatalogProjector returned true for basicEngine")
	}
	if _, ok := AsCodeIndexer(eng); ok {
		t.Error("AsCodeIndexer returned true for basicEngine")
	}
	if _, ok := AsToolGraphPreviewer(eng); ok {
		t.Error("AsToolGraphPreviewer returned true for basicEngine")
	}
	if _, ok := AsActivityReader(eng); ok {
		t.Error("AsActivityReader returned true for basicEngine")
	}
	if _, ok := AsFileSyncer(eng); ok {
		t.Error("AsFileSyncer returned true for basicEngine")
	}
}
