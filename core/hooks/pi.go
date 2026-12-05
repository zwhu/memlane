package hooks

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	pi "github.com/zwhu/memlane/engine/agents/pi"
	"github.com/zwhu/memlane/kit/agents"
)

var piAssetNames = [...]string{"tools.ts", "LICENSE.pi-cognee", "index.ts"}

func piExtensionDir(profile string) string {
	return filepath.Join(profile, "extensions", "memlane-cognee")
}

type piExtensionFile struct {
	path              string
	current, embedded []byte
}

func readPiExtensionFiles(dir string) ([]piExtensionFile, error) {
	files := make([]piExtensionFile, 0, len(piAssetNames))
	for _, name := range piAssetNames {
		bundled, err := pi.Assets.ReadFile(name)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, name)
		current, err := agents.SafeReadFile(path, 1<<20)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		files = append(files, piExtensionFile{path, current, bundled})
	}
	return files, nil
}

var piLegacyDigests = map[string][]string{
	"tools.ts": {
		"ee03f196380fab5fe9e52a0cc398df9885506393f70d84f009b1290ba4fcb4d6",
		"f82dd101bcdffa87369303bbd266a4bb040365ca7207103204e974119b8bad6e",
		"ff546c88733c6fed21c9eb507b23f689d9500f61af13eb20d99d7ff31ca63422",
		"e638fd8279e2cbdafa6374a6e15e3a17503c692c6009490d3271cfd51b1a5afb",
		"1faacc0b6f05613576b9a0899e1dfec27e656af348e017a364deca3659b52f5a",
	},
	"index.ts": {
		"9fb493c79d11842c67c97a09ea7360d16da4fa638cd15f8a213138d336eaa4f0",
		"e66471eef4fc47ec85fd7ad1e8d5cc1b8b905ecb56e9bf441dfedd2cfef2f385",
		"86ebe6b9394e37b1bd137dea44814f27599d66adf60a41fe71acf9718ef270ee",
	},
}

func (asset piExtensionFile) official() bool {
	return asset.current != nil && (bytes.Equal(asset.current, asset.embedded) ||
		slices.Contains(piLegacyDigests[filepath.Base(asset.path)], fmt.Sprintf("%x", sha256.Sum256(asset.current))))
}

func managedPiBinding(doc object) bool {
	owner, hasOwner := doc["managed_by"]
	if hasOwner {
		return owner == "memlane"
	}
	// Compatibility with the pre-native binding. A binding marked as belonging
	// to anyone else must never be taken over.
	python, _ := doc["python"].(string)
	return doc["host_kind"] == "pi" && filepath.IsAbs(python)
}

// InspectPiExtension reports the current local integration and whether an
// existing Memlane binding needs repair. A binding alone cannot load in Pi.
func InspectPiExtension(profile string) (bindingPath string, installed, needsRepair bool) {
	bindingPath, installed, needsRepair, _ = InspectPiExtensionWithExpected(profile, "", "")
	return bindingPath, installed, needsRepair
}

// InspectPiExtensionWithExpected also checks the managed binding against the current gateway and key file.
func InspectPiExtensionWithExpected(profile, expectedGatewayURL, expectedKeyFile string) (bindingPath string, installed, needsRepair, bindingMismatch bool) {
	expectedGatewayURL = strings.TrimSpace(expectedGatewayURL)
	expectedKeyFile = strings.TrimSpace(expectedKeyFile)
	dir := piExtensionDir(profile)
	bindingPath = filepath.Join(dir, "host-binding.json")
	binding, strict := readManagedPiBinding(bindingPath)
	if binding == nil {
		return bindingPath, false, false, false
	}
	gateway, hasGateway := binding["gateway_url"].(string)
	key, hasKey := binding["token_file"].(string)
	bindingMismatch = (hasGateway && expectedGatewayURL != "" && !agents.SameLoopbackGatewayURL(gateway, expectedGatewayURL)) ||
		(hasKey && expectedKeyFile != "" && !agents.SameHookKeyFile(key, expectedKeyFile))
	if !strict || ValidateGatewayURL(gateway) != nil || !filepath.IsAbs(key) || piAlternativeEntrypoint(dir) != nil {
		return bindingPath, false, true, bindingMismatch
	}
	files, err := readPiExtensionFiles(dir)
	if err != nil {
		return bindingPath, false, true, bindingMismatch
	}
	if !slices.ContainsFunc(files, func(asset piExtensionFile) bool {
		return !bytes.Equal(asset.current, asset.embedded)
	}) {
		return bindingPath, true, bindingMismatch, bindingMismatch
	}
	return bindingPath, !slices.ContainsFunc(files, func(asset piExtensionFile) bool {
		return !asset.official()
	}), true, bindingMismatch
}

