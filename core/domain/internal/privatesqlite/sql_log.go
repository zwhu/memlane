package privatesqlite

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

// SQLLogMode controls how SQL operations are recorded.
type SQLLogMode int

const (
	SQLLogOff SQLLogMode = iota
	// SQLLogFolded logs all writes, transactions, errors, slow queries, and
	// business reads while deduplicating repeated SQL text via event=sql_def,
	// folding fast background polls, and folding multi-row prepared batch loops inside transactions.
	SQLLogFolded
	// SQLLogRaw logs 100% of SQL operations inline without folding.
	SQLLogRaw
)

func (m SQLLogMode) String() string {
	switch m {
	case SQLLogFolded:
		return "folded"
	case SQLLogRaw:
		return "raw"
	default:
		return "off"
	}
}

const (
	DefaultSQLSlowThreshold     = 50 * time.Millisecond
	DefaultSQLPollFlushInterval = 60 * time.Second
	maxLoggedSQLBytes           = 8192
	maxSummarySQLBytes          = 140
	sqlLogTimeLayout            = "2006/01/02 15:04:05.000000"
)

// SQLLogConfig configures a process-wide SQL operation logger.
type SQLLogConfig struct {
	Writer        io.Writer
	Mode          SQLLogMode
	SlowThreshold time.Duration
	FlushInterval time.Duration
	// OnError receives a sanitized single-line summary whenever a SQL statement or
	// transaction fails, allowing daemon.log to mirror SQL failures without values.
	OnError func(summary string)
}

type foldedPollKey struct {
	tag  string
	pool string
	op   string
	qid  string
}

type foldedPollStat struct {
	windowStart time.Time
	count       int64
	totalDur    time.Duration
	maxDur      time.Duration
	rowsTotal   int64
	caller      string
	compacted   string
}

type txBatchKey struct {
	qid string
	op  string
}

type txBatchStat struct {
	order        int
	qid          string
	op           string
	count        int64
	totalDur     time.Duration
	maxDur       time.Duration
	openDur      time.Duration
	cursorDur    time.Duration
	hasCursor    bool
	rowsTotal    int64
	hasRows      bool
	affectedSum  int64
	hasAffected  bool
	argCount     int
	caller       string
	compactedSQL string
}

type fileStatter interface {
	Stat() (os.FileInfo, error)
}

// SQLLogger records SQLite statements and transactions without bound parameter values.
type SQLLogger struct {
	w             io.Writer
	mode          SQLLogMode
	slowThreshold time.Duration
	flushInterval time.Duration
	onError       func(string)
	now           func() time.Time

	txSeq atomic.Uint64

	mu           sync.Mutex
	closed       bool
	polls        map[foldedPollKey]*foldedPollStat
	knownQIDs    map[string]struct{}
	lastStatAt   time.Time
	lastFileSize int64
}

// NewSQLLogger builds a SQL logger with safe defaults.
func NewSQLLogger(cfg SQLLogConfig) *SQLLogger {
	mode := cfg.Mode
	if mode != SQLLogFolded && mode != SQLLogRaw {
		mode = SQLLogFolded
	}
	slow := cfg.SlowThreshold
	if slow <= 0 {
		slow = DefaultSQLSlowThreshold
	}
	flush := cfg.FlushInterval
	if flush <= 0 {
		flush = DefaultSQLPollFlushInterval
	}
	w := cfg.Writer
	if w == nil {
		w = io.Discard
	}
	return &SQLLogger{
		w:             w,
		mode:          mode,
		slowThreshold: slow,
		flushInterval: flush,
		onError:       cfg.OnError,
		now:           time.Now,
		polls:         make(map[foldedPollKey]*foldedPollStat),
		knownQIDs:     make(map[string]struct{}),
	}
}

func (l *SQLLogger) Mode() SQLLogMode             { return l.mode }
func (l *SQLLogger) SlowThreshold() time.Duration { return l.slowThreshold }
func (l *SQLLogger) nextTxID() uint64             { return l.txSeq.Add(1) }
func (l *SQLLogger) isSlow(d time.Duration) bool  { return d >= l.slowThreshold }
func formatDurationMS(d time.Duration) string {
	return fmt.Sprintf("%.3f", float64(d.Nanoseconds())/1e6)
}
func formatTimestamp(t time.Time) string { return t.Format(sqlLogTimeLayout) }

func sqlQueryID(compacted string) string {
	sum := sha256.Sum256([]byte(compacted))
	return hex.EncodeToString(sum[:4])
}

// detectLogTruncationLocked clears knownQIDs if live-inode log rotation truncated sql.log.
func (l *SQLLogger) detectLogTruncationLocked(now time.Time) {
	st, ok := l.w.(fileStatter)
	if !ok {
		return
	}
	if !l.lastStatAt.IsZero() && now.Sub(l.lastStatAt) < time.Second {
		return
	}
	l.lastStatAt = now
	info, err := st.Stat()
	if err != nil {
		return
	}
	size := info.Size()
	if size < l.lastFileSize {
		clear(l.knownQIDs)
	}
	l.lastFileSize = size
}

func (l *SQLLogger) ensureSQLDefLocked(now time.Time, qid, op, caller, compacted string) {
	if l.mode != SQLLogFolded || qid == "" {
		return
	}
	l.detectLogTruncationLocked(now)
	if _, exists := l.knownQIDs[qid]; exists {
		return
	}
	l.knownQIDs[qid] = struct{}{}
	var b strings.Builder
	b.Grow(96 + len(compacted))
	b.WriteString(formatTimestamp(now))
	b.WriteString(" event=sql_def qid=")
	b.WriteString(qid)
	b.WriteString(" op=")
	b.WriteString(op)
	if caller != "" {
		b.WriteString(" caller=")
		b.WriteString(caller)
	}
	b.WriteString(" sql=")
	b.WriteString(strconv.Quote(compacted))
	b.WriteByte('\n')
	n, _ := io.WriteString(l.w, b.String())
	l.lastFileSize += int64(n)
}

func (l *SQLLogger) writeRawLocked(line string) {
	n, _ := io.WriteString(l.w, line)
	l.lastFileSize += int64(n)
}

