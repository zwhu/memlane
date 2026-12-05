package hooks

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pi "github.com/zwhu/memlane/engine/agents/pi"
)

const (
	previousPiToolsSHA256 = "ff546c88733c6fed21c9eb507b23f689d9500f61af13eb20d99d7ff31ca63422"
	currentPiToolsSHA256  = "90769b6b515dd0488e4d49dd6bf099fbfa758a9a9a9a396c8c1daa2a91846676"
	preV29PiToolsSHA256   = "1faacc0b6f05613576b9a0899e1dfec27e656af348e017a364deca3659b52f5a"
	queriesPiToolsSHA256  = "ee03f196380fab5fe9e52a0cc398df9885506393f70d84f009b1290ba4fcb4d6"
)

func seedPreviousPiBundle(t *testing.T) (InstallOptions, map[string]string) {
	t.Helper()
	if got := fmt.Sprintf("%x", sha256.Sum256([]byte(previousPiTools))); got != previousPiToolsSHA256 {
		t.Fatalf("previous Pi tools fixture SHA-256 = %s, want %s", got, previousPiToolsSHA256)
	}
	opts := InstallOptions{Host: HostPi, ProfileDir: t.TempDir(), GatewayURL: "http://127.0.0.1:18790", KeyFile: "/key"}
	dir := piExtensionDir(opts.ProfileDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"host-binding.json": `{"managed_by":"memlane","gateway_url":"http://127.0.0.1:18790","token_file":"/key"}`,
		"tools.ts":          previousPiTools,
	}
	for _, name := range []string{"LICENSE.pi-cognee", "index.ts"} {
		data, err := pi.Assets.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(data)
	}
	for name, content := range files {
		writeConfig(t, filepath.Join(dir, name), content)
	}
	return opts, files
}

func checkPiFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, want := range files {
		if readConfig(t, filepath.Join(dir, name)) != want {
			t.Errorf("unexpected content in %s", name)
		}
	}
}

func TestPiUpgradesPreviousOfficialBundle(t *testing.T) {
	opts, files := seedPreviousPiBundle(t)
	dir := piExtensionDir(opts.ProfileDir)
	toolsPath := filepath.Join(dir, "tools.ts")
	bindingPath, installed, repair := InspectPiExtension(opts.ProfileDir)
	if bindingPath != filepath.Join(dir, "host-binding.json") || !installed || !repair {
		t.Fatalf("previous bundle inspection: path=%q installed=%t needsRepair=%t", bindingPath, installed, repair)
	}

	preview, err := InstallHostConfig(opts)
	if err != nil || preview.Applied || len(preview.Previews) != 1 {
		t.Fatalf("preview applied=%t edits=%d err=%v, want one unapplied edit", preview.Applied, len(preview.Previews), err)
	}
	edit := preview.Previews[0]
	if edit.Path != toolsPath || !edit.Changed || string(edit.Before) != previousPiTools ||
		edit.BeforeSHA256 != previousPiToolsSHA256 || edit.AfterSHA256 != currentPiToolsSHA256 ||
		edit.Summary != "upgrade managed Memlane Pi file" {
		t.Fatalf("unexpected edit: path=%q changed=%t before=%s after=%s summary=%q",
			edit.Path, edit.Changed, edit.BeforeSHA256, edit.AfterSHA256, edit.Summary)
	}
	checkPiFiles(t, dir, files)

	opts.Apply = true
	result, err := InstallHostConfig(opts)
	if err != nil || !result.Applied || len(result.Previews) != 1 {
		t.Fatalf("install applied=%t edits=%d err=%v, want one applied edit", result.Applied, len(result.Previews), err)
	}
	upgraded := readConfig(t, toolsPath)
	if got := fmt.Sprintf("%x", sha256.Sum256([]byte(upgraded))); got != currentPiToolsSHA256 || !strings.Contains(upgraded, "queries") || !strings.Contains(upgraded, "mode") {
		t.Fatalf("upgraded tools SHA-256 = %s, want %s and support for queries and mode", got, currentPiToolsSHA256)
	}
	files["tools.ts"] = string(edit.After)
	checkPiFiles(t, dir, files)
	if _, installed, repair := InspectPiExtension(opts.ProfileDir); !installed || repair {
		t.Fatalf("upgraded bundle inspection: installed=%t needsRepair=%t", installed, repair)
	}
	if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 {
		t.Fatalf("repeat install produced %d edits, err=%v", len(repeat.Previews), err)
	}
}

