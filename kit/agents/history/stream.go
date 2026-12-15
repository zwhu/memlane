package history

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/kit/agents"
)

type jsonObject = map[string]any

const (
	interruptedMarker     = "[Request interrupted by user"
	maxTurnReadCandidates = 512
)

var (
	uuidPattern     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	tailUUIDPattern = regexp.MustCompile(`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)
	roleNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

	nonRequestPrefixes = []string{
		"<command-",
		"<local-command",
		"<task-notification",
		"<system-reminder",
		"Caveat:",
		interruptedMarker,
	}

	codexInjectedPrefixes = []string{
		"<environment_context",
		"<permissions",
		"<INSTRUCTIONS>",
		"<user_instructions",
		"<turn_aborted",
		"<collaboration_mode",
		"<apps_instructions",
		"<skills_instructions",
		"# AGENTS.md instructions",
	}
)

// ParseFileStream streams src from either offset 0 or opts.Cursor.ResumeByteOffset
// after verifying head and boundary fingerprints, emitting completed QA turns and
// optional tool traces while holding back incomplete trailing lines or in-flight turns.
func ParseFileStream(ctx context.Context, src SourceFile, opts ParseOptions, cb ParseCallbacks) (ParseResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ParseResult{}, err
	}
	kind := NormalizeAgentKind(src.AgentKind)
	if !IsSupportedKind(kind) {
		return ParseResult{}, fmt.Errorf("%w: %q", ErrUnsupportedAgent, src.AgentKind)
	}
	sourcePath := strings.TrimSpace(src.SourcePath)
	if !filepath.IsAbs(sourcePath) {
		return ParseResult{}, fmt.Errorf("%w: non-absolute path %q", ErrInvalidSource, src.SourcePath)
	}
	if kind == agents.HostCodex || kind == agents.HostTraeX {
		if dbPath, threadID, ok := splitSQLiteThreadSourcePath(sourcePath); ok {
			src.AgentKind = kind
			return parseCodexSQLiteThread(ctx, src, dbPath, threadID, opts, cb)
		}
	}
	f, info, err := openRegularNoFollow(sourcePath)
	if err != nil {
		return ParseResult{}, err
	}
	defer f.Close()

	dev, ino := statDeviceInode(info)
	fileSize := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	headBytes, err := readAtBounded(f, 0, min(fileSize, maxHeaderPeekBytes))
	if err != nil {
		return ParseResult{}, err
	}
	headSum := agents.SHA256Hex(headBytes[:min(int64(len(headBytes)), headFingerprintBytes)])

	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}

	var (
		resumeOffset  int64
		baseTurnIndex int
		prevLastMsgID string
		prevLastEvent string
		prevCWD       string
		resetFromZero bool
	)
	if cur := opts.Cursor; cur != nil {
		prevPrefixLen := min(cur.FileSize, headFingerprintBytes)
		resumeValid := cur.FileSize >= 0 &&
			cur.FileSize <= fileSize &&
			cur.ResumeByteOffset >= 0 &&
			cur.ResumeByteOffset <= cur.FileSize &&
			cur.HeadFingerprint != "" &&
			int64(len(headBytes)) >= prevPrefixLen &&
			cur.HeadFingerprint == agents.SHA256Hex(headBytes[:prevPrefixLen])
		if resumeValid && cur.ResumeByteOffset > 0 {
			actualBoundary, bErr := computeBoundaryFingerprint(f, cur.ResumeByteOffset)
			if bErr != nil {
				return ParseResult{}, bErr
			}
			resumeValid = cur.BoundaryFingerprint != "" && cur.BoundaryFingerprint == actualBoundary
		}
		if resumeValid {
			resumeOffset = cur.ResumeByteOffset
			baseTurnIndex = max(0, cur.NextTurnIndex)
			prevLastMsgID = cur.LastMessageID
			prevLastEvent = cur.LastEventAt
			prevCWD = cleanAbsPath(cur.CurrentCWD)
		} else if cur.ResumeByteOffset > 0 || cur.FileSize > 0 || cur.HeadFingerprint != "" {
			resetFromZero = true
		}
	}

	src.AgentKind = kind
	src.SourcePath = filepath.Clean(sourcePath)
	src.Device = dev
	src.Inode = ino
	src.FileSize = fileSize
	src.MtimeNS = mtimeNS
	src.HeadFingerprint = headSum

	st := &streamState{
		ctx:             ctx,
		src:             src,
		file:            f,
		headBytes:       headBytes,
		opts:            opts,
		cb:              cb,
		maxLineBytes:    maxLine,
		resumeOffset:    resumeOffset,
		committedOffset: resumeOffset,
		nextTurnIndex:   baseTurnIndex,
		lastMessageID:   prevLastMsgID,
		lastEventAt:     prevLastEvent,
		currentCWD:      prevCWD,
		committedCWD:    prevCWD,
		diagnostics:     ParseDiagnostics{ResetFromZero: resetFromZero},
	}

	var parseErr error
	switch kind {
	case agents.HostCodex, agents.HostTraeX:
		parseErr = parseCodexStream(st)
	case agents.HostClaudeCode:
		parseErr = parseClaudeStream(st)
	case agents.HostPi:
		parseErr = parsePiStream(st)
	case agents.HostAntigravity:
		parseErr = parseAntigravityStream(st)
	default:
		return ParseResult{}, fmt.Errorf("%w: %q", ErrUnsupportedAgent, kind)
	}
	if parseErr != nil {
		return ParseResult{}, parseErr
	}
	if err := st.ensureMetaEmitted(); err != nil {
		return ParseResult{}, err
	}

	safeResume := st.committedOffset
	hasOpen := st.hasOpenTurn || st.partialTail
	cursorCWD := cmp.Or(st.currentCWD, st.committedCWD, st.meta.WorkspacePath)
	if st.hasOpenTurn && st.openTurnStartOffset >= resumeOffset && st.openTurnStartOffset <= st.committedOffset {
		safeResume = st.openTurnStartOffset
		cursorCWD = cmp.Or(st.openTurnPreCWD, st.committedCWD, st.meta.WorkspacePath)
	}
	if safeResume < 0 {
		safeResume = 0
	}
	if safeResume > fileSize {
		safeResume = fileSize
	}
	if safeResume < fileSize {
		hasOpen = true
	}

	boundarySum, err := computeBoundaryFingerprint(f, safeResume)
	if err != nil {
		return ParseResult{}, err
	}

	if st.lastEventAt != "" {
		st.meta.LastEventAt = maxTimestamp(st.meta.LastEventAt, st.lastEventAt)
	}

	return ParseResult{
		Meta: st.meta,
		NextCursor: ImportCursor{
			AgentKind:           kind,
			SourcePath:          src.SourcePath,
			Device:              dev,
			Inode:               ino,
			FileSize:            fileSize,
			MtimeNS:             mtimeNS,
			HeadFingerprint:     headSum,
			ResumeByteOffset:    safeResume,
			BoundaryFingerprint: boundarySum,
			NextTurnIndex:       st.nextTurnIndex,
			LastMessageID:       st.lastMessageID,
			LastEventAt:         cmp.Or(st.lastEventAt, st.meta.LastEventAt),
			CurrentCWD:          cursorCWD,
			HasOpenTurn:         hasOpen,
		},
		Diagnostics: st.diagnostics,
	}, nil
}

type streamState struct {
	ctx                 context.Context
	src                 SourceFile
	file                *os.File
	headBytes           []byte
	opts                ParseOptions
	cb                  ParseCallbacks
	maxLineBytes        int64
	resumeOffset        int64
	committedOffset     int64
	openTurnStartOffset int64
	openTurnPreCWD      string
	hasOpenTurn         bool
	partialTail         bool
	meta                ParsedSessionMeta
	metaEmitted         bool
	nextTurnIndex       int
	nextTraceIndex      int
	lastMessageID       string
	lastEventAt         string
	currentCWD          string
	committedCWD        string
	diagnostics         ParseDiagnostics
}

func (st *streamState) initMeta(sessionID, parentID, role, workspace, title, startedAt string) {
	if strings.EqualFold(parentID, sessionID) {
		parentID, role = "", ""
	}
	resolvedWS := cmp.Or(cleanAbsPath(workspace), cleanAbsPath(st.src.WorkspacePath), st.currentCWD)
	st.meta = ParsedSessionMeta{
		AgentKind:       st.src.AgentKind,
		SessionID:       cmp.Or(strings.TrimSpace(sessionID), strings.TrimSpace(st.src.SessionIDHint), stemSessionID(st.src.SourcePath)),
		ParentSessionID: cmp.Or(strings.TrimSpace(parentID), strings.TrimSpace(st.src.ParentSessionIDHint)),
		SubagentRole:    cmp.Or(strings.TrimSpace(role), strings.TrimSpace(st.src.SubagentRoleHint)),
		WorkspacePath:   resolvedWS,
		HostTitle:       cmp.Or(strings.TrimSpace(title), strings.TrimSpace(st.src.TitleHint)),
		StartedAt:       normalizeTimestamp(cmp.Or(startedAt, st.src.StartedAtHint)),
	}
	if st.currentCWD == "" {
		st.currentCWD = resolvedWS
	}
	if st.committedCWD == "" {
		st.committedCWD = st.currentCWD
	}
	if strings.EqualFold(st.meta.ParentSessionID, st.meta.SessionID) {
		st.meta.ParentSessionID = ""
		st.meta.SubagentRole = ""
	}
}

func (st *streamState) observeTime(stamp string) string {
	norm := normalizeTimestamp(stamp)
	if norm == "" {
		return ""
	}
	if st.meta.StartedAt == "" || timestampBefore(norm, st.meta.StartedAt) {
		st.meta.StartedAt = norm
	}
	st.meta.LastEventAt = maxTimestamp(st.meta.LastEventAt, norm)
	return norm
}

func (st *streamState) ensureMetaEmitted() error {
	if st.metaEmitted {
		return nil
	}
	st.metaEmitted = true
	if st.cb.OnMeta != nil {
		return st.cb.OnMeta(st.meta)
	}
	return nil
}

func (st *streamState) emitTraces(traces []ParsedToolTrace) error {
	if len(traces) == 0 {
		return nil
	}
	if err := st.ensureMetaEmitted(); err != nil {
		return err
	}
	for _, tr := range traces {
		tr.TraceIndex = st.nextTraceIndex
		st.nextTraceIndex++
		if tr.EventAt != "" {
			st.lastEventAt = maxTimestamp(st.lastEventAt, tr.EventAt)
			st.meta.LastEventAt = maxTimestamp(st.meta.LastEventAt, tr.EventAt)
		}
		if st.opts.IncludeToolTraces && st.cb.OnTrace != nil {
			if err := st.cb.OnTrace(tr); err != nil {
				return err
			}
		}
	}
	return nil
}

func (st *streamState) emitTurn(turn ParsedTurn, traces []ParsedToolTrace) error {
	if err := st.ensureMetaEmitted(); err != nil {
		return err
	}
	if err := st.emitTraces(traces); err != nil {
		return err
	}
	turn.TurnIndex = st.nextTurnIndex
	st.nextTurnIndex++
	st.lastMessageID = turn.MessageID
	eventStamp := cmp.Or(turn.AnswerAt, turn.PromptAt)
	if eventStamp != "" {
		st.lastEventAt = maxTimestamp(st.lastEventAt, eventStamp)
		st.meta.LastEventAt = maxTimestamp(st.meta.LastEventAt, eventStamp)
	}
	if turn.PromptAt != "" && (st.meta.StartedAt == "" || timestampBefore(turn.PromptAt, st.meta.StartedAt)) {
		st.meta.StartedAt = turn.PromptAt
	}
	if st.cb.OnTurn != nil {
		return st.cb.OnTurn(turn)
	}
	return nil
}

func (st *streamState) newReader() (*jsonlLineReader, error) {
	if _, err := st.file.Seek(st.resumeOffset, io.SeekStart); err != nil {
		return nil, err
	}
	return newJSONLLineReader(st.file, st.resumeOffset, st.maxLineBytes), nil
}

type lineRecord struct {
	raw       []byte
	startOff  int64
	endOff    int64
	oversized bool
}

type jsonlLineReader struct {
	r            *bufio.Reader
	pos          int64
	maxLineBytes int64
	partialTail  bool
}

func newJSONLLineReader(r io.Reader, startOffset, maxLineBytes int64) *jsonlLineReader {
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultMaxLineBytes
	}
	return &jsonlLineReader{
		r:            bufio.NewReaderSize(r, 64<<10),
		pos:          startOffset,
		maxLineBytes: maxLineBytes,
	}
}

func (lr *jsonlLineReader) next() (lineRecord, bool, error) {
	startOff := lr.pos
	var (
		buf       []byte
		consumed  int64
		oversized bool
	)
	for {
		frag, err := lr.r.ReadSlice('\n')
		if err == nil {
			consumed += int64(len(frag))
			lr.pos = startOff + consumed
			if oversized {
				return lineRecord{startOff: startOff, endOff: lr.pos, oversized: true}, true, nil
			}
			var raw []byte
			if len(buf) == 0 {
				raw = trimCRLF(frag)
				if int64(len(raw)) > lr.maxLineBytes {
					return lineRecord{startOff: startOff, endOff: lr.pos, oversized: true}, true, nil
				}
				return lineRecord{raw: bytes.Clone(raw), startOff: startOff, endOff: lr.pos}, true, nil
			}
			payloadLen := int64(len(buf)) + int64(len(trimCRLF(frag)))
			if payloadLen > lr.maxLineBytes {
				return lineRecord{startOff: startOff, endOff: lr.pos, oversized: true}, true, nil
			}
			buf = append(buf, trimCRLF(frag)...)
			return lineRecord{raw: buf, startOff: startOff, endOff: lr.pos}, true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			consumed += int64(len(frag))
			if !oversized {
				if int64(len(buf))+int64(len(frag)) > lr.maxLineBytes {
					oversized = true
					buf = nil
				} else {
					buf = append(buf, frag...)
				}
			}
			continue
		}
		if errors.Is(err, io.EOF) {
			if consumed > 0 || len(frag) > 0 {
				// Do not advance pos past a partial line without trailing '\n'.
				lr.partialTail = true
			}
			return lineRecord{}, false, nil
		}
		return lineRecord{}, false, err
	}
}

func trimCRLF(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte{'\n'})
	return bytes.TrimSuffix(line, []byte{'\r'})
}

func openRegularNoFollow(filePath string) (*os.File, os.FileInfo, error) {
	if !filepath.IsAbs(filePath) {
		return nil, nil, fmt.Errorf("%w: %q", ErrInvalidSource, filePath)
	}
	f, info, err := agents.OpenVerifiedRegularFile(filePath, func(fi os.FileInfo) bool {
		return fi.Mode().IsRegular()
	})
	if err != nil {
		return nil, nil, err
	}
	return f, info, nil
}

func verifyNoSymlinkBetween(rootDir, targetPath string) error {
	cleanRoot := filepath.Clean(rootDir)
	cleanTarget := filepath.Clean(targetPath)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: %s outside %s", ErrInvalidSource, targetPath, rootDir)
	}
	if rel == "." {
		return nil
	}
	cur := cleanRoot
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink component %s", ErrInvalidSource, cur)
		}
	}
	return nil
}

func readAtBounded(f *os.File, offset, count int64) ([]byte, error) {
	if count <= 0 {
		return nil, nil
	}
	buf := make([]byte, count)
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

func computeBoundaryFingerprint(f *os.File, offset int64) (string, error) {
	if offset <= 0 {
		return "", nil
	}
	start := max(int64(0), offset-boundaryFingerprintBytes)
	window, err := readAtBounded(f, start, offset-start)
	if err != nil {
		return "", err
	}
	return agents.SHA256Hex(window), nil
}

func statDeviceInode(info os.FileInfo) (uint64, uint64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), uint64(st.Ino)
	}
	return 0, 0
}

func cleanAbsPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !filepath.IsAbs(trimmed) || strings.IndexByte(trimmed, 0) >= 0 {
		return ""
	}
	return filepath.Clean(trimmed)
}

func stemSessionID(filePath string) string {
	base := filepath.Base(filePath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if m := tailUUIDPattern.FindStringSubmatch(stem); m != nil {
		return m[1]
	}
	return stem
}

func isUUID(s string) bool          { return uuidPattern.MatchString(strings.TrimSpace(s)) }
func isValidRoleName(s string) bool { return roleNamePattern.MatchString(strings.TrimSpace(s)) }

func stringField(in jsonObject, keys ...string) string {
	return strings.TrimSpace(rawStringField(in, keys...))
}

func rawStringField(in jsonObject, keys ...string) string {
	if in == nil {
		return ""
	}
	for _, key := range keys {
		if val, ok := in[key].(string); ok && strings.TrimSpace(val) != "" {
			return val
		}
	}
	return ""
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	var end int
	for i := range s {
		if i > maxBytes {
			break
		}
		end = i
	}
	_, size := utf8.DecodeRuneInString(s[end:])
	if end+size <= maxBytes {
		return s[:end+size]
	}
	return s[:end]
}

func hasAnyPrefix(text string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool {
		return strings.HasPrefix(text, prefix)
	})
}

func hashedTurnID(fields ...string) string {
	raw, err := json.Marshal(fields)
	if err != nil {
		raw = []byte(strings.Join(fields, "\x00"))
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("turn:%x", sum[:12])
}

func parseTimestamp(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	} {
		if ts, err := time.Parse(layout, trimmed); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}

func normalizeTimestamp(raw string) string {
	if ts, ok := parseTimestamp(raw); ok {
		return ts.UTC().Format(time.RFC3339Nano)
	}
	return ""
}

func unixMillisTimestamp(raw any) string {
	switch v := raw.(type) {
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			return time.UnixMilli(int64(v)).UTC().Format(time.RFC3339Nano)
		}
	case json.Number:
		if ms, err := v.Int64(); err == nil && ms > 0 {
			return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
		}
	}
	return ""
}

func timestampBefore(a, b string) bool {
	ta, oka := parseTimestamp(a)
	tb, okb := parseTimestamp(b)
	if oka && okb {
		return ta.Before(tb)
	}
	return a != "" && b != "" && a < b
}

func maxTimestamp(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	if timestampBefore(a, b) {
		return b
	}
	return a
}

func extractBlockText(content any, assistantOnlyText bool) string {
	switch v := content.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var parts []string
		for _, block := range v {
			switch b := block.(type) {
			case string:
				if strings.TrimSpace(b) != "" {
					parts = append(parts, b)
				}
			case jsonObject:
				switch stringField(b, "type") {
				case "input_text":
					if assistantOnlyText {
						continue
					}
				case "text", "output_text", "Text":
				default:
					continue
				}
				if txt, ok := b["text"].(string); ok && strings.TrimSpace(txt) != "" {
					parts = append(parts, txt)
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	default:
		return ""
	}
}

func hasToolResultBlock(content any) bool {
	blocks, _ := content.([]any)
	return slices.ContainsFunc(blocks, func(block any) bool {
		fields, _ := block.(jsonObject)
		return stringField(fields, "type") == "tool_result"
	})
}

func mediaOnlyPromptPlaceholder(imageCount, otherCount int) string {
	switch {
	case imageCount > 0 && otherCount == 0:
		if imageCount == 1 {
			return "[图片]"
		}
		return fmt.Sprintf("[图片 ×%d]", imageCount)
	case imageCount+otherCount > 0:
		total := imageCount + otherCount
		if total == 1 {
			return "[附件]"
		}
		return fmt.Sprintf("[附件 ×%d]", total)
	default:
		return ""
	}
}

func isImageMimeOrPath(mime, uri string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime != "" {
		return strings.HasPrefix(mime, "image/")
	}
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(uri), "data:image/") {
		return true
	}
	if cut := strings.IndexAny(uri, "?#"); cut >= 0 {
		uri = uri[:cut]
	}
	switch strings.ToLower(filepath.Ext(uri)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".heic", ".heif", ".bmp", ".avif", ".tif", ".tiff":
		return true
	default:
		return false
	}
}

func transcriptMediaPlaceholder(content any) string {
	blocks, ok := content.([]any)
	if !ok {
		return ""
	}
	var images, others int
	for _, block := range blocks {
		b, ok := block.(jsonObject)
		if !ok {
			continue
		}
		switch strings.ToLower(stringField(b, "type")) {
		case "image", "input_image", "local_image", "image_url":
			images++
		case "input_file", "file", "document", "audio", "input_audio", "video":
			mime := stringField(b, "mime_type", "mimeType", "media_type")
			uri := stringField(b, "uri", "url", "path", "file_url")
			if isImageMimeOrPath(mime, uri) {
				images++
			} else {
				others++
			}
		}
	}
	return mediaOnlyPromptPlaceholder(images, others)
}

func payloadMediaPlaceholder(payload jsonObject) string {
	if payload == nil {
		return ""
	}
	if ph := transcriptMediaPlaceholder(payload["content"]); ph != "" {
		return ph
	}
	var images, others int
	for _, spec := range []struct {
		key          string
		defaultImage bool
	}{
		{key: "images", defaultImage: true},
		{key: "local_images", defaultImage: true},
		{key: "media", defaultImage: false},
	} {
		img, oth := countMediaItems(payload[spec.key], spec.defaultImage)
		images += img
		others += oth
	}
	return mediaOnlyPromptPlaceholder(images, others)
}

func countMediaItems(raw any, defaultImage bool) (images, others int) {
	addURI := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if defaultImage || isImageMimeOrPath("", s) {
			images++
		} else {
			others++
		}
	}
	switch list := raw.(type) {
	case []string:
		for _, item := range list {
			addURI(item)
		}
	case []any:
		for _, item := range list {
			switch v := item.(type) {
			case string:
				addURI(v)
			case jsonObject:
				if len(v) == 0 {
					continue
				}
				mime := stringField(v, "mime_type", "mimeType", "media_type")
				uri := stringField(v, "uri", "url", "image_url", "path", "data")
				typ := strings.ToLower(stringField(v, "type"))
				if mime == "" && uri == "" && typ == "" {
					continue
				}
				if defaultImage || typ == "image" || typ == "input_image" || typ == "local_image" || typ == "image_url" || isImageMimeOrPath(mime, uri) {
					images++
				} else {
					others++
				}
			}
		}
	}
	return images, others
}

func isSelfCaptureTool(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if rest, ok := strings.CutPrefix(lower, "mcp__"); ok {
		server, tool, found := strings.Cut(rest, "__")
		return found && tool != "" && (server == "memlane" || server == "cognee" ||
			server == "memlane-cognee" || server == "memlane_cognee" || server == "memlane-memory")
	}
	for _, server := range []string{"memlane", "cognee"} {
		if rest, ok := strings.CutPrefix(lower, "mcp_"+server+"_"); ok {
			switch rest {
			case "health", "remember", "remember_status", "recall", "read_archive", "query_file_reads":
				return true
			}
			return false
		}
		if rest, ok := strings.CutPrefix(lower, server+"_"); ok && rest != "" {
			return true
		}
		for _, sep := range []string{".", ":"} {
			if rest, ok := strings.CutPrefix(lower, server+sep); ok && rest != "" {
				return true
			}
		}
	}
	return false
}

func isShellToolName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "shell", "shell_command", "exec_command", "run_command", "terminal", "commandexecution":
		return true
	default:
		return false
	}
}

func coerceParamsMap(raw any) map[string]any {
	switch v := raw.(type) {
	case nil:
		return map[string]any{}
	case map[string]any:
		return v
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "{") {
			var parsed map[string]any
			if json.Unmarshal([]byte(trimmed), &parsed) == nil && parsed != nil {
				return parsed
			}
		}
		if trimmed == "" {
			return map[string]any{}
		}
		return map[string]any{"input": v}
	default:
		return map[string]any{"input": v}
	}
}

func classifyToolResultStatus(hostKind, toolName string, params map[string]any, result any, explicitErr bool, errText string) (string, string) {
	if explicitErr || strings.TrimSpace(errText) != "" {
		return ToolStatusError, strings.TrimSpace(errText)
	}
	if obj, ok := result.(jsonObject); ok {
		if obj["is_error"] == true || obj["isError"] == true ||
			strings.EqualFold(stringField(obj, "status"), "error") ||
			strings.EqualFold(stringField(obj, "status"), "failed") {
			msg := cmp.Or(stringField(obj, "error_message", "errorMessage"), extractErrorField(obj["error"]))
			return ToolStatusError, msg
		}
		if code, hasCode := parseStructuredExitCode(obj); hasCode {
			if code == 0 {
				return ToolStatusSuccess, ""
			}
			if code == 1 && isBenignExitOneCommand(params) {
				return ToolStatusSuccess, ""
			}
			return ToolStatusError, cmp.Or(stringField(obj, "error_message", "errorMessage"), fmt.Sprintf("exit code %d", code))
		}
		if obj["is_error"] == false || obj["isError"] == false ||
			strings.EqualFold(stringField(obj, "status"), "success") ||
			strings.EqualFold(stringField(obj, "status"), "ok") {
			return ToolStatusSuccess, ""
		}
	}
	if (hostKind == agents.HostCodex || hostKind == agents.HostTraeX) && isShellToolName(toolName) {
		return ToolStatusUnknown, ""
	}
	return ToolStatusSuccess, ""
}

func extractErrorField(v any) string {
	switch detail := v.(type) {
	case string:
		return strings.TrimSpace(detail)
	case jsonObject:
		return stringField(detail, "message", "detail")
	default:
		return ""
	}
}

func parseStructuredExitCode(obj jsonObject) (int, bool) {
	if code, ok := parseExitCodeField(obj); ok {
		return code, true
	}
	if meta, ok := obj["metadata"].(jsonObject); ok {
		return parseExitCodeField(meta)
	}
	return 0, false
}

func parseExitCodeField(obj jsonObject) (int, bool) {
	for _, key := range []string{"exit_code", "exitCode"} {
		switch v := obj[key].(type) {
		case float64:
			if v == math.Trunc(v) {
				return int(v), true
			}
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return int(n), true
			}
		}
	}
	return 0, false
}

func isBenignExitOneCommand(params map[string]any) bool {
	cmd := stringField(params, "command", "cmd", "CommandLine", "input")
	fields := strings.Fields(strings.TrimSpace(cmd))
	if len(fields) == 0 {
		return false
	}
	switch path.Base(fields[0]) {
	case "grep", "rg", "diff":
		return !strings.ContainsAny(cmd, "|&;<>`$()")
	default:
		return false
	}
}