// WriteBanner writes a lifecycle event line (such as logger startup) to sql.log.
func (l *SQLLogger) WriteBanner(fields string) {
	if l == nil {
		return
	}
	now := l.now()
	line := fmt.Sprintf("%s event=sql_logger %s\n", formatTimestamp(now), strings.TrimSpace(fields))
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.writeRawLocked(line)
	}
}

// Flush writes all accumulated folded background poll summaries immediately.
func (l *SQLLogger) Flush() {
	if l == nil {
		return
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.flushAllLocked(now)
}

// Close flushes pending folded poll summaries and stops further writes.
func (l *SQLLogger) Close() error {
	if l == nil {
		return nil
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.flushAllLocked(now)
	l.closed = true
	return nil
}

func (l *SQLLogger) flushKeyLocked(now time.Time, key foldedPollKey) {
	stat := l.polls[key]
	if stat == nil || stat.count == 0 {
		delete(l.polls, key)
		return
	}
	l.ensureSQLDefLocked(now, key.qid, key.op, stat.caller, stat.compacted)
	avg := time.Duration(int64(stat.totalDur) / stat.count)
	line := fmt.Sprintf("%s event=sql_poll_folded tag=%s pool=%s op=%s count=%d total_ms=%s avg_ms=%s max_ms=%s rows_total=%d qid=%s caller=%s\n",
		formatTimestamp(now),
		sanitizeToken(key.tag),
		sanitizeToken(key.pool),
		sanitizeToken(key.op),
		stat.count,
		formatDurationMS(stat.totalDur),
		formatDurationMS(avg),
		formatDurationMS(stat.maxDur),
		stat.rowsTotal,
		key.qid,
		stat.caller,
	)
	l.writeRawLocked(line)
	delete(l.polls, key)
}

func (l *SQLLogger) flushTagLocked(now time.Time, tag string) {
	for key := range l.polls {
		if key.tag == tag {
			l.flushKeyLocked(now, key)
		}
	}
}

func (l *SQLLogger) flushAllLocked(now time.Time) {
	for key := range l.polls {
		l.flushKeyLocked(now, key)
	}
}

type sqlEvent struct {
	pool           string
	tx             *txState
	txID           uint64
	op             string
	prepared       bool
	pollTag        string
	pollFoldAnyRow bool
	execDur        time.Duration
	openDur        time.Duration
	cursorDur      time.Duration
	hasCursor      bool
	rows           int64
	hasRows        bool
	rowsAffected   int64
	hasAffected    bool
	argCount       int
	caller         string
	query          string
	err            error
}

func (l *SQLLogger) logStatement(ev sqlEvent) {
	if l == nil {
		return
	}
	now := l.now()
	op := sanitizeToken(cmp.Or(ev.op, classifySQLOp(ev.query)))
	slow := l.isSlow(ev.execDur) || (ev.hasCursor && l.isSlow(ev.cursorDur))
	compacted := compactSQL(ev.query, maxLoggedSQLBytes)
	qid := sqlQueryID(compacted)
	pollKey := foldedPollKey{tag: ev.pollTag, pool: ev.pool, op: op, qid: qid}

	if l.mode == SQLLogFolded && ev.pollTag != "" && ev.txID == 0 && ev.err == nil && !slow && ev.hasRows && op == "SELECT" &&
		(ev.pollFoldAnyRow || ev.rows == 0) {
		l.mu.Lock()
		if !l.closed {
			stat := l.polls[pollKey]
			if stat == nil {
				stat = &foldedPollStat{windowStart: now, caller: ev.caller, compacted: compacted}
				l.polls[pollKey] = stat
			}
			stat.count++
			stat.totalDur += ev.execDur
			if ev.execDur > stat.maxDur {
				stat.maxDur = ev.execDur
			}
			stat.rowsTotal += ev.rows
			if stat.caller == "" {
				stat.caller = ev.caller
			}
			if now.Sub(stat.windowStart) >= l.flushInterval {
				l.flushKeyLocked(now, pollKey)
			}
		}
		l.mu.Unlock()
		return
	}

	// Fold repeated fast prepared statements inside an active transaction and flush
	// them cleanly before any unfolded statement or COMMIT/ROLLBACK.
	if l.mode == SQLLogFolded && ev.prepared && ev.tx != nil && ev.txID > 0 && ev.err == nil && !slow && ev.pollTag == "" {
		ev.tx.recordPreparedFast(qid, op, ev, compacted)
		return
	}

	var priorBatches []*txBatchStat
	if ev.tx != nil && ev.txID > 0 {
		priorBatches = ev.tx.drainBatches()
	}

	errCode := classifySQLError(ev.err)
	inlineSQL := l.mode == SQLLogRaw || slow || errCode != ""
	line := formatStatementLine(now, ev, op, qid, compacted, slow, errCode, inlineSQL)

	l.mu.Lock()
	if !l.closed {
		if len(priorBatches) > 0 {
			l.writeTxBatchesLocked(now, ev.pool, ev.txID, priorBatches)
		}
		if ev.pollTag != "" {
			l.flushTagLocked(now, ev.pollTag)
		}
		if !inlineSQL {
			l.ensureSQLDefLocked(now, qid, op, ev.caller, compacted)
		}
		l.writeRawLocked(line)
	}
	l.mu.Unlock()

	if errCode != "" && l.onError != nil {
		head := compactSQL(ev.query, maxSummarySQLBytes)
		summary := fmt.Sprintf("sql error pool=%s tx=%d op=%s elapsed_ms=%s args=%d err_code=%s caller=%s sql_head=%s",
			sanitizeToken(ev.pool), ev.txID, op, formatDurationMS(ev.execDur), ev.argCount, errCode, cmp.Or(ev.caller, "unknown"), strconv.Quote(head))
		l.onError(summary)
	}
}

func formatStatementLine(now time.Time, ev sqlEvent, op, qid, compacted string, slow bool, errCode string, inlineSQL bool) string {
	var b strings.Builder
	b.Grow(168 + len(compacted))
	b.WriteString(formatTimestamp(now))
	b.WriteString(" event=sql pool=")
	b.WriteString(sanitizeToken(ev.pool))
	b.WriteString(" tx=")
	b.WriteString(strconv.FormatUint(ev.txID, 10))
	b.WriteString(" op=")
	b.WriteString(op)
	if ev.prepared {
		b.WriteString(" prep=true")
	}
	if ev.pollTag != "" {
		b.WriteString(" poll=")
		b.WriteString(sanitizeToken(ev.pollTag))
	}
	b.WriteString(" slow=")
	b.WriteString(strconv.FormatBool(slow))
	b.WriteString(" elapsed_ms=")
	b.WriteString(formatDurationMS(ev.execDur))
	if ev.hasCursor {
		b.WriteString(" open_ms=")
		b.WriteString(formatDurationMS(ev.openDur))
		b.WriteString(" cursor_ms=")
		b.WriteString(formatDurationMS(ev.cursorDur))
	}
	if ev.hasRows {
		b.WriteString(" rows=")
		b.WriteString(strconv.FormatInt(ev.rows, 10))
	}
	if ev.hasAffected {
		b.WriteString(" rows_affected=")
		b.WriteString(strconv.FormatInt(ev.rowsAffected, 10))
	} else if !ev.hasRows && ev.err == nil && op != "PREPARE" {
		b.WriteString(" rows_affected=unknown")
	}
	b.WriteString(" args=")
	b.WriteString(strconv.Itoa(ev.argCount))
	if qid != "" {
		b.WriteString(" qid=")
		b.WriteString(qid)
	}
	if errCode != "" {
		b.WriteString(" err_code=")
		b.WriteString(errCode)
	}
	if ev.caller != "" {
		b.WriteString(" caller=")
		b.WriteString(ev.caller)
	}
	if inlineSQL {
		b.WriteString(" sql=")
		b.WriteString(strconv.Quote(compacted))
	}
	b.WriteByte('\n')
	return b.String()
}

type txEvent struct {
	pool     string
	txID     uint64
	op       string
	readOnly bool
	gateWait time.Duration
	beginDur time.Duration
	sqlDur   time.Duration
	endDur   time.Duration
	holdDur  time.Duration
	stmts    int64
	batches  []*txBatchStat
	caller   string
	err      error
}

func (l *SQLLogger) logTx(ev txEvent) {
	if l == nil {
		return
	}
	now := l.now()
	slow := l.isSlow(ev.holdDur) || l.isSlow(ev.gateWait+ev.holdDur)
	errCode := classifySQLError(ev.err)

	var b strings.Builder
	b.Grow(192)
	b.WriteString(formatTimestamp(now))
	b.WriteString(" event=sql_tx pool=")
	b.WriteString(sanitizeToken(ev.pool))
	b.WriteString(" tx=")
	b.WriteString(strconv.FormatUint(ev.txID, 10))
	b.WriteString(" op=")
	b.WriteString(ev.op)
	b.WriteString(" read_only=")
	b.WriteString(strconv.FormatBool(ev.readOnly))
	b.WriteString(" slow=")
	b.WriteString(strconv.FormatBool(slow))
	b.WriteString(" gate_wait_ms=")
	b.WriteString(formatDurationMS(ev.gateWait))
	b.WriteString(" begin_ms=")
	b.WriteString(formatDurationMS(ev.beginDur))
	if ev.op != "BEGIN" {
		b.WriteString(" exec_ms=")
		b.WriteString(formatDurationMS(ev.sqlDur))
		b.WriteString(" end_ms=")
		b.WriteString(formatDurationMS(ev.endDur))
		b.WriteString(" hold_ms=")
		b.WriteString(formatDurationMS(ev.holdDur))
		b.WriteString(" stmts=")
		b.WriteString(strconv.FormatInt(ev.stmts, 10))
	}
	if errCode != "" {
		b.WriteString(" err_code=")
		b.WriteString(errCode)
	}
	if ev.caller != "" {
		b.WriteString(" caller=")
		b.WriteString(ev.caller)
	}
	b.WriteByte('\n')
	line := b.String()

	l.mu.Lock()
	if !l.closed {
		l.writeTxBatchesLocked(now, ev.pool, ev.txID, ev.batches)
		l.writeRawLocked(line)
	}
	l.mu.Unlock()

	if errCode != "" && l.onError != nil {
		dur := ev.holdDur
		if ev.op == "BEGIN" {
			dur = ev.beginDur
		}
		summary := fmt.Sprintf("sql tx error pool=%s tx=%d op=%s elapsed_ms=%s gate_wait_ms=%s stmts=%d err_code=%s caller=%s",
			sanitizeToken(ev.pool), ev.txID, ev.op, formatDurationMS(dur), formatDurationMS(ev.gateWait), ev.stmts, errCode, cmp.Or(ev.caller, "unknown"))
		l.onError(summary)
	}
}

func (l *SQLLogger) flushOrphanTxBatches(pool string, txID uint64, batches []*txBatchStat) {
	if l == nil || len(batches) == 0 {
		return
	}
	now := l.now()
	l.mu.Lock()
	if !l.closed {
		l.writeTxBatchesLocked(now, pool, txID, batches)
	}
	l.mu.Unlock()
}

func (l *SQLLogger) writeTxBatchesLocked(now time.Time, pool string, txID uint64, batches []*txBatchStat) {
	for _, batch := range batches {
		l.ensureSQLDefLocked(now, batch.qid, batch.op, batch.caller, batch.compactedSQL)
		if batch.count == 1 {
			singleLine := formatStatementLine(now, sqlEvent{
				pool:         pool,
				txID:         txID,
				op:           batch.op,
				prepared:     true,
				execDur:      batch.totalDur,
				openDur:      batch.openDur,
				cursorDur:    batch.cursorDur,
				hasCursor:    batch.hasCursor,
				rows:         batch.rowsTotal,
				hasRows:      batch.hasRows,
				rowsAffected: batch.affectedSum,
				hasAffected:  batch.hasAffected,
				argCount:     batch.argCount,
				caller:       batch.caller,
			}, batch.op, batch.qid, batch.compactedSQL, false, "", false)
			l.writeRawLocked(singleLine)
			continue
		}
		avg := time.Duration(int64(batch.totalDur) / batch.count)
		var bb strings.Builder
		bb.Grow(168)
		bb.WriteString(formatTimestamp(now))
		bb.WriteString(" event=sql_batch_tx pool=")
		bb.WriteString(sanitizeToken(pool))
		bb.WriteString(" tx=")
		bb.WriteString(strconv.FormatUint(txID, 10))
		bb.WriteString(" op=")
		bb.WriteString(batch.op)
		bb.WriteString(" prep=true count=")
		bb.WriteString(strconv.FormatInt(batch.count, 10))
		bb.WriteString(" total_ms=")
		bb.WriteString(formatDurationMS(batch.totalDur))
		bb.WriteString(" avg_ms=")
		bb.WriteString(formatDurationMS(avg))
		bb.WriteString(" max_ms=")
		bb.WriteString(formatDurationMS(batch.maxDur))
		if batch.hasRows {
			bb.WriteString(" rows_total=")
			bb.WriteString(strconv.FormatInt(batch.rowsTotal, 10))
		}
		if batch.hasAffected {
			bb.WriteString(" rows_affected=")
			bb.WriteString(strconv.FormatInt(batch.affectedSum, 10))
		}
		bb.WriteString(" args=")
		bb.WriteString(strconv.Itoa(batch.argCount))
		bb.WriteString(" qid=")
		bb.WriteString(batch.qid)
		if batch.caller != "" {
			bb.WriteString(" caller=")
			bb.WriteString(batch.caller)
		}
		bb.WriteByte('\n')
		l.writeRawLocked(bb.String())
	}
}

var activeSQLLogger atomic.Pointer[SQLLogger]

// SetSQLLogger atomically installs l (or disables logging when l is nil) and
// returns the previously active logger.
func SetSQLLogger(l *SQLLogger) *SQLLogger {
	return activeSQLLogger.Swap(l)
}

// CurrentSQLLogger returns the currently installed SQL logger, if any.
func CurrentSQLLogger() *SQLLogger {
	return activeSQLLogger.Load()
}

type backgroundPollKey struct{}
type txGateWaitKey struct{}

type backgroundPollTagValue struct {
	tag        string
	foldAnyRow bool
}

// WithBackgroundPoll tags ctx as a periodic work-queue poll so 0-row fast reads
// are folded in SQLLogFolded mode while non-empty work claims log immediately.
func WithBackgroundPoll(ctx context.Context, tag string) context.Context {
	return withBackgroundPoll(ctx, tag, false)
}

// WithBackgroundStatusPoll tags ctx as a periodic status/health refresh so fast
// reads are folded into periodic summaries regardless of row count, while slow
// or failing queries still log immediately in full.
func WithBackgroundStatusPoll(ctx context.Context, tag string) context.Context {
	return withBackgroundPoll(ctx, tag, true)
}

func withBackgroundPoll(ctx context.Context, tag string, foldAnyRow bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return ctx
	}
	return context.WithValue(ctx, backgroundPollKey{}, backgroundPollTagValue{tag: tag, foldAnyRow: foldAnyRow})
}

func backgroundPollInfo(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(backgroundPollKey{}).(backgroundPollTagValue)
	if !ok {
		return "", false
	}
	return v.tag, v.foldAnyRow
}

// WithTxGateWait records time spent waiting for a Go-level write gate before BeginTx.
func WithTxGateWait(ctx context.Context, wait time.Duration) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if prev, ok := ctx.Value(txGateWaitKey{}).(time.Duration); ok {
		wait += prev
	}
	return context.WithValue(ctx, txGateWaitKey{}, wait)
}