func TestInspectPiExtensionWithExpected(t *testing.T) {
	profile := t.TempDir()
	const installedGatewayURL = "http://localhost:18790/"
	key := filepath.Join(profile, "agent.key")
	otherKey := filepath.Join(profile, "other.key")
	writeConfig(t, key, "test-key")
	writeConfig(t, otherKey, "test-key")
	opts := InstallOptions{Host: HostPi, ProfileDir: profile, GatewayURL: installedGatewayURL, KeyFile: key, Apply: true}
	if _, err := InstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	wantBinding := filepath.Join(piExtensionDir(profile), "host-binding.json")
	for _, tc := range []struct {
		name, gateway, key string
		removeKey          bool
		wantMismatch       bool
	}{
		{name: "loopback aliases and whitespace", gateway: " http://127.0.0.1:18790 ", key: " " + key + " "},
		{name: "gateway only", gateway: "http://127.0.0.1:18790"},
		{name: "key only", key: key},
		{name: "gateway mismatch", gateway: "http://127.0.0.1:18791", key: key, wantMismatch: true},
		{name: "key mismatch", gateway: installedGatewayURL, key: otherKey, wantMismatch: true},
		{name: "missing key", gateway: installedGatewayURL, key: key, removeKey: true, wantMismatch: true},
		{name: "empty expectations with missing key", removeKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.removeKey {
				if err := os.Remove(key); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { writeConfig(t, key, "test-key") })
			}
			binding, installed, repair, mismatch := InspectPiExtensionWithExpected(profile, tc.gateway, tc.key)
			if binding != wantBinding || !installed || repair != tc.wantMismatch || mismatch != tc.wantMismatch {
				t.Fatalf("binding=%q installed=%t needsRepair=%t bindingMismatch=%t, want path %q, installed and repair=%t",
					binding, installed, repair, mismatch, wantBinding, tc.wantMismatch)
			}
			if tc.gateway == "" && tc.key == "" {
				legacyBinding, legacyInstalled, legacyRepair := InspectPiExtension(profile)
				if legacyBinding != binding || legacyInstalled != installed || legacyRepair != repair {
					t.Fatalf("legacy inspection changed for missing key: path=%q installed=%t needsRepair=%t", legacyBinding, legacyInstalled, legacyRepair)
				}
			}
		})
	}
}

func TestInspectPiExtensionRequiresStrictBinding(t *testing.T) {
	profile := t.TempDir()
	const gateway = "http://localhost:18174"
	key := filepath.Join(profile, "agent.key")
	writeConfig(t, key, "test-key")
	if _, err := InstallHostConfig(InstallOptions{
		Host: HostPi, ProfileDir: profile, GatewayURL: gateway, KeyFile: key, Apply: true,
	}); err != nil {
		t.Fatal(err)
	}
	bindingPath := filepath.Join(piExtensionDir(profile), "host-binding.json")
	valid := fmt.Sprintf(`{"managed_by":"memlane","gateway_url":%q,"token_file":%q}`, gateway, key)
	commented := "{/* managed binding */" + valid[1:]
	for _, tc := range []struct {
		name, binding    string
		repair, mismatch bool
	}{
		{name: "commented", binding: commented, repair: true},
		{name: "commented and stale", binding: strings.Replace(commented, gateway, "http://localhost:18175", 1), repair: true, mismatch: true},
		{name: "trailing comma", binding: strings.TrimSuffix(valid, "}") + ",}", repair: true},
		{name: "leading zero port", binding: strings.Replace(valid, gateway, "http://localhost:018174", 1), repair: true, mismatch: true},
		{name: "commented third-party binding", binding: strings.Replace(commented, `"memlane"`, `"other"`, 1)},
		{name: "array", binding: "[" + valid + "]"},
		{name: "null", binding: "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeConfig(t, bindingPath, tc.binding)
			path, installed, repair, mismatch := InspectPiExtensionWithExpected(profile, gateway, key)
			if path != bindingPath || installed || repair != tc.repair || mismatch != tc.mismatch {
				t.Fatalf("binding=%q installed=%t repair=%t mismatch=%t, want path %q, uninstalled, repair=%t mismatch=%t",
					path, installed, repair, mismatch, bindingPath, tc.repair, tc.mismatch)
			}
		})
	}
}

