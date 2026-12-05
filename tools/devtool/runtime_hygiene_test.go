package main

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestDevDaemonsDoNotBlockCleanupButCompetingTasksAndCompilersDo(t *testing.T) {
	t.Parallel()
	g := testGuard(t)
	daemons := []string{
		"104 devtool task -- /tmp/memlane dev start",
		"105 /bin/sh scripts/devtool.sh task -- memlane dev start",
	}
	require(t, !g.otherTasks(daemons), "daemon counted as a competing task")
	for _, line := range []string{"200 devtool task -- sh scripts/go.sh test ./...", "201 devtool go-exec go test"} {
		require(t, g.otherTasks(append(slices.Clone(daemons), line)), "task missed: %s", line)
	}
	processes := []string{"300 " + filepath.Join(g.root, ".local/toolchains/go-1.27.4/go/bin/go") + " test ./..."}
	result := result(g.trimCaches(0, processes)).must(t)
	require(t, slices.Equal(result, []string{compilerDeferred}), "%+v", result)
}
