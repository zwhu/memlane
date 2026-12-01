package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zwhu/memlane/tools/devtool/release"
	"github.com/zwhu/memlane/tools/devtool/site"
)

var extraCommands = map[string]func([]string) int{}
var repoRootOverride string

func repoRoot() (string, error) {
	if repoRootOverride != "" {
		return filepath.Abs(repoRootOverride)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		mod, modErr := os.Stat(filepath.Join(dir, "go.mod"))
		scripts, scriptsErr := os.Stat(filepath.Join(dir, "scripts"))
		if modErr == nil && mod.Mode().IsRegular() && scriptsErr == nil && scripts.IsDir() {
			return dir, nil
		}
		if dir == filepath.Dir(dir) {
			return cwd, nil
		}
	}
}

var builtinCommands = map[string]func([]string) int{
	"disk-space":           runDiskSpace,
	"task":                 runTask,
	"mygo-sdk":             runMyGoSDK,
	"go-exec":              runGoExec,
	"lint":                 runLint,
	"diff-guard":           runDiffGuard,
	"check":                runCheck,
	"build-release":        release.RunBuildRelease,
	"prepare-release-site": site.RunPrepareReleaseSite,
}

func init() { release.PrepareSDKFunc = prepareMyGoSDK }

func dispatch(args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		names := []string{"help"}
		for name := range builtinCommands {
			names = append(names, name)
		}
		for name := range extraCommands {
			if builtinCommands[name] == nil && name != "help" {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		fmt.Printf("usage: devtool <%s> [args...]\n", strings.Join(names, "|"))
		return 0
	}
	if command := builtinCommands[args[0]]; command != nil {
		return command(args[1:])
	}
	if command := extraCommands[args[0]]; command != nil {
		return command(args[1:])
	}
	fmt.Fprintf(os.Stderr, "unknown devtool command %q\n", args[0])
	return 2
}

func main() { os.Exit(dispatch(os.Args[1:])) }