func TestPiRepairsCommentedBindingWithMatchingValues(t *testing.T) {
	profile := t.TempDir()
	const gateway = "http://localhost:18174"
	key := filepath.Join(profile, "agent.key")
	writeConfig(t, key, "test-key")
	opts := InstallOptions{Host: HostPi, ProfileDir: profile, GatewayURL: gateway, KeyFile: key, Apply: true}
	if _, err := InstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	bindingPath := filepath.Join(piExtensionDir(profile), "host-binding.json")
	strict := readConfig(t, bindingPath)
	commented := "{/* managed binding */" + strict[1:]
	writeConfig(t, bindingPath, commented)
	if _, installed, repair, mismatch := InspectPiExtensionWithExpected(profile, gateway, key); installed || !repair || mismatch {
		t.Fatalf("commented binding: installed=%t needsRepair=%t bindingMismatch=%t", installed, repair, mismatch)
	}

	opts.Apply = false
	preview, err := InstallHostConfig(opts)
	if err != nil || preview.Applied || len(preview.Previews) != 1 {
		t.Fatalf("preview applied=%t edits=%d err=%v, want one unapplied edit", preview.Applied, len(preview.Previews), err)
	}
	edit := preview.Previews[0]
	if edit.Path != bindingPath || !edit.Changed || string(edit.Before) != commented || string(edit.After) != strict {
		t.Fatalf("expected strict JSON rewrite for %s, got %+v", bindingPath, edit)
	}
	if got := readConfig(t, bindingPath); got != commented {
		t.Fatal("preview changed the binding on disk")
	}

	opts.Apply = true
	result, err := InstallHostConfig(opts)
	if err != nil || !result.Applied {
		t.Fatalf("repair applied=%t err=%v", result.Applied, err)
	}
	if got := readConfig(t, bindingPath); got != strict || !json.Valid([]byte(got)) {
		t.Fatalf("repaired binding is not the expected strict JSON: %q", got)
	}
	if _, installed, repair, mismatch := InspectPiExtensionWithExpected(profile, gateway, key); !installed || repair || mismatch {
		t.Fatalf("repaired binding: installed=%t needsRepair=%t bindingMismatch=%t", installed, repair, mismatch)
	}
}

func TestInspectPiExtensionWithExpectedKeepsOfficialLegacyBundleInstalled(t *testing.T) {
	opts, _ := seedPreviousPiBundle(t)
	binding, installed, repair, mismatch := InspectPiExtensionWithExpected(opts.ProfileDir, "http://localhost:18791", "")
	if binding != filepath.Join(piExtensionDir(opts.ProfileDir), "host-binding.json") || !installed || !repair || !mismatch {
		t.Fatalf("official legacy bundle: path=%q installed=%t needsRepair=%t bindingMismatch=%t", binding, installed, repair, mismatch)
	}
}

