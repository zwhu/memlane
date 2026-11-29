package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"
)

func TestInspectOwnerReadOnlyCreatesNoFiles(t *testing.T) {
	store := t.TempDir()
	before, err := os.Stat(store)
	if err != nil {
		t.Fatal(err)
	}
	insp, err := InspectOwnerReadOnly(store)
	if err != nil || insp.Locked || insp.HasReceipt {
		t.Fatalf("empty store inspection = %+v, %v", insp, err)
	}
	entries, err := os.ReadDir(store)
	if err != nil || len(entries) != 0 {
		t.Fatalf("empty store entries = %v, %v", entries, err)
	}
	after, err := os.Stat(store)
	if err != nil || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("store directory modified: %v, %v", after, err)
	}

	lock, err := AcquireOwner(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	path := filepath.Join(store, ownerLockFilename)
	// A mode other than 0600 detects any attempted permission normalization.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	before, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, wantLocked := range []bool{true, false} {
		insp, err := InspectOwnerReadOnly(store)
		if err != nil || insp.Locked != wantLocked || insp.HasReceipt {
			t.Fatalf("inspection with locked=%v: %+v, %v", wantLocked, insp, err)
		}
		after, err := os.Stat(path)
		if err != nil || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
			t.Fatalf("owner lock modified: %v, %v", after, err)
		}
		if err := lock.Release(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAcquireUpgradeLock(t *testing.T) {
	store := t.TempDir()
	alias := filepath.Join(t.TempDir(), "store alias")
	if err := os.Symlink(store, alias); err != nil {
		t.Fatal(err)
	}
	lock, err := AcquireUpgradeLock(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	if other, err := AcquireUpgradeLock(alias); !errors.Is(err, ErrUpgradeLocked) {
		_ = other.Release()
		t.Fatalf("overlapping upgrade = %v", err)
	}
	for range 2 {
		if err := lock.Release(); err != nil {
			t.Fatal(err)
		}
	}
	again, err := AcquireUpgradeLock(alias)
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestStopVerifiedOwnerBound(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store := t.TempDir()
	opts := StopOwnerOptions{StoreRoot: store, ConfigPath: filepath.Join(store, "runtime.json"),
		Grace: time.Second, KillWait: time.Second}
	owner := exec.Command("/bin/sleep", "60")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	exitReady := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = owner.Wait()
		close(exitReady)
	}()
	t.Cleanup(func() {
		_ = owner.Process.Kill()
		<-exitReady
	})
	pid := owner.Process.Pid
	started, err := ProcessStartTime(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}

	if err := StopVerifiedOwnerBound(ctx, opts, pid, started); !errors.Is(err, ErrOwnerProcessChanged) {
		t.Fatalf("empty store: %v", err)
	}
	lock, err := AcquireOwner(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	if err := StopVerifiedOwnerBound(ctx, opts, pid, started); !errors.Is(err, ErrOwnerBusy) {
		t.Fatalf("locked store without receipt: %v", err)
	}
	rec := OwnerRecord{PID: pid, Started: started, OfficialData: store, Config: opts.ConfigPath, Phase: "starting"}
	if err := lock.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}
	opts.ExpectedFingerprint = OwnerFingerprint(rec)
	if len(opts.ExpectedFingerprint) != 64 {
		t.Fatalf("invalid fingerprint %q", opts.ExpectedFingerprint)
	}
	alias := filepath.Join(t.TempDir(), "store alias")
	if err := os.Symlink(store, alias); err != nil {
		t.Fatal(err)
	}
	aliasRecord := rec
	aliasRecord.Started = " " + rec.Started + " "
	aliasRecord.OfficialData = alias
	aliasRecord.Config = filepath.Join(alias, "runtime.json")
	if OwnerFingerprint(aliasRecord) != opts.ExpectedFingerprint {
		t.Fatal("canonical paths and trimmed start must have the same fingerprint")
	}
	for _, tc := range []struct {
		name        string
		pid         int
		started     string
		fingerprint string
		want        error
	}{
		{"wrong PID", pid + 1, started, opts.ExpectedFingerprint, ErrOwnerFingerprintMismatch},
		{"self PID", os.Getpid(), started, opts.ExpectedFingerprint, ErrOwnerFingerprintMismatch},
		{"empty start", pid, " ", opts.ExpectedFingerprint, ErrOwnerFingerprintMismatch},
		{"wrong start", pid, "another start", opts.ExpectedFingerprint, ErrOwnerFingerprintMismatch},
		{"wrong fingerprint", pid, started, "another fingerprint", ErrOwnerFingerprintMismatch},
		{"starting", pid, started, opts.ExpectedFingerprint, ErrOwnerBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := opts
			attempt.ExpectedFingerprint = tc.fingerprint
			if err := StopVerifiedOwnerBound(ctx, attempt, tc.pid, tc.started); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if matched, err := ProcessStartMatches(ctx, pid, started); err != nil || !matched {
				t.Fatalf("owner changed after rejected stop: %v, %v", matched, err)
			}
		})
	}

	actPath := filepath.Join(store, "first-install-activation.lock")
	if _, err := os.Lstat(actPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected stops created an activation lock: %v", err)
	}
	act, err := os.OpenFile(actPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer act.Close()
	if err := flock(act, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	opts.AllowStarting = true
	if err := StopVerifiedOwnerBound(ctx, opts, pid, started); !errors.Is(err, ErrOwnerBusy) {
		t.Fatalf("locked activation: %v", err)
	}
	if err := flock(act, syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		<-exitReady
		released <- lock.Release()
	}()
	if err := StopVerifiedOwnerBound(ctx, opts, pid, " "+started+" "); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-released:
		if err != nil {
			t.Fatal(err)
		}
		var status *exec.ExitError
		if !errors.As(exitErr, &status) || status.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
			t.Fatalf("owner did not exit by SIGTERM: %v", exitErr)
		}
	case <-ctx.Done():
		t.Fatal("owner did not exit")
	}
	insp, err := InspectOwnerReadOnly(store)
	if err != nil || insp.Locked || insp.HasReceipt {
		t.Fatalf("after stop: %+v, %v", insp, err)
	}
	archives, err := filepath.Glob(filepath.Join(store, ".memlane-dev-owner-recovered-*.json"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("retained receipt was not archived: %v, %v", archives, err)
	}
}

func TestStopVerifiedOwnerBoundRefusesEscalationAfterReceiptReplacement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store := t.TempDir()
	config := filepath.Join(store, "runtime.json")
	ready := filepath.Join(store, "ready")
	replaced := filepath.Join(store, "replaced")

	lock, err := AcquireOwner(store)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	// The owner simulates a receipt replacement during its TERM handler and
	// stays alive so the test can detect an unwanted SIGKILL.
	owner := exec.Command("/bin/sh", "-c", `
		trap 'mv "$2" "$3"' TERM
		touch "$1"
		while :; do sleep 0.02; done
	`, "owner", ready, replaced, lock.ReceiptPath())
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = owner.Process.Kill()
		_ = owner.Wait()
	}()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("owner did not become ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
	pid := owner.Process.Pid
	started, err := ProcessStartTime(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	rec := OwnerRecord{PID: pid, Started: started, OfficialData: store, Config: config, Phase: "ready"}
	if err := lock.WriteRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replaced, []byte(`{"pid":2,"started":"different owner"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := StopOwnerOptions{StoreRoot: store, ConfigPath: config, Grace: time.Second, KillWait: time.Second,
		ExpectedFingerprint: OwnerFingerprint(rec)}
	if err := StopVerifiedOwnerBound(ctx, opts, pid, started); !errors.Is(err, ErrOwnerFingerprintMismatch) {
		t.Fatalf("receipt replacement during shutdown: %v", err)
	}
	if matched, err := ProcessStartMatches(ctx, pid, started); err != nil || !matched {
		t.Fatalf("owner changed after refused escalation: %v, %v", matched, err)
	}
	current, _, err := ReadOwnerRecord(store)
	if err != nil || current.PID != 2 {
		t.Fatalf("replacement receipt changed: %+v, %v", current, err)
	}
}

func TestTrackAndStopDescendantsProtectsAgainstPIDReuse(t *testing.T) {
	known := map[int]string{
		7001: "Sat Nov 21 10:00:00 2026", // still owned under parent 500
		7002: "Sat Nov 21 10:00:00 2026", // reparented to PID 1 (detached setsid grandchild)
		7003: "Sat Nov 21 09:00:00 2026", // exited and PID reused with newer lstart!
	}
	table := map[int]ProcessInfo{
		500:  {PID: 500, PPID: 1, PGID: 500, Started: "Sat Nov 21 09:59:00 2026"},
		7001: {PID: 7001, PPID: 500, PGID: 7001, Started: "Sat Nov 21 10:00:00 2026"},
		7002: {PID: 7002, PPID: 1, PGID: 7002, Started: "Sat Nov 21 10:00:00 2026"},
		7003: {PID: 7003, PPID: 1, PGID: 7003, Started: "Sat Nov 21 11:30:00 2026"}, // reused!
		7004: {PID: 7004, PPID: 7001, PGID: 7004, Started: "Sat Nov 21 10:05:00 2026"},
	}

	changed := trackDescendantsFromTable([]int{500}, known, table)
	if !changed {
		t.Fatal("expected known map to change after adding 7004 and pruning reused 7003")
	}
	if _, reusedKept := known[7003]; reusedKept {
		t.Fatal("expected reused PID 7003 with mismatched lstart to be pruned")
	}
	if known[7002] != "Sat Nov 21 10:00:00 2026" {
		t.Fatalf("expected detached reparented descendant 7002 preserved, got %q", known[7002])
	}
	if known[7004] != "Sat Nov 21 10:05:00 2026" {
		t.Fatalf("expected nested descendant 7004 captured, got %q", known[7004])
	}

	// Verify stopTrackedDescendantsWith never signals a reused PID even if caller passes it.
	signaled := make(map[int][]syscall.Signal)
	targetKnown := map[int]string{
		7001: "Sat Nov 21 10:00:00 2026",
		7003: "Sat Nov 21 09:00:00 2026", // stale lstart; table holds newer 11:30:00
	}
	live7001 := true
	err := stopTrackedDescendantsWith(
		context.Background(),
		targetKnown,
		150*time.Millisecond,
		150*time.Millisecond,
		func(context.Context) (map[int]ProcessInfo, error) {
			out := map[int]ProcessInfo{
				7003: {PID: 7003, PPID: 1, PGID: 7003, Started: "Sat Nov 21 11:30:00 2026"},
			}
			if live7001 {
				out[7001] = ProcessInfo{PID: 7001, PPID: 500, PGID: 7001, Started: "Sat Nov 21 10:00:00 2026"}
			}
			return out, nil
		},
		func(pid int, sig syscall.Signal) error {
			signaled[pid] = append(signaled[pid], sig)
			if pid == 7001 && sig == syscall.SIGKILL {
				live7001 = false
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("stopTrackedDescendantsWith failed: %v", err)
	}
	if len(signaled[7003]) != 0 {
		t.Fatalf("PID reuse guard failed: signaled mismatched PID 7003 with %v", signaled[7003])
	}
	if len(signaled[7001]) != 2 || signaled[7001][0] != syscall.SIGTERM || signaled[7001][1] != syscall.SIGKILL {
		t.Fatalf("expected SIGTERM then SIGKILL on 7001, got %v", signaled[7001])
	}
}

func TestLoopbackClientDisablesProxy(t *testing.T) {
	proxy := startIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("loopback request reached the proxy or followed a redirect")
		w.WriteHeader(http.StatusBadGateway)
	}))
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(key, proxy.URL)
	}
	target := startIPv4TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test-key" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("target did not receive authentication headers")
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, proxy.URL, http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	headers := map[string]string{"X-Api-Key": "test-key", "Authorization": "Bearer test-token"}
	client := NewLoopbackClient(time.Second)
	// net/http bypasses proxies for literal loopback hosts by default, so
	// also verify that this client has explicitly disabled proxy selection.
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("client transport does not explicitly disable proxying: %T", client.Transport)
	}
	for _, tc := range []struct {
		path   string
		status int
	}{{"/ok", http.StatusOK}, {"/redirect", http.StatusFound}} {
		req, err := http.NewRequest(http.MethodGet, target.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("GET %s returned HTTP %d, want %d", tc.path, resp.StatusCode, tc.status)
		}
	}
	result, err := LoopbackGetJSON(context.Background(), target.URL, "/ok", headers, time.Second)
	if err != nil || result["ok"] != true {
		t.Fatalf("LoopbackGetJSON: %v, %v", result, err)
	}
	_, err = LoopbackGetJSON(context.Background(), target.URL, "/redirect", headers, time.Second)
	var statusErr *HTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusFound {
		t.Fatalf("LoopbackGetJSON redirect: %v", err)
	}
}

// LoopbackGetJSON requires an explicit IPv4 loopback origin.
func startIPv4TestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func TestLegacyOwnerReceiptRoundTrip(t *testing.T) {
	store := t.TempDir()
	record := OwnerRecord{
		PID: 1234, Started: "example start", Phase: "ready",
		Config: filepath.Join(store, "runtime.json"), OfficialData: store,
		ServiceURL: "http://127.0.0.1:4001", CompletionURL: "http://127.0.0.1:4002",
		ProjectControlURL: "http://127.0.0.1:4003", ResourcesDir: "/example/resources",
		ResourcesHash: "hash", RuntimeConfig: "/example/runtime.json", GenerationMode: "mode",
		GenerationReference: &GenerationReference{ID: "profile", Revision: 3},
		Children:            []int{1235}, ServiceChildren: map[string]int{"worker": 1235},
		ChildStartTimes:     map[string]string{"1235": "child start"},
		ObservedDescendants: map[string]string{"1236": "descendant start"},
	}

	lock, err := AcquireOwner(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	if err := lock.WriteRecord(record); err != nil {
		t.Fatal(err)
	}
	receipt := lock.ReceiptPath()
	if filepath.Base(receipt) != ".memlane-dev-owner.json" {
		t.Fatalf("unexpected receipt path: %s", receipt)
	}
	raw, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{
		"pid", "started", "phase", "config", "official_data", "service_url",
		"completion_url", "project_control_url", "resources_dir", "resources_hash",
		"runtime_config", "generation_mode", "generation_reference", "children",
		"service_children", "child_start_times", "observed_descendants",
	}
	if len(data) != len(wantKeys) {
		t.Fatalf("unexpected receipt schema: %s", raw)
	}
	for _, key := range wantKeys {
		if _, ok := data[key]; !ok {
			t.Errorf("receipt missing %q", key)
		}
	}
	var reference GenerationReference
	if err := json.Unmarshal(data["generation_reference"], &reference); err != nil || reference != *record.GenerationReference {
		t.Fatalf("generation reference = %+v, %v", reference, err)
	}
	read, _, err := ReadOwnerRecord(store)
	if err != nil || !reflect.DeepEqual(record, read) {
		t.Fatalf("receipt round trip = %+v, %v", read, err)
	}
}

func TestSupervisorNewPreservesResourcesAndMetadata(t *testing.T) {
	store := t.TempDir()
	cfgPath := filepath.Join(store, "runtime.json")
	ref := &GenerationReference{ID: "profile-a", Revision: 7}
	sup := New(Config{
		StoreRoot:           store,
		ConfigPath:          cfgPath,
		PhaseOnReady:        "ready",
		ServiceURL:          "http://127.0.0.1:4101",
		CompletionURL:       "http://127.0.0.1:4102",
		ControlURL:          "http://127.0.0.1:4103",
		ResourcesDir:        "/opt/memlane/runtime-abc123",
		ResourcesHash:       "abc123",
		RuntimeConfig:       cfgPath,
		GenerationMode:      "agent_bridge",
		GenerationReference: ref,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sup.Start(ctx, nil); err != nil {
		t.Fatalf("supervisor start: %v", err)
	}
	defer func() { _ = sup.Stop(context.Background()) }()

	rec, _, err := ReadOwnerRecord(store)
	if err != nil {
		t.Fatalf("read owner record: %v", err)
	}
	if rec.ResourcesDir != "/opt/memlane/runtime-abc123" ||
		rec.ResourcesHash != "abc123" ||
		rec.RuntimeConfig != cfgPath ||
		rec.GenerationMode != "agent_bridge" ||
		rec.GenerationReference == nil ||
		*rec.GenerationReference != *ref {
		t.Fatalf("metadata lost in supervisor owner record: %+v", rec)
	}
}