func (st *streamState) appendTrailingReadCandidates(cands []RawReadCandidate) {
	st.meta.TrailingReadCandidates = appendTrailingCandidatesBounded(st.meta.TrailingReadCandidates, cands)
}

func sameReadCandidateKey(a, b RawReadCandidate) bool {
	return a.ToolName == b.ToolName &&
		a.Command == b.Command &&
		a.CWD == b.CWD &&
		slices.Equal(a.PathArgs, b.PathArgs)
}

func appendRawReadCandidate(dst []RawReadCandidate, cand RawReadCandidate) []RawReadCandidate {
	for _, existing := range dst {
		if sameReadCandidateKey(existing, cand) {
			return dst
		}
	}
	if len(dst) >= maxTurnReadCandidates {
		return dst
	}
	return append(dst, cand)
}

func appendTrailingCandidatesBounded(dst []RawReadCandidate, cands []RawReadCandidate) []RawReadCandidate {
	for _, cand := range cands {
		dst = appendRawReadCandidate(dst, cand)
	}
	return dst
}

var (
	rawCandidatePathKeys = []string{
		"path",
		"file_path",
		"filepath",
		"target_file",
		"targetfile",
		"file",
		"filename",
		"absolute_path",
		"absolutepath",
		"notebook_path",
		"notebookpath",
	}
	rawCandidatePathSliceKeys = []string{
		"paths",
		"file_paths",
		"filepaths",
		"files",
	}
	rawCandidateCommandKeys = []string{
		"command",
		"cmd",
		"command_line",
		"commandline",
		"input",
	}
	rawCandidateExecCommandKeys = []string{
		"command",
		"cmd",
		"command_line",
		"commandline",
		"code",
		"script",
		"input",
	}
	rawCandidateCWDKeys = []string{
		"cwd",
		"workdir",
		"working_directory",
		"workingdirectory",
		"working_dir",
		"workingdir",
	}
)

