package bootstrap

import "github.com/zwhu/memlane/kit/agents"

type RecommendedProcessingCLI struct {
	Kind                 string `json:"kind"`
	DisplayName          string `json:"display_name"`
	BundlesProcessingCLI bool   `json:"bundles_processing_cli,omitempty"`
	InstallCommand       string `json:"install_command,omitempty"`
	DocsURL              string `json:"docs_url,omitempty"`
	LoginHint            string `json:"login_hint,omitempty"`
}

var loginHints = map[string]string{
	agents.HostCodex:       "安装后在终端运行 codex 完成登录",
	agents.HostPi:          "安装后运行 pi 并配置模型登录",
	agents.HostTraeX:       "安装后运行 traecli / traex 完成登录",
	agents.HostAntigravity: "安装并登录 Gemini App 后即可使用内置 agy CLI",
}

func RecommendedProcessingCLIs() []RecommendedProcessingCLI {
	var recommendations []RecommendedProcessingCLI
	for _, kind := range agents.AllowedKinds() {
		spec, _ := agents.HostSpecification(kind)
		if spec.SupportsProcessingCLI {
			recommendations = append(recommendations, RecommendedProcessingCLI{
				Kind: kind, DisplayName: spec.DisplayName, BundlesProcessingCLI: spec.BundlesProcessingCLI,
				InstallCommand: spec.InstallCommand, DocsURL: spec.DocsURL, LoginHint: loginHints[kind],
			})
		}
	}
	return recommendations
}

func AllowedAgentKinds() []string             { return agents.AllowedKinds() }
func ReadBundleVersion(appPath string) string { return agents.ReadBundleVersion(appPath) }
