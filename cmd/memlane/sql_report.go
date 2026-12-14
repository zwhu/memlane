package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type devSQLLogSummary struct {
	SessionPID       int     `json:"session_pid,omitempty"`
	Mode             string  `json:"mode,omitempty"`
	SlowThresholdMS  float64 `json:"slow_threshold_ms,omitempty"`
	LogBytes         int64   `json:"log_bytes"`
	TotalExecutions  int64   `json:"total_executions"`
	TotalSQLTimeMS   float64 `json:"total_sql_ms"`
	SlowQueries      int64   `json:"slow_queries"`
	SlowTransactions int64   `json:"slow_transactions"`
	SQLErrors        int64   `json:"sql_errors"`
	MaxStatementMS   float64 `json:"max_statement_ms"`
	TopSlowCaller    string  `json:"top_slow_caller,omitempty"`
	InspectError     string  `json:"inspect_error,omitempty"`
}

type sqlQueryHotspot struct {
	Key        string  `json:"key"`
	QID        string  `json:"qid,omitempty"`
	Op         string  `json:"op"`
	Pool       string  `json:"pool"`
	Caller     string  `json:"caller"`
	Count      int64   `json:"count"`
	SlowCount  int64   `json:"slow_count"`
	ErrorCount int64   `json:"error_count"`
	TotalMS    float64 `json:"total_ms"`
	AvgMS      float64 `json:"avg_ms"`
	MaxMS      float64 `json:"max_ms"`
	PctTotal   float64 `json:"pct_total"`
	SQLPreview string  `json:"sql_preview,omitempty"`
}

type sqlTxHotspot struct {
	TxID       uint64  `json:"tx"`
	Pool       string  `json:"pool"`
	Op         string  `json:"op"`
	Slow       bool    `json:"slow"`
	GateWaitMS float64 `json:"gate_wait_ms"`
	BeginMS    float64 `json:"begin_ms"`
	ExecMS     float64 `json:"exec_ms"`
	EndMS      float64 `json:"end_ms"`
	HoldMS     float64 `json:"hold_ms"`
	Stmts      int64   `json:"stmts"`
	ErrCode    string  `json:"err_code,omitempty"`
	Caller     string  `json:"caller"`
	Timestamp  string  `json:"timestamp"`
}

type sqlPerfReport struct {
	SchemaVersion int               `json:"schema_version"`
	LogPath       string            `json:"log_path"`
	Scope         string            `json:"scope"`
	StartedAt     string            `json:"started_at,omitempty"`
	LastEventAt   string            `json:"last_event_at,omitempty"`
	Summary       devSQLLogSummary  `json:"summary"`
	ByMaxMS       []sqlQueryHotspot `json:"top_by_max_ms"`
	ByTotalMS     []sqlQueryHotspot `json:"top_by_total_ms"`
	TopTx         []sqlTxHotspot    `json:"top_transactions"`
	CheckPassed   *bool             `json:"check_passed,omitempty"`
}

func runDevSQLReport(args []string, stdout, stderr io.Writer) int {
	flags := commandFlags("dev sql-report", stderr)
	configPath := flags.String("config", "", "runtime configuration")
	logPathFlag := flags.String("log", "", "explicit sql.log path")
	allSessions := flags.Bool("all-sessions", false, "aggregate across all daemon sessions in sql.log")
	topN := flags.Int("top", 10, "maximum rows per hotspot table")
	checkMode := flags.Bool("check", false, "exit non-zero if slow queries exceed --max-slow or SQL errors exist")
	maxSlow := flags.Int64("max-slow", 0, "maximum allowed slow queries/transactions in --check mode")
	jsonOut := flags.Bool("json", false, "print JSON report")
	if ok, code := parseFlags(flags, args, true); !ok {
		return code
	}
	if *topN <= 0 {
		*topN = 10
	}

	targetLog := strings.TrimSpace(*logPathFlag)
	if targetLog == "" {
		cfg, err := readRuntime(*configPath)
		if err != nil {
			return reportError(stderr, err)
		}
		resolved, err := resolveRuntime(cfg)
		if err != nil {
			return reportError(stderr, err)
		}
		targetLog = filepath.Join(resolved.CanonicalStoreRoot, "logs", sqlLogFilename)
	} else if abs, err := filepath.Abs(targetLog); err == nil {
		targetLog = abs
	}

	report, err := buildSQLPerfReport(targetLog, *allSessions, *topN)
	if err != nil {
		return reportError(stderr, err)
	}

	exitCode := 0
	if *checkMode {
		totalSlow := report.Summary.SlowQueries + report.Summary.SlowTransactions
		passed := report.Summary.SQLErrors == 0 && totalSlow <= max(0, *maxSlow)
		report.CheckPassed = &passed
		if !passed {
			exitCode = 1
		}
	}

	if *jsonOut {
		if encErr := json.NewEncoder(stdout).Encode(report); encErr != nil {
			return reportError(stderr, encErr)
		}
		return exitCode
	}
	printHumanSQLPerfReport(stdout, report, *checkMode, *maxSlow)
	return exitCode
}