func txGateWaitFromContext(ctx context.Context) time.Duration {
	if ctx == nil {
		return 0
	}
	wait, _ := ctx.Value(txGateWaitKey{}).(time.Duration)
	return wait
}

// OpenPool opens a SQLite connection pool backed by modernc.org/sqlite.NewConnector
// so all registered custom functions are preserved and SQL operations are traced
// whenever a SQLLogger is active.
func OpenPool(pool, dsn string) (*sql.DB, error) {
	base, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	pool = cmp.Or(strings.TrimSpace(pool), "default")
	return sql.OpenDB(&tracingConnector{Connector: base, pool: pool}), nil
}

type tracingConnector struct {
	driver.Connector
	pool string
}

func (c *tracingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &tracedConn{conn: conn, pool: c.pool}, nil
}

type txState struct {
	id        uint64
	logger    *SQLLogger
	pool      string
	startWall time.Time
	beginDur  time.Duration
	gateWait  time.Duration
	readOnly  bool
	caller    string
	stmts     atomic.Int64
	sqlDurNs  atomic.Int64

	batchMu  sync.Mutex
	batchSeq int
	batches  map[txBatchKey]*txBatchStat
}

func (s *txState) recordPreparedFast(qid, op string, ev sqlEvent, compacted string) {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	if s.batches == nil {
		s.batches = make(map[txBatchKey]*txBatchStat, 2)
	}
	key := txBatchKey{qid: qid, op: op}
	stat := s.batches[key]
	if stat == nil {
		s.batchSeq++
		stat = &txBatchStat{
			order:        s.batchSeq,
			qid:          qid,
			op:           op,
			openDur:      ev.openDur,
			cursorDur:    ev.cursorDur,
			hasCursor:    ev.hasCursor,
			hasRows:      ev.hasRows,
			hasAffected:  ev.hasAffected,
			argCount:     ev.argCount,
			caller:       ev.caller,
			compactedSQL: compacted,
		}
		s.batches[key] = stat
	}
	stat.count++
	stat.totalDur += ev.execDur
	if ev.execDur > stat.maxDur {
		stat.maxDur = ev.execDur
	}
	if ev.hasRows {
		stat.rowsTotal += ev.rows
	}
	if ev.hasAffected {
		stat.affectedSum += ev.rowsAffected
	}
}

