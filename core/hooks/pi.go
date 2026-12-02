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

func recognizedPiLegacyBundle(files []piExtensionFile) bool {
	// Each official bundle pairs its tools and index hashes with the embedded license.
	if !bytes.Equal(files[1].current, files[1].embedded) {
		return false
	}
	type bundle struct{ toolsSHA256, indexSHA256 string }
	official := [...]bundle{
		{"f82dd101bcdffa87369303bbd266a4bb040365ca7207103204e974119b8bad6e", "9fb493c79d11842c67c97a09ea7360d16da4fa638cd15f8a213138d336eaa4f0"},
		{"f82dd101bcdffa87369303bbd266a4bb040365ca7207103204e974119b8bad6e", "e66471eef4fc47ec85fd7ad1e8d5cc1b8b905ecb56e9bf441dfedd2cfef2f385"},
		{"ff546c88733c6fed21c9eb507b23f689d9500f61af13eb20d99d7ff31ca63422", "86ebe6b9394e37b1bd137dea44814f27599d66adf60a41fe71acf9718ef270ee"},
	}
	return slices.Contains(official[:], bundle{
		toolsSHA256: fmt.Sprintf("%x", sha256.Sum256(files[0].current)),
		indexSHA256: fmt.Sprintf("%x", sha256.Sum256(files[2].current)),
	})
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
	dir := piExtensionDir(profile)
	bindingPath = filepath.Join(dir, "host-binding.json")
	raw, err := agents.SafeReadFile(bindingPath, 1<<20)
	if err != nil {
		return bindingPath, false, false
	}
	binding, err := agents.ParseJSONC(raw)
	if err != nil || !managedPiBinding(binding) {
		return bindingPath, false, false
	}
	gateway, _ := binding["gateway_url"].(string)
	key, _ := binding["token_file"].(string)
	if ValidateGatewayURL(gateway) != nil || !filepath.IsAbs(key) || piAlternativeEntrypoint(dir) != nil {
		return bindingPath, false, true
	}
	files, err := readPiExtensionFiles(dir)
	if err != nil {
		return bindingPath, false, true
	}
	if !slices.ContainsFunc(files, func(asset piExtensionFile) bool {
		return !bytes.Equal(asset.current, asset.embedded)
	}) {
		return bindingPath, true, false
	}
	return bindingPath, recognizedPiLegacyBundle(files), true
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
	legacy := recognizedPiLegacyBundle(files)
	// User-owned code can import any of the installed files. Remove the code as
	// a group only when every remaining file belongs to a known Memlane bundle.
	removeAssets := remove && entrypointErr == nil && (legacy || !slices.ContainsFunc(files, func(asset piExtensionFile) bool {
		return asset.current != nil && !bytes.Equal(asset.current, asset.embedded)
	}))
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
		case legacy && asset.current != nil:
			previews = append(previews, agents.EditPreview{
				Path: asset.path, Before: asset.current, After: asset.embedded,
				Changed: true, Summary: "upgrade managed Memlane Pi file",
				BeforeSHA256: fmt.Sprintf("%x", sha256.Sum256(asset.current)),
				AfterSHA256:  fmt.Sprintf("%x", sha256.Sum256(asset.embedded)),
			})
		case asset.current == nil:
			previews = append(previews, newPreview(asset.path, asset.embedded))
		default:
			return result, fmt.Errorf("Pi extension file is not managed by this release: %s", asset.path)
		}
	}
	result.Previews = previews
	if !opts.Apply {
		return result, nil
	}
	for _, preview := range previews {
		if remove {
			current, err := agents.SafeReadFile(preview.Path, 1<<20)
			if err != nil {
				return result, err
			}
			if !bytes.Equal(current, preview.Before) {
				return result, errors.New("Pi extension removal preview is stale")
			}
			if err := os.Remove(preview.Path); err != nil {
				return result, err
			}
		} else if err := applyHostPreview(preview); err != nil {
			return result, err
		}
	}
	result.Applied = true
	return result, nil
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
		if err != nil || !managedPiBinding(doc) {
			return agents.EditPreview{}, true, nil
		}
		return piRemovePreview(path, current), false, nil
	}
	binding, err := agents.PreviewJSONEdit(path, func(doc object) error {
		if !managedPiBinding(doc) {
			return errors.New("Pi binding is not managed by Memlane")
		}
		setPiBinding(doc, opts)
		return nil
	}, "edit managed Memlane Pi binding")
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
