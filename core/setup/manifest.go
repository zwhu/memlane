package setup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
)

type SourceSpec struct {
	Commit   string   `json:"commit"`
	URL      string   `json:"archive_url"`
	SHA256   string   `json:"archive_sha256"`
	Packages []string `json:"packages"`
}

type ModelFile struct {
	Name          string `json:"name"`
	SHA256        string `json:"sha256"`
	DownloadBytes int64  `json:"download_bytes"`
	URL           string `json:"url"`
}

type ModelRepository struct {
	Repo     string      `json:"repo"`
	Revision string      `json:"revision"`
	Files    []ModelFile `json:"files"`
}

type ModelSpec struct {
	Schema       int               `json:"schema"`
	Model        string            `json:"model"`
	Provider     string            `json:"provider"`
	Dimensions   int               `json:"dimensions"`
	Repositories []ModelRepository `json:"repositories"`
}

func (s ModelSpec) Digest() string {
	b, _ := json.Marshal(s)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type ServiceSpec struct {
	SourceSpec
	SDKVersion string `json:"sdk_version"`
}

func LoadRuntimeManifests(assets fs.FS) (ServiceSpec, ModelSpec, error) {
	var sources struct {
		Service ServiceSpec `json:"service"`
	}
	var model ModelSpec
	for _, entry := range []struct {
		name   string
		target any
	}{
		{"coding-memory-components.json", &sources},
		{"embedding-components.json", &model},
	} {
		content, err := fs.ReadFile(assets, entry.name)
		if err != nil {
			return ServiceSpec{}, ModelSpec{}, err
		}
		if err := json.Unmarshal(content, entry.target); err != nil {
			return ServiceSpec{}, ModelSpec{}, err
		}
	}
	service := sources.Service
	if len(service.Commit) != 40 || len(service.SHA256) != 64 || len(service.Packages) == 0 || service.SDKVersion == "" {
		return ServiceSpec{}, ModelSpec{}, errors.New("invalid fixed Cognee manifest")
	}
	if model.Schema != 1 || model.Model == "" || model.Dimensions <= 0 || len(model.Repositories) == 0 {
		return ServiceSpec{}, ModelSpec{}, errors.New("invalid fixed embedding manifest")
	}
	return service, model, nil
}