func isExcludedNonReadTool(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return true
	}
	if rest, ok := strings.CutPrefix(lower, "mcp__"); ok {
		if _, tool, found := strings.Cut(rest, "__"); found && tool != "" {
			lower = tool
		}
	}
	if idx := strings.LastIndexAny(lower, ".:/"); idx >= 0 && idx+1 < len(lower) {
		lower = lower[idx+1:]
	}
	switch lower {
	case "edit", "edit_file", "multi_edit", "multiedit",
		"write", "write_file", "write_to_file",
		"replace_file_content", "multi_replace_file_content",
		"filechange", "apply_patch", "delete_file",
		"grep", "grep_search", "glob", "find_by_name", "list_dir":
		return true
	default:
		return false
	}
}

func isRelevantCandidateArgKey(key string) bool {
	lk := strings.ToLower(strings.TrimSpace(key))
	return slices.Contains(rawCandidatePathKeys, lk) ||
		slices.Contains(rawCandidatePathSliceKeys, lk) ||
		slices.Contains(rawCandidateExecCommandKeys, lk) ||
		slices.Contains(rawCandidateCWDKeys, lk)
}

func extractRawReadCandidate(toolName string, params map[string]any, fallbackCWD string, afterError bool) (RawReadCandidate, bool) {
	toolName = strings.TrimSpace(toolName)
	if toolName == "" || isSelfCaptureTool(toolName) || isExcludedNonReadTool(toolName) || len(params) == 0 {
		return RawReadCandidate{}, false
	}

	lower := make(map[string]any, len(params))
	for k, v := range params {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" {
			continue
		}
		if _, exists := lower[lk]; !exists || k == lk {
			lower[lk] = v
		}
	}

	var pathArgs []string
	addPath := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || slices.Contains(pathArgs, trimmed) {
			return
		}
		pathArgs = append(pathArgs, trimmed)
	}

	for _, key := range rawCandidatePathKeys {
		if val, ok := lower[key].(string); ok {
			addPath(val)
		}
	}
	for _, key := range rawCandidatePathSliceKeys {
		switch items := lower[key].(type) {
		case []string:
			for _, item := range items {
				addPath(item)
			}
		case []any:
			for _, item := range items {
				if s, ok := item.(string); ok {
					addPath(s)
				}
			}
		}
	}

	cmdKeys := rawCandidateCommandKeys
	if strings.EqualFold(toolName, "exec") {
		cmdKeys = rawCandidateExecCommandKeys
	}
	var command string
	for _, key := range cmdKeys {
		val, exists := lower[key]
		if !exists || val == nil {
			continue
		}
		if s, ok := val.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				command = trimmed
				break
			}
			continue
		}
		if key == "input" || key == "code" || key == "script" {
			continue
		}
		if parts := stringSliceValue(val); len(parts) > 0 {
			if formatted := formatCommandFromArgv(parts); formatted != "" {
				command = formatted
				break
			}
		}
	}

	if len(pathArgs) == 0 && command == "" {
		return RawReadCandidate{}, false
	}

	var paramCWD string
	for _, key := range rawCandidateCWDKeys {
		if s, ok := lower[key].(string); ok {
			if abs := cleanAbsPath(s); abs != "" {
				paramCWD = abs
				break
			}
		}
	}

	return RawReadCandidate{
		ToolName:   toolName,
		Command:    command,
		PathArgs:   pathArgs,
		CWD:        cmp.Or(paramCWD, cleanAbsPath(fallbackCWD)),
		AfterError: afterError,
	}, true
}

