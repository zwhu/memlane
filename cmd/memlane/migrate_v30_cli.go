package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/kit/daemon"
)

func runMigrateV30(ctx context.Context, args []string, stdout io.Writer) int {
	flags := flag.NewFlagSet("setup migrate-v30", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	root := flags.String("store-root", "", "")
	dryRun := flags.Bool("dry-run", false, "")
	apply := flags.Bool("apply", false, "")
	verify := flags.Bool("verify", false, "")
	out := map[string]any{"ok": false}
	emit := func(code int) int {
		if err := json.NewEncoder(stdout).Encode(out); err != nil {
			return 1
		}
		return code
	}
	if flags.Parse(args) != nil || flags.NArg() != 0 || *root == "" ||
		(*dryRun && (*apply || *verify)) || (*apply && *verify) {
		out["error"] = "usage: setup migrate-v30 --store-root <dir> [--dry-run | --apply | --verify]"
		return emit(2)
	}
	var err error
	switch {
	case *apply:
		out["mode"] = "apply"
		var report domain.UnifiedMigrationReport
		report, err = domain.MigrateV30(ctx, *root, func(ctx context.Context, path string) error {
			store, err := native.OpenStore(ctx, path, 1)
			if err != nil {
				return err
			}
			return store.Close()
		})
		if err == nil {
			rows := make(map[string]int, len(report.Tables))
			for name, digest := range report.Tables {
				rows[name] = digest.Rows
			}
			migration := map[string]any{
				"already_migrated": report.AlreadyMigrated, "domain_version": report.DomainVersion,
				"native_version": report.NativeVersion, "target_version": domain.UnifiedSchemaVersion,
				"backup_retained": report.BackupDir != "", "table_rows": rows,
				"discarded_staged_groups": report.DiscardedStagedGroups, "filtered_graph_sources": report.FilteredGraphSources,
				"quarantined_raw_entries": report.QuarantinedRawEntries,
			}
			if report.BackupDir != "" {
				migration["backup_directory"] = "backups"
				migration["backup_files"] = []string{"memlane.sqlite3", "memory.sqlite3"}
				migration["backup_read_only"] = true
			}
			out["migration"] = migration
		}
	default:
		out["mode"] = "dry_run"
		if *verify {
			out["mode"] = "verify"
		}
		var inspection domain.V30Inspection
		inspection, err = domain.InspectV30(ctx, *root, *verify)
		out["inspection"] = inspection
	}
	if err != nil {
		switch {
		case errors.Is(err, daemon.ErrOwnerLocked), errors.Is(err, daemon.ErrUpgradeLocked):
			out["error"] = "store_locked"
		case errors.Is(err, daemon.ErrRecoveryRequired):
			out["error"] = "owner_recovery_required"
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			out["error"] = "interrupted"
		case errors.Is(err, domain.ErrConflict):
			out["error"] = "store_conflict"
		default:
			out["error"] = "operation_failed"
		}
		return emit(1)
	}
	out["ok"] = true
	return emit(0)
}
