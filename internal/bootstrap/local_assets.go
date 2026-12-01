package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/zwhu/memlane/core/setup"
	"github.com/zwhu/memlane/kit/aiinstaller"
)

type SourceSpec = setup.SourceSpec

func checkBundledArchive(ctx context.Context, source, digest string) error {
	file, err := os.Open(source)
	if err != nil {
		return err
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return errors.New("官方源码归档 SHA-256 不匹配")
	}
	return nil
}

func stageLocalSource(ctx context.Context, env *environment, req Requirement, archive string) (string, string, error) {
	root := req.Destination
	targetSource, targetArchive := filepath.Join(root, "source"), filepath.Join(root, "service.tar.gz")
	err := env.Installer().withLock(func() error {
		spec := env.source
		if err := VerifySource(targetArchive, targetSource, spec.SHA256, spec.Packages); err == nil {
			return nil
		}
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
			return errors.New("本地 Cognee 源码组件校验失败，原目录已保留")
		}
		if err := aiinstaller.PreparePrivateDir(filepath.Dir(root)); err != nil {
			return err
		}
		staging, err := os.MkdirTemp(filepath.Dir(root), ".source-local-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staging)
		stagedArchive := filepath.Join(staging, "service.tar.gz")
		if err := copyLocalAsset(archive, stagedArchive); err != nil {
			return err
		}
		if err := checkBundledArchive(ctx, stagedArchive, spec.SHA256); err != nil {
			return err
		}
		stagedSource := filepath.Join(staging, "source")
		if err := os.Mkdir(stagedSource, 0700); err != nil {
			return err
		}
		if err := aiinstaller.ExtractTarGzPackages(ctx, stagedArchive, stagedSource, spec.Packages); err != nil {
			return err
		}
		if err := VerifySource(stagedArchive, stagedSource, spec.SHA256, spec.Packages); err != nil {
			return err
		}
		identity, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(staging, ".memlane-source.json"), identity, 0600); err != nil {
			return err
		}
		return os.Rename(staging, root)
	})
	return targetSource, targetArchive, err
}

func stageLocalModel(ctx context.Context, env *environment, destination, bundled string) (string, error) {
	err := env.Installer().withLock(func() error {
		spec := env.model
		if err := VerifyModelFiles(ctx, destination, spec); err == nil {
			return nil
		}
		if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
			return errors.New("本地向量模型校验失败，原目录已保留")
		}
		staging, err := os.MkdirTemp(filepath.Dir(destination), ".embedding-local-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staging)
		for _, repo := range spec.Repositories {
			snapshot := modelSnapshot(staging, repo)
			if err := os.MkdirAll(snapshot, 0700); err != nil {
				return err
			}
			for _, item := range repo.Files {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := copyLocalAsset(filepath.Join(modelSnapshot(bundled, repo), item.Name), filepath.Join(snapshot, item.Name)); err != nil {
					return err
				}
			}
			refs := filepath.Join(filepath.Dir(filepath.Dir(snapshot)), "refs")
			if err := os.Mkdir(refs, 0700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(refs, "main"), []byte(repo.Revision), 0600); err != nil {
				return err
			}
		}
		if err := VerifyModelFiles(ctx, staging, spec); err != nil {
			return err
		}
		identity, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(staging, ".memlane-model.json"), identity, 0600); err != nil {
			return err
		}
		return os.Rename(staging, destination)
	})
	return destination, err
}

func copyLocalAsset(source, destination string) error {
	file, err := os.Open(source)
	if err != nil {
		return err
	}
	defer file.Close()
	target, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, file)
	return errors.Join(err, target.Close())
}
