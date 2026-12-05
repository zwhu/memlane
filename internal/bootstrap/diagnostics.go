package bootstrap

import (
	"github.com/zwhu/memlane/core/setup"
	"github.com/zwhu/memlane/kit/aiinstaller"
)

type DiagnosticInput = aiinstaller.DiagnosticInput

func RedactInstallerText(s string) string { return aiinstaller.RedactText(s) }

func Diagnostics(input DiagnosticInput) (string, string, error) {
	return setup.Diagnostics(input)
}
func ExportDiagnostic(path string, input DiagnosticInput) error {
	return setup.ExportDiagnostic(path, input)
}