func (s *txState) drainBatches() []*txBatchStat {
	s.batchMu.Lock()
	defer s.batchMu.Unlock()
	if len(s.batches) == 0 {
		return nil
	}
	out := make([]*txBatchStat, 0, len(s.batches))
	for _, stat := range s.batches {
		out = append(out, stat)
	}
	clear(s.batches)
	slices.SortFunc(out, func(a, b *txBatchStat) int { return cmp.Compare(a.order, b.order) })
	return out
}

type tracedConn struct {
	conn     driver.Conn
	pool     string
	activeTx atomic.Pointer[txState]
}

var (
	_ driver.Conn               = (*tracedConn)(nil)
	_ driver.ConnBeginTx        = (*tracedConn)(nil)
	_ driver.ConnPrepareContext = (*tracedConn)(nil)
	_ driver.ExecerContext      = (*tracedConn)(nil)
	_ driver.QueryerContext     = (*tracedConn)(nil)
	_ driver.Pinger             = (*tracedConn)(nil)
	_ driver.SessionResetter    = (*tracedConn)(nil)
	_ driver.Validator          = (*tracedConn)(nil)
)

func (c *tracedConn) currentTxID() (*txState, uint64) {
	tx := c.activeTx.Load()
	if tx == nil {
		return nil, 0
	}
	return tx, tx.id
}

