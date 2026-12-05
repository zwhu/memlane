package setupcli

import (
	"cmp"
	"context"
	"io"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/setup"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/aiinstaller/cli"
)

const DefaultVersion = setup.DefaultVersion

func DispatchIO(ctx context.Context, args []string, runtimeAssets fs.FS, version string, stdout, stderr io.Writer) (bool, int) {
	return (Runner{}).DispatchIO(ctx, args, runtimeAssets, version, stdout, stderr)
}

type commandSpec struct {
	switches []string
	values   []string
	run      func(*session)
}

var specs = map[string]commandSpec{
	"doctor":     {[]string{"include-logs"}, []string{"agent", "operation-id"}, (*session).doctor},
	"start":      {run: (*session).startLocal},
	"generation": {[]string{"apply"}, []string{"bridge", "saved-profile"}, (*session).configureGeneration},
	"connect":    {[]string{"dry-run", "apply"}, []string{"agent", "phase", "instance-id", "profile", "reviewed-sha"}, (*session).connect},
	"repair":     {[]string{"dry-run", "apply"}, []string{"owner-fingerprint", "operation-id", "instance-id", "profile", "reviewed-sha"}, (*session).repair},
	"verify":     {[]string{"expect-runtime-current"}, []string{"stage", "agent"}, (*session).verify},
	"stop":       {[]string{"dry-run", "apply"}, []string{"owner-fingerprint"}, (*session).stop},
	"version":    {},
	"help":       {},
}

type repairSpec struct {
	target        string
	applyRequires string
	run           func(*session)
}

var repairs = []repairSpec{
	{"stale-daemon", "owner-fingerprint", (*session).repairStaleDaemon},
	{"pending-ops", "operation-id", (*session).repairPending},
	{"trae-hooks", "reviewed-sha", (*session).repairHooks},
	{"stale-owner", "", (*session).repairStaleOwner},
	{"upgrade", "reviewed-sha", (*session).repairUpgrade},
}

var commandAliases = map[string]string{"--help": "help", "-h": "help", "--version": "version"}

func commandManifest() *cli.CommandManifest {
	m := &cli.CommandManifest{SchemaVersion: 1, Commands: map[string][]string{"--cli": {}}, ExitCodes: cli.StatusMap()}
	for name := range specs {
		spec := flagsFor(name)
		for _, flag := range append(spec.switches, spec.values...) {
			m.Commands[name] = append(m.Commands[name], "--"+flag)
		}
	}
	for _, repair := range repairs {
		m.RepairTargets = append(m.RepairTargets, repair.target)
	}
	for alias, command := range commandAliases {
		m.Commands[alias] = m.Commands[command]
	}
	return m
}

var componentIDs = setup.ComponentIDs()

func flagsFor(command string) commandSpec {
	spec := specs[command]
	spec.switches = append(slices.Clone(spec.switches), "json")
	if command != "help" && command != "version" {
		spec.values = append(slices.Clone(spec.values), "config", "component-root")
	}
	return spec
}

type options struct {
	values map[string]string
	repair *repairSpec
}

func (o options) get(name string) string { return o.values[name] }
func (o options) has(name string) bool   { return o.values[name] != "" }

func (o options) applying() bool { return o.has("apply") }

func (o options) wantsAgent(kind string) bool { return !o.has("agent") || o.get("agent") == kind }
func (o options) hasExplicitPaths() bool      { return o.has("config") || o.has("component-root") }

func parse(command string, args []string) (options, bool) {
	o := options{values: map[string]string{}}
	spec := flagsFor(command)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") {
			if command != "repair" || o.repair != nil {
				return o, false
			}
			index := slices.IndexFunc(repairs, func(spec repairSpec) bool { return spec.target == arg })
			if index < 0 {
				return o, false
			}
			o.repair = &repairs[index]
			continue
		}
		name, value, inline := strings.Cut(arg[2:], "=")
		switch {
		case slices.Contains(spec.switches, name):
			if inline && value != "true" {
				return o, false
			}
			o.values[name] = "true"
		case slices.Contains(spec.values, name):
			if !inline {
				i++
				if i == len(args) || strings.HasPrefix(args[i], "-") {
					return o, false
				}
				value = args[i]
			}
			if old := o.get(name); value == "" || old != "" && old != value {
				return o, false
			}
			o.values[name] = value
		default:
			return o, false
		}
	}
	return o, o.valid(command)
}

