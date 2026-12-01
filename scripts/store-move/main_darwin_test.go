package main

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func fixture(t *testing.T) migration {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := localAPFS(base); err != nil {
		t.Skip(err)
	}
	m := migration{
		Old: filepath.Join(base, "workspace", "official-store"),
		New: filepath.Join(base, "managed", "library"),
		Configs: [2]string{
			filepath.Join(base, "workspace", "runtime.json"),
			filepath.Join(base, "installed", "runtime.json"),
		},
	}
	for _, path := range []string{m.Old, filepath.Dir(m.New), filepath.Dir(m.Configs[1])} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range m.Configs {
		data, err := json.Marshal(map[string]any{
			"official_data": m.Old, "token_file": filepath.Join(m.Old, "key"),
			"store_root": m.Old, "engine_token_file": filepath.Join(m.Old, "engine.token"),
			"management_token_file": filepath.Join(m.Old, "management.token"),
			"engine_config":         filepath.Join(m.Old, "engine", "config.json"),
			"engine_work_dir":       filepath.Join(m.Old, "engine"),
			"python":                filepath.Join(base, "components", "python"),
			"agent_key_files": map[string]string{
				"test": filepath.Join("..", "workspace", "official-store", "agent-keys", "test.token"),
			},
			"unknown": m.Old, "official_archive": filepath.Join(m.Old, "archive"),
			"project_control": map[string]any{"agent_control_token_files": map[string]any{"test": filepath.Join(m.Old, "agent")}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(m.Old, "memlane.sqlite3")
	sql(t, db, "CREATE TABLE notes(content); INSERT INTO notes VALUES ('original');")
	if err := os.Chmod(db, 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

func sql(t *testing.T, path, statement string) string {
	t.Helper()
	out, err := exec.Command("/usr/bin/sqlite3", path, statement).CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3: %v: %s", err, out)
	}
	return string(out)
}

func TestBackupChecksClosedWALWithoutWritingSnapshot(t *testing.T) {
	m := fixture(t)
	db := filepath.Join(m.Old, "memlane.sqlite3")
	cmd := exec.Command("/usr/bin/sqlite3", "-batch", "-bail", db,
		"PRAGMA journal_mode=WAL; INSERT INTO notes VALUES ('wal mode');", ".filectrl persist_wal 0")
	if output, err := cmd.CombinedOutput(); err != nil || !bytes.HasPrefix(output, []byte("wal\n")) {
		t.Fatalf("could not prepare a closed WAL database: %v: %s", err, output)
	}
	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) < 20 || !bytes.Equal(before[18:20], []byte{2, 2}) {
		t.Fatal("closed SQLite database does not have the WAL header")
	}
	assertNoSidecars := func(database string) {
		t.Helper()
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Lstat(database + suffix); !os.IsNotExist(err) {
				t.Fatalf("unexpected SQLite sidecar at %s: %v", database+suffix, err)
			}
		}
	}
	assertNoSidecars(db)
	state := filepath.Join(filepath.Dir(m.New), stateName)
	if err := m.ensureBackup(state, m.Old); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(state, "store", "memlane.sqlite3")
	assertNoSidecars(db)
	assertNoSidecars(snapshot)
	after, err := os.ReadFile(snapshot)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("snapshot changed during validation: %v", err)
	}
	readback := filepath.Join(t.TempDir(), "readback.sqlite3")
	if err := unix.Clonefile(snapshot, readback, 0); err != nil {
		t.Fatal(err)
	}
	if got := sql(t, readback, "PRAGMA query_only=ON; SELECT content FROM notes ORDER BY rowid;"); got != "original\nwal mode\n" {
		t.Fatalf("unexpected snapshot data: %q", got)
	}
}

func requireConfigRoot(t *testing.T, m migration, root string) {
	t.Helper()
	for _, path := range m.Configs {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			Root       string            `json:"official_data"`
			StoreRoot  string            `json:"store_root"`
			Token      string            `json:"token_file"`
			EngineKey  string            `json:"engine_token_file"`
			Management string            `json:"management_token_file"`
			Engine     string            `json:"engine_config"`
			WorkDir    string            `json:"engine_work_dir"`
			Python     string            `json:"python"`
			AgentKeys  map[string]string `json:"agent_key_files"`
			Unknown    string            `json:"unknown"`
			Archive    string            `json:"official_archive"`
			Project    struct {
				Tokens map[string]string `json:"agent_control_token_files"`
			} `json:"project_control"`
		}
		if err := json.Unmarshal(data, &config); err != nil {
			t.Fatal(err)
		}
		if config.Root != root || config.StoreRoot != root || config.Token != filepath.Join(root, "key") ||
			config.EngineKey != filepath.Join(root, "engine.token") || config.Management != filepath.Join(root, "management.token") ||
			config.Engine != filepath.Join(root, "engine", "config.json") || config.WorkDir != filepath.Join(root, "engine") ||
			config.Python != filepath.Join(filepath.Dir(filepath.Dir(m.Old)), "components", "python") ||
			localRuntimePath(filepath.Dir(path), config.AgentKeys["test"]) != filepath.Join(root, "agent-keys", "test.token") ||
			config.Project.Tokens["test"] != filepath.Join(root, "agent") ||
			config.Unknown != m.Old || config.Archive != filepath.Join(m.Old, "archive") {
			t.Fatalf("unexpected config after migration: %s", data)
		}
	}
}

func TestMoveRejectsManagedOrDivergentConfigBeforeSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, field, value, detail string
	}{
		{"first-install", "first_install", `{"schema":1}`, "external runtime configurations only"},
		{"divergent-store-root", "store_root", `"../installed"`, "different stores"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fixture(t)
			path := m.Configs[1]
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			fields[tc.field] = json.RawMessage(tc.value)
			before, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal(err)
			}
			original, err := os.Stat(m.Old)
			if err != nil {
				t.Fatal(err)
			}
			if err := migrate("move", m); err == nil || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("expected configuration validation failure: %v", err)
			}
			result, err := os.Stat(m.Old)
			if err != nil || !os.SameFile(result, original) {
				t.Fatalf("source changed after rejection: %v", err)
			}
			for _, absent := range []string{m.New, filepath.Join(filepath.Dir(m.New), stateName)} {
				if _, err := os.Lstat(absent); !os.IsNotExist(err) {
					t.Fatalf("created %s after rejection: %v", absent, err)
				}
			}
			if current, err := os.ReadFile(path); err != nil || string(current) != string(before) {
				t.Fatalf("configuration changed after rejection: %v", err)
			}
		})
	}
}