func inspectDevSQLLogHealth(storeRoot string, expectedPID int) *devSQLLogSummary {
	if strings.TrimSpace(storeRoot) == "" {
		return nil
	}
	path := filepath.Join(storeRoot, "logs", sqlLogFilename)
	report, err := buildSQLPerfReport(path, false, 1)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &devSQLLogSummary{InspectError: "sql_log_unreadable"}
	}
	if expectedPID > 0 && report.Summary.SessionPID > 0 && report.Summary.SessionPID != expectedPID {
		return nil
	}
	return &report.Summary
}

func buildSQLPerfReport(logPath string, allSessions bool, topN int) (sqlPerfReport, error) {
	scope := "latest_session"
	if allSessions {
		scope = "all_sessions"
	}
	report := sqlPerfReport{
		SchemaVersion: 1,
		LogPath:       logPath,
		Scope:         scope,
		ByMaxMS:       []sqlQueryHotspot{},
		ByTotalMS:     []sqlQueryHotspot{},
		TopTx:         []sqlTxHotspot{},
	}

	f, err := os.Open(logPath)
	if err != nil {
		return report, err
	}
	defer f.Close()
	if info, statErr := f.Stat(); statErr == nil {
		report.Summary.LogBytes = info.Size()
	}

	defs := make(map[string]string)
	aggs := make(map[string]*sqlQueryHotspot)
	var txs []sqlTxHotspot

	resetSession := func() {
		clear(aggs)
		txs = txs[:0]
		report.StartedAt = ""
		report.LastEventAt = ""
		report.Summary = devSQLLogSummary{LogBytes: report.Summary.LogBytes}
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			parseSQLLogLine(strings.TrimRight(line, "\r\n"), allSessions, defs, aggs, &txs, &report, resetSession)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return report, readErr
		}
	}

	hotspots := make([]sqlQueryHotspot, 0, len(aggs))
	for _, h := range aggs {
		if h.Count > 0 {
			h.AvgMS = h.TotalMS / float64(h.Count)
		}
		if report.Summary.TotalSQLTimeMS > 0 {
			h.PctTotal = (h.TotalMS / report.Summary.TotalSQLTimeMS) * 100
		}
		if h.SQLPreview == "" && h.QID != "" {
			h.SQLPreview = clipSQLPreview(defs[h.QID], 140)
		}
		hotspots = append(hotspots, *h)
	}

	byMax := slices.Clone(hotspots)
	slices.SortFunc(byMax, func(a, b sqlQueryHotspot) int {
		return cmp.Or(cmp.Compare(b.MaxMS, a.MaxMS), cmp.Compare(b.TotalMS, a.TotalMS), cmp.Compare(a.Key, b.Key))
	})
	for _, h := range byMax {
		if h.SlowCount > 0 {
			report.Summary.TopSlowCaller = h.Caller
			break
		}
	}
	report.ByMaxMS = byMax[:min(topN, len(byMax))]

	byTotal := slices.Clone(hotspots)
	slices.SortFunc(byTotal, func(a, b sqlQueryHotspot) int {
		return cmp.Or(cmp.Compare(b.TotalMS, a.TotalMS), cmp.Compare(b.MaxMS, a.MaxMS), cmp.Compare(a.Key, b.Key))
	})
	report.ByTotalMS = byTotal[:min(topN, len(byTotal))]

	slices.SortFunc(txs, func(a, b sqlTxHotspot) int {
		return cmp.Or(cmp.Compare(b.HoldMS+b.GateWaitMS, a.HoldMS+a.GateWaitMS), cmp.Compare(b.HoldMS, a.HoldMS))
	})
	report.TopTx = txs[:min(topN, len(txs))]
	return report, nil
}