func (o *options) valid(command string) bool {
	for _, name := range []string{"config", "component-root", "profile"} {
		if o.has(name) && (!filepath.IsAbs(o.get(name)) || strings.ContainsRune(o.get(name), 0)) {
			return false
		}
	}
	if o.has("agent") && !isAgent(o.get("agent")) || o.applying() && o.has("dry-run") {
		return false
	}
	if o.has("instance-id") && cli.SafeInstanceID(o.get("instance-id")) == "" ||
		o.has("operation-id") && cli.SafeOperationID(o.get("operation-id")) == "" {
		return false
	}
	// Digests supplied by users are compared to fresh values. A stale value
	// is a preflight conflict even if a former version used a different format.
	switch command {
	case "generation":
		return !(o.has("bridge") && o.has("saved-profile")) && o.applying() == (o.has("bridge") || o.has("saved-profile"))
	case "connect":
		phase := o.get("phase")
		return o.has("agent") && oneOf(phase, "", "prepare", "activate", "review") &&
			(!o.applying() || oneOf(phase, "prepare", "review") || o.has("reviewed-sha"))
	case "repair":
		return o.repair != nil && (!o.has("operation-id") || controlplane.ValidOperationID(o.get("operation-id"))) &&
			(!o.applying() || o.repair.applyRequires == "" || o.has(o.repair.applyRequires))
	case "verify":
		return oneOf(o.get("stage"), "", "components", "setup", "connection")
	case "stop":
		return !o.applying() || o.has("owner-fingerprint")
	}
	return true
}

func oneOf(s string, options ...string) bool { return slices.Contains(options, s) }
func isAgent(s string) bool                  { return slices.Contains(bootstrap.AllowedAgentKinds(), s) }

func commandMode(command string, o options) string {
	if o.applying() || command == "start" {
		return "apply"
	}
	switch command {
	case "connect", "repair", "stop":
		return "dry_run"
	default:
		return "read_only"
	}
}

func (r Runner) DispatchIO(ctx context.Context, args []string, runtimeAssets fs.FS, version string, stdout, _ io.Writer) (bool, int) {
	if len(args) == 0 {
		return false, 0
	}
	explicit := args[0] == "--cli"
	if explicit {
		args = args[1:]
	}
	command := "cli"
	if len(args) > 0 {
		command = args[0]
		args = args[1:]
		command = cmp.Or(commandAliases[command], command)
	}
	if _, known := specs[command]; !known {
		if !explicit {
			return false, 0
		}
		// Include the unknown token in the secret scan, without echoing it.
		args = append([]string{command}, args...)
		command = "cli"
	}
	r.defaults()
	o, valid := parse(command, args)
	e := newEnvelope(command, commandMode(command, o))
	e.App = appSummary{Version: DefaultVersion, Platform: runtime.GOOS + "/" + runtime.GOARCH}
	switch {
	case secretInput(args, r.Environ):
		e.Block(ExitFatal, "secret_input_forbidden")
	case !valid || command == "cli":
		e.Block(ExitInvalidArguments, "invalid_arguments")
	default:
		e.App = r.app(version, runtimeAssets)
		s := session{Runner: r, ctx: ctx, runtimeAssets: runtimeAssets, options: o, envelope: &e}
		s.run()
	}
	e.Finalize()
	if err := cli.EncodeJSON(stdout, e); err != nil {
		return true, ExitFatal
	}
	return true, e.ExitCode
}

func (r Runner) app(version string, assets fs.FS) appSummary {
	if version == "" {
		macos := filepath.Dir(r.Executable)
		contents := filepath.Dir(macos)
		bundle := filepath.Dir(contents)
		if filepath.Base(macos) == "MacOS" && filepath.Base(contents) == "Contents" && strings.HasSuffix(bundle, ".app") {
			if bundleVersion := bootstrap.ReadBundleVersion(bundle); cli.ValidVersion(bundleVersion) {
				version = bundleVersion
			}
		}
	}
	hash, _ := bootstrap.BundledRuntimeHash(assets)
	return appSummary{
		Version:            SanitizeString(cmp.Or(version, DefaultVersion), ""),
		Executable:         SanitizeString(r.Executable, r.HomeDir),
		BundledRuntimeHash: hash,
		Platform:           runtime.GOOS + "/" + runtime.GOARCH,
	}
}

func (s *session) run() {
	run := specs[s.Command].run
	if run == nil {
		s.Capabilities = commandManifest()
		return
	}
	if s.loadPaths() {
		run(s)
	}
}
