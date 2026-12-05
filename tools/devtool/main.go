package main

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func repoRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	root := findAncestor(cwd, func(dir string) bool {
		info, err := os.Stat(filepath.Join(dir, "scripts"))
		return err == nil && info.IsDir() && isRegular(filepath.Join(dir, "go.mod"), true)
	})
	return cmp.Or(root, cwd), nil
}

func findAncestor(start string, matches func(string) bool) string {
	for dir := start; dir != ""; dir = filepath.Dir(dir) {
		if matches(dir) {
			return dir
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return ""
}

func isRegular(path string, followLinks bool) bool {
	stat := os.Lstat
	if followLinks {
		stat = os.Stat
	}
	info, err := stat(path)
	return err == nil && info.Mode().IsRegular()
}

func findReleaseRoot(followLinks, resolveExecutable bool) string {
	cwd, _ := os.Getwd()
	starts := []string{cwd}
	if exe, err := os.Executable(); err == nil {
		if resolveExecutable {
			if resolved, err := filepath.EvalSymlinks(exe); err == nil {
				exe = resolved
			}
		}
		starts = append(starts, filepath.Dir(exe))
	}
	for _, start := range starts {
		if root := findAncestor(start, func(dir string) bool {
			return isRegular(filepath.Join(dir, "go.mod"), followLinks) &&
				isRegular(filepath.Join(dir, "mygo.json"), followLinks)
		}); root != "" {
			return root
		}
	}
	return ""
}

var builtinCommands = map[string]func([]string) int{
	"disk-space":           runDiskSpace,
	"task":                 runTask,
	"mygo-sdk":             runMyGoSDK,
	"go-exec":              runGoExec,
	"lint":                 runLint,
	"diff-guard":           runDiffGuard,
	"check":                runCheck,
	"build-release":        runBuildRelease,
	"prepare-release-site": prepareReleaseSite,
}

func dispatch(args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		names := append(slices.Collect(maps.Keys(builtinCommands)), "help")
		slices.Sort(names)
		fmt.Printf("usage: devtool <%s> [args...]\n", strings.Join(names, "|"))
		return 0
	}
	if command := builtinCommands[args[0]]; command != nil {
		return command(args[1:])
	}
	fmt.Fprintf(os.Stderr, "unknown devtool command %q\n", args[0])
	return 2
}

func main() { os.Exit(dispatch(os.Args[1:])) }