func TestPiPreservesModifiedPreviousOfficialBundle(t *testing.T) {
	opts, files := seedPreviousPiBundle(t)
	dir := piExtensionDir(opts.ProfileDir)
	files["tools.ts"] = "!" + previousPiTools[1:]
	writeConfig(t, filepath.Join(dir, "tools.ts"), files["tools.ts"])
	if _, installed, repair := InspectPiExtension(opts.ProfileDir); installed || !repair {
		t.Fatalf("modified bundle inspection: installed=%t needsRepair=%t", installed, repair)
	}
	opts.Apply = true
	if _, err := InstallHostConfig(opts); err == nil || !strings.Contains(err.Error(), "Pi extension file is not managed by this release") {
		t.Fatalf("install error = %v, want unmanaged file error", err)
	}
	checkPiFiles(t, dir, files)
	if _, err := UninstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	delete(files, "host-binding.json")
	checkPiFiles(t, dir, files)
}

func TestPiUninstallsPreviousOfficialBundle(t *testing.T) {
	opts, files := seedPreviousPiBundle(t)
	opts.Apply = true
	if _, err := UninstallHostConfig(opts); err != nil {
		t.Fatal(err)
	}
	for name := range files {
		if _, err := os.Lstat(filepath.Join(piExtensionDir(opts.ProfileDir), name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s to be removed, stat error = %v", name, err)
		}
	}
}

// Exact engine/agents/pi/tools.ts from the e0840b1d release.
const previousPiTools = `/** Adapted from @kerryhatcher/pi-cognee 0.1.0, src/tools.ts.
 * Upstream commit: 5807e9e5e8231db8b04c0d1d7fb4c5dd3a28dd9b.
 * MIT, Copyright (c) 2026 Kerry Hatcher; see LICENSE.pi-cognee.
 * Memlane: retain three tool names (delete is desktop-only), constrain targets, replace backend.
 */
import { createHash } from "node:crypto";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

export type MemoryCall = (path: string, payload: Record<string, unknown>, signal?: AbortSignal) =>
  Promise<Record<string, unknown>>;

function deterministicRememberKey(cwd: string, data: string, explicit?: string): string {
  const trimmed = typeof explicit === "string" ? explicit.trim() : "";
  if (trimmed) return trimmed;
  return "pi:" + createHash("sha256").update(JSON.stringify([cwd, data])).digest("hex");
}

export function registerTools(pi: ExtensionAPI, call: MemoryCall) {
  const tool = async (ctx: ExtensionContext, name: string, args: Record<string, unknown>, signal?: AbortSignal) => {
    const reply = await call("/mcp", { jsonrpc: "2.0", id: 1, method: "tools/call",
      params: { name, arguments: { ...args, project_path: ctx.cwd } } }, signal);
    const result = reply.result ?? reply.error ?? reply;
    return { content: [{ type: "text" as const, text: JSON.stringify(result) }], details: result };
  };
  pi.registerTool({
    name: "cognee_health", label: "Cognee Health",
    description: "Check this managed connection and current project permissions.",
    parameters: Type.Object({}),
    async execute(_id, _params, signal, _update, ctx) { return tool(ctx, "health", {}, signal); },
  });
  pi.registerTool({
    name: "cognee_remember", label: "Remember (Store Memory)",
    description: "Store text in the current authorized project. Submission and knowledge completion are separate.",
    parameters: Type.Object({
      data: Type.String({ maxLength: 32000, description: "Text content to store." }),
      idempotency_key: Type.Optional(Type.String({ maxLength: 256, description: "Optional idempotency key for safe retries." })),
    }),
    async execute(_id, params, signal, _update, ctx) {
      const idempotency_key = deterministicRememberKey(ctx.cwd, params.data, params.idempotency_key);
      return tool(ctx, "remember", { content: params.data, idempotency_key }, signal);
    },
  });
  pi.registerTool({
    name: "cognee_recall", label: "Recall Memory",
    description: "Recall authorized current project and common knowledge; project conventions take priority.",
    parameters: Type.Object({ query: Type.String({ maxLength: 16000, description: "Natural-language query." }) }),
    async execute(_id, params, signal, _update, ctx) { return tool(ctx, "recall", { query: params.query }, signal); },
  });
}
`

func TestPiPartialOfficialUpgrade(t *testing.T) {
	legacy, err := os.ReadFile("testdata/pi-index-4fc4ae7a.ts.txt")
	if err != nil {
		t.Fatal(err)
	}
	const digest = "9fb493c79d11842c67c97a09ea7360d16da4fa638cd15f8a213138d336eaa4f0"
	if got := fmt.Sprintf("%x", sha256.Sum256(legacy)); got != digest {
		t.Fatalf("official index digest = %s, want %s", got, digest)
	}
	for _, action := range []string{"upgrade", "uninstall", "modified", "missing"} {
		t.Run(action, func(t *testing.T) {
			opts := InstallOptions{Host: HostPi, ProfileDir: t.TempDir(), GatewayURL: "http://127.0.0.1:18790", KeyFile: "/key", Apply: true}
			if _, err := InstallHostConfig(opts); err != nil {
				t.Fatal(err)
			}
			dir := piExtensionDir(opts.ProfileDir)
			index := filepath.Join(dir, "index.ts")
			content := string(legacy)
			if action == "modified" {
				content = "!" + content[1:]
			}
			writeConfig(t, index, content)
			license := filepath.Join(dir, "LICENSE.pi-cognee")
			if action == "missing" {
				if err := os.Remove(license); err != nil {
					t.Fatal(err)
				}
			}
			binding, installed, repair := InspectPiExtension(opts.ProfileDir)
			wantInstalled := action != "modified" && action != "missing"
			if binding != filepath.Join(dir, "host-binding.json") || installed != wantInstalled || !repair {
				t.Errorf("partial bundle inspection: path=%q installed=%t needsRepair=%t", binding, installed, repair)
			}
			switch action {
			case "upgrade":
				opts.Apply = false
				preview, err := InstallHostConfig(opts)
				if err != nil || preview.Applied || len(preview.Previews) != 1 ||
					preview.Previews[0].Path != index || preview.Previews[0].BeforeSHA256 != digest {
					t.Fatalf("expected only an index upgrade, got %+v, %v", preview, err)
				}
				checkPiFiles(t, dir, map[string]string{"index.ts": content})
				opts.Apply = true
				if result, err := InstallHostConfig(opts); err != nil || !result.Applied || len(result.Previews) != 1 {
					t.Fatalf("upgrade applied=%t edits=%d err=%v", result.Applied, len(result.Previews), err)
				}
				if _, installed, repair := InspectPiExtension(opts.ProfileDir); !installed || repair {
					t.Fatalf("upgraded bundle inspection: installed=%t needsRepair=%t", installed, repair)
				}
				if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 {
					t.Fatalf("repeat install edits=%d err=%v", len(repeat.Previews), err)
				}
			case "uninstall":
				if _, err := UninstallHostConfig(opts); err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{index, license, binding, filepath.Join(dir, "tools.ts")} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("%s should have been removed, stat err=%v", path, err)
					}
				}
			case "modified":
				// Change the desired binding too, to verify no preview is applied.
				files := map[string]string{"index.ts": content}
				for _, name := range []string{"tools.ts", "LICENSE.pi-cognee", "host-binding.json"} {
					files[name] = readConfig(t, filepath.Join(dir, name))
				}
				opts.KeyFile = "/other-key"
				if _, err := InstallHostConfig(opts); err == nil || !strings.Contains(err.Error(), "Pi extension file is not managed by this release") {
					t.Fatalf("install error = %v, want unmanaged file error", err)
				}
				checkPiFiles(t, dir, files)
				if _, err := UninstallHostConfig(opts); err != nil {
					t.Fatal(err)
				}
				delete(files, "host-binding.json")
				checkPiFiles(t, dir, files)
			case "missing":
				if result, err := InstallHostConfig(opts); err != nil || len(result.Previews) != 2 {
					t.Fatalf("expected index upgrade and license restore, got %d edits, %v", len(result.Previews), err)
				}
				if _, installed, repair := InspectPiExtension(opts.ProfileDir); !installed || repair {
					t.Fatalf("restored bundle inspection: installed=%t needsRepair=%t", installed, repair)
				}
			}
		})
	}
}

