package agents

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	configLimit        = 1 << 20
	directoryOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fileReadFlags      = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC
)

// openParent walks every component without following symlinks, starting at
// the canonical system path for standard macOS temporary directory aliases.
func openParent(path string, create bool) (*os.File, string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	path = CleanSystemPath(path)
	parts := splitPath(path)
	if len(parts) == 0 {
		return nil, "", errors.New("file path required")
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", err
	}
	for _, part := range parts[:len(parts)-1] {
		next, e := unix.Openat(fd, part, directoryOpenFlags, 0)
		if create && errors.Is(e, unix.ENOENT) {
			e = unix.Mkdirat(fd, part, 0o700)
			if e == nil || errors.Is(e, unix.EEXIST) {
				next, e = unix.Openat(fd, part, directoryOpenFlags, 0)
			}
		}
		unix.Close(fd)
		if e != nil {
			return nil, "", e
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), filepath.Dir(path)), parts[len(parts)-1], nil
}

func openRegular(path string) (*os.File, os.FileInfo, error) {
	dir, name, err := openParent(path, false)
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	return targetAt(dir, name)
}

func SafeReadFile(path string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 || maxBytes == math.MaxInt64 {
		return nil, errors.New("invalid file limit")
	}
	f, info, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, maxBytes, info.Size(), errors.New("file exceeds limit"))
}

// A negative size indicates that the caller only needs the bounded read.
func readBounded(f *os.File, limit, size int64, overflow error) ([]byte, error) {
	if size > limit {
		return nil, overflow
	}
	readLimit := limit
	if readLimit < math.MaxInt64 {
		readLimit++
	}
	data, err := io.ReadAll(io.LimitReader(f, readLimit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, overflow
	}
	return data, nil
}

func readConfig[T any](path string, limit int64, parse func([]byte) (T, error)) (T, error) {
	raw, err := SafeReadFile(path, limit)
	if err != nil {
		var zero T
		return zero, err
	}
	return parse(raw)
}

func configParser(path string, jsonParser func([]byte) (map[string]any, error)) func([]byte) (map[string]any, error) {
	if filepath.Ext(path) == ".toml" {
		return ParseTOML
	}
	return jsonParser
}

func jsonConfig[T any](raw []byte) (T, error) {
	var value T
	err := json.Unmarshal(raw, &value)
	return value, err
}

func object(value any) map[string]any {
	result, _ := value.(map[string]any)
	return result
}

type EditPreview struct {
	Path, BeforeSHA256, AfterSHA256 string
	Before, After                   []byte
	Changed                         bool
	Summary                         string
}

func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func SameFileBytes(a, b []byte) bool {
	return (a == nil) == (b == nil) && bytes.Equal(a, b)
}

func NewEditPreview(path string, before, after []byte, summary string) EditPreview {
	return EditPreview{
		Path:         path,
		BeforeSHA256: SHA256Hex(before),
		AfterSHA256:  SHA256Hex(after),
		Before:       before,
		After:        after,
		Changed:      !SameFileBytes(before, after),
		Summary:      summary,
	}
}

var (
	editMu          sync.Mutex
	errStalePreview = errors.New("edit preview is stale")
)

func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	editMu.Lock()
	defer editMu.Unlock()
	dir, name, err := openParent(path, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	return atomicWriteFileAt(dir, name, data, perm, "", 0, false)
}

func atomicWriteFileAt(dir *os.File, name string, data []byte, perm os.FileMode, expected string, limit int64, create bool) error {
	perm = cmp.Or(perm, 0o600)
	if err := checkWriteTarget(dir, name); err != nil {
		return err
	}
	temp, err := createEditTemp(dir)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(int(dir.Fd()), temp.Name(), 0)
	defer temp.Close()
	if _, err = temp.Write(data); err != nil {
		return err
	}
	if err = temp.Chmod(perm.Perm()); err != nil {
		return err
	}
	if err = temp.Sync(); err != nil {
		return err
	}
	if err = temp.Close(); err != nil {
		return err
	}
	if create {
		return unix.Linkat(int(dir.Fd()), temp.Name(), int(dir.Fd()), name, 0)
	}
	if expected != "" {
		current, err := readWriteTarget(dir, name, limit)
		if err != nil {
			return err
		}
		if SHA256Hex(current) != expected {
			return errStalePreview
		}
	} else if err := checkWriteTarget(dir, name); err != nil {
		return err
	}
	if err = unix.Renameat(int(dir.Fd()), temp.Name(), int(dir.Fd()), name); err != nil {
		return err
	}
	// The rename has committed. Directory sync is best effort.
	_ = dir.Sync()
	return nil
}

func ApplyEditPreview(preview EditPreview, perm os.FileMode) error {
	editMu.Lock()
	defer editMu.Unlock()
	if SHA256Hex(preview.Before) != preview.BeforeSHA256 || SHA256Hex(preview.After) != preview.AfterSHA256 {
		return fmt.Errorf("invalid edit preview")
	}
	limit := int64(max(configLimit, len(preview.Before)))
	create := preview.Before == nil && preview.Changed
	if create || preview.BeforeSHA256 != preview.AfterSHA256 {
		dir, name, err := openParent(preview.Path, create)
		if err != nil {
			return err
		}
		defer dir.Close()
		return atomicWriteFileAt(dir, name, preview.After, perm, preview.BeforeSHA256, limit, create)
	}
	current, err := SafeReadFile(preview.Path, limit)
	if err != nil {
		return err
	}
	if SHA256Hex(current) != preview.BeforeSHA256 {
		return errStalePreview
	}
	return nil
}

func RemoveReviewedFile(path string, before []byte) error {
	editMu.Lock()
	defer editMu.Unlock()
	dir, name, err := openParent(path, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	current, err := readWriteTarget(dir, name, int64(len(before)))
	if err != nil {
		return err
	}
	if !bytes.Equal(current, before) {
		return errStalePreview
	}
	return unix.Unlinkat(int(dir.Fd()), name, 0)
}

func CleanSystemPath(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "darwin" {
		for _, alias := range []string{"/tmp", "/var"} {
			if strings.HasPrefix(path, alias+"/") {
				return "/private" + path
			}
		}
	}
	return path
}

func ResolveExistingAncestorSymlinks(dir string) (cleaned, canonical string) {
	if !filepath.IsAbs(dir) {
		return "", ""
	}
	cleaned = filepath.Clean(dir)
	for path := cleaned; ; path = filepath.Dir(path) {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return cleaned, filepath.Join(resolved, strings.TrimPrefix(cleaned, path))
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(path) == path {
			return cleaned, cleaned
		}
	}
}

func splitPath(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == filepath.Separator })
}

