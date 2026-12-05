package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// DefaultLogLimitBytes bounds an active service log file before tail rotation.
const DefaultLogLimitBytes int64 = 20 * 1024 * 1024

// RedactPattern defines a regular expression and its replacement template.
type RedactPattern struct {
	Pattern     *regexp.Regexp
	Replacement string
}

// LogRedactor applies the standard rules followed by ExtraRedactPatterns.
// A nil LogRedactor applies only the standard rules.
type LogRedactor struct {
	ExtraRedactPatterns []RedactPattern
}

func NewLogRedactor(extra ...RedactPattern) *LogRedactor {
	return &LogRedactor{ExtraRedactPatterns: slices.Clone(extra)}
}

var redactionRules = []RedactPattern{
	{regexp.MustCompile(`(?i)(Bearer[ \t]+)\S+`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)(Basic[ \t]+)\S+`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)(X-Api-Key[ \t]*:[ \t]*)\S+`), `${1}[REDACTED]`},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`), `sk-[REDACTED]`},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`), `[REDACTED]`},
	{regexp.MustCompile(`(?i)((?:https?|socks(?:4a?|5h?))://)[^/\s"'<>@]+@`), `${1}[REDACTED]@`},
	{regexp.MustCompile(`(?i)(\b(?:api[_-]?key|access[_-]?token|auth[_-]?token|token|secret|password)\b[ \t]*[=:][ \t]*)([^\s,;]+)`), `${1}[REDACTED]`},
}

// OpenPrivateLog opens or creates an append-only 0600 regular log file.
func OpenPrivateLog(path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("service log path must be absolute")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := checkPrivateLogDir(dir); err != nil {
		return nil, err
	}
	file, _, err := openRegularFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, true,
		"service log must be a private regular file")
	if err != nil {
		return nil, err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// TrimServiceLog copies up to limit trailing bytes into path+".previous" and
// truncates path in place so active O_APPEND child descriptors keep the inode.
func (r *LogRedactor) TrimServiceLog(path string, limit int64) error {
	if limit <= 0 {
		limit = DefaultLogLimitBytes
	}
	if !filepath.IsAbs(path) {
		return errors.New("service log path must be absolute")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("service log cannot be a symlink or non-regular file")
	}
	if info.Size() <= limit {
		return nil
	}

	source, srcInfo, err := openRegularFile(path, os.O_RDONLY, false, "service log must be a regular file")
	if err != nil {
		return err
	}
	defer source.Close()
	if srcInfo.Size() <= limit {
		return nil
	}
	tail, err := readBoundedLogTail(source, srcInfo.Size(), limit)
	if err != nil {
		return err
	}

	prev, _, err := openRegularFile(path+".previous", os.O_WRONLY|os.O_CREATE, false,
		"previous log path must be a regular file")
	if err != nil {
		return err
	}
	if err := prev.Truncate(0); err != nil {
		_ = prev.Close()
		return err
	}
	if err := writePrivateFile(prev, r.RedactBytes(tail)); err != nil {
		return err
	}

	target, targetInfo, err := openRegularFile(path, os.O_WRONLY, false, "service log must be a regular file")
	if err != nil {
		return err
	}
	defer target.Close()
	if !os.SameFile(srcInfo, targetInfo) {
		return errors.New("service log changed during rotation")
	}
	if err := target.Truncate(0); err != nil {
		return fmt.Errorf("truncate service log: %w", err)
	}
	return nil
}

// TrimServiceLogDir trims all direct regular *.log files inside a private log directory
// while preserving live inodes and skipping symlinks or non-regular entries.
func (r *LogRedactor) TrimServiceLogDir(dir string, limit int64) error {
	return r.trimServiceLogDir(dir, limit, nil)
}

func (r *LogRedactor) trimServiceLogDir(dir string, limit int64, redactors map[string]*LogRedactor) error {
	if !filepath.IsAbs(dir) {
		return errors.New("service log directory must be absolute")
	}
	if err := checkPrivateLogDir(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".log") || entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(dir, name)
		redactor, ok := redactors[path]
		if !ok {
			redactor = r
		}
		if trimErr := redactor.TrimServiceLog(path, limit); trimErr != nil {
			errs = append(errs, trimErr)
		}
	}
	return errors.Join(errs...)
}

func checkPrivateLogDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("service log directory must be private and non-symlink")
	}
	return nil
}

// applyRedaction keeps byte and string redaction on the same rule sequence.
func applyRedaction[T ~string | ~[]byte](r *LogRedactor, value T, replace func(*regexp.Regexp, T, string) T) T {
	for _, rule := range redactionRules {
		value = replace(rule.Pattern, value, rule.Replacement)
	}
	if r != nil {
		for _, rule := range r.ExtraRedactPatterns {
			if rule.Pattern != nil {
				value = replace(rule.Pattern, value, rule.Replacement)
			}
		}
	}
	return value
}

// RedactBytes strips bearer tokens, API keys, proxy credentials, and credential assignments
// from raw log bytes before persisting rotated tails.
func (r *LogRedactor) RedactBytes(raw []byte) []byte {
	return applyRedaction(r, raw, func(pattern *regexp.Regexp, value []byte, replacement string) []byte {
		return pattern.ReplaceAll(value, []byte(replacement))
	})
}

// RedactLine strips bearer tokens, API keys, and credential assignments.
func (r *LogRedactor) RedactLine(line string) string {
	return applyRedaction(r, line, (*regexp.Regexp).ReplaceAllString)
}

// ReadLogTail reads trailing redacted lines from a private regular log file.
func (r *LogRedactor) ReadLogTail(path string, maxLines int, maxBytes int64) ([]string, error) {
	if maxLines <= 0 {
		maxLines = 50
	}
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("service log path must be absolute")
	}
	f, info, err := openRegularFile(path, os.O_RDONLY, true, "service log must be a private regular file")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := readBoundedLogTail(f, info.Size(), maxBytes)
	if err != nil {
		return nil, err
	}

	var nonEmpty []string
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		nonEmpty = append(nonEmpty, r.RedactLine(line))
	}
	if len(nonEmpty) > maxLines {
		nonEmpty = nonEmpty[len(nonEmpty)-maxLines:]
	}
	return nonEmpty, nil
}

// readBoundedLogTail discards a split first line before redaction so a
// credential suffix cannot survive without its identifying prefix.
func readBoundedLogTail(file *os.File, size, limit int64) ([]byte, error) {
	if size <= limit {
		return io.ReadAll(io.LimitReader(file, size))
	}
	if _, err := file.Seek(size-limit-1, io.SeekStart); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) <= 1 {
		return nil, err
	}
	if raw[0] == '\n' {
		return raw[1:], nil
	}
	if end := bytes.IndexByte(raw[1:], '\n'); end >= 0 {
		return raw[end+2:], nil
	}
	return nil, nil
}

func RedactLogLine(line string) string {
	return (*LogRedactor)(nil).RedactLine(line)
}

func ReadLogTail(path string, maxLines int, maxBytes int64) ([]string, error) {
	return (*LogRedactor)(nil).ReadLogTail(path, maxLines, maxBytes)
}
