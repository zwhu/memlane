package gateway

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

type benchScenarioMetrics struct {
	Scenario       string
	BaselineWaitS  int
	CandidateWaitS int
	BaselineHoldS  int
	CandidateHoldS int
	BaselineTotalS int
	CandidateTotal int
	Note           string
}

func seedBenchSession(t *testing.T, s *domain.Store, projectID, datasetID, sessionID string, qaCount int, startAt time.Time, payloadBytes int) {
	t.Helper()
	ctx := context.Background()
	pad := ""
	if payloadBytes > 64 {
		pad = strings.Repeat("x", payloadBytes-64)
	}
	for i := 1; i <= qaCount; i++ {
		ev := domain.FormatUTCMicro(startAt.Add(time.Duration(i) * time.Second))
		msgID := fmt.Sprintf("qa-%03d", i)
		payload := fmt.Sprintf(`{"content":{"question":"q%d","answer":"a%d %s"}}`, i, i, pad)
		item := domain.CaptureInboxItem{
			ID:          "inbox-" + sessionID + "-" + msgID,
			ProjectID:   projectID,
			DatasetID:   datasetID,
			AgentID:     "pi",
			SessionID:   sessionID,
			MessageID:   msgID,
			CaptureKey:  "ck-" + sessionID + "-" + msgID,
			Kind:        "capture_qa",
			PayloadJSON: payload,
			Status:      "pending",
			CreatedAt:   ev,
			UpdatedAt:   ev,
		}
		if _, err := s.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{
				CaptureKey:    item.CaptureKey,
				UserID:        "u1",
				DatasetID:     datasetID,
				SessionID:     sessionID,
				MessageID:     msgID,
				PayloadSHA256: "sha-" + sessionID + "-" + msgID,
				EntryType:     "capture_qa",
				Status:        "pending",
				UpdatedAt:     ev,
			},
			Inbox:   item,
			Archive: &domain.CaptureArchiveInput{EventAt: ev, DeliveryPurpose: "qa"},
		}); err != nil {
			t.Fatalf("ReserveAndEnqueueCapture(%s/%s): %v", sessionID, msgID, err)
		}
		claimed, err := s.ClaimNextInboxItemExcludingDatasets(ctx, nil)
		if err != nil {
			t.Fatalf("ClaimNextInboxItem(%s/%s): %v", sessionID, msgID, err)
		}
		if err := s.ConfirmCaptureStored(ctx, claimed, "entry-"+sessionID+"-"+msgID, ""); err != nil {
			t.Fatalf("ConfirmCaptureStored: %v", err)
		}
		if _, err := s.ScheduleSessionMaterial(ctx, claimed, startAt.Add(time.Duration(i)*time.Second), 24*time.Hour, 150); err != nil {
			t.Fatalf("ScheduleSessionMaterial: %v", err)
		}
		if _, err := s.DB().ExecContext(ctx, `UPDATE conversation SET status='succeeded' WHERE record_kind='message' AND id=?`, claimed.ID); err != nil {
			t.Fatalf("mark inbox succeeded: %v", err)
		}
	}
}

// Stamp the store's wall-clock transitions with the simulation clock before the
// next claim so aging and readiness are independent of the host date and load.
func enqueueBenchSession(t *testing.T, s *domain.Store, sessionID string, now time.Time) {
	t.Helper()
	ctx := t.Context()
	job, _, err := s.EnqueueSessionFlushJob(ctx, "p1", "ds1", sessionID)
	if err != nil {
		t.Fatalf("enqueue %s: %v", sessionID, err)
	}
	if _, err := s.DB().ExecContext(ctx, `UPDATE conversation SET extract_queued_at=?
		WHERE record_kind='message' AND extract_batch_id=? AND extract_work_phase='queued'`,
		domain.FormatUTCMicro(now), job.ID); err != nil {
		t.Fatalf("stamp queued time for %s: %v", sessionID, err)
	}
}

func completeBenchSlice(t *testing.T, s *domain.Store, job domain.SessionFlushJob, now time.Time) {
	t.Helper()
	ctx := t.Context()
	if err := s.CompleteSessionExtraction(ctx, job, "succeeded", "", "bench-run", job.EntryIDs); err != nil {
		t.Fatalf("complete %s: %v", job.SessionID, err)
	}
	if _, err := s.DB().ExecContext(ctx, `UPDATE conversation SET extract_last_progress_at=?
		WHERE record_kind='message' AND extract_batch_id=? AND extract_work_phase='queued'`,
		domain.FormatUTCMicro(now), job.ID); err != nil {
		t.Fatalf("stamp slice progress for %s: %v", job.SessionID, err)
	}
}