func piAlternativeEntrypoint(dir string) error {
	for _, name := range []string{"package.json", "index.js", "index.mjs", "index.cjs"} {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("Pi extension has an existing entry point at %s", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func editPiExtension(opts InstallOptions, result InstallResult, remove bool) (InstallResult, error) {
	dir := piExtensionDir(opts.ProfileDir)
	bindingPath := filepath.Join(dir, "host-binding.json")
	binding, foreignBinding, err := previewPiBinding(bindingPath, opts, remove)
	if err != nil {
		return result, err
	}
	if foreignBinding {
		result.Applied = opts.Apply
		return result, nil
	}
	entrypointErr := piAlternativeEntrypoint(dir)
	if !remove && entrypointErr != nil {
		return result, entrypointErr
	}
	files, err := readPiExtensionFiles(dir)
	if err != nil {
		return result, err
	}
	// User-owned code can import any asset. Validate all present files before
	// replacing or removing any of them.
	unmanaged := slices.IndexFunc(files, func(asset piExtensionFile) bool {
		return asset.current != nil && !asset.official()
	})
	if !remove && unmanaged >= 0 {
		return result, fmt.Errorf("Pi extension file is not managed by this release: %s", files[unmanaged].path)
	}
	removeAssets := remove && entrypointErr == nil && unmanaged < 0
	var previews []agents.EditPreview
	if remove && binding.Changed {
		previews = append(previews, binding)
	}
	if remove {
		// Removing the entry point first keeps intact support files available
		// while Pi could still discover and load the extension.
		files[0], files[2] = files[2], files[0]
	}
	for _, asset := range files {
		// Write the index last so Pi cannot load the new extension before its
		// supporting files and binding are in place.
		if !remove && filepath.Base(asset.path) == "index.ts" && binding.Changed {
			previews = append(previews, binding)
		}
		if remove {
			if removeAssets && asset.current != nil {
				previews = append(previews, piRemovePreview(asset.path, asset.current))
			}
			continue
		}
		switch {
		case bytes.Equal(asset.current, asset.embedded):
		case asset.current != nil:
			previews = append(previews, agents.EditPreview{
				Path: asset.path, Before: asset.current, After: asset.embedded,
				Changed: true, Summary: "upgrade managed Memlane Pi file",
				BeforeSHA256: fmt.Sprintf("%x", sha256.Sum256(asset.current)),
				AfterSHA256:  fmt.Sprintf("%x", sha256.Sum256(asset.embedded)),
			})
		default:
			previews = append(previews, newPreview(asset.path, asset.embedded))
		}
	}
	result.Previews, result.piBinding = previews, binding
	if !opts.Apply {
		return result, nil
	}
	if err := applyPiPreview(result, remove); err != nil {
		return result, err
	}
	result.Applied = true
	return result, nil
}

func applyPiPreview(result InstallResult, remove bool) error {
	if len(result.Previews) == 0 {
		return nil
	}
	binding := result.piBinding
	if binding.Path == "" {
		binding.Path = filepath.Join(filepath.Dir(result.Previews[0].Path), "host-binding.json")
	}
	_, _, unlock, err := lockBindingDir(binding.Path, true)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := agents.SafeReadFile(binding.Path, 1<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if (current == nil) != (binding.Before == nil) || !bytes.Equal(current, binding.Before) {
		return ErrHookBindingChanged
	}
	if !remove {
		return ApplyHostInstallPreview(result.Previews)
	}
	for _, preview := range result.Previews {
		if err := agents.RemoveReviewedFile(preview.Path, preview.Before); err != nil {
			return err
		}
	}
	return nil
}

func piBindingMatches(raw []byte, gatewayURL, keyFile string) bool {
	binding, _ := agents.ParseJSONC(raw)
	url, _ := binding["gateway_url"].(string)
	key, _ := binding["token_file"].(string)
	return managedPiBinding(binding) && agents.SameHookKeyFile(key, keyFile) && agents.SameLoopbackGatewayURL(url, gatewayURL)
}

func previewPiBinding(path string, opts InstallOptions, remove bool) (agents.EditPreview, bool, error) {
	current, err := agents.SafeReadFile(path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		if remove {
			return agents.EditPreview{}, false, nil
		}
		doc := object{}
		setPiBinding(doc, opts)
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return agents.EditPreview{}, false, err
		}
		return newPreview(path, append(data, '\n')), false, nil
	}
	if err != nil {
		return agents.EditPreview{}, false, err
	}
	if remove {
		doc, err := agents.ParseJSONC(current)
		if err != nil || !managedPiBinding(doc) || opts.StoreRoot != "" && piBindingDocUsesOtherStore(doc, opts.StoreRoot) {
			return agents.EditPreview{}, true, nil
		}
		return piRemovePreview(path, current), false, nil
	}
	const summary = "edit managed Memlane Pi binding"
	var strictDoc object
	if json.Unmarshal(current, &strictDoc) != nil {
		doc, err := agents.ParseJSONC(current)
		if err != nil {
			return agents.EditPreview{}, false, err
		}
		if !managedPiBinding(doc) {
			return agents.EditPreview{}, false, errors.New("Pi binding is not managed by Memlane")
		}
		setPiBinding(doc, opts)
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return agents.EditPreview{}, false, err
		}
		data = append(data, '\n')
		return agents.EditPreview{
			Path: path, Before: current, After: data,
			BeforeSHA256: fmt.Sprintf("%x", sha256.Sum256(current)),
			AfterSHA256:  fmt.Sprintf("%x", sha256.Sum256(data)),
			Changed:      !bytes.Equal(current, data), Summary: summary,
		}, false, nil
	}
	binding, err := agents.PreviewJSONEdit(path, func(doc object) error {
		if !managedPiBinding(doc) {
			return errors.New("Pi binding is not managed by Memlane")
		}
		setPiBinding(doc, opts)
		return nil
	}, summary)
	return binding, false, err
}

func setPiBinding(doc object, opts InstallOptions) {
	clear(doc)
	doc["managed_by"], doc["gateway_url"], doc["token_file"] = "memlane", opts.GatewayURL, opts.KeyFile
}

func piRemovePreview(path string, before []byte) agents.EditPreview {
	return agents.EditPreview{
		Path: path, Before: before, Changed: true, Summary: "remove managed Memlane Pi file",
		BeforeSHA256: fmt.Sprintf("%x", sha256.Sum256(before)), AfterSHA256: fmt.Sprintf("%x", sha256.Sum256(nil)),
	}
}

// PiBindingUsesOtherStore reports whether the managed extension names a key outside this store.
func PiBindingUsesOtherStore(profile, storeRoot string) bool {
	binding, _ := readManagedPiBinding(filepath.Join(piExtensionDir(profile), "host-binding.json"))
	return piBindingDocUsesOtherStore(binding, storeRoot)
}

func piBindingDocUsesOtherStore(binding object, storeRoot string) bool {
	key, _ := binding["token_file"].(string)
	_, err := boundKeyPath(storeRoot, key)
	return key != "" && err != nil
}

func readManagedPiBinding(path string) (object, bool) {
	raw, err := agents.SafeReadFile(path, 1<<20)
	if err != nil {
		return nil, false
	}
	var binding object
	strict := json.Unmarshal(raw, &binding) == nil
	if !strict {
		// JSONC can identify a managed binding that Pi's JSON.parse rejects.
		binding, err = agents.ParseJSONC(raw)
		if err != nil {
			return nil, false
		}
	}
	if !managedPiBinding(binding) {
		return nil, false
	}
	return binding, strict
}