func (c *tracedConn) Ping(ctx context.Context) error {
	if p, ok := c.conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *tracedConn) clearActiveTx() {
	tx := c.activeTx.Swap(nil)
	if tx == nil || tx.logger == nil {
		return
	}
	if batches := tx.drainBatches(); len(batches) > 0 {
		tx.logger.flushOrphanTxBatches(tx.pool, tx.id, batches)
	}
}

func (c *tracedConn) ResetSession(ctx context.Context) error {
	c.clearActiveTx()
	if sr, ok := c.conn.(driver.SessionResetter); ok {
		return sr.ResetSession(ctx)
	}
	return nil
}

func (c *tracedConn) IsValid() bool {
	if v, ok := c.conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *tracedConn) Close() error {
	c.clearActiveTx()
	return c.conn.Close()
}

func (c *tracedConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *tracedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	logger := activeSQLLogger.Load()
	var start time.Time
	var caller string
	if logger != nil {
		start = logger.now()
		caller = resolveSQLCaller()
	}
	var (
		stmt driver.Stmt
		err  error
	)
	if pc, ok := c.conn.(driver.ConnPrepareContext); ok {
		stmt, err = pc.PrepareContext(ctx, query)
	} else {
		stmt, err = c.conn.Prepare(query)
	}
	if logger != nil {
		dur := logger.now().Sub(start)
		if err != nil || logger.isSlow(dur) {
			tx, txID := c.currentTxID()
			logger.logStatement(sqlEvent{
				pool:    c.pool,
				tx:      tx,
				txID:    txID,
				op:      "PREPARE",
				execDur: dur,
				caller:  caller,
				query:   query,
				err:     err,
			})
		}
	}
	if err != nil {
		return nil, err
	}
	return &tracedStmt{stmt: stmt, conn: c, query: query}, nil
}

func (c *tracedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *tracedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	logger := activeSQLLogger.Load()
	if logger == nil {
		if cb, ok := c.conn.(driver.ConnBeginTx); ok {
			return cb.BeginTx(ctx, opts)
		}
		return c.conn.Begin()
	}
	caller := resolveSQLCaller()
	gateWait := txGateWaitFromContext(ctx)
	start := logger.now()
	var (
		tx  driver.Tx
		err error
	)
	if cb, ok := c.conn.(driver.ConnBeginTx); ok {
		tx, err = cb.BeginTx(ctx, opts)
	} else {
		tx, err = c.conn.Begin()
	}
	beginDur := logger.now().Sub(start)
	if err != nil {
		logger.logTx(txEvent{
			pool:     c.pool,
			op:       "BEGIN",
			readOnly: opts.ReadOnly,
			gateWait: gateWait,
			beginDur: beginDur,
			caller:   caller,
			err:      err,
		})
		return nil, err
	}
	state := &txState{
		id:        logger.nextTxID(),
		logger:    logger,
		pool:      c.pool,
		startWall: start,
		beginDur:  beginDur,
		gateWait:  gateWait,
		readOnly:  opts.ReadOnly,
		caller:    caller,
	}
	c.activeTx.Store(state)
	return &tracedTx{tx: tx, conn: c, logger: logger, state: state}, nil
}

func (c *tracedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	ec, ok := c.conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	logger := activeSQLLogger.Load()
	if logger == nil {
		return ec.ExecContext(ctx, query, args)
	}
	caller := resolveSQLCaller()
	start := logger.now()
	res, err := ec.ExecContext(ctx, query, args)
	if errors.Is(err, driver.ErrSkip) {
		return nil, err
	}
	dur := logger.now().Sub(start)
	tx, txID := c.currentTxID()
	if tx != nil {
		tx.stmts.Add(1)
		tx.sqlDurNs.Add(int64(dur))
	}
	pollTag, foldAny := backgroundPollInfo(ctx)
	ev := sqlEvent{
		pool:           c.pool,
		tx:             tx,
		txID:           txID,
		pollTag:        pollTag,
		pollFoldAnyRow: foldAny,
		execDur:        dur,
		argCount:       len(args),
		caller:         caller,
		query:          query,
		err:            err,
	}
	if err == nil && res != nil {
		if n, affErr := res.RowsAffected(); affErr == nil {
			ev.rowsAffected = n
			ev.hasAffected = true
		}
	}
	logger.logStatement(ev)
	return res, err
}

func (c *tracedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	logger := activeSQLLogger.Load()
	if logger == nil {
		return qc.QueryContext(ctx, query, args)
	}
	caller := resolveSQLCaller()
	start := logger.now()
	rows, err := qc.QueryContext(ctx, query, args)
	if errors.Is(err, driver.ErrSkip) {
		return nil, err
	}
	openDur := logger.now().Sub(start)
	tx, txID := c.currentTxID()
	pollTag, foldAny := backgroundPollInfo(ctx)
	if err != nil {
		if tx != nil {
			tx.stmts.Add(1)
			tx.sqlDurNs.Add(int64(openDur))
		}
		logger.logStatement(sqlEvent{
			pool:           c.pool,
			tx:             tx,
			txID:           txID,
			pollTag:        pollTag,
			pollFoldAnyRow: foldAny,
			execDur:        openDur,
			argCount:       len(args),
			caller:         caller,
			query:          query,
			err:            err,
		})
		return nil, err
	}
	return newTracedRows(rows, logger, c.pool, tx, txID, false, pollTag, foldAny, start, openDur, len(args), caller, query), nil
}

