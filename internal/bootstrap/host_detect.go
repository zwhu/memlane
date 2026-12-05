package bootstrap

import "github.com/zwhu/memlane/kit/agents"

type DetectedHost struct {
	Kind                  string `json:"kind"`
	DisplayName           string `json:"display_name"`
	Detected              bool   `json:"detected"`
	BetaPrimary           bool   `json:"beta_primary"`
	Executable            string `json:"executable,omitempty"`
	Application           string `json:"application,omitempty"`
	Version               string `json:"version,omitempty"`
	ProfileDir            string `json:"profile_dir,omitempty"`
	ProfileFound          bool   `json:"profile_found"`
	SupportsCapture       bool   `json:"supports_capture"`
	SupportsProcessingCLI bool   `json:"supports_processing_cli"`
	BundlesProcessingCLI  bool   `json:"bundles_processing_cli,omitempty"`
	InstallCommand        string `json:"install_command,omitempty"`
	DocsURL               string `json:"docs_url,omitempty"`
	LoginHint             string `json:"login_hint,omitempty"`
}

type RecommendedProcessingCLI struct {
	Kind                 string `json:"kind"`
	DisplayName          string `json:"display_name"`
	BundlesProcessingCLI bool   `json:"bundles_processing_cli,omitempty"`
	InstallCommand       string `json:"install_command,omitempty"`
	DocsURL              string `json:"docs_url,omitempty"`
	LoginHint            string `json:"login_hint,omitempty"`
}

type HostDetectOptions struct {
	Home            string
	AppDirs         []string
	LookPath        func(string) (string, error)
	Environ         func(string) string
	BetaPrimaryOnly bool
}

var loginHints = map[string]string{
	agents.HostCodex:       "安装后在终端运行 codex 完成登录",
	agents.HostPi:          "安装后运行 pi 并配置模型登录",
	agents.HostTraeX:       "安装后运行 traecli / traex 完成登录",
	agents.HostAntigravity: "安装并登录 Gemini App 后即可使用内置 agy CLI",
}

func betaPrimary(kind string) bool {
	return kind == agents.HostTraeIDE || loginHints[kind] != ""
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

func AllowedAgentKinds() []string                     { return agents.AllowedKinds() }
func NormalizeSelectedAgents(kinds []string) []string { return agents.NormalizeKinds(kinds) }
func ReadBundleVersion(appPath string) string         { return agents.ReadBundleVersion(appPath) }

func DetectLocalHosts(opts HostDetectOptions) []DetectedHost {
	var kinds []string
	if opts.BetaPrimaryOnly {
		for _, kind := range agents.AllowedKinds() {
			if betaPrimary(kind) {
				kinds = append(kinds, kind)
			}
		}
	}
	detected := agents.DetectHosts(agents.DiscoveryOptions{
		Home: opts.Home, AppDirs: opts.AppDirs, LookPath: opts.LookPath, Environ: opts.Environ, Kinds: kinds,
	})
	hosts := make([]DetectedHost, 0, len(detected))
	for _, host := range detected {
		hosts = append(hosts, DetectedHost{
			Kind: host.Kind, DisplayName: host.DisplayName, Detected: host.Detected, BetaPrimary: betaPrimary(host.Kind),
			Executable: host.Executable, Application: host.Application, Version: host.Version,
			ProfileDir: host.ProfileDir, ProfileFound: host.ProfileFound, SupportsCapture: host.SupportsCapture,
			SupportsProcessingCLI: host.SupportsProcessingCLI, BundlesProcessingCLI: host.BundlesProcessingCLI,
			InstallCommand: host.InstallCommand, DocsURL: host.DocsURL, LoginHint: loginHints[host.Kind],
		})
	}
	return hosts
}