func TestPiRecognizesBaselineToolsForUpgradeAndUninstall(t *testing.T) {
	baseline, err := os.ReadFile("testdata/pi_tools_queries.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(baseline)); got != queriesPiToolsSHA256 {
		t.Fatalf("baseline tools digest = %s, want %s", got, queriesPiToolsSHA256)
	}
	for _, action := range []string{"upgrade", "uninstall"} {
		t.Run(action, func(t *testing.T) {
			opts, files := seedPreviousPiBundle(t)
			dir := piExtensionDir(opts.ProfileDir)
			path := filepath.Join(dir, "tools.ts")
			writeConfig(t, path, string(baseline))
			opts.Apply = true
			if action == "uninstall" {
				if _, err := UninstallHostConfig(opts); err != nil {
					t.Fatal(err)
				}
				for name := range files {
					if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("baseline file %s was not removed: %v", name, err)
					}
				}
				return
			}
			if _, err := InstallHostConfig(opts); err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprintf("%x", sha256.Sum256([]byte(readConfig(t, path)))); got != currentPiToolsSHA256 {
				t.Fatalf("installed tools digest = %s, want %s", got, currentPiToolsSHA256)
			}
		})
	}
}

func TestRetireFileReadsUpgradesOfficialPiBundle(t *testing.T) {
	baseline, err := os.ReadFile("testdata/pi_tools_pre_v29.txt")
	syncMust(t, err)
	if got := fmt.Sprintf("%x", sha256.Sum256(baseline)); got != preV29PiToolsSHA256 {
		t.Fatalf("frozen Pi tools digest = %s, want %s", got, preV29PiToolsSHA256)
	}
	opts, files := seedPreviousPiBundle(t)
	dir := piExtensionDir(opts.ProfileDir)
	files["tools.ts"] = string(baseline)
	writeConfig(t, filepath.Join(dir, "tools.ts"), files["tools.ts"])

	preview, err := InstallHostConfig(opts)
	if err != nil || preview.Applied || len(preview.Previews) != 1 ||
		preview.Previews[0].BeforeSHA256 != preV29PiToolsSHA256 || preview.Previews[0].AfterSHA256 != currentPiToolsSHA256 {
		t.Fatalf("expected a single preview of the tools upgrade: %+v, %v", preview, err)
	}
	checkPiFiles(t, dir, files)
	opts.Apply = true
	result, err := InstallHostConfig(opts)
	if err != nil || !result.Applied || len(result.Previews) != 1 {
		t.Fatalf("expected a single applied tools upgrade: %+v, %v", result, err)
	}
	files["tools.ts"] = string(preview.Previews[0].After)
	checkPiFiles(t, dir, files)
	if repeat, err := InstallHostConfig(opts); err != nil || len(repeat.Previews) != 0 {
		t.Fatalf("repeat install changed files: %+v, %v", repeat, err)
	}
}

func TestRetireFileReadsKeepsPiToolsSymlinkProtected(t *testing.T) {
	baseline, err := os.ReadFile("testdata/pi_tools_pre_v29.txt")
	syncMust(t, err)
	opts, files := seedPreviousPiBundle(t)
	dir := piExtensionDir(opts.ProfileDir)
	path := filepath.Join(dir, "tools.ts")
	target := filepath.Join(t.TempDir(), "linked-tools.ts")
	writeConfig(t, target, string(baseline))
	syncMust(t, os.Remove(path))
	syncMust(t, os.Symlink(target, path))

	opts.Apply = true
	if _, err := InstallHostConfig(opts); err == nil {
		t.Fatal("Pi upgrade accepted a symlinked tools.ts")
	}
	if link, err := os.Readlink(path); err != nil || link != target {
		t.Fatalf("tools link changed: %q, %v", link, err)
	}
	files["tools.ts"] = string(baseline)
	checkPiFiles(t, dir, files)
}
