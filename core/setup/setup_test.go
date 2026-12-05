package setup

import (
	"slices"
	"testing"
)

func TestNativeSetupDefaults(t *testing.T) {
	if DefaultVersion != "0.1.0-beta.3" || !slices.Equal(ComponentIDs(), []string{"native-engine"}) {
		t.Fatalf("unexpected setup defaults: %s, %v", DefaultVersion, ComponentIDs())
	}
}