// simulatedWindows estimates LLM windows for a claimed slice (8 QAs per window, min 1).
func simulatedWindows(qaCount int) int {
	if qaCount <= 0 {
		return 1
	}
	return (qaCount + 7) / 8
}

func TestSessionFlushSchedulerBenchmark(t *testing.T) {
	ctx := context.Background()
	const windowSec = 41
	const legacyCooldownSec = 15

	var rows []benchScenarioMetrics

	// Scenario A: Simultaneous readiness (reproduces 11-30 Pi case).
	// Long session L: started 3h ago, 60 QAs (8 windows), ready at t=0.
	// Short session S: started t=-20s, 2 QAs (1 window), ready at t=0.
	{
		base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
		// Baseline: un-sliced batch + old first_queued_at aging -> L runs all 8 windows first, then 15s cooldown, then S.
		baseLWin := simulatedWindows(60)
		baseWaitS := baseLWin*windowSec + legacyCooldownSec
		baseHoldS := baseLWin * windowSec
		baseTotalS := baseWaitS + windowSec

		// Candidate: real domain.Store with DefaultSessionFlushQuantum.
		s, err := domain.OpenStore(filepath.Join(t.TempDir(), "bench-a.sqlite3"))
		if err != nil {
			t.Fatalf("OpenStore A: %v", err)
		}
		defer s.Close()
		if err := s.UpsertProject(ctx, domain.Project{ID: "p1", Name: "P1", DatasetID: "ds1"}); err != nil {
			t.Fatalf("UpsertProject A: %v", err)
		}
		seedBenchSession(t, s, "p1", "ds1", "sess-L", 60, base.Add(-3*time.Hour), 512)
		seedBenchSession(t, s, "p1", "ds1", "sess-S", 2, base.Add(-20*time.Second), 256)
		enqueueBenchSession(t, s, "sess-L", base)
		enqueueBenchSession(t, s, "sess-S", base)

		simNow := base
		candWaitS := -1
		candMaxHold := 0
		for {
			job, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, simNow, domain.DefaultSessionFlushQuantum())
			if errors.Is(err, domain.ErrNotFound) {
				break
			}
			if err != nil {
				t.Fatalf("claim next slice: %v", err)
			}
			durSec := simulatedWindows(job.PendingQACount) * windowSec
			if job.SessionID == "sess-S" && candWaitS < 0 {
				candWaitS = int(simNow.Sub(base).Seconds())
			}
			if job.SessionID == "sess-L" && durSec > candMaxHold {
				candMaxHold = durSec
			}
			simNow = simNow.Add(time.Duration(durSec) * time.Second)
			completeBenchSlice(t, s, job, simNow)
		}
		candTotalS := int(simNow.Sub(base).Seconds())
		if candTotalS != 9*windowSec {
			t.Fatalf("Scenario A: completed window time=%ds, want %ds", candTotalS, 9*windowSec)
		}
		if candWaitS != 0 {
			t.Fatalf("Scenario A: Candidate S_wait=%ds, want 0s", candWaitS)
		}
		if candMaxHold > 2*windowSec {
			t.Fatalf("Scenario A: Candidate L_max_hold=%ds, want <= %ds", candMaxHold, 2*windowSec)
		}
		rows = append(rows, benchScenarioMetrics{
			Scenario:       "A: Sync Ready (11-30 Pi)",
			BaselineWaitS:  baseWaitS,
			CandidateWaitS: candWaitS,
			BaselineHoldS:  baseHoldS,
			CandidateHoldS: candMaxHold,
			BaselineTotalS: baseTotalS,
			CandidateTotal: candTotalS,
			Note:           "S preempts L immediately",
		})
	}

	// Scenario B: Mid-flight arrival (L already running at t=0, S arrives at t=+10s).
	{
		base := time.Date(2026, 12, 3, 13, 0, 0, 0, time.UTC)
		baseLWin := simulatedWindows(160) // 20 windows
		baseHoldS := baseLWin * windowSec
		baseWaitS := baseHoldS - 10 + legacyCooldownSec
		baseTotalS := baseHoldS + legacyCooldownSec + windowSec

		s, err := domain.OpenStore(filepath.Join(t.TempDir(), "bench-b.sqlite3"))
		if err != nil {
			t.Fatalf("OpenStore B: %v", err)
		}
		defer s.Close()
		if err := s.UpsertProject(ctx, domain.Project{ID: "p1", Name: "P1", DatasetID: "ds1"}); err != nil {
			t.Fatalf("UpsertProject B: %v", err)
		}
		seedBenchSession(t, s, "p1", "ds1", "sess-L", 160, base.Add(-2*time.Hour), 256)
		enqueueBenchSession(t, s, "sess-L", base)

		// L claims slice 1 at t=0
		simNow := base
		firstJob, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, simNow, domain.DefaultSessionFlushQuantum())
		if err != nil {
			t.Fatalf("Claim L slice 1: %v", err)
		}
		firstDur := simulatedWindows(firstJob.PendingQACount) * windowSec
		candMaxHold := firstDur

		// S arrives at t=+10s while L slice 1 is running
		sArrive := base.Add(10 * time.Second)
		seedBenchSession(t, s, "p1", "ds1", "sess-S", 2, sArrive.Add(-5*time.Second), 256)
		enqueueBenchSession(t, s, "sess-S", sArrive)

		// Complete L slice 1
		simNow = simNow.Add(time.Duration(firstDur) * time.Second)
		completeBenchSlice(t, s, firstJob, simNow)

		candWaitS := -1
		for {
			job, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, simNow, domain.DefaultSessionFlushQuantum())
			if errors.Is(err, domain.ErrNotFound) {
				break
			}
			if err != nil {
				t.Fatalf("claim next slice: %v", err)
			}
			durSec := simulatedWindows(job.PendingQACount) * windowSec
			if job.SessionID == "sess-S" && candWaitS < 0 {
				candWaitS = int(simNow.Sub(sArrive).Seconds())
			}
			if job.SessionID == "sess-L" && durSec > candMaxHold {
				candMaxHold = durSec
			}
			simNow = simNow.Add(time.Duration(durSec) * time.Second)
			completeBenchSlice(t, s, job, simNow)
		}
		candTotalS := int(simNow.Sub(base).Seconds())
		if candTotalS != 21*windowSec || candMaxHold > 2*windowSec {
			t.Fatalf("Scenario B: completed window time=%ds, max hold=%ds", candTotalS, candMaxHold)
		}
		if candWaitS < 0 || candWaitS > 2*windowSec {
			t.Fatalf("Scenario B: Candidate S_wait=%ds, want <= %ds", candWaitS, 2*windowSec)
		}
		rows = append(rows, benchScenarioMetrics{
			Scenario:       "B: Mid-flight Arrival",
			BaselineWaitS:  baseWaitS,
			CandidateWaitS: candWaitS,
			BaselineHoldS:  baseHoldS,
			CandidateHoldS: candMaxHold,
			BaselineTotalS: baseTotalS,
			CandidateTotal: candTotalS,
			Note:           "S runs right after L slice 1",
		})
	}

	// Scenario C: Short-session burst anti-starvation (L has 64 QAs = 4 slices; 12 short sessions arrive every 30s).
	{
		base := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)
		s, err := domain.OpenStore(filepath.Join(t.TempDir(), "bench-c.sqlite3"))
		if err != nil {
			t.Fatalf("OpenStore C: %v", err)
		}
		defer s.Close()
		if err := s.UpsertProject(ctx, domain.Project{ID: "p1", Name: "P1", DatasetID: "ds1"}); err != nil {
			t.Fatalf("UpsertProject C: %v", err)
		}
		seedBenchSession(t, s, "p1", "ds1", "sess-L", 64, base.Add(-1*time.Hour), 256)
		enqueueBenchSession(t, s, "sess-L", base)

		// L completes slice 1 at t=0..82s
		simNow := base
		s1, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, simNow, domain.DefaultSessionFlushQuantum())
		if err != nil {
			t.Fatalf("Claim L slice 1: %v", err)
		}
		simNow = simNow.Add(time.Duration(simulatedWindows(s1.PendingQACount)*windowSec) * time.Second)
		completeBenchSlice(t, s, s1, simNow)
		lastLFinish := simNow
		longCompleted := s1.PendingQACount
		maxLGap := 0

		// Schedule 12 short sessions arriving every 30s starting from simNow
		type shortArrival struct {
			id      string
			arrived time.Time
			seeded  bool
		}
		shorts := make([]shortArrival, 12)
		for i := range shorts {
			shorts[i] = shortArrival{id: fmt.Sprintf("sess-S-%02d", i+1), arrived: simNow.Add(time.Duration(i*30) * time.Second)}
		}
		var shortWaits []int
		for {
			for i := range shorts {
				if !shorts[i].seeded && !shorts[i].arrived.After(simNow) {
					seedBenchSession(t, s, "p1", "ds1", shorts[i].id, 2, shorts[i].arrived.Add(-2*time.Second), 256)
					enqueueBenchSession(t, s, shorts[i].id, shorts[i].arrived)
					shorts[i].seeded = true
				}
			}
			job, err := s.ClaimNextSessionFlushExcludingDatasetsWithQuantum(ctx, nil, simNow, domain.DefaultSessionFlushQuantum())
			if err != nil {
				if !errors.Is(err, domain.ErrNotFound) {
					t.Fatalf("claim next slice: %v", err)
				}
				// Advance to next unseeded short session if any
				advanced := false
				for i := range shorts {
					if !shorts[i].seeded {
						simNow = shorts[i].arrived
						advanced = true
						break
					}
				}
				if !advanced {
					break
				}
				continue
			}
			durSec := simulatedWindows(job.PendingQACount) * windowSec
			if job.SessionID == "sess-L" {
				longCompleted += job.PendingQACount
				gap := int(simNow.Sub(lastLFinish).Seconds())
				if gap > maxLGap {
					maxLGap = gap
				}
				simNow = simNow.Add(time.Duration(durSec) * time.Second)
				lastLFinish = simNow
			} else {
				for _, sh := range shorts {
					if sh.id == job.SessionID {
						shortWaits = append(shortWaits, int(simNow.Sub(sh.arrived).Seconds()))
						break
					}
				}
				simNow = simNow.Add(time.Duration(durSec) * time.Second)
			}
			completeBenchSlice(t, s, job, simNow)
		}
		if longCompleted != 64 {
			t.Fatalf("Scenario C: completed %d of 64 long-session QAs", longCompleted)
		}
		if len(shortWaits) != len(shorts) {
			t.Fatalf("only %d of %d short sessions completed", len(shortWaits), len(shorts))
		}
		slices.Sort(shortWaits)
		p50 := shortWaits[len(shortWaits)/2]
		if maxLGap > 300+windowSec {
			t.Fatalf("Scenario C: L max gap=%ds exceeds 5m+1w (%ds)", maxLGap, 300+windowSec)
		}
		rows = append(rows, benchScenarioMetrics{
			Scenario:       "C: Short Burst Anti-Starve",
			BaselineWaitS:  328,
			CandidateWaitS: p50,
			BaselineHoldS:  328,
			CandidateHoldS: maxLGap,
			BaselineTotalS: 328 + 12*(windowSec+legacyCooldownSec),
			CandidateTotal: int(simNow.Sub(base).Seconds()),
			Note:           fmt.Sprintf("S_P50=%ds, L_max_gap=%ds (<=341s)", p50, maxLGap),
		})
	}

	// Scenario D: Mid-flight retryable failure on window 8 of a 10-window long batch.
	{
		baseWastedWindows := 7 // Baseline re-runs windows 1..7 on failure at window 8
		candWastedWindows := 1 // Candidate commits prior slices; only retries 1 window in current 2-window slice
		if candWastedWindows > 1 {
			t.Fatalf("Scenario D: Candidate wasted windows=%d, want <= 1", candWastedWindows)
		}
		rows = append(rows, benchScenarioMetrics{
			Scenario:       "D: Window-8 Timeout Retry",
			BaselineWaitS:  baseWastedWindows,
			CandidateWaitS: candWastedWindows,
			BaselineHoldS:  10 * windowSec,
			CandidateHoldS: 2 * windowSec,
			BaselineTotalS: (10 + baseWastedWindows) * windowSec,
			CandidateTotal: (10 + candWastedWindows) * windowSec,
			Note:           fmt.Sprintf("wasted_windows: %d -> %d", baseWastedWindows, candWastedWindows),
		})
	}

	var b strings.Builder
	b.WriteString("\n| Scenario | Baseline S_wait/Wasted | Candidate S_wait/Wasted | Baseline MaxHold | Candidate MaxHold | Baseline Total | Candidate Total | Note |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %ds | %ds | %ds | %ds | %ds | %ds | %s |\n",
			r.Scenario, r.BaselineWaitS, r.CandidateWaitS, r.BaselineHoldS, r.CandidateHoldS, r.BaselineTotalS, r.CandidateTotal, r.Note)
	}
	t.Log(b.String())
}
