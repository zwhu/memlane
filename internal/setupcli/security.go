package setupcli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/zwhu/memlane/core/setup"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/internal/supervisor"
	"github.com/zwhu/memlane/kit/aiinstaller/cli"
)

func secretInput(args []string, environ func(string) string) bool {
	guard := cli.SecretGuard{EnvPrefix: setup.MemlaneBrand().CLIEnvPrefix}
	return guard.ContainsSecretInput(args, environ)
}

type runtimeConfig struct {
	First          *bootstrap.FirstInstallation `json:"first_install"`
	Root           string                       `json:"official_data"`
	StoreRoot      string                       `json:"store_root"`
	GatewayURL     string                       `json:"gateway_url"`
	ResourcesDir   string                       `json:"resources_dir"`
	EngineWorkDir  string                       `json:"engine_work_dir"`
	GraphAssets    string                       `json:"graph_assets"`
	CompletionURL  string                       `json:"completion_url"`
	OwnerTokenFile string                       `json:"token_file"`
	GenerationFile string                       `json:"generation_file"`
	Control        controlplane.Config          `json:"project_control"`
}

var errUnsafePath = cli.ErrUnsafePath

func resolveSafePath(path string) (string, error) {
	return cli.ResolveSafePath(path)
}

func (cfg runtimeConfig) firstInstall() bool {
	if cfg.First == nil || cfg.First.Schema != 1 || len(cfg.First.StoreID) != 32 || !filepath.IsAbs(cfg.Root) || cli.CheckPath(cfg.Root) != nil {
		return false
	}
	var receipt bootstrap.StoreReceipt
	return cli.ReadBoundedJSON(filepath.Join(cfg.Root, "store-identity.json"), &receipt) == nil &&
		receipt.Schema == 1 && receipt.StorageInitialized &&
		receipt.StoreID == cfg.First.StoreID &&
		(cfg.OwnerTokenFile == "" || cfg.OwnerTokenFile == filepath.Join(cfg.Root, "owner.token"))
}

func (s *session) loadPaths() bool {
	s.configPath, s.root = s.get("config"), s.get("component-root")
	var err error
	if s.configPath == "" {
		s.configPath, err = s.DefaultConfigFn()
		if s.reject(err != nil, ExitFatal, "config_path_unavailable") {
			return false
		}
	}
	if s.root == "" {
		s.root, err = s.DefaultComponentRootFn()
		if s.reject(err != nil, ExitFatal, "component_root_unavailable") {
			return false
		}
	}
	for _, path := range []*string{&s.configPath, &s.root} {
		*path, err = resolveSafePath(*path)
		if s.reject(err != nil, ExitFatal, "unsafe_local_path") {
			return false
		}
	}
	s.Environment.ConfigPath = SanitizeString(s.configPath, s.HomeDir)
	s.Environment.ComponentRoot = SanitizeString(s.root, s.HomeDir)
	switch err := cli.ReadBoundedJSON(s.configPath, &s.config); {
	case err == nil:
		if s.config.StoreRoot != "" {
			s.config.Root = s.config.StoreRoot
		}
		switch {
		case !s.config.firstInstall():
			s.Environment.StoreMode = "external_readonly"
		case s.config.First.Setup:
			s.Environment.StoreMode = "first_install_setup"
		default:
			s.Environment.StoreMode = "ready"
		}
	case !errors.Is(err, os.ErrNotExist):
		s.Block(ExitFatal, "runtime_config_unreadable")
		return false
	}
	if s.reject(s.Mode == "apply" && s.Environment.StoreMode == "external_readonly", ExitFatal, "non_first_install_config_read_only") {
		return false
	}
	if s.firstInstall() {
		s.opsDir = controlplane.OperationsDir(s.config.GenerationFile, s.config.Control.ManagementTokenFile)
	}
	return true
}

func (s *session) firstInstall() bool {
	return oneOf(s.Environment.StoreMode, "first_install_setup", "ready")
}

func (s *session) loadSelections() bool {
	sel, err := bootstrap.LoadSelections(s.root, s.configPath)
	if s.reject(err != nil && !errors.Is(err, os.ErrNotExist), ExitFatal, "component_selections_unreadable") {
		return false
	}
	filter := s.get("agent")
	s.Environment.SelectedAgents = slices.DeleteFunc(append([]string{}, sel.SelectedAgents...), func(kind string) bool {
		return filter != "" && kind != filter
	})
	return true
}

func diskFree(path string) (uint64, error) {
	for {
		var stat syscall.Statfs_t
		if err := syscall.Statfs(path, &stat); err == nil {
			return uint64(stat.Bavail) * uint64(stat.Bsize), nil
		} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return 0, err
		}
		parent := filepath.Dir(path)
		if path == parent {
			return 0, os.ErrNotExist
		}
		path = parent
	}
}

var installerRedactors = []func(string) string{supervisor.RedactLogLine, controlplane.RedactSecretText}
var installerLogLines = []string{"starting", "ready", "stopped", "Owned service groups exited; daily store released."}

// SanitizeString is for display paths and known metadata.
func SanitizeString(s string, home string, extraSecrets ...string) string {
	return cli.SanitizeString(s, home, installerRedactors, extraSecrets...)
}

// SanitizeLogLine emits known launcher and service state messages.
func SanitizeLogLine(line string, home string, extraSecrets ...string) string {
	return cli.SanitizeLogLine(line, home, installerLogLines, installerRedactors, extraSecrets...)
}
