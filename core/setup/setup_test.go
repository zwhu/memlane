package setup

import (
	"os"
	"strings"
	"testing"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

func TestRuntimeManifestsPinSourceAndModel(t *testing.T) {
	service, model, err := LoadRuntimeManifests(os.DirFS("../../engine"))
	if err != nil {
		t.Fatal(err)
	}
	if service.SDKVersion != "1.6.7" || service.Commit != "ec6f40859e5f2df9e7862dde27d580ac3268ed43" ||
		len(service.SHA256) != 64 || len(service.Packages) == 0 {
		t.Fatalf("invalid Cognee pin: %+v", service)
	}
	if model.Model != "BAAI/bge-small-zh-v1.5" || model.Dimensions != 512 || len(model.Repositories) == 0 {
		t.Fatalf("invalid model pin: %+v", model)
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