type tracedStmt struct {
	stmt  driver.Stmt
	conn  *tracedConn
	query string
}

var (
	_ driver.Stmt             = (*tracedStmt)(nil)
	_ driver.StmtExecContext  = (*tracedStmt)(nil)
	_ driver.StmtQueryContext = (*tracedStmt)(nil)
)

func (s *tracedStmt) Close() error  { return s.stmt.Close() }
func (s *tracedStmt) NumInput() int { return s.stmt.NumInput() }

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return named
}

func namedToValues(args []driver.NamedValue) ([]driver.Value, error) {
	vals := make([]driver.Value, len(args))
	for i, nv := range args {
		if nv.Name != "" {
			return nil, errors.New("named SQL parameters require StmtExecContext/StmtQueryContext")
		}
		vals[i] = nv.Value
	}
	return vals, nil
}

func (s *tracedStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

func (s *tracedStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *tracedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	execStmt := func() (driver.Result, error) {
		if sec, ok := s.stmt.(driver.StmtExecContext); ok {
			return sec.ExecContext(ctx, args)
		}
		vals, err := namedToValues(args)
		if err != nil {
			return nil, err
		}
		return s.stmt.Exec(vals)
	}
	logger := activeSQLLogger.Load()
	if logger == nil {
		return execStmt()
	}
	caller := resolveSQLCaller()
	start := logger.now()
	res, err := execStmt()
	dur := logger.now().Sub(start)
	tx, txID := s.conn.currentTxID()
	if tx != nil {
		tx.stmts.Add(1)
		tx.sqlDurNs.Add(int64(dur))
	}
	pollTag, foldAny := backgroundPollInfo(ctx)
	ev := sqlEvent{
		pool:           s.conn.pool,
		tx:             tx,
		txID:           txID,
		prepared:       true,
		pollTag:        pollTag,
		pollFoldAnyRow: foldAny,
		execDur:        dur,
		argCount:       len(args),
		caller:         caller,
		query:          s.query,
		err:            err,
	}
	if err == nil && res != nil {
		if n, affErr := res.RowsAffected(); affErr == nil {
			ev.rowsAffected = n
			ev.hasAffected = true
		}
	}
	logger.logStatement(ev)
	return res, err
}

func (s *tracedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	queryStmt := func() (driver.Rows, error) {
		if sqc, ok := s.stmt.(driver.StmtQueryContext); ok {
			return sqc.QueryContext(ctx, args)
		}
		vals, err := namedToValues(args)
		if err != nil {
			return nil, err
		}
		return s.stmt.Query(vals)
	}
	logger := activeSQLLogger.Load()
	if logger == nil {
		return queryStmt()
	}
	caller := resolveSQLCaller()
	start := logger.now()
	rows, err := queryStmt()
	openDur := logger.now().Sub(start)
	tx, txID := s.conn.currentTxID()
	pollTag, foldAny := backgroundPollInfo(ctx)
	if err != nil {
		if tx != nil {
			tx.stmts.Add(1)
			tx.sqlDurNs.Add(int64(openDur))
		}
		logger.logStatement(sqlEvent{
			pool:           s.conn.pool,
			tx:             tx,
			txID:           txID,
			prepared:       true,
			pollTag:        pollTag,
			pollFoldAnyRow: foldAny,
			execDur:        openDur,
			argCount:       len(args),
			caller:         caller,
			query:          s.query,
			err:            err,
		})
		return nil, err
	}
	return newTracedRows(rows, logger, s.conn.pool, tx, txID, true, pollTag, foldAny, start, openDur, len(args), caller, s.query), nil
}

type tracedRows struct {
	rows           driver.Rows
	logger         *SQLLogger
	pool           string
	tx             *txState
	txID           uint64
	prepared       bool
	pollTag        string
	pollFoldAnyRow bool
	startWall      time.Time
	openDur        time.Duration
	argCount       int
	caller         string
	query          string

	sqlDurNs atomic.Int64
	rowCount atomic.Int64

	errMu   sync.Mutex
	iterErr error
	once    sync.Once
}

var (
	_ driver.Rows                           = (*tracedRows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*tracedRows)(nil)
	_ driver.RowsColumnTypeLength           = (*tracedRows)(nil)
	_ driver.RowsColumnTypeNullable         = (*tracedRows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*tracedRows)(nil)
	_ driver.RowsColumnTypeScanType         = (*tracedRows)(nil)
)

func newTracedRows(
	rows driver.Rows,
	logger *SQLLogger,
	pool string,
	tx *txState,
	txID uint64,
	prepared bool,
	pollTag string,
	pollFoldAnyRow bool,
	startWall time.Time,
	openDur time.Duration,
	argCount int,
	caller string,
	query string,
) *tracedRows {
	tr := &tracedRows{
		rows:           rows,
		logger:         logger,
		pool:           pool,
		tx:             tx,
		txID:           txID,
		prepared:       prepared,
		pollTag:        pollTag,
		pollFoldAnyRow: pollFoldAnyRow,
		startWall:      startWall,
		openDur:        openDur,
		argCount:       argCount,
		caller:         caller,
		query:          query,
	}
	tr.sqlDurNs.Store(int64(openDur))
	return tr
}

func (r *tracedRows) Columns() []string { return r.rows.Columns() }

func (r *tracedRows) Next(dest []driver.Value) error {
	start := r.logger.now()
	err := r.rows.Next(dest)
	r.sqlDurNs.Add(int64(r.logger.now().Sub(start)))
	if err == nil {
		r.rowCount.Add(1)
		return nil
	}
	if !errors.Is(err, io.EOF) {
		r.errMu.Lock()
		if r.iterErr == nil {
			r.iterErr = err
		}
		r.errMu.Unlock()
	}
	return err
}

func (r *tracedRows) Close() error {
	start := r.logger.now()
	closeErr := r.rows.Close()
	end := r.logger.now()
	totalSQL := time.Duration(r.sqlDurNs.Add(int64(end.Sub(start))))
	cursorDur := end.Sub(r.startWall)
	r.once.Do(func() {
		r.errMu.Lock()
		iterErr := r.iterErr
		r.errMu.Unlock()
		finalErr := cmp.Or(iterErr, closeErr)
		if r.tx != nil {
			r.tx.stmts.Add(1)
			r.tx.sqlDurNs.Add(int64(totalSQL))
		}
		r.logger.logStatement(sqlEvent{
			pool:           r.pool,
			tx:             r.tx,
			txID:           r.txID,
			prepared:       r.prepared,
			pollTag:        r.pollTag,
			pollFoldAnyRow: r.pollFoldAnyRow,
			execDur:        totalSQL,
			openDur:        r.openDur,
			cursorDur:      cursorDur,
			hasCursor:      true,
			rows:           r.rowCount.Load(),
			hasRows:        true,
			argCount:       r.argCount,
			caller:         r.caller,
			query:          r.query,
			err:            finalErr,
		})
	})
	return closeErr
}

func (r *tracedRows) ColumnTypeDatabaseTypeName(index int) string {
	if ct, ok := r.rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return ct.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *tracedRows) ColumnTypeLength(index int) (int64, bool) {
	if ct, ok := r.rows.(driver.RowsColumnTypeLength); ok {
		return ct.ColumnTypeLength(index)
	}
	return 0, false
}

func (r *tracedRows) ColumnTypeNullable(index int) (bool, bool) {
	if ct, ok := r.rows.(driver.RowsColumnTypeNullable); ok {
		return ct.ColumnTypeNullable(index)
	}
	return false, false
}

func (r *tracedRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	if ct, ok := r.rows.(driver.RowsColumnTypePrecisionScale); ok {
		return ct.ColumnTypePrecisionScale(index)
	}
	return 0, 0, false
}

func (r *tracedRows) ColumnTypeScanType(index int) reflect.Type {
	if ct, ok := r.rows.(driver.RowsColumnTypeScanType); ok {
		return ct.ColumnTypeScanType(index)
	}
	return reflect.TypeFor[any]()
}

type tracedTx struct {
	tx     driver.Tx
	conn   *tracedConn
	logger *SQLLogger
	state  *txState
	once   sync.Once
}

func (t *tracedTx) Commit() error {
	start := t.logger.now()
	err := t.tx.Commit()
	t.finish("COMMIT", start, err)
	return err
}

func (t *tracedTx) Rollback() error {
	start := t.logger.now()
	err := t.tx.Rollback()
	t.finish("ROLLBACK", start, err)
	return err
}

func (t *tracedTx) finish(op string, opStart time.Time, err error) {
	end := t.logger.now()
	endDur := end.Sub(opStart)
	holdDur := end.Sub(t.state.startWall)
	t.once.Do(func() {
		batches := t.state.drainBatches()
		t.conn.activeTx.CompareAndSwap(t.state, nil)
		t.logger.logTx(txEvent{
			pool:     t.conn.pool,
			txID:     t.state.id,
			op:       op,
			readOnly: t.state.readOnly,
			gateWait: t.state.gateWait,
			beginDur: t.state.beginDur,
			sqlDur:   time.Duration(t.state.sqlDurNs.Load()),
			endDur:   endDur,
			holdDur:  holdDur,
			stmts:    t.state.stmts.Load(),
			batches:  batches,
			caller:   t.state.caller,
			err:      err,
		})
	})
}

func resolveSQLCaller() string {
	var pcs [18]uintptr
	n := runtime.Callers(3, pcs[:])
	if n == 0 {
		return ""
	}
	frames := runtime.CallersFrames(pcs[:n])
	var fallback string
	for {
		frame, more := frames.Next()
		fn := frame.Function
		slashFile := filepath.ToSlash(frame.File)
		switch {
		case fn == "" || strings.HasPrefix(fn, "runtime.") || strings.HasPrefix(fn, "database/sql."):
		case strings.Contains(slashFile, "/core/domain/internal/privatesqlite/") && !strings.HasSuffix(slashFile, "_test.go"):
		case strings.Contains(slashFile, "/core/engine/native/internal/sqliteutil/") && !strings.HasSuffix(slashFile, "_test.go"):
		case isSQLHelperFrame(slashFile, fn):
			if fallback == "" {
				fallback = fmt.Sprintf("%s:%d", filepath.Base(frame.File), frame.Line)
			}
		default:
			return fmt.Sprintf("%s:%d", filepath.Base(frame.File), frame.Line)
		}
		if !more {
			break
		}
	}
	return fallback
}

func isSQLHelperFrame(slashFile, fn string) bool {
	if strings.HasSuffix(slashFile, "/core/domain/store.go") {
		return !strings.HasSuffix(fn, ".ensureAppConfig")
	}
	if strings.HasSuffix(slashFile, "/core/domain/unified_store.go") && strings.HasSuffix(fn, ".WriteTx") {
		return true
	}
	if strings.HasSuffix(slashFile, "/core/engine/native/engine.go") && strings.HasSuffix(fn, ".readTx") {
		return true
	}
	if strings.HasSuffix(slashFile, "/core/gateway/http_helpers.go") && strings.Contains(fn, ".readRows") {
		return true
	}
	return false
}

func sanitizeToken(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "unknown"
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '-' || ch == '.' || ch == ':' || ch == '(' || ch == ')' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// compactSQL strips top-level SQL comments, collapses unquoted whitespace runs
// into single spaces, and caps the returned string at maxBytes.
func compactSQL(query string, maxBytes int) string {
	var b strings.Builder
	b.Grow(min(len(query), max(maxBytes, 64)))
	pendingSpace := false
	writeSpace := func() {
		if b.Len() > 0 {
			pendingSpace = true
		}
	}
	flushSpace := func() {
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
	}

	for i := 0; i < len(query); {
		if maxBytes > 0 && b.Len() >= maxBytes {
			return truncateUTF8Safe(b.String(), maxBytes) + fmt.Sprintf(" ...[truncated total=%dB]", len(query))
		}
		ch := query[i]
		if ch == '-' && i+1 < len(query) && query[i+1] == '-' {
			i += 2
			for i < len(query) && query[i] != '\n' {
				i++
			}
			writeSpace()
			continue
		}
		if ch == '/' && i+1 < len(query) && query[i+1] == '*' {
			i += 2
			for i+1 < len(query) && (query[i] != '*' || query[i+1] != '/') {
				i++
			}
			if i+1 < len(query) {
				i += 2
			} else {
				i = len(query)
			}
			writeSpace()
			continue
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			flushSpace()
			quote := ch
			b.WriteByte(ch)
			i++
			for i < len(query) {
				c := query[i]
				if c == '\n' || c == '\r' || c == '\t' {
					b.WriteByte(' ')
				} else {
					b.WriteByte(c)
				}
				i++
				if c == quote {
					if i < len(query) && query[i] == quote {
						b.WriteByte(query[i])
						i++
						continue
					}
					break
				}
			}
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			writeSpace()
			i++
			continue
		}
		flushSpace()
		b.WriteByte(ch)
		i++
	}
	out := b.String()
	if maxBytes > 0 && len(out) > maxBytes {
		return truncateUTF8Safe(out, maxBytes) + fmt.Sprintf(" ...[truncated total=%dB]", len(query))
	}
	return out
}

func truncateUTF8Safe(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && (s[maxBytes]&0xc0) == 0x80 {
		maxBytes--
	}
	return s[:maxBytes]
}

// classifySQLOp extracts the primary SQL verb, resolving CTEs (`WITH ... SELECT/INSERT/UPDATE/DELETE`).
func classifySQLOp(query string) string {
	i := skipSQLTrivia(query, 0)
	word, next := readSQLWord(query, i)
	if word == "" {
		return "UNKNOWN"
	}
	upper := strings.ToUpper(word)
	if upper != "WITH" {
		return upper
	}
	i = skipSQLTrivia(query, next)
	if w, n := readSQLWord(query, i); strings.EqualFold(w, "RECURSIVE") {
		i = skipSQLTrivia(query, n)
	}
	for i < len(query) {
		cteName, n := readSQLWord(query, i)
		if cteName == "" {
			break
		}
		i = skipSQLTrivia(query, n)
		if i < len(query) && query[i] == '(' {
			i = skipBalancedParens(query, i)
			i = skipSQLTrivia(query, i)
		}
		kw, n := readSQLWord(query, i)
		if !strings.EqualFold(kw, "AS") {
			return strings.ToUpper(cteName)
		}
		i = skipSQLTrivia(query, n)
		for i < len(query) && query[i] != '(' {
			w, wn := readSQLWord(query, i)
			if w == "" {
				break
			}
			i = skipSQLTrivia(query, wn)
		}
		if i >= len(query) || query[i] != '(' {
			break
		}
		i = skipBalancedParens(query, i)
		i = skipSQLTrivia(query, i)
		if i < len(query) && query[i] == ',' {
			i = skipSQLTrivia(query, i+1)
			continue
		}
		verb, _ := readSQLWord(query, i)
		if verb != "" {
			return strings.ToUpper(verb)
		}
		break
	}
	return "WITH"
}

func skipSQLTrivia(s string, i int) int {
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == ';':
			i++
		case s[i] == '-' && i+1 < len(s) && s[i+1] == '-':
			i += 2
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case s[i] == '/' && i+1 < len(s) && s[i+1] == '*':
			i += 2
			for i+1 < len(s) && (s[i] != '*' || s[i+1] != '/') {
				i++
			}
			if i+1 < len(s) {
				i += 2
			} else {
				return len(s)
			}
		default:
			return i
		}
	}
	return i
}

