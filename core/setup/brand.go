package setup

import "github.com/zwhu/memlane/kit/aiinstaller"

const DefaultVersion = "0.1.0-beta.3"

func MemlaneBrand() aiinstaller.AppBrand {
	return aiinstaller.AppBrand{
		Name:                "Memlane",
		ExecutablePath:      "/Applications/Memlane.app/Contents/MacOS/Memlane",
		UserAgent:           "Memlane/" + DefaultVersion,
		StateDirName:        "Memlane",
		CLIEnvPrefix:        "MEMLANE",
		DoctorArgs:          []string{"doctor", "--json"},
		PrivacyGuardNote:    "不要读取或复制凭证、登录文件、聊天记录、真实记忆内容，不创建替代日常库。",
		DiagnosticRetryNote: "保留已完成进度、原操作ID和同一问题累计失败次数；累计第4次验收失败就停止并汇报。",
	}
}

func ComponentIDs() []string {
	return []string{"uv", "python", "runtime", "cognee-source", "embedding"}
}

func Diagnostics(input aiinstaller.DiagnosticInput) (report, prompt string, err error) {
	return aiinstaller.Diagnostics(MemlaneBrand(), input)
}

func DiagnosticArchive(input aiinstaller.DiagnosticInput) ([]byte, error) {
	return aiinstaller.DiagnosticArchive(MemlaneBrand(), input)
}

func ExportDiagnostic(path string, input aiinstaller.DiagnosticInput) error {
	return aiinstaller.ExportDiagnostic(MemlaneBrand(), path, input)
}
