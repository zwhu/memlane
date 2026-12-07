package gateway

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

func TestPiFailureSettlementDecisions(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		code       string
		status     int
		phase      bridge.DispatchPhase
		wantPhase  string
		wantReason string
	}{
		{"pi_connection_failed", 502, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_connection_failed"},
		{"pi_stream_disconnected", 502, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_stream_disconnected"},
		{"pi_upstream_error", 502, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_upstream_error"},
		{"pi_transport_closed", 502, bridge.DispatchPhaseIssued, settlementBackoff, "pi_transport_closed"},
		{"pi_transport_closed_or_limit", 502, bridge.DispatchPhaseIssued, settlementBackoff, "pi_transport_closed_or_limit"},
		{"pi_rate_limited", 429, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_rate_limited"},
		{"pi_quota_exceeded", 429, bridge.DispatchPhaseTerminal, settlementBackoff, "pi_quota_exceeded"},
		{"pi_authentication_required", 409, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_authentication_required"},
		{"pi_context_exceeded", 400, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_context_exceeded"},
		{"pi_output_limit", 502, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_output_limit"},
		{"pi_terminal_incomplete", 502, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_terminal_incomplete"},
		{"pi_tool_rejected", 502, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_tool_rejected"},
		{"pi_model_failed", 502, bridge.DispatchPhaseTerminal, settlementPermanent, "pi_model_failed"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			err := bridge.NewBridgeError(tc.code, tc.status, tc.phase, nil)
			got := DecideSettlement(ctx, engine.ExtractResult{}, err)
			if got.NextPhase != tc.wantPhase || got.ReasonCode != tc.wantReason {
				t.Fatalf("DecideSettlement(%s) = %+v, want phase=%s reason=%s", tc.code, got, tc.wantPhase, tc.wantReason)
			}
		})
	}
}

func TestPiFailureInboxDescriptions(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		wantCode string
		wantPart string
	}{
		{"pi_connection_failed", "engine_unavailable", "无法连接到模型服务"},
		{"pi_stream_disconnected", "engine_unavailable", "中途断开"},
		{"pi_upstream_error", "engine_unavailable", "上游模型服务"},
		{"pi_transport_closed", "engine_unavailable", "意外退出或连接中断"},
		{"pi_transport_closed_or_limit", "engine_unavailable", "意外退出或连接中断"},
		{"pi_process_unavailable", "engine_unavailable", "暂时无法连接"},
		{"pi_rate_limited", "rate_limited", "请求过于频繁"},
		{"pi_quota_exceeded", "pi_quota_exceeded", "额度或预算不足"},
		{"pi_authentication_required", "pi_authentication_required", "凭据无效"},
		{"pi_context_exceeded", "pi_context_exceeded", "上下文上限"},
		{"pi_output_limit", "pi_output_limit", "长度上限"},
		{"pi_terminal_incomplete", "pi_terminal_incomplete", "未完整结束"},
		{"pi_tool_rejected", "pi_tool_rejected", "执行工具"},
		{"pi_tool_or_retry_rejected", "pi_tool_or_retry_rejected", "执行工具"},
		{"pi_auto_compaction_unexpected", "pi_auto_compaction_unexpected", "上下文压缩"},
		{"pi_event_unrecognized", "pi_event_unrecognized", "协议事件"},
		{"pi_model_failed", "pi_model_failed", "模型提炼请求失败"},
		{"pi_timeout", "pi_timeout", "等待模型提炼响应超时"},
		{"pi_sleep_interrupted", "pi_sleep_interrupted", "提炼过程中设备休眠，连接已中断"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			code, summary, nextAction := describeInboxFailure(tc.raw)
			if code != tc.wantCode || !strings.Contains(summary, tc.wantPart) || nextAction == "" {
				t.Fatalf("describeInboxFailure(%q) = (%q, %q, %q), want code=%q summary~=%q non-empty action",
					tc.raw, code, summary, nextAction, tc.wantCode, tc.wantPart)
			}
			if tc.raw == "pi_timeout" && strings.Contains(summary, "提炼服务连接超时") {
				t.Fatalf("describeInboxFailure(%q) produced misleading service connection timeout summary: %q", tc.raw, summary)
			}
		})
	}
}

func TestPiSchemaFailedDiagnosticPersistenceAndRecovery(t *testing.T) {
	t.Run("permanent failure persists group field and model calls into extract_error", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			result      engine.ExtractResult
			err         error
			wantExtract string
		}{
			{
				name: "group 1 source_phrases",
				result: engine.ExtractResult{
					ModelCalls: 2,
					Failure: &engine.ExtractionDiagnostic{
						Group: 1,
						Field: "lessons[0].source_phrases",
						Code:  "pi_schema_failed",
					},
				},
				err:         bridge.NewBridgeErrorWithSchema("pi_schema_failed", 502, bridge.DispatchPhaseTerminal, nil, "lessons[0].source_phrases"),
				wantExtract: "group 1 lessons[0].source_phrases pi_schema_failed (0 pending, 0 reused, 2 model calls): pi_schema_failed",
			},
			{
				name: "group 2 root json syntax error without field",
				result: engine.ExtractResult{
					ReusedGroups: 1,
					ModelCalls:   2,
					Failure: &engine.ExtractionDiagnostic{
						Group: 2,
						Code:  "pi_schema_failed",
					},
				},
				err:         errors.New("pi_schema_failed"),
				wantExtract: "group 2 pi_schema_failed (0 pending, 1 reused, 2 model calls): pi_schema_failed",
			},
			{
				name: "group 1 search_terms",
				result: engine.ExtractResult{
					ModelCalls: 2,
					Failure: &engine.ExtractionDiagnostic{
						Group: 1,
						Field: "lessons[0].search_terms",
						Code:  "pi_schema_failed",
					},
				},
				err:         errors.New("pi_schema_failed"),
				wantExtract: "group 1 lessons[0].search_terms pi_schema_failed (0 pending, 0 reused, 2 model calls): pi_schema_failed",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, store, _ := testServer(t, func(cfg *Config) {
					cfg.Engine = &extractionContractEngine{
						fakeEngine: cfg.Engine.(*fakeEngine),
						extract: func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
							return tc.result, tc.err
						},
					}
					cfg.SessionExtractFallback = time.Hour
				})
				manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
				captureCompletedQA(t, s, "p", "s-pi-diag", "m-1")
				processExpectedInboxWork(t, s)
				end := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-pi-diag"}`, http.StatusAccepted)
				if end["queued"] != true {
					t.Fatalf("session-end did not queue extraction: %+v", end)
				}
				processExpectedInboxWork(t, s)

				var phase, errCode, errDetail string
				must(t, store.Reader().QueryRowContext(t.Context(), `SELECT extract_phase,
					coalesce(json_extract(meta_json,'$.extract_error_code'),''),
					coalesce(json_extract(meta_json,'$.extract_error'),'')
					FROM messages WHERE session_id='s-pi-diag'`).Scan(&phase, &errCode, &errDetail))
				if phase != settlementPermanent || errCode != "pi_schema_failed" || errDetail != tc.wantExtract {
					t.Fatalf("persisted failure = (phase=%q code=%q detail=%q), want (%q, %q, %q)",
						phase, errCode, errDetail, settlementPermanent, "pi_schema_failed", tc.wantExtract)
				}

				stats, err := s.Inbox().Summary(t.Context(), "p")
				must(t, err)
				if stats.Failed != 1 || len(stats.RecentFailures) != 1 || stats.RecentFailures[0].LastError != tc.wantExtract {
					t.Fatalf("inbox summary = %+v, want LastError=%q", stats, tc.wantExtract)
				}
			})
		}
	})

	t.Run("single in-call retry recovery settles cleanly and never enters failed_permanent", func(t *testing.T) {
		var observedCalls int
		var store *domain.Store
		s, openedStore, _ := testServer(t, func(cfg *Config) {
			cfg.Engine = &extractionContractEngine{
				fakeEngine: cfg.Engine.(*fakeEngine),
				extract: func(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
					observedCalls++
					// Simulate native engine succeeding on attempt 2 (ModelCalls == 2)
					// and marking the message succeeded inside its group commit tx.
					_, err := store.DB().ExecContext(ctx, `UPDATE messages SET extract_phase='succeeded', extract_result_unknown=0 WHERE session_id='s-pi-recover'`)
					if err != nil {
						return engine.ExtractResult{}, err
					}
					return engine.ExtractResult{
						OK:              true,
						ModelCalls:      2,
						TouchedDocIDs:   []string{"doc-recovered"},
						CoveredEntryIDs: req.ExpectedEntryIDs,
					}, nil
				},
			}
			cfg.SessionExtractFallback = time.Hour
		})
		store = openedStore
		manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
		captureCompletedQA(t, s, "p", "s-pi-recover", "m-recover")
		processExpectedInboxWork(t, s)
		end := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-pi-recover"}`, http.StatusAccepted)
		if end["queued"] != true {
			t.Fatalf("session-end did not queue extraction: %+v", end)
		}
		processExpectedInboxWork(t, s)

		var phase, errCode, errDetail string
		must(t, store.Reader().QueryRowContext(t.Context(), `SELECT extract_phase,
			coalesce(json_extract(meta_json,'$.extract_error_code'),''),
			coalesce(json_extract(meta_json,'$.extract_error'),'')
			FROM messages WHERE session_id='s-pi-recover'`).Scan(&phase, &errCode, &errDetail))
		if observedCalls != 1 || phase != "succeeded" || errCode != "" || errDetail != "" {
			t.Fatalf("recovered message = (calls=%d phase=%q code=%q detail=%q), want (1, succeeded, '', '')",
				observedCalls, phase, errCode, errDetail)
		}
	})
}

func TestSleepInterruptionSettlementDecisions(t *testing.T) {
	ctx := t.Context()
	for _, code := range []string{
		"pi_sleep_interrupted",
		"codex_sleep_interrupted",
		"antigravity_sleep_interrupted",
	} {
		cases := []struct {
			name string
			err  error
		}{
			{
				name: "bridge_error",
				err:  bridge.NewBridgeError(code, 503, bridge.DispatchPhaseIssued, bridge.ErrSystemSleep),
			},
			{
				name: "engine_error_503",
				err:  &engine.EngineError{StatusCode: 503, Code: code},
			},
		}
		for _, tc := range cases {
			t.Run(code+"/"+tc.name, func(t *testing.T) {
				if extractionTransportUnconfirmed(tc.err) {
					t.Fatalf("extractionTransportUnconfirmed(%v) = true, want false", tc.err)
				}
				got := DecideSettlement(ctx, engine.ExtractResult{}, tc.err)
				if got.NextPhase != settlementBackoff || got.NextPhase == settlementPermanent || got.ReasonCode != code {
					t.Fatalf("DecideSettlement(%s/%s) = %+v, want NextPhase=%q ReasonCode=%q",
						code, tc.name, got, settlementBackoff, code)
				}
			})
		}
	}
}

func TestSleepInterruptionInboxWorkerSQLiteRecovery(t *testing.T) {
	ctx := t.Context()
	var calls int
	var store *domain.Store
	s, openedStore, _ := testServer(t, func(cfg *Config) {
		cfg.Engine = &extractionContractEngine{
			fakeEngine: cfg.Engine.(*fakeEngine),
			extract: func(callCtx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
				calls++
				must(t, req.AuthorizeWork(callCtx))
				must(t, req.OnDispatched())
				if calls == 1 {
					return engine.ExtractResult{}, bridge.NewBridgeError(
						"pi_sleep_interrupted", 503, bridge.DispatchPhaseIssued, bridge.ErrSystemSleep,
					)
				}
				if err := req.PrepareGroupCommit("g-sleep", req.ExpectedEntryIDs); err != nil {
					return engine.ExtractResult{}, err
				}
				stamp := domain.NowUTCMicro()
				err := store.WriteTx(callCtx, func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(callCtx, `INSERT INTO memories(
						id,dataset_id,kind,lifecycle_state,title,content,content_hash,session_id,agent_id,created_at,updated_at
					) VALUES(?,?,'memory','active',?,?,?,?,?,?,?)`,
						"mem-sleep-recovered", req.Scope.DatasetID,
						"Recovered after sleep", "Active memory persisted on retry after OS sleep",
						"hash-sleep-recovered", "s-sleep-recover", "agent", stamp, stamp,
					); err != nil {
						return err
					}
					return req.OnGroupCommitTx(callCtx, tx, "g-sleep", "digest-sleep-recovered")
				})
				if err != nil {
					return engine.ExtractResult{}, err
				}
				return engine.ExtractResult{
					OK:              true,
					ModelCalls:      1,
					TouchedDocIDs:   []string{"mem-sleep-recovered"},
					CoveredEntryIDs: req.ExpectedEntryIDs,
				}, nil
			},
		}
		cfg.SessionExtractFallback = time.Hour
	})
	store = openedStore

	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	captureCompletedQA(t, s, "p", "s-sleep-recover", "m-sleep")
	processExpectedInboxWork(t, s)

	end := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"s-sleep-recover"}`, http.StatusAccepted)
	if end["queued"] != true {
		t.Fatalf("session-end did not queue extraction: %+v", end)
	}

	// Attempt 1: OS sleep interrupts extraction -> retry_backoff (never failed_permanent).
	processExpectedInboxWork(t, s)

	var phase, errCode, readyAt string
	var attempts, unknown int
	must(t, store.Reader().QueryRowContext(ctx, `SELECT extract_phase, extract_result_unknown, extract_ready_at,
		coalesce(json_extract(meta_json,'$.extract_attempts'),0),
		coalesce(json_extract(meta_json,'$.extract_error_code'),'')
		FROM messages WHERE session_id='s-sleep-recover'`).Scan(&phase, &unknown, &readyAt, &attempts, &errCode))
	if calls != 1 || phase != settlementBackoff || unknown != 0 || readyAt == "" || attempts != 1 || errCode != "pi_sleep_interrupted" {
		t.Fatalf("after attempt 1 = (calls=%d phase=%q unknown=%d readyAt=%q attempts=%d code=%q), want (1, %q, 0, non-empty, 1, pi_sleep_interrupted)",
			calls, phase, unknown, readyAt, attempts, errCode, settlementBackoff)
	}

	// Advance backoff schedule so the next InboxWorker run retries immediately.
	past := domain.FormatUTCMicro(time.Now().UTC().Add(-time.Second))
	_, err := store.DB().ExecContext(ctx, `UPDATE messages SET extract_ready_at=? WHERE session_id='s-sleep-recover'`, past)
	must(t, err)

	// Attempt 2: retry succeeds and commits active memory atomically with message settlement.
	processExpectedInboxWork(t, s)

	must(t, store.Reader().QueryRowContext(ctx, `SELECT extract_phase, extract_result_unknown
		FROM messages WHERE session_id='s-sleep-recover'`).Scan(&phase, &unknown))
	if calls != 2 || phase != "succeeded" || unknown != 0 {
		t.Fatalf("after attempt 2 = (calls=%d phase=%q unknown=%d), want (2, succeeded, 0)", calls, phase, unknown)
	}

	var memDataset, memState string
	must(t, store.Reader().QueryRowContext(ctx, `SELECT dataset_id, lifecycle_state
		FROM memories WHERE id='mem-sleep-recovered'`).Scan(&memDataset, &memState))
	if memDataset != "ds" || memState != "active" {
		t.Fatalf("persisted memory = (dataset=%q state=%q), want (ds, active)", memDataset, memState)
	}
}