func TestMoveAndRollbackPreserveLiveTree(t *testing.T) {
	m := fixture(t)
	rootBefore, err := private(m.Old, true)
	if err != nil {
		t.Fatal(err)
	}
	owner := filepath.Join(m.Old, ".service-owner")
	lock, err := acquire(owner)
	if err != nil {
		t.Fatal(err)
	}
	lockInfo, err := lock.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(m.Configs[0], "com.memlane.test", []byte("retained"), 0); err != nil {
		t.Fatal(err)
	}

	oldURI := writeTextURI(t, m.Old, "old.md", "old absolute reference")
	if err := migrate("move", m); err != nil {
		t.Fatal(err)
	}
	if !linkIs(m.Old, m.New) {
		t.Fatal("missing compatibility link")
	}
	stat, err := private(m.New, true)
	if err != nil || stat.Ino != rootBefore.Ino || stat.Dev != rootBefore.Dev {
		t.Fatalf("the live store did not retain its inode: %v", err)
	}
	newLock, err := os.Stat(filepath.Join(m.New, ".service-owner"))
	if err != nil || !os.SameFile(lockInfo, newLock) {
		t.Fatalf("owner lock inode changed: %v", err)
	}
	attr := make([]byte, 8)
	if n, err := unix.Getxattr(m.Configs[0], "com.memlane.test", attr); err != nil || string(attr[:n]) != "retained" {
		t.Fatalf("configuration extended attribute lost: %v", err)
	}
	requireConfigRoot(t, m, m.New)
	requireTextURI(t, oldURI, "old absolute reference")
	newURI := writeTextURI(t, m.New, "new.md", "new absolute reference")
	if err := migrate("move", m); err != nil {
		t.Fatalf("retry: %v", err)
	}

	sql(t, filepath.Join(m.Old, "memlane.sqlite3"), "INSERT INTO notes VALUES ('added');")
	if got := sql(t, filepath.Join(m.New, "memlane.sqlite3"), "SELECT content FROM notes ORDER BY rowid;"); got != "original\nadded\n" {
		t.Fatalf("the old and new names do not share writes: %q", got)
	}
	if err := migrate("rollback", m); err != nil {
		t.Fatal(err)
	}
	requireConfigRoot(t, m, m.Old)
	if !linkIs(m.New, m.Old) || !movedStoreMatches(m.Old, rootBefore.Dev, rootBefore.Ino) {
		t.Fatal("rollback did not restore the physical store and retain the new alias")
	}
	requireTextURI(t, oldURI, "old absolute reference")
	requireTextURI(t, newURI, "new absolute reference")
	if got := sql(t, filepath.Join(m.Old, "memlane.sqlite3"), "SELECT content FROM notes ORDER BY rowid;"); got != "original\nadded\n" {
		t.Fatalf("rollback lost new writes: %q", got)
	}
	snapshot := filepath.Join(filepath.Dir(m.New), stateName, "store", "memlane.sqlite3")
	if got := sql(t, snapshot, "SELECT content FROM notes;"); got != "original\n" {
		t.Fatalf("recovery snapshot changed: %q", got)
	}
	if err := migrate("move", m); err != nil {
		t.Fatalf("new migration after rollback: %v", err)
	}
	requireTextURI(t, oldURI, "old absolute reference")
	requireTextURI(t, newURI, "new absolute reference")
	if got := sql(t, snapshot, "SELECT content FROM notes ORDER BY rowid;"); got != "original\nadded\n" {
		t.Fatalf("new migration reused a stale snapshot: %q", got)
	}
}

