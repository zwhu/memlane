package daemon

import (
	"bytes"
	"errors"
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
	{regexp.MustCompile(`(?i)((?:Bearer|Basic)[ \t]+)\S+`), `${1}[REDACTED]`},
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
	file, _, err := openRegularFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, true)
	if err != nil {
		return nil, err
	}
	if err := file.Chmod(0o600); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

// TrimServiceLog copies up to limit trailing bytes into path+".previous" and
// truncates path in place so active O_APPEND child descriptors keep the inode.
func (r *LogRedactor) TrimServiceLog(path string, limit int64) error {
	limit = positiveOr(limit, DefaultLogLimitBytes)
	if !filepath.IsAbs(path) {
		return errors.New("service log path must be absolute")
	}
	file, info, err := openRegularFile(path, os.O_RDWR, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	if info.Size() <= limit {
		return nil
	}
	tail, err := readBoundedLogTail(file, info.Size(), limit)
	if err != nil {
		return err
	}

	prev, _, err := openRegularFile(path+".previous", os.O_WRONLY|os.O_CREATE, true)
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

	return file.Truncate(0)
}

// TrimServiceLogDir trims all direct regular *.log files inside a private log directory
// while preserving live inodes and skipping symlinks or non-regular entries.
func (r *LogRedactor) TrimServiceLogDir(dir string, limit int64, skip ...string) error {
	if !filepath.IsAbs(dir) {
		return errors.New("service log directory must be absolute")
	}
	if err := checkPrivateLogDir(dir); !errors.Is(err, os.ErrNotExist) && err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var trimErr error
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.Type().IsRegular() && strings.HasSuffix(path, ".log") && !slices.Contains(skip, path) {
			trimErr = errors.Join(trimErr, r.TrimServiceLog(path, limit))
		}
	}
	return trimErr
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

func (r *LogRedactor) RedactBytes(raw []byte) []byte {
	return []byte(r.RedactLine(string(raw)))
}

func (r *LogRedactor) RedactLine(line string) string {
	rules := redactionRules
	if r != nil {
		rules = slices.Concat(rules, r.ExtraRedactPatterns)
	}
	for _, rule := range rules {
		if rule.Pattern != nil {
			line = rule.Pattern.ReplaceAllString(line, rule.Replacement)
		}
	}
	return line
}

// ReadLogTail reads trailing redacted lines from a private regular log file.
func (r *LogRedactor) ReadLogTail(path string, maxLines int, maxBytes int64) ([]string, error) {
	maxLines = positiveOr(maxLines, 50)
	maxBytes = positiveOr(maxBytes, 64*1024)
	if !filepath.IsAbs(path) {
		return nil, errors.New("service log path must be absolute")
	}
	f, info, err := openRegularFile(path, os.O_RDONLY, true)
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
	for line := range strings.SplitSeq(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			nonEmpty = append(nonEmpty, r.RedactLine(line))
		}
	}
	return nonEmpty[max(0, len(nonEmpty)-maxLines):], nil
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
	_, lineAligned, _ := bytes.Cut(raw, []byte{'\n'})
	return lineAligned, nil
}

func RedactLogLine(line string) string {
	return (*LogRedactor)(nil).RedactLine(line)
}
