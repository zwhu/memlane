package setup

import (
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

func TestComponentIDsAreZeroPython(t *testing.T) {
	if got := ComponentIDs(); !slices.Equal(got, []string{"native-engine"}) {
		t.Fatalf("ComponentIDs() = %v", got)
	}
}

func TestMemlaneBrandDiagnostics(t *testing.T) {
	brand := MemlaneBrand()
	if brand.Name != "Memlane" || brand.StateDirName != "Memlane" || brand.CLIEnvPrefix != "MEMLANE" || brand.UserAgent != "Memlane/"+DefaultVersion {
		t.Fatalf("brand = %+v", brand)
	}
	input := aiinstaller.DiagnosticInput{Error: "password=private-value"}
	report, prompt, err := Diagnostics(input)
	if err != nil || !strings.Contains(prompt, brand.ExecutablePath+" doctor --json") || !strings.Contains(prompt, brand.PrivacyGuardNote) || strings.Contains(report, "private-value") {
		t.Fatalf("Diagnostics() = %s, %s, %v", report, prompt, err)
	}
	archive, err := DiagnosticArchive(input)
	if err != nil || !strings.HasPrefix(string(archive), "PK") {
		t.Fatalf("DiagnosticArchive() = %d bytes, %v", len(archive), err)
	}
}