var errRegularFile = errors.New("regular file required")

func targetAt(dir *os.File, name string) (*os.File, os.FileInfo, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, fileReadFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = errRegularFile
		}
		return nil, nil, err
	}
	return f, info, nil
}

func checkWriteTarget(dir *os.File, name string) error {
	f, _, err := targetAt(dir, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}

func readWriteTarget(dir *os.File, name string, limit int64) ([]byte, error) {
	f, _, err := targetAt(dir, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBounded(f, limit, -1, errStalePreview)
}

func createEditTemp(dir *os.File) (*os.File, error) {
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, err
	}
	name := ".agent-edit-" + hex.EncodeToString(suffix[:])
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

type spanEdit struct {
	start, end int
	text       string
}

type TOMLChange struct {
	TablePath []string
	Key       string
	Value     any
	Delete    bool
}

func SetKey(table []string, key string, value any) TOMLChange {
	return TOMLChange{TablePath: table, Key: key, Value: value}
}
func DeleteKey(table []string, key string) TOMLChange {
	return TOMLChange{TablePath: table, Key: key, Delete: true}
}
func DeleteTable(table []string) TOMLChange { return TOMLChange{TablePath: table, Delete: true} }

func quoteTOML(key string) string {
	if key != "" && !strings.ContainsFunc(key, func(r rune) bool {
		return r > 127 || !isBareKey(byte(r))
	}) {
		return key
	}
	raw, _ := json.Marshal(key)
	return string(raw)
}

func tomlKey(path []string) string {
	quoted := make([]string, len(path))
	for i, key := range path {
		quoted[i] = quoteTOML(key)
	}
	return strings.Join(quoted, ".")
}

func tomlValue(value any) (string, error) {
	switch v := value.(type) {
	case map[string]any:
		parts := []string{}
		for _, key := range slices.Sorted(maps.Keys(v)) {
			encoded, err := tomlValue(v[key])
			if err != nil {
				return "", err
			}
			parts = append(parts, quoteTOML(key)+" = "+encoded)
		}
		return "{" + strings.Join(parts, ", ") + "}", nil
	case []any:
		parts := []string{}
		for _, item := range v {
			encoded, err := tomlValue(item)
			if err != nil {
				return "", err
			}
			parts = append(parts, encoded)
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	default:
		raw, err := json.Marshal(value)
		if err != nil {
			return "", err
		}
		p := tomlParser{s: string(raw)}
		if _, err := p.value(0); err != nil || p.i != len(raw) {
			return "", errTOML
		}
		return string(raw), nil
	}
}

func lineTail(data string, end int) int {
	if i := strings.IndexByte(data[end:], '\n'); i >= 0 {
		return end + i + 1
	}
	return len(data)
}

func applySpans(data string, spans []spanEdit) string {
	var out strings.Builder
	offset := 0
	for _, span := range spans {
		out.WriteString(data[offset:span.start])
		out.WriteString(span.text)
		offset = span.end
	}
	out.WriteString(data[offset:])
	return out.String()
}

func deleteTOMLEntry(data string, entry tomlEntry) spanEdit {
	end := lineTail(data, entry.end)
	replacement := ""
	if comment := strings.IndexByte(data[entry.end:end], '#'); comment >= 0 {
		indent := data[entry.line:]
		indent = indent[:len(indent)-len(strings.TrimLeft(indent, " \t"))]
		replacement = indent + data[entry.end+comment:end]
	}
	return spanEdit{entry.line, end, replacement}
}

func applyTOMLChange(data string, change TOMLChange) (string, error) {
	_, entries, err := parseTOML(data)
	if err != nil {
		return "", err
	}
	if change.Key == "" && (!change.Delete || len(change.TablePath) == 0) {
		return "", errTOML
	}
	target := slices.Clone(change.TablePath)
	if change.Key != "" {
		target = append(target, change.Key)
	}
	var encoded string
	if !change.Delete {
		encoded, err = tomlValue(change.Value)
		if err != nil {
			return "", err
		}
	}
	var spans []spanEdit
	insert := 0
	foundTable := len(change.TablePath) == 0
	inTable := foundTable
	for _, entry := range entries {
		if entry.table {
			inTable = slices.Equal(entry.path, change.TablePath)
			foundTable = foundTable || inTable
		}
		if inTable {
			insert = lineTail(data, entry.end)
		}
		same := slices.Equal(entry.path, target)
		if change.Delete && (change.Key == "" && len(entry.path) >= len(target) && slices.Equal(entry.path[:len(target)], target) || change.Key != "" && same && !entry.table) {
			spans = append(spans, deleteTOMLEntry(data, entry))
		} else if !change.Delete && same && !entry.table {
			return applySpans(data, []spanEdit{{entry.value, entry.end, encoded}}), nil
		}
	}
	if change.Delete {
		return applySpans(data, spans), nil
	}
	header := ""
	if !foundTable {
		insert = len(data)
		header = "[" + tomlKey(change.TablePath) + "]\n"
	}
	if insert > 0 && data[insert-1] != '\n' {
		header = "\n" + header
	}
	return applySpans(data, []spanEdit{{insert, insert, header + quoteTOML(change.Key) + " = " + encoded + "\n"}}), nil
}

// PreviewTOMLEdit edits the same snapshot the caller used to select changes.
func PreviewTOMLEdit(path string, before []byte, edits []TOMLChange, summary string) (EditPreview, error) {
	after := string(before)
	var err error
	for _, edit := range edits {
		after, err = applyTOMLChange(after, edit)
		if err != nil {
			return EditPreview{}, err
		}
	}
	if _, err := ParseTOML([]byte(after)); err != nil {
		return EditPreview{}, err
	}
	var afterBytes []byte
	if before != nil || after != "" {
		afterBytes = []byte(after)
	}
	return NewEditPreview(path, before, afterBytes, summary), nil
}