func formatCommandFromArgv(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 3 {
		base := path.Base(parts[0])
		if (base == "sh" || base == "bash" || base == "zsh") && (parts[1] == "-c" || parts[1] == "-lc") {
			return strings.TrimSpace(parts[2])
		}
	}
	formatted := make([]string, 0, len(parts))
	for _, arg := range parts {
		if !strings.ContainsAny(arg, " \t\n\r'\"") {
			formatted = append(formatted, arg)
			continue
		}
		if strings.ContainsAny(arg, "'\x00\n\r") {
			return ""
		}
		formatted = append(formatted, "'"+arg+"'")
	}
	return strings.Join(formatted, " ")
}

func stringSliceValue(raw any) []string {
	switch list := raw.(type) {
	case []string:
		var out []string
		for _, item := range list {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		var out []string
		for _, item := range list {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func isToolCallErrorForReadCandidate(toolName, status string, result any) bool {
	if status == ToolStatusError {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(toolName), "exec") {
		return isExecResultError(result)
	}
	if status == ToolStatusSuccess {
		// Never sniff body text when structured status already confirmed success
		// or when a non-shell read tool returned without a host error flag.
		return false
	}
	// status == ToolStatusUnknown (e.g., Codex/TraeX plain-text shell output).
	if isShellToolName(toolName) {
		return isShellPlainTextError(result)
	}
	return false
}

func isExecResultError(result any) bool {
	switch v := result.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(strings.ToLower(trimmed), "script failed") {
			return true
		}
		return isShellPlainTextError(trimmed)
	case []any:
		for _, item := range v {
			var txt string
			switch b := item.(type) {
			case string:
				txt = b
			case jsonObject:
				txt, _ = b["text"].(string)
			}
			trimmed := strings.TrimSpace(txt)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(strings.ToLower(trimmed), "script failed") {
				return true
			}
			if strings.HasPrefix(trimmed, "{") {
				if obj, ok := decodeJSONLine([]byte(trimmed)); ok {
					if obj["is_error"] == true || obj["isError"] == true {
						return true
					}
					st := strings.ToLower(stringField(obj, "status"))
					if st == "error" || st == "failed" || st == "rejected" {
						return true
					}
					if code, hasCode := parseStructuredExitCode(obj); hasCode && code != 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

func isShellPlainTextError(result any) bool {
	var text string
	switch v := result.(type) {
	case string:
		text = v
	case jsonObject:
		if _, hasCode := parseStructuredExitCode(v); hasCode {
			return false
		}
		if v["is_error"] == false || v["isError"] == false {
			return false
		}
		s, _ := v["output"].(string)
		text = s
	default:
		return false
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	linesChecked := 0
	for line := range strings.SplitSeq(trimmed, "\n") {
		if linesChecked >= 12 {
			break
		}
		cur := strings.TrimSpace(line)
		if cur == "" {
			continue
		}
		linesChecked++
		lower := strings.ToLower(cur)
		if lower == "output:" || lower == "command output:" ||
			strings.HasPrefix(lower, "showing lines ") ||
			strings.HasPrefix(lower, "partial read (") {
			break
		}
		if code, matched := matchExitCodeHeaderLine(lower); matched {
			return code != 0
		}
	}
	// Check trailing non-empty line for hosts (e.g. TraeX Bash) that append "Exit code <N>" at the end.
	lastLine := lastNonEmptyLine(trimmed)
	if lastLine != "" {
		if code, matched := matchExactExitCodeTrailer(strings.ToLower(lastLine)); matched {
			return code != 0
		}
	}
	return false
}

func matchExitCodeHeaderLine(lower string) (int, bool) {
	for _, prefix := range []string{
		"command exited with code ",
		"process exited with code ",
		"exit code: ",
		"exit status ",
	} {
		if rest, ok := strings.CutPrefix(lower, prefix); ok {
			if code, parsed := parseLeadingInt(rest); parsed {
				return code, true
			}
		}
	}
	return 0, false
}

func matchExactExitCodeTrailer(lower string) (int, bool) {
	for _, prefix := range []string{
		"exit code: ",
		"exit code ",
		"command exited with code ",
		"process exited with code ",
		"exit status ",
	} {
		if rest, ok := strings.CutPrefix(lower, prefix); ok {
			rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "."))
			if n, err := strconv.Atoi(rest); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

func lastNonEmptyLine(s string) string {
	idx := len(s)
	for idx > 0 {
		nl := strings.LastIndexByte(s[:idx], '\n')
		line := strings.TrimSpace(s[nl+1 : idx])
		if line != "" {
			return line
		}
		if nl < 0 {
			break
		}
		idx = nl
	}
	return ""
}

func parseLeadingInt(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	end := 0
	if s[0] == '-' || s[0] == '+' {
		end = 1
	}
	startDigits := end
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == startDigits {
		return 0, false
	}
	n, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0, false
	}
	return n, true
}

func decodeJSONLine(raw []byte) (jsonObject, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj jsonObject
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	return obj, true
}
