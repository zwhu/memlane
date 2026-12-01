package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zwhu/memlane/core/setup"
)

type ModelFile = setup.ModelFile
type ModelRepository = setup.ModelRepository
type ModelSpec = setup.ModelSpec

func modelSnapshot(root string, r ModelRepository) string {
	return filepath.Join(root, "hub", "models--"+strings.ReplaceAll(r.Repo, "/", "--"), "snapshots", r.Revision)
}

func VerifyModelFiles(ctx context.Context, root string, spec ModelSpec) error {
	if spec.Schema != 1 || len(spec.Repositories) == 0 || spec.Dimensions <= 0 {
		return errors.New("invalid fixed model manifest")
	}
	for _, r := range spec.Repositories {
		if len(r.Revision) != 40 || len(r.Files) == 0 || strings.Contains(r.Repo, "..") || strings.ContainsAny(r.Repo, "\\") {
			return errors.New("invalid model repository pin")
		}
		for _, entry := range r.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			if filepath.Base(entry.Name) != entry.Name || entry.Name == ".." || len(entry.SHA256) != 64 {
				return errors.New("invalid model file pin")
			}
			p := filepath.Join(modelSnapshot(root, r), entry.Name)
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			h := sha256.New()
			n, err := io.Copy(h, f)
			f.Close()
			if err != nil {
				return err
			}
			if n != entry.DownloadBytes || hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
				return fmt.Errorf("模型文件校验失败：%s", entry.Name)
			}
		}
	}
	return nil
}

// ProbeModel encodes synthetic text offline from explicit, verified snapshots.
// No library is initialized, no credentials are inherited, and no model fetch
// or cache mutation is needed in an externally owned cache.
func ProbeModel(ctx context.Context, python, root string, spec ModelSpec) error {
	var onnx, tokenizer string
	for _, repo := range spec.Repositories {
		for _, f := range repo.Files {
			if strings.HasSuffix(f.Name, ".onnx") {
				onnx = modelSnapshot(root, repo)
			}
			if repo.Repo == spec.Model && f.Name == "tokenizer.json" {
				tokenizer = filepath.Join(modelSnapshot(root, repo), f.Name)
			}
		}
	}
	if onnx == "" || tokenizer == "" {
		return errors.New("model/tokenizer snapshot missing")
	}
	code := `import json,math,sys
from fastembed import TextEmbedding
from tokenizers import Tokenizer
model=TextEmbedding(model_name=sys.argv[1],specific_model_path=sys.argv[2],local_files_only=True,threads=1)
vectors=list(model.embed(['安装环境检测']))
assert len(vectors)==1 and len(vectors[0])==int(sys.argv[4])
assert all(math.isfinite(float(x)) for x in vectors[0]) and sum(float(x)**2 for x in vectors[0])>0
tokenizer=Tokenizer.from_file(sys.argv[3]); assert len(tokenizer.encode('安装环境检测').ids)>0
print(json.dumps(dict(dimensions=len(vectors[0]),offline=True)))`
	b, err := isolatedPython(ctx, routineProbeTimeout, python, code, spec.Model, onnx, tokenizer, fmt.Sprint(spec.Dimensions))
	if err != nil {
		return fmt.Errorf("本地模型能力验证未通过：%w", err)
	}
	var result struct {
		Dimensions int
		Offline    bool
	}
	if err := json.Unmarshal(b, &result); err != nil {
		return err
	}
	if result.Dimensions != spec.Dimensions || !result.Offline {
		return errors.New("invalid embedding probe receipt")
	}
	return nil
}