func movedStoreMatches(root string, device int32, inode uint64) bool {
	stat, err := private(root, true)
	return err == nil && stat.Dev == device && stat.Ino == inode
}

func writeTextURI(t *testing.T, root, name, text string) string {
	t.Helper()
	path := filepath.Join(root, "data", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func requireTextURI(t *testing.T, rawURI, want string) {
	t.Helper()
	uri, err := url.Parse(rawURI)
	if err != nil || uri.Scheme != "file" {
		t.Fatalf("invalid text URI %q: %v", rawURI, err)
	}
	data, err := os.ReadFile(uri.Path)
	if err != nil || string(data) != want {
		t.Fatalf("can't read %q = %q, want %q: %v", rawURI, data, want, err)
	}
}

func TestResumeBetweenConfigWrites(t *testing.T) {
	m := fixture(t)
	state := filepath.Join(filepath.Dir(m.New), stateName)
	if _, err := m.identify(state, "move"); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureBackup(state, m.Old); err != nil {
		t.Fatal(err)
	}
	oldURI := writeTextURI(t, m.Old, "absolute.md", "continuous absolute reference")
	newURI := (&url.URL{Scheme: "file", Path: filepath.Join(m.New, "data", "absolute.md")}).String()
	if err := m.prepareExchange(m.Old, m.New); err != nil {
		t.Fatal(err)
	}
	requireTextURI(t, oldURI, "continuous absolute reference")
	requireTextURI(t, newURI, "continuous absolute reference")
	if err := unix.RenamexNp(m.Old, m.New, unix.RENAME_SWAP); err != nil {
		t.Fatal(err)
	}
	requireTextURI(t, oldURI, "continuous absolute reference")
	requireTextURI(t, newURI, "continuous absolute reference")
	edit, err := prepareConfig(m.Configs[0], m.Old, m.New)
	if err != nil {
		t.Fatal(err)
	}
	if err := edit.apply(); err != nil {
		t.Fatal(err)
	}
	if err := migrate("move", m); err != nil {
		t.Fatal(err)
	}
	requireConfigRoot(t, m, m.New)
	if !linkIs(m.Old, m.New) {
		t.Fatal("retry did not restore the ordinary compatibility alias")
	}
}

func TestResumeOnEitherSideOfStoreExchange(t *testing.T) {
	for _, action := range []string{"move", "rollback"} {
		for _, swapped := range []bool{false, true} {
			phase := "before-swap"
			if swapped {
				phase = "after-swap"
			}
			t.Run(action+"/"+phase, func(t *testing.T) {
				m := fixture(t)
				state := filepath.Join(filepath.Dir(m.New), stateName)
				oldURI := writeTextURI(t, m.Old, "old.md", "continuous old reference")
				physical, alias := m.Old, m.New
				if action == "rollback" {
					if err := migrate("move", m); err != nil {
						t.Fatal(err)
					}
					physical, alias = m.New, m.Old
				}
				newPath := (&url.URL{Scheme: "file", Path: filepath.Join(m.New, "data", "old.md")}).String()
				if _, err := m.identify(state, action); err != nil {
					t.Fatal(err)
				}
				if err := m.ensureBackup(state, physical); err != nil {
					t.Fatal(err)
				}
				if action == "rollback" {
					if err := recordRollback(state); err != nil {
						t.Fatal(err)
					}
				}
				if err := m.prepareExchange(physical, alias); err != nil {
					t.Fatal(err)
				}
				if swapped {
					if err := unix.RenamexNp(physical, alias, unix.RENAME_SWAP); err != nil {
						t.Fatal(err)
					}
				}
				requireTextURI(t, oldURI, "continuous old reference")
				requireTextURI(t, newPath, "continuous old reference")
				if err := migrate(action, m); err != nil {
					t.Fatal(err)
				}
				requireConfigRoot(t, m, alias)
				if !linkIs(physical, alias) || !m.matches(alias) {
					t.Fatal("retry did not preserve the physical inode and normalize the compatibility link")
				}
				for _, path := range []string{m.Old, m.New} {
					if _, err := os.Lstat(filepath.Join(filepath.Dir(path), m.exchangeName())); !os.IsNotExist(err) {
						t.Fatalf("retry did not clean up an exchange link: %v", err)
					}
				}
			})
		}
	}
}

func TestMovePreservesAnUnrelatedExchangeEntry(t *testing.T) {
	m := fixture(t)
	path := filepath.Join(filepath.Dir(m.New), m.exchangeName())
	if err := os.WriteFile(path, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := migrate("move", m); err == nil || !strings.Contains(err.Error(), "unrelated exchange entry") {
		t.Fatalf("unrelated auxiliary path was accepted: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "unrelated" {
		t.Fatalf("unrelated auxiliary path changed: %v", err)
	}
	requireConfigRoot(t, m, m.Old)
}

func TestMoveRefusesUnrelatedTargetAndActiveOwner(t *testing.T) {
	m := fixture(t)
	if err := os.Mkdir(m.New, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := migrate("move", m); err == nil {
		t.Fatal("unrelated destination was accepted")
	}
	if err := os.Remove(m.New); err != nil {
		t.Fatal(err)
	}
	lock, err := acquire(filepath.Join(m.Old, ".service-owner"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := migrate("move", m); err == nil {
		t.Fatal("active owner was accepted")
	}
	requireConfigRoot(t, m, m.Old)
}

func TestMoveRefusesAnUnmanagedOpenDatabase(t *testing.T) {
	m := fixture(t)
	requireOpenDatabaseBlocksMove(t, m, filepath.Join(m.Old, "memlane.sqlite3"))
}

func requireOpenDatabaseBlocksMove(t *testing.T, m migration, path string) {
	t.Helper()
	db, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	process := exec.Command("/bin/sleep", "15")
	process.Stdin = db
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = process.Process.Kill()
		_ = process.Wait()
	}()
	if err := migrate("move", m); err == nil || !strings.Contains(err.Error(), "store is open by another process") {
		t.Fatalf("expected the open database to block migration: %v", err)
	}
	requireConfigRoot(t, m, m.Old)
}

func nativeMemorySQLite(t *testing.T, m migration) string {
	t.Helper()
	db := filepath.Join(m.Old, "memory.sqlite3")
	sql(t, db, "CREATE TABLE notes(content); INSERT INTO notes VALUES ('original');")
	if err := os.Chmod(db, 0o600); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestNativeMemorySQLiteBackupMoveAndRollback(t *testing.T) {
	for _, tc := range []struct {
		name, noCheckpoint string
	}{
		{"closed-wal", "off"},
		{"persisted-wal", "on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fixture(t)
			db := nativeMemorySQLite(t, m)
			cmd := exec.Command("/usr/bin/sqlite3", "-batch", "-bail", db, "PRAGMA journal_mode=WAL;",
				".dbconfig no_ckpt_on_close "+tc.noCheckpoint,
				"PRAGMA wal_autocheckpoint=0; INSERT INTO notes VALUES ('wal row');", ".filectrl persist_wal 0")
			if out, err := cmd.CombinedOutput(); err != nil || !bytes.HasPrefix(out, []byte("wal\n")) {
				t.Fatalf("prepare native WAL: %v: %s", err, out)
			}

			names := []string{"memlane.sqlite3", "memory.sqlite3"}
			inodes := make(map[string]os.FileInfo)
			for _, name := range names {
				info, err := os.Stat(filepath.Join(m.Old, name))
				if err != nil {
					t.Fatal(err)
				}
				inodes[name] = info
			}
			originalFiles := make(map[string][]byte)
			for _, suffix := range []string{"", "-wal", "-shm"} {
				data, err := os.ReadFile(db + suffix)
				if suffix != "" && tc.noCheckpoint == "off" && os.IsNotExist(err) {
					continue
				}
				if err != nil || len(data) == 0 || (suffix != "" && tc.noCheckpoint == "off") {
					t.Fatalf("unexpected native WAL state for %s: %d bytes, %v", db+suffix, len(data), err)
				}
				originalFiles[suffix] = data
			}
			header := originalFiles[""]
			if len(header) < 20 || !bytes.Equal(header[18:20], []byte{2, 2}) {
				t.Fatal("native database does not have a WAL header")
			}

			state := filepath.Join(filepath.Dir(m.New), stateName)
			snapshot := filepath.Join(state, "store")
			requireUntouched := func(root string) {
				t.Helper()
				for _, suffix := range []string{"", "-wal", "-shm"} {
					path := filepath.Join(root, "memory.sqlite3"+suffix)
					want, present := originalFiles[suffix]
					if !present {
						if _, err := os.Lstat(path); !os.IsNotExist(err) {
							t.Fatalf("unexpected native SQLite sidecar %s: %v", path, err)
						}
						continue
					}
					got, err := os.ReadFile(path)
					if err != nil || !bytes.Equal(got, want) {
						t.Fatalf("native SQLite file changed at %s: %v", path, err)
					}
				}
			}
			// Check backup directly in an independent state directory so migrate
			// still has to create its own snapshot from the live store.
			backup := filepath.Join(filepath.Dir(state), "backup-check")
			if err := m.ensureBackup(backup, m.Old); err != nil {
				t.Fatal(err)
			}
			requireUntouched(m.Old)
			requireUntouched(filepath.Join(backup, "store"))

			const query = "SELECT content FROM notes ORDER BY rowid;"
			requireRows := func(root, name, want string) {
				t.Helper()
				if got := sql(t, filepath.Join(root, name), query); got != want {
					t.Fatalf("%s under %s: got %q, want %q", name, root, got, want)
				}
			}
			requireSnapshotRows := func(name, want string) {
				t.Helper()
				readback := t.TempDir()
				for _, suffix := range []string{"", "-wal"} {
					err := unix.Clonefile(filepath.Join(snapshot, name+suffix), filepath.Join(readback, name+suffix), 0)
					if err != nil && !(suffix == "-wal" && os.IsNotExist(err)) {
						t.Fatal(err)
					}
				}
				requireRows(readback, name, want)
			}
			run := func(action string) {
				t.Helper()
				if err := migrate(action, m); err != nil {
					t.Fatalf("%s: %v", action, err)
				}
				for _, root := range []string{m.Old, m.New} {
					for _, name := range names {
						info, err := os.Stat(filepath.Join(root, name))
						if err != nil || !os.SameFile(inodes[name], info) {
							t.Fatalf("%s under %s lost its inode after %s: %v", name, root, action, err)
						}
					}
				}
			}
			run("move")
			requireUntouched(m.New)
			requireUntouched(snapshot)
			sql(t, filepath.Join(m.Old, "memlane.sqlite3"), "INSERT INTO notes VALUES ('added');")
			sql(t, filepath.Join(m.New, "memory.sqlite3"), "INSERT INTO notes VALUES ('added');")
			requireRows(m.New, "memlane.sqlite3", "original\nadded\n")
			requireRows(m.Old, "memory.sqlite3", "original\nwal row\nadded\n")
			requireSnapshotRows("memlane.sqlite3", "original\n")
			requireSnapshotRows("memory.sqlite3", "original\nwal row\n")
			run("rollback")
			requireRows(m.Old, "memory.sqlite3", "original\nwal row\nadded\n")
			sql(t, filepath.Join(m.New, "memory.sqlite3"), "INSERT INTO notes VALUES ('after rollback');")
			run("move")
			requireRows(m.New, "memory.sqlite3", "original\nwal row\nadded\nafter rollback\n")
			requireSnapshotRows("memory.sqlite3", "original\nwal row\nadded\nafter rollback\n")
			requireSnapshotRows("memlane.sqlite3", "original\nadded\n")
		})
	}
}

func TestMoveRejectsCorruptOrOrphanMemorySQLite(t *testing.T) {
	t.Run("corrupt", func(t *testing.T) {
		m := fixture(t)
		db := filepath.Join(m.Old, "memory.sqlite3")
		corrupt := []byte("corrupt SQLite data")
		if err := os.WriteFile(db, corrupt, 0o600); err != nil {
			t.Fatal(err)
		}
		root, err := os.Lstat(m.Old)
		if err != nil {
			t.Fatal(err)
		}
		var configs [2][]byte
		for i, path := range m.Configs {
			configs[i], err = os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := migrate("move", m); err == nil || !strings.Contains(err.Error(), "quick_check of cloned memory.sqlite3") {
			t.Fatalf("expected native SQLite corruption to block migration: %v", err)
		}
		if info, err := os.Lstat(m.Old); err != nil || !os.SameFile(root, info) {
			t.Fatalf("source directory changed: %v", err)
		}
		if got, err := os.ReadFile(db); err != nil || !bytes.Equal(got, corrupt) {
			t.Fatalf("source database changed: %v", err)
		}
		for _, path := range []string{m.New, filepath.Join(filepath.Dir(m.New), stateName)} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("created %s after rejecting corruption: %v", path, err)
			}
		}
		for i, path := range m.Configs {
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, configs[i]) {
				t.Fatalf("configuration %s changed: %v", path, err)
			}
		}
	})
	for _, suffix := range []string{"-wal", "-shm"} {
		t.Run("orphan"+suffix, func(t *testing.T) {
			m := fixture(t)
			name := "memory.sqlite3" + suffix
			if err := os.WriteFile(filepath.Join(m.Old, name), []byte("orphan"), 0o600); err != nil {
				t.Fatal(err)
			}
			state := filepath.Join(filepath.Dir(m.New), stateName)
			if err := m.ensureBackup(state, m.Old); err == nil ||
				!strings.Contains(err.Error(), "orphan SQLite sidecar") || !strings.Contains(err.Error(), name) {
				t.Fatalf("expected orphan sidecar to block backup: %v", err)
			}
			if _, err := os.Lstat(state); !os.IsNotExist(err) {
				t.Fatalf("published a snapshot after rejecting an orphan: %v", err)
			}
		})
	}
}

func TestMoveRefusesOpenNativeMemorySQLite(t *testing.T) {
	m := fixture(t)
	requireOpenDatabaseBlocksMove(t, m, nativeMemorySQLite(t, m))
}

func TestMoveNativeOnlyRuntimeConfigWithoutOfficialData(t *testing.T) {
	m := fixture(t)
	nativeMemorySQLite(t, m)
	config := func(root string) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"engine": "native", "store_root": root,
			"embedding": map[string]string{"provider": "openai", "api_key_file": filepath.Join(root, "embed.key")},
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, path := range m.Configs {
		if err := os.WriteFile(path, config(m.Old), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct{ action, root string }{{"move", m.New}, {"rollback", m.Old}} {
		if err := migrate(step.action, m); err != nil {
			t.Fatal(err)
		}
		for _, path := range m.Configs {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, data); err != nil {
				t.Fatal(err)
			}
			if want := config(step.root); !bytes.Equal(compact.Bytes(), want) {
				t.Fatalf("%s config after %s: got %s, want %s", path, step.action, &compact, want)
			}
		}
	}
}