func readSQLWord(s string, i int) (string, int) {
	if i >= len(s) {
		return "", i
	}
	if s[i] == '"' || s[i] == '`' || s[i] == '[' {
		closeCh := s[i]
		if closeCh == '[' {
			closeCh = ']'
		}
		j := i + 1
		for j < len(s) && s[j] != closeCh {
			j++
		}
		if j < len(s) {
			j++
		}
		return s[i:j], j
	}
	start := i
	for i < len(s) {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '$' {
			i++
		} else {
			break
		}
	}
	return s[start:i], i
}

func skipBalancedParens(s string, i int) int {
	if i >= len(s) || s[i] != '(' {
		return i
	}
	depth := 0
	for i < len(s) {
		ch := s[i]
		switch {
		case ch == '-' && i+1 < len(s) && s[i+1] == '-':
			i += 2
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < len(s) && s[i+1] == '*':
			i += 2
			for i+1 < len(s) && (s[i] != '*' || s[i+1] != '/') {
				i++
			}
			if i+1 < len(s) {
				i += 2
			} else {
				return len(s)
			}
		case ch == '\'' || ch == '"' || ch == '`':
			quote := ch
			i++
			for i < len(s) {
				if s[i] == quote {
					i++
					if i < len(s) && s[i] == quote {
						i++
						continue
					}
					break
				}
				i++
			}
		case ch == '(':
			depth++
			i++
		case ch == ')':
			depth--
			i++
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return i
}

func classifySQLError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline_exceeded"
	case errors.Is(err, driver.ErrBadConn):
		return "driver_bad_conn"
	case errors.Is(err, sql.ErrTxDone):
		return "sql_tx_done"
	}
	var se *sqlite.Error
	if errors.As(err, &se) && se != nil {
		code := se.Code()
		if name := sqliteSymbolicCode(code); name != "" {
			return fmt.Sprintf("%s(%d)", name, code)
		}
		return fmt.Sprintf("SQLITE_CODE(%d)", code)
	}
	return "sql_error"
}

func sqliteSymbolicCode(code int) string {
	switch code {
	case 275:
		return "SQLITE_CONSTRAINT_CHECK"
	case 787:
		return "SQLITE_CONSTRAINT_FOREIGNKEY"
	case 1299:
		return "SQLITE_CONSTRAINT_NOTNULL"
	case 1555:
		return "SQLITE_CONSTRAINT_PRIMARYKEY"
	case 2067:
		return "SQLITE_CONSTRAINT_UNIQUE"
	}
	for _, candidate := range []int{code, code & 0xff} {
		desc := sqlite.ErrorCodeString[candidate]
		if start := strings.LastIndexByte(desc, '('); start >= 0 {
			if end := strings.IndexByte(desc[start+1:], ')'); end > 0 {
				sym := desc[start+1 : start+1+end]
				if strings.HasPrefix(sym, "SQLITE_") {
					return sym
				}
			}
		}
	}
	return ""
}
