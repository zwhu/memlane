package runtimeassets

import (
	"bytes"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	pi "github.com/zwhu/memlane/core/hooks/assets/pi"
	profileprompts "github.com/zwhu/memlane/core/profiles/prompts"
	officialgraph "github.com/zwhu/memlane/web/official-graph"
)

// FS ships the Pi extension, profile export prompt, and official graph bundle
// under the canonical materialized paths consumed by bootstrap.PrepareRuntimeResources.
var FS fs.FS = buildRuntimeAssetsFS()

type assetMount struct {
	prefix string
	source fs.FS
}

func buildRuntimeAssetsFS() fs.FS {
	files := make(map[string][]byte)
	dirs := map[string]bool{".": true}
	mounts := []assetMount{
		{prefix: "engine/agents/pi", source: pi.Assets},
		{prefix: "engine/prompts", source: profileprompts.Assets},
		{prefix: "web/official-graph", source: officialgraph.Dist},
	}
	for _, mount := range mounts {
		addDirChain(dirs, mount.prefix)
		err := fs.WalkDir(mount.source, ".", func(rel string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if rel == "." {
				return nil
			}
			target := path.Join(mount.prefix, rel)
			if entry.IsDir() {
				addDirChain(dirs, target)
				return nil
			}
			data, err := fs.ReadFile(mount.source, rel)
			if err != nil {
				return err
			}
			addDirChain(dirs, path.Dir(target))
			files[target] = data
			return nil
		})
		if err != nil {
			panic(err)
		}
	}
	return &bundleFS{files: files, dirs: dirs}
}

func addDirChain(dirs map[string]bool, dir string) {
	for dir != "" && dir != "." {
		dirs[dir] = true
		dir = path.Dir(dir)
	}
}

type bundleFS struct {
	files map[string][]byte
	dirs  map[string]bool
}

func (b *bundleFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if data, ok := b.files[name]; ok {
		return &bundleFile{
			info:   bundleInfo{name: path.Base(name), size: int64(len(data)), mode: 0o444},
			reader: bytes.NewReader(data),
		}, nil
	}
	if b.dirs[name] {
		entries, err := b.ReadDir(name)
		if err != nil {
			return nil, err
		}
		base := "."
		if name != "." {
			base = path.Base(name)
		}
		return &bundleDir{
			info:    bundleInfo{name: base, mode: fs.ModeDir | 0o555},
			entries: entries,
		}, nil
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func (b *bundleFS) ReadFile(name string) ([]byte, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
	}
	data, ok := b.files[name]
	if !ok {
		if b.dirs[name] {
			return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}
		}
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	return slices.Clone(data), nil
}

func (b *bundleFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
	}
	if !b.dirs[name] {
		if _, ok := b.files[name]; ok {
			return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrInvalid}
		}
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	seen := make(map[string]fs.DirEntry)
	for dir := range b.dirs {
		if dir != "." && path.Dir(dir) == name {
			base := path.Base(dir)
			seen[base] = bundleInfo{name: base, mode: fs.ModeDir | 0o555}
		}
	}
	for file, data := range b.files {
		if path.Dir(file) == name {
			base := path.Base(file)
			seen[base] = bundleInfo{name: base, size: int64(len(data)), mode: 0o444}
		}
	}
	entries := make([]fs.DirEntry, 0, len(seen))
	for _, entry := range seen {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return entries, nil
}

func (b *bundleFS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	if data, ok := b.files[name]; ok {
		return bundleInfo{name: path.Base(name), size: int64(len(data)), mode: 0o444}, nil
	}
	if b.dirs[name] {
		base := "."
		if name != "." {
			base = path.Base(name)
		}
		return bundleInfo{name: base, mode: fs.ModeDir | 0o555}, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

type bundleInfo struct {
	name string
	size int64
	mode fs.FileMode
}

func (i bundleInfo) Name() string               { return i.name }
func (i bundleInfo) Size() int64                { return i.size }
func (i bundleInfo) Mode() fs.FileMode          { return i.mode }
func (i bundleInfo) ModTime() time.Time         { return time.Time{} }
func (i bundleInfo) IsDir() bool                { return i.mode.IsDir() }
func (i bundleInfo) Sys() any                   { return nil }
func (i bundleInfo) Type() fs.FileMode          { return i.mode.Type() }
func (i bundleInfo) Info() (fs.FileInfo, error) { return i, nil }

type bundleFile struct {
	info   bundleInfo
	reader *bytes.Reader
}

func (f *bundleFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *bundleFile) Read(p []byte) (int, error) { return f.reader.Read(p) }
func (f *bundleFile) Close() error               { return nil }

type bundleDir struct {
	info    bundleInfo
	entries []fs.DirEntry
	offset  int
}

func (d *bundleDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *bundleDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: fs.ErrInvalid}
}
func (d *bundleDir) Close() error { return nil }

func (d *bundleDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		out := d.entries[d.offset:]
		d.offset = len(d.entries)
		return out, nil
	}
	if d.offset >= len(d.entries) {
		return nil, io.EOF
	}
	end := min(d.offset+n, len(d.entries))
	out := d.entries[d.offset:end]
	d.offset = end
	return out, nil
}