func parseSQLLogLine(
	line string,
	allSessions bool,
	defs map[string]string,
	aggs map[string]*sqlQueryHotspot,
	txs *[]sqlTxHotspot,
	report *sqlPerfReport,
	resetSession func(),
) {
	// Expected timestamp prefix: "2006/01/02 15:04:05.000000 "
	if len(line) < 28 || line[10] != ' ' || line[26] != ' ' {
		return
	}
	stamp := line[:26]
	rest := line[27:]

	var inlineSQL string
	if idx := strings.Index(rest, ` sql="`); idx >= 0 {
		if unquoted, err := strconv.Unquote(rest[idx+5:]); err == nil {
			inlineSQL = unquoted
		}
		rest = rest[:idx]
	}

	fields := make(map[string]string, 14)
	for tok := range strings.FieldsSeq(rest) {
		if k, v, ok := strings.Cut(tok, "="); ok {
			fields[k] = v
		}
	}

	ev := fields["event"]
	if ev == "" {
		return
	}

	switch ev {
	case "sql_logger":
		if fields["status"] == "started" {
			if !allSessions {
				resetSession()
			}
			if report.StartedAt == "" {
				report.StartedAt = stamp
			}
			report.Summary.SessionPID, _ = strconv.Atoi(fields["pid"])
			report.Summary.Mode = fields["mode"]
			report.Summary.SlowThresholdMS, _ = strconv.ParseFloat(fields["slow_threshold_ms"], 64)
		}
		report.LastEventAt = stamp

	case "sql_def":
		if qid := fields["qid"]; qid != "" && inlineSQL != "" {
			defs[qid] = inlineSQL
		}

	case "sql":
		report.LastEventAt = stamp
		if report.StartedAt == "" {
			report.StartedAt = stamp
		}
		qid := fields["qid"]
		if qid != "" && inlineSQL != "" {
			defs[qid] = inlineSQL
		}
		elapsed, _ := strconv.ParseFloat(fields["elapsed_ms"], 64)
		slow := fields["slow"] == "true"
		hasErr := fields["err_code"] != ""
		recordHotspot(aggs, fields, qid, inlineSQL, 1, elapsed, elapsed, slow, hasErr)

		report.Summary.TotalExecutions++
		report.Summary.TotalSQLTimeMS += elapsed
		if elapsed > report.Summary.MaxStatementMS {
			report.Summary.MaxStatementMS = elapsed
		}
		if slow {
			report.Summary.SlowQueries++
		}
		if hasErr {
			report.Summary.SQLErrors++
		}

	case "sql_poll_folded", "sql_batch_tx":
		report.LastEventAt = stamp
		if report.StartedAt == "" {
			report.StartedAt = stamp
		}
		cnt, _ := strconv.ParseInt(fields["count"], 10, 64)
		if cnt <= 0 {
			return
		}
		totalMS, _ := strconv.ParseFloat(fields["total_ms"], 64)
		maxMS, _ := strconv.ParseFloat(fields["max_ms"], 64)
		recordHotspot(aggs, fields, fields["qid"], "", cnt, totalMS, maxMS, false, false)

		report.Summary.TotalExecutions += cnt
		report.Summary.TotalSQLTimeMS += totalMS
		if maxMS > report.Summary.MaxStatementMS {
			report.Summary.MaxStatementMS = maxMS
		}

	case "sql_tx":
		report.LastEventAt = stamp
		if report.StartedAt == "" {
			report.StartedAt = stamp
		}
		slow := fields["slow"] == "true"
		errCode := fields["err_code"]
		if slow {
			report.Summary.SlowTransactions++
		}
		if errCode != "" {
			report.Summary.SQLErrors++
		}
		if fields["read_only"] == "true" && !slow && errCode == "" {
			return
		}
		txID, _ := strconv.ParseUint(fields["tx"], 10, 64)
		gateMS, _ := strconv.ParseFloat(fields["gate_wait_ms"], 64)
		beginMS, _ := strconv.ParseFloat(fields["begin_ms"], 64)
		execMS, _ := strconv.ParseFloat(fields["exec_ms"], 64)
		endMS, _ := strconv.ParseFloat(fields["end_ms"], 64)
		holdMS, _ := strconv.ParseFloat(fields["hold_ms"], 64)
		stmts, _ := strconv.ParseInt(fields["stmts"], 10, 64)
		*txs = append(*txs, sqlTxHotspot{
			TxID:       txID,
			Pool:       fields["pool"],
			Op:         fields["op"],
			Slow:       slow,
			GateWaitMS: gateMS,
			BeginMS:    beginMS,
			ExecMS:     execMS,
			EndMS:      endMS,
			HoldMS:     holdMS,
			Stmts:      stmts,
			ErrCode:    errCode,
			Caller:     fields["caller"],
			Timestamp:  stamp,
		})
	}
}

func recordHotspot(
	aggs map[string]*sqlQueryHotspot,
	fields map[string]string,
	qid, inlineSQL string,
	count int64,
	totalMS, maxMS float64,
	slow, hasErr bool,
) {
	caller := cmp.Or(fields["caller"], "unknown")
	op := cmp.Or(fields["op"], "UNKNOWN")
	pool := cmp.Or(fields["pool"], "default")
	key := caller + "|" + op + "|" + qid
	if qid == "" && inlineSQL != "" {
		key = caller + "|" + op + "|" + clipSQLPreview(inlineSQL, 80)
	}
	h := aggs[key]
	if h == nil {
		h = &sqlQueryHotspot{
			Key:    key,
			QID:    qid,
			Op:     op,
			Pool:   pool,
			Caller: caller,
		}
		aggs[key] = h
	}
	h.Count += count
	h.TotalMS += totalMS
	if maxMS > h.MaxMS {
		h.MaxMS = maxMS
	}
	if slow {
		h.SlowCount += count
	}
	if hasErr {
		h.ErrorCount += count
	}
	if h.SQLPreview == "" && inlineSQL != "" {
		h.SQLPreview = clipSQLPreview(inlineSQL, 140)
	}
}

func clipSQLPreview(sqlText string, maxRunes int) string {
	sqlText = strings.TrimSpace(sqlText)
	if sqlText == "" {
		return ""
	}
	runes := []rune(sqlText)
	if len(runes) <= maxRunes {
		return sqlText
	}
	return string(runes[:maxRunes]) + "..."
}

func printHumanSQLPerfReport(w io.Writer, r sqlPerfReport, checkMode bool, maxSlow int64) {
	s := r.Summary
	fmt.Fprintf(w, "=== Memlane SQL Performance Report (%s) ===\n", r.Scope)
	fmt.Fprintf(w, "Log: %s (%.2f MiB)\n", r.LogPath, float64(s.LogBytes)/(1024*1024))
	if r.StartedAt != "" {
		fmt.Fprintf(w, "Window: %s -> %s | pid=%d mode=%s slow_threshold=%.1fms\n",
			r.StartedAt, r.LastEventAt, s.SessionPID, cmp.Or(s.Mode, "unknown"), s.SlowThresholdMS)
	}
	fmt.Fprintf(w, "Totals: executions=%d | total_sql=%.2fms | max_stmt=%.3fms | slow_queries=%d | slow_txs=%d | errors=%d\n",
		s.TotalExecutions, s.TotalSQLTimeMS, s.MaxStatementMS, s.SlowQueries, s.SlowTransactions, s.SQLErrors)

	if len(r.ByMaxMS) > 0 {
		fmt.Fprintln(w, "\n--- Top Single-Execution Latency (by max_ms) ---")
		for i, h := range r.ByMaxMS {
			fmt.Fprintf(w, "%2d. max=%8.3fms | avg=%7.3fms | cnt=%6d | slow=%4d | %-6s %-6s %-26s qid=%s\n",
				i+1, h.MaxMS, h.AvgMS, h.Count, h.SlowCount, h.Pool, h.Op, h.Caller, cmp.Or(h.QID, "-"))
			if h.SQLPreview != "" {
				fmt.Fprintf(w, "    sql: %s\n", h.SQLPreview)
			}
		}
	}

	if len(r.ByTotalMS) > 0 {
		fmt.Fprintln(w, "\n--- Top Cumulative SQLite Time (by total_ms) ---")
		for i, h := range r.ByTotalMS {
			fmt.Fprintf(w, "%2d. total=%9.2fms (%5.1f%%) | avg=%7.3fms | max=%8.3fms | cnt=%6d | %-6s %-6s %s\n",
				i+1, h.TotalMS, h.PctTotal, h.AvgMS, h.MaxMS, h.Count, h.Pool, h.Op, h.Caller)
			if h.SQLPreview != "" {
				fmt.Fprintf(w, "    sql: %s\n", h.SQLPreview)
			}
		}
	}

	if len(r.TopTx) > 0 {
		fmt.Fprintln(w, "\n--- Top Write Transactions (by hold_ms + gate_wait_ms) ---")
		for i, tx := range r.TopTx {
			fmt.Fprintf(w, "%2d. hold=%8.3fms | gate_wait=%7.3fms | exec=%8.3fms | end=%6.3fms | stmts=%4d | tx=%d %s %s\n",
				i+1, tx.HoldMS, tx.GateWaitMS, tx.ExecMS, tx.EndMS, tx.Stmts, tx.TxID, tx.Op, tx.Caller)
		}
	}

	if checkMode && r.CheckPassed != nil {
		if *r.CheckPassed {
			fmt.Fprintf(w, "\nSQL CHECK PASSED (slow<=%d, errors=0)\n", max(0, maxSlow))
		} else {
			fmt.Fprintf(w, "\nSQL CHECK FAILED (slow_queries=%d, slow_txs=%d, max_allowed=%d, errors=%d)\n",
				s.SlowQueries, s.SlowTransactions, max(0, maxSlow), s.SQLErrors)
		}
	}
}
