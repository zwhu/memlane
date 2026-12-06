package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway/recall"
)

const (
	benchDataDirEnv     = "MEMLANE_BENCH_DATA_DIR"
	benchReportOutEnv   = "MEMLANE_BENCH_REPORT_OUT"
	locomoFileName      = "locomo10.json"
	longMemEvalFileName = "longmemeval_oracle.json"
)

// flexString decodes JSON values that appear as either string or number in
// public benchmark releases (e.g. LoCoMo "answer": 2022, LongMemEval "answer": 3).
type flexString string

func (s *flexString) UnmarshalJSON(raw []byte) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		*s = ""
		return nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		*s = flexString(str)
		return nil
	}
	var num json.Number
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err == nil {
		*s = flexString(num.String())
		return nil
	}
	return fmt.Errorf("unsupported answer JSON token: %s", trimmed)
}

// --- LoCoMo (ACL 2024, Snap Research) Schema & Parser ---

// Official LoCoMo category mapping verified against snap-research/locomo
// task_eval/evaluation.py and task_eval/evaluation_stats.py (keys = [4, 1, 2, 3, 5]):
//
//	4 = Single-hop, 1 = Multi-hop, 2 = Temporal, 3 = Open-domain, 5 = Adversarial.
const (
	locomoCatMultiHop    = 1
	locomoCatTemporal    = 2
	locomoCatOpenDomain  = 3
	locomoCatSingleHop   = 4
	locomoCatAdversarial = 5
)

func locomoCategoryName(cat int) string {
	switch cat {
	case locomoCatSingleHop:
		return "Single-hop (Cat 4)"
	case locomoCatMultiHop:
		return "Multi-hop (Cat 1)"
	case locomoCatTemporal:
		return "Temporal (Cat 2)"
	case locomoCatOpenDomain:
		return "Open-domain (Cat 3)"
	case locomoCatAdversarial:
		return "Adversarial (Cat 5)"
	default:
		return fmt.Sprintf("Category %d", cat)
	}
}

type locomoSample struct {
	SampleID    string                     `json:"sample_id"`
	QA          []locomoQA                 `json:"qa"`
	ConvRaw     map[string]json.RawMessage `json:"conversation"`
	ObsRaw      map[string]json.RawMessage `json:"observation"`
	Speakers    []string                   `json:"-"`
	Sessions    []locomoSession            `json:"-"`
	ObsBySess   map[string][]locomoObs     `json:"-"`
	ValidDiaIDs map[string]bool            `json:"-"`
}

type locomoQA struct {
	Question          string     `json:"question"`
	Answer            flexString `json:"answer"`
	AdversarialAnswer flexString `json:"adversarial_answer"`
	EvidenceRaw       []string   `json:"evidence"`
	Category          int        `json:"category"`
	EvidenceTurns     []string   `json:"-"`
	EvidenceSessions  []string   `json:"-"`
}

type locomoTurn struct {
	Speaker     string `json:"speaker"`
	DiaID       string `json:"dia_id"`
	Text        string `json:"text"`
	BlipCaption string `json:"blip_caption"`
}

type locomoSession struct {
	Num      int
	ID       string // Canonical "D<num>" matching evidence anchors
	DateTime string
	ISODate  string
	Turns    []locomoTurn
}

type locomoObs struct {
	Speaker string
	Text    string
	DiaIDs  []string
}

var (
	locomoSessionKeyRe = regexp.MustCompile(`^session_(\d+)$`)
	locomoDiaTokenRe   = regexp.MustCompile(`(?i)D:?(\d+):(\d+)`)
	monthNameMap       = map[string]int{
		"jan": 1, "january": 1, "feb": 2, "february": 2, "mar": 3, "march": 3,
		"apr": 4, "april": 4, "may": 5, "jun": 6, "june": 6,
		"jul": 7, "july": 7, "aug": 8, "august": 8, "sep": 9, "sept": 9, "september": 9,
		"oct": 10, "october": 10, "nov": 11, "november": 11, "dec": 12, "december": 12,
	}
	locomoDateRe = regexp.MustCompile(`(?i)(\d{1,2})\s+([A-Za-z]+),?\s+(\d{4})`)
	lmeDateRe    = regexp.MustCompile(`^(\d{4})/(\d{2})/(\d{2})`)
)

func normalizeLoCoMoEvidence(rawItems []string) (turns, sessions []string) {
	seenTurn := map[string]bool{}
	seenSess := map[string]bool{}
	for _, item := range rawItems {
		for _, m := range locomoDiaTokenRe.FindAllStringSubmatch(item, -1) {
			sessNum, err1 := strconv.Atoi(m[1])
			turnNum, err2 := strconv.Atoi(m[2])
			if err1 != nil || err2 != nil || sessNum <= 0 || turnNum <= 0 {
				continue
			}
			sessID := fmt.Sprintf("D%d", sessNum)
			diaID := fmt.Sprintf("D%d:%d", sessNum, turnNum)
			if !seenTurn[diaID] {
				seenTurn[diaID] = true
				turns = append(turns, diaID)
			}
			if !seenSess[sessID] {
				seenSess[sessID] = true
				sessions = append(sessions, sessID)
			}
		}
	}
	return turns, sessions
}

func parseLoCoMoObsEvidence(raw json.RawMessage) []string {
	var single string
	if json.Unmarshal(raw, &single) == nil {
		trimmed := strings.TrimSpace(single)
		if strings.HasPrefix(trimmed, "[") {
			var nested []string
			if json.Unmarshal([]byte(trimmed), &nested) == nil {
				turns, _ := normalizeLoCoMoEvidence(nested)
				return turns
			}
		}
		turns, _ := normalizeLoCoMoEvidence([]string{single})
		return turns
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		turns, _ := normalizeLoCoMoEvidence(list)
		return turns
	}
	return nil
}

func parseLoCoMoISODate(raw string) string {
	m := locomoDateRe.FindStringSubmatch(raw)
	if len(m) != 4 {
		return "2023-01-01"
	}
	day, _ := strconv.Atoi(m[1])
	mon := monthNameMap[strings.ToLower(m[2])]
	year, _ := strconv.Atoi(m[3])
	if mon == 0 || day <= 0 || year <= 0 {
		return "2023-01-01"
	}
	return fmt.Sprintf("%04d-%02d-%02d", year, mon, day)
}

func parseLoCoMoSamples(data []byte) ([]locomoSample, error) {
	var samples []locomoSample
	if err := json.Unmarshal(data, &samples); err != nil {
		return nil, err
	}
	for sIdx := range samples {
		s := &samples[sIdx]
		s.ValidDiaIDs = map[string]bool{}
		s.ObsBySess = map[string][]locomoObs{}
		for _, spKey := range []string{"speaker_a", "speaker_b"} {
			if rawSp, ok := s.ConvRaw[spKey]; ok {
				var sp string
				if json.Unmarshal(rawSp, &sp) == nil && strings.TrimSpace(sp) != "" {
					s.Speakers = append(s.Speakers, strings.TrimSpace(sp))
				}
			}
		}
		for key, raw := range s.ConvRaw {
			m := locomoSessionKeyRe.FindStringSubmatch(key)
			if len(m) != 2 {
				continue
			}
			num, err := strconv.Atoi(m[1])
			if err != nil || num <= 0 {
				continue
			}
			var turns []locomoTurn
			if err := json.Unmarshal(raw, &turns); err != nil || len(turns) == 0 {
				continue
			}
			var dt string
			if dtRaw, ok := s.ConvRaw[fmt.Sprintf("session_%d_date_time", num)]; ok {
				_ = json.Unmarshal(dtRaw, &dt)
			}
			sessID := fmt.Sprintf("D%d", num)
			for tIdx := range turns {
				normTurns, _ := normalizeLoCoMoEvidence([]string{turns[tIdx].DiaID})
				if len(normTurns) == 1 {
					turns[tIdx].DiaID = normTurns[0]
					s.ValidDiaIDs[normTurns[0]] = true
				}
			}
			s.Sessions = append(s.Sessions, locomoSession{
				Num:      num,
				ID:       sessID,
				DateTime: dt,
				ISODate:  parseLoCoMoISODate(dt),
				Turns:    turns,
			})
		}
		slices.SortFunc(s.Sessions, func(a, b locomoSession) int { return cmp.Compare(a.Num, b.Num) })

		for key, raw := range s.ObsRaw {
			if !strings.HasSuffix(key, "_observation") {
				continue
			}
			numStr := strings.TrimSuffix(strings.TrimPrefix(key, "session_"), "_observation")
			num, err := strconv.Atoi(numStr)
			if err != nil || num <= 0 {
				continue
			}
			var bySpeaker map[string][][2]json.RawMessage
			if json.Unmarshal(raw, &bySpeaker) != nil {
				continue
			}
			sessID := fmt.Sprintf("D%d", num)
			speakers := make([]string, 0, len(bySpeaker))
			for sp := range bySpeaker {
				speakers = append(speakers, sp)
			}
			slices.Sort(speakers)
			for _, sp := range speakers {
				for _, pair := range bySpeaker[sp] {
					var text string
					if json.Unmarshal(pair[0], &text) != nil || strings.TrimSpace(text) == "" {
						continue
					}
					s.ObsBySess[sessID] = append(s.ObsBySess[sessID], locomoObs{
						Speaker: sp,
						Text:    strings.TrimSpace(text),
						DiaIDs:  parseLoCoMoObsEvidence(pair[1]),
					})
				}
			}
		}

		for qIdx := range s.QA {
			turns, _ := normalizeLoCoMoEvidence(s.QA[qIdx].EvidenceRaw)
			var validTurns, validSessions []string
			seenSess := map[string]bool{}
			for _, dia := range turns {
				if !s.ValidDiaIDs[dia] {
					continue
				}
				validTurns = append(validTurns, dia)
				sessID, _, _ := strings.Cut(dia, ":")
				if !seenSess[sessID] {
					seenSess[sessID] = true
					validSessions = append(validSessions, sessID)
				}
			}
			s.QA[qIdx].EvidenceTurns = validTurns
			s.QA[qIdx].EvidenceSessions = validSessions
		}
	}
	return samples, nil
}

// --- LongMemEval (ICLR 2025) Schema & Parser ---

type longMemEvalTurn struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	HasAnswer bool   `json:"has_answer"`
}

type longMemEvalItem struct {
	QuestionID         string              `json:"question_id"`
	QuestionType       string              `json:"question_type"`
	Question           string              `json:"question"`
	Answer             flexString          `json:"answer"`
	QuestionDate       string              `json:"question_date"`
	HaystackDates      []string            `json:"haystack_dates"`
	HaystackSessionIDs []string            `json:"haystack_session_ids"`
	HaystackSessions   [][]longMemEvalTurn `json:"haystack_sessions"`
	AnswerSessionIDs   []string            `json:"answer_session_ids"`
	IsAbstention       bool                `json:"-"`
	GoldTurnKeys       []string            `json:"-"`
	LatestSessionID    string              `json:"-"`
	OlderSessionID     string              `json:"-"`
	AsksHistorical     bool                `json:"-"`
}

type lmeQAPair struct {
	TurnKey   string // "<session_id>#<pair_idx>"
	Question  string
	Answer    string
	HasAnswer bool
}

type lmeSessionRecord struct {
	SessionID string
	RawDate   string
	ISODate   string
	Pairs     []lmeQAPair
}

var historicalCueRe = regexp.MustCompile(`(?i)\b(previous|previously|initially|originally|prior|earlier|used to|before i (?:got|updated|purchased|moved|switched|started))\b`)

func parseLMEISODate(raw string) string {
	if m := lmeDateRe.FindStringSubmatch(strings.TrimSpace(raw)); len(m) == 4 {
		return m[1] + "-" + m[2] + "-" + m[3]
	}
	return "2023-01-01"
}

func pairLMESessionTurns(sessionID string, turns []longMemEvalTurn) []lmeQAPair {
	var pairs []lmeQAPair
	for i := 0; i < len(turns); {
		t0 := turns[i]
		pair := lmeQAPair{TurnKey: fmt.Sprintf("%s#%d", sessionID, len(pairs))}
		if strings.EqualFold(t0.Role, "user") {
			pair.Question = strings.TrimSpace(t0.Content)
			pair.HasAnswer = t0.HasAnswer
			if i+1 < len(turns) && strings.EqualFold(turns[i+1].Role, "assistant") {
				pair.Answer = strings.TrimSpace(turns[i+1].Content)
				pair.HasAnswer = pair.HasAnswer || turns[i+1].HasAnswer
				i += 2
			} else {
				i++
			}
		} else {
			pair.Answer = strings.TrimSpace(t0.Content)
			pair.HasAnswer = t0.HasAnswer
			i++
		}
		if pair.Question != "" || pair.Answer != "" {
			pairs = append(pairs, pair)
		}
	}
	return pairs
}

func parseLongMemEvalItems(data []byte) ([]longMemEvalItem, []lmeSessionRecord, error) {
	var items []longMemEvalItem
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, nil, err
	}
	sessionMap := map[string]*lmeSessionRecord{}
	var sessionOrder []string

	for idx := range items {
		it := &items[idx]
		it.IsAbstention = strings.HasSuffix(it.QuestionID, "_abs")
		it.AsksHistorical = historicalCueRe.MatchString(it.Question)
		answerSet := map[string]bool{}
		for _, sid := range it.AnswerSessionIDs {
			answerSet[sid] = true
		}

		var datedAns []struct {
			sid  string
			date string
		}
		for sIdx, sid := range it.HaystackSessionIDs {
			if sIdx >= len(it.HaystackSessions) {
				break
			}
			var rawDate string
			if sIdx < len(it.HaystackDates) {
				rawDate = it.HaystackDates[sIdx]
			}
			pairs := pairLMESessionTurns(sid, it.HaystackSessions[sIdx])
			for _, p := range pairs {
				if p.HasAnswer && !it.IsAbstention {
					it.GoldTurnKeys = append(it.GoldTurnKeys, p.TurnKey)
				}
			}
			if answerSet[sid] {
				datedAns = append(datedAns, struct{ sid, date string }{sid: sid, date: strings.TrimSpace(rawDate)})
			}
			if _, exists := sessionMap[sid]; !exists {
				sessionMap[sid] = &lmeSessionRecord{
					SessionID: sid,
					RawDate:   rawDate,
					ISODate:   parseLMEISODate(rawDate),
					Pairs:     pairs,
				}
				sessionOrder = append(sessionOrder, sid)
			}
		}
		if it.QuestionType == "knowledge-update" && !it.IsAbstention && len(datedAns) >= 2 {
			slices.SortStableFunc(datedAns, func(a, b struct{ sid, date string }) int {
				return cmp.Compare(a.date, b.date)
			})
			it.OlderSessionID = datedAns[0].sid
			it.LatestSessionID = datedAns[len(datedAns)-1].sid
		}
	}

	sessions := make([]lmeSessionRecord, 0, len(sessionOrder))
	for _, sid := range sessionOrder {
		sessions = append(sessions, *sessionMap[sid])
	}
	return items, sessions, nil
}

// --- Deterministic Completer for Unified v30 Distillation & Concept Graph ---

var windowTurnHeaderRe = regexp.MustCompile(`(?m)^\[#(\d+)\] \[role=user\] User: (.*)$`)
var capitalizedEntityRe = regexp.MustCompile(`\b([A-Z][a-zA-Z0-9+_-]{2,}(?:\s+[A-Z][a-zA-Z0-9+_-]{2,}){0,2})\b`)

type scriptedWindowLesson struct {
	MatchQuestion string
	Title         string
	Statement     string
	LessonType    string
	StateKey      string
	SearchTerms   []string
	TopicEntities []string // Specific non-speaker entities; pairs form concept edges
	HubEntity     string   // Only populated in controlled hub-pathology micro-benchmark
}

type deterministicBenchCompleter struct {
	mu      sync.Mutex
	lessons []scriptedWindowLesson
}

func (c *deterministicBenchCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	var prompt string
	if len(req.Messages) > 0 {
		prompt = req.Messages[len(req.Messages)-1].Content
	}
	_, windowBody, _ := strings.Cut(prompt, "SESSION WINDOW\n")
	matches := windowTurnHeaderRe.FindAllStringSubmatch(windowBody, -1)

	indexByQuestion := map[string][]int{}
	for _, m := range matches {
		idx, err := strconv.Atoi(m[1])
		if err != nil || idx <= 0 {
			continue
		}
		qLine := strings.TrimSpace(m[2])
		indexByQuestion[qLine] = append(indexByQuestion[qLine], idx)
	}

	c.mu.Lock()
	var candidates []scriptedWindowLesson
	for _, item := range c.lessons {
		if len(indexByQuestion[item.MatchQuestion]) > 0 {
			candidates = append(candidates, item)
		}
	}
	c.mu.Unlock()

	lessons := make([]map[string]any, 0, len(candidates))
	entities := make([]map[string]any, 0)
	edges := make([]map[string]any, 0)
	seenEntity := map[string]bool{}
	addEntity := func(name, kind string) {
		key := strings.ToLower(strings.TrimSpace(name)) + "|" + kind
		if strings.TrimSpace(name) == "" || seenEntity[key] {
			return
		}
		seenEntity[key] = true
		entities = append(entities, map[string]any{
			"name":        name,
			"entity_type": kind,
			"summary":     name,
			"aliases":     []string{},
		})
	}

	for _, cand := range candidates {
		idxs := indexByQuestion[cand.MatchQuestion]
		if len(idxs) == 0 {
			continue
		}
		lessonIdx := len(lessons)
		lType := cmp.Or(cand.LessonType, "convention")
		lessons = append(lessons, map[string]any{
			"title":          cand.Title,
			"statement":      cand.Statement,
			"why_learned":    "benchmark session observation",
			"lesson_type":    lType,
			"state_key":      cand.StateKey,
			"source_indices": []int{idxs[0]},
			"search_terms":   cand.SearchTerms,
		})

		if hub := strings.TrimSpace(cand.HubEntity); hub != "" {
			addEntity(hub, "person")
			for _, dst := range cand.TopicEntities {
				dst = strings.TrimSpace(dst)
				if dst == "" || strings.EqualFold(dst, hub) {
					continue
				}
				addEntity(dst, "concept")
				edges = append(edges, map[string]any{
					"lesson_index": lessonIdx,
					"src_name":     hub,
					"src_type":     "person",
					"dst_name":     dst,
					"dst_type":     "concept",
					"rel":          "discussed",
					"fact_text":    cand.Statement,
				})
			}
			continue
		}

		// Connect specific concept pairs (aligns with coding_distill_and_graph.txt:
		// avoid attaching every memory to a generic User/Speaker super-hub).
		for i := 0; i+1 < len(cand.TopicEntities); i++ {
			src := strings.TrimSpace(cand.TopicEntities[i])
			dst := strings.TrimSpace(cand.TopicEntities[i+1])
			if src == "" || dst == "" || strings.EqualFold(src, dst) {
				continue
			}
			addEntity(src, "concept")
			addEntity(dst, "concept")
			edges = append(edges, map[string]any{
				"lesson_index": lessonIdx,
				"src_name":     src,
				"src_type":     "concept",
				"dst_name":     dst,
				"dst_type":     "concept",
				"rel":          "related_to",
				"fact_text":    cand.Statement,
			})
		}
	}

	payload, err := json.Marshal(map[string]any{
		"lessons":  lessons,
		"entities": entities,
		"edges":    edges,
	})
	if err != nil {
		return native.CompletionResponse{}, err
	}
	return native.CompletionResponse{
		Content:     string(payload),
		ModelDigest: req.ExpectedModelDigest,
	}, nil
}

func (*deterministicBenchCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{}, errors.New("unexpected probe in offline benchmark")
}

func extractSpecificTopics(text string, excludeSpeakers []string) []string {
	seen := map[string]bool{
		"the": true, "this": true, "that": true, "there": true, "they": true, "their": true,
		"when": true, "what": true, "where": true, "after": true, "before": true, "during": true,
		"monday": true, "tuesday": true, "wednesday": true, "thursday": true, "friday": true, "saturday": true, "sunday": true,
		"january": true, "february": true, "march": true, "april": true, "may": true, "june": true,
		"july": true, "august": true, "september": true, "october": true, "november": true, "december": true,
	}
	for _, sp := range excludeSpeakers {
		seen[strings.ToLower(strings.TrimSpace(sp))] = true
	}
	var out []string
	for _, m := range capitalizedEntityRe.FindAllStringSubmatch(text, -1) {
		cand := strings.TrimSpace(m[1])
		low := strings.ToLower(cand)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, cand)
		if len(out) >= 3 {
			break
		}
	}
	return out
}

// --- Metrics & Deduplicated IR Evaluation ---

type irAccumulator struct {
	Count          int
	AnyHit1        int
	AnyHit5        int
	AnyHit10       int
	AllHit5        int
	AllHit10       int
	FracRecall1Sum float64
	FracRecall5Sum float64
	FracRecall10   float64
	MRR10Sum       float64
	LatenciesUS    []float64
}

func (a *irAccumulator) merge(other irAccumulator) {
	a.Count += other.Count
	a.AnyHit1 += other.AnyHit1
	a.AnyHit5 += other.AnyHit5
	a.AnyHit10 += other.AnyHit10
	a.AllHit5 += other.AllHit5
	a.AllHit10 += other.AllHit10
	a.FracRecall1Sum += other.FracRecall1Sum
	a.FracRecall5Sum += other.FracRecall5Sum
	a.FracRecall10 += other.FracRecall10
	a.MRR10Sum += other.MRR10Sum
	a.LatenciesUS = append(a.LatenciesUS, other.LatenciesUS...)
}

type irSummary struct {
	Count        int
	FracRecall1  float64
	FracRecall5  float64
	FracRecall10 float64
	AnyRecall1   float64
	AnyRecall5   float64
	AnyRecall10  float64
	AllRecall5   float64
	AllRecall10  float64
	MRR10        float64
	LatencyP50MS float64
	LatencyP95MS float64
}

// recordGroundedQuery evaluates a ranked slice of SearchHits against a non-empty
// gold ID set (either unique SessionIDs or unique TurnIDs).
// Crucial methodological invariants:
//  1. K-budget slicing happens on actual returned SearchHits first (hits[:min(K,len)]),
//     never peeking past rank K.
//  2. Matched gold IDs inside hits[:K] are deduplicated as a set so multiple chunks/turns
//     from the same session never double-count toward FracRecall@K or AllRecall@K.
func (a *irAccumulator) recordGroundedQuery(hitGoldIDs [][]string, gold []string, latency time.Duration) (anyAt10, allAt10 bool) {
	if len(gold) == 0 {
		return false, false
	}
	goldSet := make(map[string]bool, len(gold))
	for _, g := range gold {
		goldSet[g] = true
	}
	a.Count++
	a.LatenciesUS = append(a.LatenciesUS, float64(latency.Microseconds()))

	firstRank := 0
	matchedAt := func(k int) int {
		seenGold := map[string]bool{}
		bound := min(k, len(hitGoldIDs))
		for i := range bound {
			for _, id := range hitGoldIDs[i] {
				if goldSet[id] {
					seenGold[id] = true
				}
			}
		}
		return len(seenGold)
	}
	for i := range min(10, len(hitGoldIDs)) {
		hit := false
		for _, id := range hitGoldIDs[i] {
			if goldSet[id] {
				hit = true
				break
			}
		}
		if hit {
			firstRank = i + 1
			break
		}
	}

	m1 := matchedAt(1)
	m5 := matchedAt(5)
	m10 := matchedAt(10)
	denom := float64(len(goldSet))

	if m1 > 0 {
		a.AnyHit1++
	}
	if m5 > 0 {
		a.AnyHit5++
	}
	if m10 > 0 {
		a.AnyHit10++
		anyAt10 = true
	}
	if m5 == len(goldSet) {
		a.AllHit5++
	}
	if m10 == len(goldSet) {
		a.AllHit10++
		allAt10 = true
	}
	a.FracRecall1Sum += float64(m1) / denom
	a.FracRecall5Sum += float64(m5) / denom
	a.FracRecall10 += float64(m10) / denom
	if firstRank > 0 {
		a.MRR10Sum += 1.0 / float64(firstRank)
	}
	return anyAt10, allAt10
}

func (a *irAccumulator) summarize() irSummary {
	if a.Count == 0 {
		return irSummary{}
	}
	n := float64(a.Count)
	lat := slices.Clone(a.LatenciesUS)
	slices.Sort(lat)
	percentile := func(p float64) float64 {
		if len(lat) == 0 {
			return 0
		}
		idx := int(math.Ceil(p*float64(len(lat)))) - 1
		idx = max(0, min(len(lat)-1, idx))
		return lat[idx] / 1000.0
	}
	return irSummary{
		Count:        a.Count,
		FracRecall1:  a.FracRecall1Sum / n,
		FracRecall5:  a.FracRecall5Sum / n,
		FracRecall10: a.FracRecall10 / n,
		AnyRecall1:   float64(a.AnyHit1) / n,
		AnyRecall5:   float64(a.AnyHit5) / n,
		AnyRecall10:  float64(a.AnyHit10) / n,
		AllRecall5:   float64(a.AllHit5) / n,
		AllRecall10:  float64(a.AllHit10) / n,
		MRR10:        a.MRR10Sum / n,
		LatencyP50MS: percentile(0.50),
		LatencyP95MS: percentile(0.95),
	}
}

type hookAbstentionSummary struct {
	PositiveTotal           int
	PositiveTriggered       int
	PositiveRelevantTop5    int
	NegativeTotal           int
	NegativeAbstained       int
	NegativeFalseInjected   int
	NegativeTrapTurnHit     int
	PositiveTriggerRate     float64
	PositiveRecall5         float64
	AbstentionRate          float64
	FalsePositiveInjectRate float64
	AbstentionPrecision     float64
	InjectionPrecision      float64
}

func finalizeAbstention(posTotal, posTriggered, posRel5, negTotal, negAbstained, negTrapHit int) hookAbstentionSummary {
	s := hookAbstentionSummary{
		PositiveTotal:         posTotal,
		PositiveTriggered:     posTriggered,
		PositiveRelevantTop5:  posRel5,
		NegativeTotal:         negTotal,
		NegativeAbstained:     negAbstained,
		NegativeFalseInjected: negTotal - negAbstained,
		NegativeTrapTurnHit:   negTrapHit,
	}
	if posTotal > 0 {
		s.PositiveTriggerRate = float64(posTriggered) / float64(posTotal)
		s.PositiveRecall5 = float64(posRel5) / float64(posTotal)
	}
	if negTotal > 0 {
		s.AbstentionRate = float64(negAbstained) / float64(negTotal)
		s.FalsePositiveInjectRate = float64(s.NegativeFalseInjected) / float64(negTotal)
	}
	silentTotal := (posTotal - posTriggered) + negAbstained
	if silentTotal > 0 {
		s.AbstentionPrecision = float64(negAbstained) / float64(silentTotal)
	}
	injectedTotal := posTriggered + s.NegativeFalseInjected
	if injectedTotal > 0 {
		s.InjectionPrecision = float64(posRel5) / float64(injectedTotal)
	}
	return s
}

// --- Deterministic Query Expansion & Failure Attribution Helpers ---

var extraEnglishFunctionWords = func() map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(`a an i in on at to of by as or if it is am be been being do does did
my me we us our he him his she her they them their its from into over after before during between under
up out off so than too very also just now then once more most many much first last new old`) {
		m[w] = true
	}
	return m
}()

var temporalQuestionRe = regexp.MustCompile(`(?i)\b(when|date|year|month|week|yesterday|ago|before|after|first|last|earlier|later|how long|how many days)\b`)
var relativeTimeEvidenceRe = regexp.MustCompile(`(?i)\b(yesterday|last week|last month|last year|two days ago|few days ago|next week|next month|tomorrow|recently|other day)\b`)

func naiveEnglishStem(word string) string {
	w := strings.ToLower(strings.TrimSpace(word))
	if len(w) <= 3 {
		return w
	}
	irregular := map[string]string{
		"went": "go", "gone": "go", "bought": "buy", "ran": "run", "running": "run",
		"took": "take", "taken": "take", "made": "make", "met": "meet", "kept": "keep",
		"paid": "pay", "drove": "drive", "driven": "drive", "wrote": "write", "written": "write",
		"spoke": "speak", "spoken": "speak", "chose": "choose", "chosen": "choose",
		"taught": "teach", "caught": "catch", "spent": "spend", "built": "build",
	}
	if base, ok := irregular[w]; ok {
		return base
	}
	switch {
	case strings.HasSuffix(w, "ies") && len(w) > 4:
		return w[:len(w)-3] + "y"
	case strings.HasSuffix(w, "ing") && len(w) > 5:
		base := w[:len(w)-3]
		if len(base) >= 3 && base[len(base)-1] == base[len(base)-2] {
			base = base[:len(base)-1]
		}
		return base
	case strings.HasSuffix(w, "ed") && len(w) > 4:
		base := w[:len(w)-2]
		if strings.HasSuffix(base, "i") {
			return base[:len(base)-1] + "y"
		}
		return base
	case strings.HasSuffix(w, "es") && len(w) > 4 && (strings.HasSuffix(w, "ches") || strings.HasSuffix(w, "shes") || strings.HasSuffix(w, "xes") || strings.HasSuffix(w, "sses")):
		return w[:len(w)-2]
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && len(w) > 3:
		return w[:len(w)-1]
	}
	return w
}

func expandEnglishInflections(word string) []string {
	stem := naiveEnglishStem(word)
	cands := []string{stem, stem + "s", stem + "ed", stem + "ing"}
	if strings.HasSuffix(stem, "e") && len(stem) > 3 {
		cands = append(cands, stem+"d", stem[:len(stem)-1]+"ing")
	}
	if strings.HasSuffix(stem, "y") && len(stem) > 3 {
		cands = append(cands, stem[:len(stem)-1]+"ies", stem[:len(stem)-1]+"ied")
	}
	reverseIrregular := map[string][]string{
		"go": {"went", "going"}, "buy": {"bought", "buying", "purchase", "purchased"},
		"run": {"ran", "running"}, "paint": {"painted", "painting"},
		"keep": {"kept", "keeping"}, "meet": {"met", "meeting"},
		"spend": {"spent", "spending"}, "catch": {"caught", "catching"},
		"choose": {"chose", "chosen", "choosing"}, "teach": {"taught", "teaching"},
	}
	cands = append(cands, reverseIrregular[stem]...)
	var out []string
	seen := map[string]bool{strings.ToLower(word): true}
	for _, c := range cands {
		c = strings.ToLower(strings.TrimSpace(c))
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func buildDeterministicExpandedQueries(rawQuery string) []string {
	compiled := native.CompileFTSQuery(rawQuery)
	var coreTerms []string
	for _, t := range compiled.Terms {
		if !extraEnglishFunctionWords[t] && len(t) >= 2 {
			coreTerms = append(coreTerms, t)
		}
	}
	if len(coreTerms) == 0 {
		return nil
	}
	var queries []string
	focused := strings.Join(coreTerms[:min(8, len(coreTerms))], " ")
	if !strings.EqualFold(focused, strings.TrimSpace(rawQuery)) {
		queries = append(queries, focused)
	}
	var morphTerms []string
	for _, t := range coreTerms {
		for _, inf := range expandEnglishInflections(t) {
			morphTerms = append(morphTerms, inf)
			if len(morphTerms) >= 10 {
				break
			}
		}
		if len(morphTerms) >= 10 {
			break
		}
	}
	if len(morphTerms) > 0 {
		queries = append(queries, strings.Join(morphTerms, " "))
	}
	if len(queries) > 2 {
		queries = queries[:2]
	}
	return queries
}

type failureAttributionCounts struct {
	TotalMissedAllAt10            int
	LexicalGapParaphrase          int
	LexicalGapMorphological       int
	KnowledgeUpdateStaleInterfere int
	MultiSessionDispersed         int
	TemporalRelativeOrUnindexed   int
	TokenizerStopwordDilution     int
	SameSessionFloodingInTop10    int
	SampleCasesByBucket           map[string]string
}

func newFailureAttribution() failureAttributionCounts {
	return failureAttributionCounts{SampleCasesByBucket: map[string]string{}}
}

func (f *failureAttributionCounts) merge(other failureAttributionCounts) {
	f.TotalMissedAllAt10 += other.TotalMissedAllAt10
	f.LexicalGapParaphrase += other.LexicalGapParaphrase
	f.LexicalGapMorphological += other.LexicalGapMorphological
	f.KnowledgeUpdateStaleInterfere += other.KnowledgeUpdateStaleInterfere
	f.MultiSessionDispersed += other.MultiSessionDispersed
	f.TemporalRelativeOrUnindexed += other.TemporalRelativeOrUnindexed
	f.TokenizerStopwordDilution += other.TokenizerStopwordDilution
	f.SameSessionFloodingInTop10 += other.SameSessionFloodingInTop10
	keys := make([]string, 0, len(other.SampleCasesByBucket))
	for k := range other.SampleCasesByBucket {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		f.recordSample(k, other.SampleCasesByBucket[k])
	}
}

func (f *failureAttributionCounts) recordSample(bucket, desc string) {
	if f.SampleCasesByBucket[bucket] == "" && desc != "" {
		f.SampleCasesByBucket[bucket] = desc
	}
}

func contentWordsSet(text string) (exactWords, stemmedWords map[string]bool) {
	exactWords = map[string]bool{}
	stemmedWords = map[string]bool{}
	q := native.CompileFTSQuery(text)
	for _, w := range q.Terms {
		if extraEnglishFunctionWords[w] || len(w) < 2 {
			continue
		}
		exactWords[w] = true
		stemmedWords[naiveEnglishStem(w)] = true
	}
	return exactWords, stemmedWords
}

func classifyFailureReason(
	f *failureAttributionCounts,
	caseID, qType, question, evidenceText string,
	goldCount int,
	anyAt10, allAt10, staleOutrankedLatest, top10SameSessionFlood bool,
) {
	if allAt10 {
		return
	}
	f.TotalMissedAllAt10++
	if top10SameSessionFlood {
		f.SameSessionFloodingInTop10++
	}
	if qType == "knowledge-update" && staleOutrankedLatest {
		f.KnowledgeUpdateStaleInterfere++
		f.recordSample("knowledge_update_stale", fmt.Sprintf("%s: %q", caseID, question))
		return
	}
	if goldCount > 1 && anyAt10 && !allAt10 {
		f.MultiSessionDispersed++
		f.recordSample("multi_session_dispersed", fmt.Sprintf("%s (gold=%d): %q", caseID, goldCount, question))
		return
	}
	if (qType == "temporal-reasoning" || qType == "Temporal (Cat 2)" || temporalQuestionRe.MatchString(question)) &&
		relativeTimeEvidenceRe.MatchString(evidenceText) {
		f.TemporalRelativeOrUnindexed++
		f.recordSample("temporal_relative", fmt.Sprintf("%s: %q", caseID, question))
		return
	}
	qExact, qStem := contentWordsSet(question)
	evExact, evStem := contentWordsSet(evidenceText)
	exactOverlap, stemOverlap := 0, 0
	for w := range qExact {
		if evExact[w] {
			exactOverlap++
		}
	}
	for s := range qStem {
		if evStem[s] {
			stemOverlap++
		}
	}
	if exactOverlap == 0 {
		if stemOverlap > 0 {
			f.LexicalGapMorphological++
			f.recordSample("lexical_morphological", fmt.Sprintf("%s: %q", caseID, question))
		} else {
			f.LexicalGapParaphrase++
			f.recordSample("lexical_paraphrase", fmt.Sprintf("%s: %q", caseID, question))
		}
		return
	}
	if qType == "temporal-reasoning" || qType == "Temporal (Cat 2)" {
		f.TemporalRelativeOrUnindexed++
		f.recordSample("temporal_relative", fmt.Sprintf("%s: %q", caseID, question))
		return
	}
	f.TokenizerStopwordDilution++
	f.recordSample("tokenizer_stopword", fmt.Sprintf("%s: %q", caseID, question))
}

func hasSameSessionFlooding(hits []engine.SearchHit, goldSessions []string) bool {
	gold := map[string]bool{}
	for _, s := range goldSessions {
		gold[s] = true
	}
	counts := map[string]int{}
	for _, h := range hits[:min(10, len(hits))] {
		if h.SessionID != "" && !gold[h.SessionID] {
			counts[h.SessionID]++
			if counts[h.SessionID] >= 3 {
				return true
			}
		}
	}
	return false
}

// --- Temporary Unified v30 Store Helpers ---

func openTempBenchEngineAt(t *testing.T, storeRoot string, completer native.Completer) (*domain.Store, *native.Engine) {
	t.Helper()
	store, err := domain.OpenStore(filepath.Join(storeRoot, "memlane.sqlite3"))
	if err != nil {
		t.Fatalf("open temp v30 store: %v", err)
	}
	eng, err := native.OpenWithHandles(t.Context(), native.Config{
		StorePath: storeRoot,
		Location:  time.UTC,
		Completer: completer,
	}, store.SQLiteHandles())
	if err != nil {
		_ = store.Close()
		t.Fatalf("open temp native engine: %v", err)
	}
	return store, eng
}

func openTempBenchEngine(t *testing.T, completer native.Completer) (*domain.Store, *native.Engine) {
	t.Helper()
	store, eng := openTempBenchEngineAt(t, t.TempDir(), completer)
	t.Cleanup(func() {
		_ = eng.Close()
		_ = store.Close()
	})
	return store, eng
}

func copySQLiteFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	return errors.Join(copyErr, closeErr)
}

func parallelFor(n int, fn func(idx int)) {
	if n <= 0 {
		return
	}
	workers := min(n, max(1, runtime.GOMAXPROCS(0)))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			fn(i)
		})
	}
	wg.Wait()
}

// --- LoCoMo Full Evaluation Pipeline (Isolated Per-Conversation v30 Stores) ---

type locomoEvalReport struct {
	Convs                    int
	Sessions                 int
	IngestedTurns            int
	DistilledMemories        int
	GraphEdges               int
	PositiveQACount          int
	AdversarialQACount       int
	SkippedEmptyEvidence     int
	RawOnlyChunksTurn        irSummary
	GroupAChunksTurn         irSummary
	GroupAHybridTurn         irSummary
	GroupAChunksSession      irSummary
	GroupAHybridSession      irSummary
	GroupAByCategoryTurn     map[int]irSummary
	GroupBHookLenient        hookAbstentionSummary
	GroupBHookStrict         hookAbstentionSummary
	GroupBHookPrunedStrict   hookAbstentionSummary
	GroupCExpandedChunksTurn irSummary
	Failures                 failureAttributionCounts
}

type builtLoCoMoConv struct {
	sample         locomoSample
	ds             string
	sessionIDs     []string
	scopes         []recall.AuthorizedScope
	store          *domain.Store
	eng            *native.Engine
	entryToDia     map[string]string
	turnTextByDia  map[string]string
	rawTurnAcc     irAccumulator
	ingestedTurns  int
	distilledCount int
	edgeCount      int
	hybridHitsByQ  [][]engine.SearchHit
	hybridAny10ByQ []bool
	hybridAll10ByQ []bool
}

func runLoCoMoBenchmark(t *testing.T, samples []locomoSample) locomoEvalReport {
	t.Helper()
	ctx := t.Context()

	// Pre-allocate isolated temp roots on the main test goroutine.
	roots := make([]string, len(samples))
	for i := range samples {
		roots[i] = t.TempDir()
	}

	convs := make([]builtLoCoMoConv, len(samples))
	var buildErrMu sync.Mutex
	var buildErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		buildErrMu.Lock()
		if buildErr == nil {
			buildErr = err
		}
		buildErrMu.Unlock()
	}

	// Phase 1 (Parallel across CPU cores): Build isolated Unified v30 store per conversation,
	// evaluate Raw-QA-Only control, then distill session observations + concept graph.
	parallelFor(len(samples), func(idx int) {
		sample := samples[idx]
		ds := "locomo-" + sample.SampleID
		projID := "proj-" + sample.SampleID
		completer := &deterministicBenchCompleter{}

		store, err := domain.OpenStore(filepath.Join(roots[idx], "memlane.sqlite3"))
		if err != nil {
			recordErr(fmt.Errorf("open store %s: %w", ds, err))
			return
		}
		eng, err := native.OpenWithHandles(ctx, native.Config{
			StorePath: roots[idx],
			Location:  time.UTC,
			Completer: completer,
		}, store.SQLiteHandles())
		if err != nil {
			_ = store.Close()
			recordErr(fmt.Errorf("open engine %s: %w", ds, err))
			return
		}

		if err := store.UpsertProject(ctx, domain.Project{
			ID: projID, Name: "LoCoMo " + sample.SampleID, DatasetID: ds,
		}); err != nil {
			_ = eng.Close()
			_ = store.Close()
			recordErr(err)
			return
		}

		entryToDia := map[string]string{}
		turnTextByDia := map[string]string{}
		var sessionIDs []string
		turnOrder := 0
		edgeBudget := 5
		for _, sess := range sample.Sessions {
			sessionIDs = append(sessionIDs, sess.ID)
			diaQuestionLine := map[string]string{}
			for _, turn := range sess.Turns {
				turnOrder++
				body := strings.TrimSpace(turn.Speaker + ": " + turn.Text)
				if strings.TrimSpace(turn.BlipCaption) != "" {
					body += " [shares " + strings.TrimSpace(turn.BlipCaption) + "]"
				}
				stamp := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(turnOrder) * time.Second).Format(time.RFC3339)
				ing, err := eng.Ingest(ctx, engine.IngestRequest{
					Scope:      engine.Scope{DatasetID: ds},
					Kind:       engine.IngestKindCaptureQA,
					SourceMeta: engine.SourceMeta{SessionID: sess.ID, ContextDate: sess.ISODate},
					Content: map[string]any{
						"question": body,
						"answer":   "acknowledged",
						"time":     stamp,
					},
				})
				if err != nil {
					_ = eng.Close()
					_ = store.Close()
					recordErr(err)
					return
				}
				entryToDia[ing.EntryID] = turn.DiaID
				diaQuestionLine[turn.DiaID] = strings.Join(strings.Fields(body), " ")
				turnTextByDia[turn.DiaID] = body
			}

			for _, obs := range sample.ObsBySess[sess.ID] {
				var qLine string
				for _, d := range obs.DiaIDs {
					if cand := diaQuestionLine[d]; cand != "" {
						qLine = cand
						break
					}
				}
				if qLine == "" && len(sess.Turns) > 0 {
					qLine = diaQuestionLine[sess.Turns[0].DiaID]
				}
				if qLine == "" {
					continue
				}
				var topics []string
				if edgeBudget > 0 {
					candTopics := extractSpecificTopics(obs.Text, sample.Speakers)
					if len(candTopics) >= 2 {
						topics = candTopics[:2]
						edgeBudget--
					}
				}
				completer.lessons = append(completer.lessons, scriptedWindowLesson{
					MatchQuestion: qLine,
					Title:         obs.Speaker + " session observation",
					Statement:     obs.Text,
					LessonType:    "convention",
					TopicEntities: topics,
				})
			}
		}

		scopes := []recall.AuthorizedScope{{
			Scope: engine.Scope{DatasetID: ds}, ProjectID: projID, Kind: recall.ScopeKindProject,
		}}
		mapTurns := func(hits []engine.SearchHit) [][]string {
			out := make([][]string, len(hits))
			for i, h := range hits {
				var dias []string
				for _, eid := range h.SourceEntryIDs {
					if d := entryToDia[eid]; d != "" && !slices.Contains(dias, d) {
						dias = append(dias, d)
					}
				}
				out[i] = dias
			}
			return out
		}

		var rawAcc irAccumulator
		for _, qa := range sample.QA {
			if qa.Category == locomoCatAdversarial || len(qa.EvidenceTurns) == 0 {
				continue
			}
			t0 := time.Now()
			res, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: eng, Scopes: scopes, Query: qa.Question,
				Mode: engine.SearchModeChunks, Limit: 10,
			})
			if err != nil {
				_ = eng.Close()
				_ = store.Close()
				recordErr(err)
				return
			}
			rawAcc.recordGroundedQuery(mapTurns(res.Hits), qa.EvidenceTurns, time.Since(t0))
		}

		convs[idx] = builtLoCoMoConv{
			sample:         sample,
			ds:             ds,
			sessionIDs:     sessionIDs,
			scopes:         scopes,
			store:          store,
			eng:            eng,
			entryToDia:     entryToDia,
			turnTextByDia:  turnTextByDia,
			rawTurnAcc:     rawAcc,
			ingestedTurns:  turnOrder,
			hybridHitsByQ:  make([][]engine.SearchHit, len(sample.QA)),
			hybridAny10ByQ: make([]bool, len(sample.QA)),
			hybridAll10ByQ: make([]bool, len(sample.QA)),
		}
	})
	for i := range convs {
		if convs[i].eng != nil {
			c := convs[i]
			t.Cleanup(func() {
				_ = c.eng.Close()
				_ = c.store.Close()
			})
		}
	}
	if buildErr != nil {
		t.Fatalf("build LoCoMo raw stores: %v", buildErr)
	}

	// Phase 1b: Uncontended single-threaded latency calibration for Group C0 (Raw QA Archive BEFORE Extract),
	// running the exact same 25 positive queries later calibrated in Phase 2a.
	var seqLatRaw []float64
	for cIdx := range convs {
		c := &convs[cIdx]
		for _, qa := range c.sample.QA {
			if qa.Category == locomoCatAdversarial || len(qa.EvidenceTurns) == 0 {
				continue
			}
			if len(seqLatRaw) >= 25 {
				break
			}
			t0 := time.Now()
			_, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question, Mode: engine.SearchModeChunks, Limit: 10,
			})
			seqLatRaw = append(seqLatRaw, float64(time.Since(t0).Microseconds()))
			if err != nil {
				t.Fatalf("seq locomo raw chunks: %v", err)
			}
		}
		if len(seqLatRaw) >= 25 {
			break
		}
	}

	// Phase 1c (Parallel across CPU cores): Distill verified session observations + concept graph.
	parallelFor(len(convs), func(idx int) {
		c := &convs[idx]
		ext, err := c.eng.Extract(ctx, engine.ExtractRequest{
			Scope:      engine.Scope{DatasetID: c.ds},
			Mode:       engine.ExtractModeSessions,
			SessionIDs: c.sessionIDs,
		})
		if err != nil {
			recordErr(err)
			return
		}
		if err := c.eng.VerifySearchIndexIntegrity(ctx); err != nil {
			recordErr(err)
			return
		}
		gp, err := c.eng.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: c.ds}})
		if err != nil {
			recordErr(err)
			return
		}
		c.distilledCount = len(ext.TouchedDocIDs)
		c.edgeCount = len(gp.Edges)
	})
	if buildErr != nil {
		t.Fatalf("distill LoCoMo stores: %v", buildErr)
	}

	// Phase 2a: Uncontended single-threaded latency calibration (up to 25 positive queries)
	// for Group A1 (chunks), Group A2 (hybrid), and Group C1 (Expanded Queries RRF).
	var seqLatChunks, seqLatHybrid, seqLatExpanded []float64
	for cIdx := range convs {
		c := &convs[cIdx]
		for _, qa := range c.sample.QA {
			if qa.Category == locomoCatAdversarial || len(qa.EvidenceTurns) == 0 {
				continue
			}
			if len(seqLatChunks) >= 25 {
				break
			}
			t0 := time.Now()
			_, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question, Mode: engine.SearchModeChunks, Limit: 10,
			})
			seqLatChunks = append(seqLatChunks, float64(time.Since(t0).Microseconds()))
			if err != nil {
				t.Fatalf("seq locomo chunks: %v", err)
			}
			t1 := time.Now()
			_, err = recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question, Mode: engine.SearchModeHybrid, Limit: 10,
			})
			seqLatHybrid = append(seqLatHybrid, float64(time.Since(t1).Microseconds()))
			if err != nil {
				t.Fatalf("seq locomo hybrid: %v", err)
			}
			expanded := buildDeterministicExpandedQueries(qa.Question)
			t2 := time.Now()
			_, err = recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question, Queries: expanded, Mode: engine.SearchModeChunks, Limit: 10,
			})
			seqLatExpanded = append(seqLatExpanded, float64(time.Since(t2).Microseconds()))
			if err != nil {
				t.Fatalf("seq locomo expanded: %v", err)
			}
		}
		if len(seqLatChunks) >= 25 {
			break
		}
	}

	type convEvalMetrics struct {
		chunksTurn, hybridTurn                   irAccumulator
		chunksSess, hybridSess                   irAccumulator
		byCatTurn                                map[int]*irAccumulator
		expandedTurn                             irAccumulator
		failures                                 failureAttributionCounts
		posTotal, advTotal, skippedEmpty         int
		lenientPosTrig, lenientPosRel5           int
		lenientAdvAbstain, lenientAdvTrap        int
		strictPosTrig, strictPosRel5             int
		strictAdvAbstain, strictAdvTrap          int
		prunedStrictPosTrig, prunedStrictPosRel5 int
		prunedStrictAdvAbstain, prunedTrap       int
	}
	evals := make([]convEvalMetrics, len(convs))
	parallelFor(len(convs), func(idx int) {
		c := &convs[idx]
		m := convEvalMetrics{
			byCatTurn: map[int]*irAccumulator{},
			failures:  newFailureAttribution(),
		}
		for _, cat := range []int{locomoCatSingleHop, locomoCatMultiHop, locomoCatTemporal, locomoCatOpenDomain} {
			m.byCatTurn[cat] = &irAccumulator{}
		}
		mapTurns := func(hits []engine.SearchHit) [][]string {
			out := make([][]string, len(hits))
			for i, h := range hits {
				var dias []string
				for _, eid := range h.SourceEntryIDs {
					if d := c.entryToDia[eid]; d != "" && !slices.Contains(dias, d) {
						dias = append(dias, d)
					}
				}
				out[i] = dias
			}
			return out
		}
		mapSessions := func(hits []engine.SearchHit) [][]string {
			out := make([][]string, len(hits))
			for i, h := range hits {
				if h.SessionID != "" {
					out[i] = []string{h.SessionID}
				}
			}
			return out
		}

		for qIdx, qa := range c.sample.QA {
			if qa.Category == locomoCatAdversarial {
				m.advTotal++
				trapSet := map[string]bool{}
				for _, d := range qa.EvidenceTurns {
					trapSet[d] = true
				}
				checkTrap := func(hits []engine.SearchHit) bool {
					for _, dias := range mapTurns(hits[:min(5, len(hits))]) {
						for _, d := range dias {
							if trapSet[d] {
								return true
							}
						}
					}
					return false
				}

				resLenient, err := recall.Execute(ctx, recall.SearchOptions{
					Engine: c.eng, Scopes: c.scopes, Query: qa.Question,
					Mode: engine.SearchModeChunks, Kind: "distilled", Limit: 5, StrictHookRelevance: false,
				})
				if err != nil {
					recordErr(err)
					return
				}
				if len(resLenient.Hits) == 0 {
					m.lenientAdvAbstain++
				} else if checkTrap(resLenient.Hits) {
					m.lenientAdvTrap++
				}

				resStrict, err := recall.Execute(ctx, recall.SearchOptions{
					Engine: c.eng, Scopes: c.scopes, Query: qa.Question,
					Mode: engine.SearchModeChunks, Kind: "distilled", Limit: 5, StrictHookRelevance: true,
				})
				if err != nil {
					recordErr(err)
					return
				}
				if len(resStrict.Hits) == 0 {
					m.strictAdvAbstain++
				} else if checkTrap(resStrict.Hits) {
					m.strictAdvTrap++
				}

				prunedQ := pruneFunctionWordsForStrictHook(qa.Question)
				resPruned, err := recall.Execute(ctx, recall.SearchOptions{
					Engine: c.eng, Scopes: c.scopes, Query: prunedQ,
					Mode: engine.SearchModeChunks, Kind: "distilled", Limit: 5, StrictHookRelevance: true,
				})
				if err != nil {
					recordErr(err)
					return
				}
				if len(resPruned.Hits) == 0 {
					m.prunedStrictAdvAbstain++
				} else if checkTrap(resPruned.Hits) {
					m.prunedTrap++
				}
				continue
			}

			if len(qa.EvidenceTurns) == 0 {
				m.skippedEmpty++
				continue
			}
			m.posTotal++

			t0 := time.Now()
			resChunks, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question,
				Mode: engine.SearchModeChunks, Limit: 10, StrictHookRelevance: false,
			})
			dChunks := time.Since(t0)
			if err != nil {
				recordErr(err)
				return
			}
			m.chunksTurn.recordGroundedQuery(mapTurns(resChunks.Hits), qa.EvidenceTurns, dChunks)
			m.chunksSess.recordGroundedQuery(mapSessions(resChunks.Hits), qa.EvidenceSessions, dChunks)

			t1 := time.Now()
			resHybrid, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question,
				Mode: engine.SearchModeHybrid, Limit: 10, StrictHookRelevance: false,
			})
			dHybrid := time.Since(t1)
			if err != nil {
				recordErr(err)
				return
			}
			any10, all10 := m.hybridTurn.recordGroundedQuery(mapTurns(resHybrid.Hits), qa.EvidenceTurns, dHybrid)
			m.hybridSess.recordGroundedQuery(mapSessions(resHybrid.Hits), qa.EvidenceSessions, dHybrid)
			if acc := m.byCatTurn[qa.Category]; acc != nil {
				acc.recordGroundedQuery(mapTurns(resHybrid.Hits), qa.EvidenceTurns, dHybrid)
			}

			gold := map[string]bool{}
			for _, d := range qa.EvidenceTurns {
				gold[d] = true
			}
			hasRelTurn := func(hits []engine.SearchHit) bool {
				for _, dias := range mapTurns(hits[:min(5, len(hits))]) {
					for _, d := range dias {
						if gold[d] {
							return true
						}
					}
				}
				return false
			}

			resHookLen, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question,
				Mode: engine.SearchModeChunks, Kind: "distilled", Limit: 5, StrictHookRelevance: false,
			})
			if err != nil {
				recordErr(err)
				return
			}
			if len(resHookLen.Hits) > 0 {
				m.lenientPosTrig++
				if hasRelTurn(resHookLen.Hits) {
					m.lenientPosRel5++
				}
			}

			resHookStrict, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question,
				Mode: engine.SearchModeChunks, Kind: "distilled", Limit: 5, StrictHookRelevance: true,
			})
			if err != nil {
				recordErr(err)
				return
			}
			if len(resHookStrict.Hits) > 0 {
				m.strictPosTrig++
				if hasRelTurn(resHookStrict.Hits) {
					m.strictPosRel5++
				}
			}

			prunedQ := pruneFunctionWordsForStrictHook(qa.Question)
			resHookPruned, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: prunedQ,
				Mode: engine.SearchModeChunks, Kind: "distilled", Limit: 5, StrictHookRelevance: true,
			})
			if err != nil {
				recordErr(err)
				return
			}
			if len(resHookPruned.Hits) > 0 {
				m.prunedStrictPosTrig++
				if hasRelTurn(resHookPruned.Hits) {
					m.prunedStrictPosRel5++
				}
			}

			expanded := buildDeterministicExpandedQueries(qa.Question)
			t2 := time.Now()
			resExp, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: c.eng, Scopes: c.scopes, Query: qa.Question, Queries: expanded,
				Mode: engine.SearchModeChunks, Limit: 10, StrictHookRelevance: false,
			})
			dExp := time.Since(t2)
			if err != nil {
				recordErr(err)
				return
			}
			m.expandedTurn.recordGroundedQuery(mapTurns(resExp.Hits), qa.EvidenceTurns, dExp)

			var evBuilder strings.Builder
			for _, d := range qa.EvidenceTurns {
				evBuilder.WriteString(c.turnTextByDia[d])
				evBuilder.WriteByte(' ')
			}
			flood := hasSameSessionFlooding(resHybrid.Hits, qa.EvidenceSessions)
			classifyFailureReason(
				&m.failures,
				fmt.Sprintf("%s#%d", c.sample.SampleID, qIdx),
				locomoCategoryName(qa.Category),
				qa.Question,
				evBuilder.String(),
				len(qa.EvidenceTurns),
				any10, all10, false, flood,
			)
		}
		evals[idx] = m
	})
	if buildErr != nil {
		t.Fatalf("LoCoMo parallel evaluation: %v", buildErr)
	}

	var (
		rawChunksTurn                            irAccumulator
		groupAChunksTurn, groupAHybridTurn       irAccumulator
		groupAChunksSess, groupAHybridSess       irAccumulator
		byCatTurn                                = map[int]*irAccumulator{}
		groupCExpandedTurn                       irAccumulator
		failures                                 = newFailureAttribution()
		totalSessions, totalTurns                int
		totalMemories, totalEdges                int
		posTotal, advTotal, skippedEmpty         int
		lenientPosTrig, lenientPosRel5           int
		lenientAdvAbstain, lenientAdvTrap        int
		strictPosTrig, strictPosRel5             int
		strictAdvAbstain, strictAdvTrap          int
		prunedStrictPosTrig, prunedStrictPosRel5 int
		prunedStrictAdvAbstain, prunedTrap       int
	)
	for _, cat := range []int{locomoCatSingleHop, locomoCatMultiHop, locomoCatTemporal, locomoCatOpenDomain} {
		byCatTurn[cat] = &irAccumulator{}
	}
	for idx, c := range convs {
		totalSessions += len(c.sample.Sessions)
		totalTurns += c.ingestedTurns
		totalMemories += c.distilledCount
		totalEdges += c.edgeCount
		rawChunksTurn.merge(c.rawTurnAcc)

		m := evals[idx]
		groupAChunksTurn.merge(m.chunksTurn)
		groupAHybridTurn.merge(m.hybridTurn)
		groupAChunksSess.merge(m.chunksSess)
		groupAHybridSess.merge(m.hybridSess)
		for cat, acc := range m.byCatTurn {
			byCatTurn[cat].merge(*acc)
		}
		groupCExpandedTurn.merge(m.expandedTurn)
		failures.merge(m.failures)
		posTotal += m.posTotal
		advTotal += m.advTotal
		skippedEmpty += m.skippedEmpty
		lenientPosTrig += m.lenientPosTrig
		lenientPosRel5 += m.lenientPosRel5
		lenientAdvAbstain += m.lenientAdvAbstain
		lenientAdvTrap += m.lenientAdvTrap
		strictPosTrig += m.strictPosTrig
		strictPosRel5 += m.strictPosRel5
		strictAdvAbstain += m.strictAdvAbstain
		strictAdvTrap += m.strictAdvTrap
		prunedStrictPosTrig += m.prunedStrictPosTrig
		prunedStrictPosRel5 += m.prunedStrictPosRel5
		prunedStrictAdvAbstain += m.prunedStrictAdvAbstain
		prunedTrap += m.prunedTrap
	}
	if len(seqLatChunks) > 0 {
		rawChunksTurn.LatenciesUS = seqLatRaw
		groupAChunksTurn.LatenciesUS = seqLatChunks
		groupAChunksSess.LatenciesUS = seqLatChunks
		groupAHybridTurn.LatenciesUS = seqLatHybrid
		groupAHybridSess.LatenciesUS = seqLatHybrid
		groupCExpandedTurn.LatenciesUS = seqLatExpanded
	}

	catSummaries := map[int]irSummary{}
	for cat, acc := range byCatTurn {
		catSummaries[cat] = acc.summarize()
	}

	return locomoEvalReport{
		Convs:                    len(samples),
		Sessions:                 totalSessions,
		IngestedTurns:            totalTurns,
		DistilledMemories:        totalMemories,
		GraphEdges:               totalEdges,
		PositiveQACount:          posTotal,
		AdversarialQACount:       advTotal,
		SkippedEmptyEvidence:     skippedEmpty,
		RawOnlyChunksTurn:        rawChunksTurn.summarize(),
		GroupAChunksTurn:         groupAChunksTurn.summarize(),
		GroupAHybridTurn:         groupAHybridTurn.summarize(),
		GroupAChunksSession:      groupAChunksSess.summarize(),
		GroupAHybridSession:      groupAHybridSess.summarize(),
		GroupAByCategoryTurn:     catSummaries,
		GroupBHookLenient:        finalizeAbstention(posTotal, lenientPosTrig, lenientPosRel5, advTotal, lenientAdvAbstain, lenientAdvTrap),
		GroupBHookStrict:         finalizeAbstention(posTotal, strictPosTrig, strictPosRel5, advTotal, strictAdvAbstain, strictAdvTrap),
		GroupBHookPrunedStrict:   finalizeAbstention(posTotal, prunedStrictPosTrig, prunedStrictPosRel5, advTotal, prunedStrictAdvAbstain, prunedTrap),
		GroupCExpandedChunksTurn: groupCExpandedTurn.summarize(),
		Failures:                 failures,
	}
}

func pruneFunctionWordsForStrictHook(raw string) string {
	_, words := native.TokenizeForIndex(raw, "", "")
	var kept []string
	seen := map[string]bool{}
	for w := range strings.FieldsSeq(words) {
		if extraEnglishFunctionWords[w] || seen[w] {
			continue
		}
		seen[w] = true
		kept = append(kept, w)
	}
	if len(kept) == 0 {
		return raw
	}
	return strings.Join(kept, " ")
}

// --- LongMemEval Full Evaluation Pipeline (Multi-Scale Haystack + KU Lifecycle Ablation) ---

type kuLifecycleAblation struct {
	CurrentStateCount              int
	HistoricalStateCount           int
	RawArchiveLatestFirstRate      float64
	RawArchiveStalePolluteTop5Rate float64
	RawArchiveHistoricalRecall5    float64
	KeylessMemLatestFirstRate      float64
	KeylessMemStalePolluteTop5Rate float64
	SharedKeyLatestFirstRate       float64
	SharedKeyStalePolluteTop5Rate  float64
	SharedKeyDistilledHistRecall5  float64
	SharedKeyHybridHistRecall5     float64
}

type longMemEvalReport struct {
	TotalQuestions           int
	PositiveQuestions        int
	AbstentionQuestions      int
	UniqueSessions           int
	IngestedQAPairs          int
	Haystack50TargetSize     int
	Haystack100TargetSize    int
	OracleTurnSummary        irSummary
	Haystack50ChunksSession  irSummary
	Haystack50HybridSession  irSummary
	Haystack50ChunksTurn     irSummary
	Haystack100ChunksSession irSummary
	Haystack100HybridSession irSummary
	Haystack100HybridTurn    irSummary
	Haystack100ByTypeSession map[string]irSummary
	GroupBHookLenient50      hookAbstentionSummary
	GroupBHookStrict50       hookAbstentionSummary
	GroupBHookPrunedStrict50 hookAbstentionSummary
	GroupBHookStrict100      hookAbstentionSummary
	GroupCExpanded100Session irSummary
	GroupCExpanded100Turn    irSummary
	KUAblation               kuLifecycleAblation
	Failures100              failureAttributionCounts
}

func runLongMemEvalBenchmark(t *testing.T, items []longMemEvalItem, sessions []lmeSessionRecord, bucketTarget int) longMemEvalReport {
	t.Helper()
	ctx := t.Context()
	if bucketTarget < 2 {
		bucketTarget = 50
	}
	largeTarget := bucketTarget * 2

	sessionByID := make(map[string]lmeSessionRecord, len(sessions))
	totalPairs := 0
	for _, s := range sessions {
		sessionByID[s.SessionID] = s
		totalPairs += len(s.Pairs)
	}

	type bucketSpec struct {
		root           string
		ds             string
		projID         string
		qIndices       []int
		sessionSet     map[string]bool
		sessionIDs     []string
		store          *domain.Store
		eng            *native.Engine
		scopes         []recall.AuthorizedScope
		entryToTurnKey map[string]string
	}
	planBuckets := func(prefix string, target int) ([]*bucketSpec, int) {
		var list []*bucketSpec
		for qIdx, it := range items {
			if len(list) == 0 || len(list[len(list)-1].sessionIDs) >= target {
				bIdx := len(list)
				list = append(list, &bucketSpec{
					root:       t.TempDir(),
					ds:         fmt.Sprintf("%s-%02d", prefix, bIdx),
					projID:     fmt.Sprintf("proj-%s-%02d", prefix, bIdx),
					sessionSet: map[string]bool{},
				})
			}
			b := list[len(list)-1]
			b.qIndices = append(b.qIndices, qIdx)
			for _, sid := range it.HaystackSessionIDs {
				if !b.sessionSet[sid] {
					b.sessionSet[sid] = true
					b.sessionIDs = append(b.sessionIDs, sid)
				}
			}
		}
		want := min(target, len(sessions))
		for bIdx, b := range list {
			for sIdx := range sessions {
				if len(b.sessionIDs) >= want {
					break
				}
				cand := sessions[(sIdx+bIdx*17)%len(sessions)].SessionID
				if !b.sessionSet[cand] {
					b.sessionSet[cand] = true
					b.sessionIDs = append(b.sessionIDs, cand)
				}
			}
		}
		return list, want
	}

	buckets50, want50 := planBuckets("lme-b50", bucketTarget)
	buckets100, want100 := planBuckets("lme-b100", largeTarget)
	allBuckets := slices.Concat(buckets50, buckets100)

	var errMu sync.Mutex
	var firstErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}

	// Build all isolated Haystack-50 and Haystack-100 stores in parallel across CPU cores.
	parallelFor(len(allBuckets), func(idx int) {
		b := allBuckets[idx]
		store, err := domain.OpenStore(filepath.Join(b.root, "memlane.sqlite3"))
		if err != nil {
			recordErr(err)
			return
		}
		eng, err := native.OpenWithHandles(ctx, native.Config{
			StorePath: b.root, Location: time.UTC,
		}, store.SQLiteHandles())
		if err != nil {
			_ = store.Close()
			recordErr(err)
			return
		}
		if err := store.UpsertProject(ctx, domain.Project{
			ID: b.projID, Name: "LongMemEval Bucket " + b.ds, DatasetID: b.ds,
		}); err != nil {
			_ = eng.Close()
			_ = store.Close()
			recordErr(err)
			return
		}
		entryMap := map[string]string{}
		seq := 0
		for _, sid := range b.sessionIDs {
			sess, ok := sessionByID[sid]
			if !ok {
				continue
			}
			for _, pair := range sess.Pairs {
				seq++
				stamp := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(seq) * time.Second).Format(time.RFC3339)
				ing, err := eng.Ingest(ctx, engine.IngestRequest{
					Scope:      engine.Scope{DatasetID: b.ds},
					Kind:       engine.IngestKindCaptureQA,
					SourceMeta: engine.SourceMeta{SessionID: sess.SessionID, ContextDate: sess.ISODate},
					Content: map[string]any{
						"question": cmp.Or(pair.Question, "(empty user prompt)"),
						"answer":   cmp.Or(pair.Answer, "(empty assistant reply)"),
						"time":     stamp,
					},
				})
				if err != nil {
					_ = eng.Close()
					_ = store.Close()
					recordErr(err)
					return
				}
				entryMap[ing.EntryID] = pair.TurnKey
			}
		}
		if err := eng.VerifySearchIndexIntegrity(ctx); err != nil {
			_ = eng.Close()
			_ = store.Close()
			recordErr(err)
			return
		}
		b.store = store
		b.eng = eng
		b.scopes = []recall.AuthorizedScope{{Scope: engine.Scope{DatasetID: b.ds}, ProjectID: b.projID, Kind: recall.ScopeKindProject}}
		b.entryToTurnKey = entryMap
	})
	for _, b := range allBuckets {
		if b.eng != nil {
			bs, be := b.store, b.eng
			t.Cleanup(func() {
				_ = be.Close()
				_ = bs.Close()
			})
		}
	}
	if firstErr != nil {
		t.Fatalf("build LongMemEval stores: %v", firstErr)
	}

	questionB50 := make([]*bucketSpec, len(items))
	for _, b := range buckets50 {
		for _, qIdx := range b.qIndices {
			questionB50[qIdx] = b
		}
	}
	questionB100 := make([]*bucketSpec, len(items))
	for _, b := range buckets100 {
		for _, qIdx := range b.qIndices {
			questionB100[qIdx] = b
		}
	}

	mapSessions := func(hits []engine.SearchHit) [][]string {
		out := make([][]string, len(hits))
		for i, h := range hits {
			if h.SessionID != "" {
				out[i] = []string{h.SessionID}
			}
		}
		return out
	}

	// Uncontended single-threaded latency calibration (up to 30 positive questions)
	// covering ALL LongMemEval table rows: Oracle-Local, Haystack-50 (chunks/hybrid),
	// Haystack-100 (chunks/hybrid), and Group C1 (Expanded Queries RRF on Haystack-100).
	var seqLatOracle, seqLat50c, seqLat50h, seqLat100c, seqLat100h, seqLat100Exp []float64
	for qIdx, it := range items {
		if it.IsAbstention {
			continue
		}
		if len(seqLat100c) >= 30 {
			break
		}
		b50, b100 := questionB50[qIdx], questionB100[qIdx]
		oracleAllowed := map[string]bool{}
		for _, sid := range it.HaystackSessionIDs {
			oracleAllowed[sid] = true
		}
		if len(it.GoldTurnKeys) > 0 {
			tO := time.Now()
			_, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: b50.eng, Scopes: b50.scopes, Query: it.Question,
				Mode: engine.SearchModeChunks, Limit: 1000,
				HitFilter: func(raw []engine.SearchHit) []engine.SearchHit {
					var kept []engine.SearchHit
					for _, h := range raw {
						if oracleAllowed[h.SessionID] {
							kept = append(kept, h)
						}
					}
					return kept
				},
			})
			seqLatOracle = append(seqLatOracle, float64(time.Since(tO).Microseconds()))
			if err != nil {
				t.Fatalf("seqOracle: %v", err)
			}
		}
		t0 := time.Now()
		_, err := recall.Execute(ctx, recall.SearchOptions{
			Engine: b50.eng, Scopes: b50.scopes, Query: it.Question, Mode: engine.SearchModeChunks, Limit: 10,
		})
		seqLat50c = append(seqLat50c, float64(time.Since(t0).Microseconds()))
		if err != nil {
			t.Fatalf("seq50c: %v", err)
		}
		t1 := time.Now()
		_, err = recall.Execute(ctx, recall.SearchOptions{
			Engine: b50.eng, Scopes: b50.scopes, Query: it.Question, Mode: engine.SearchModeHybrid, Limit: 10,
		})
		seqLat50h = append(seqLat50h, float64(time.Since(t1).Microseconds()))
		if err != nil {
			t.Fatalf("seq50h: %v", err)
		}
		t2 := time.Now()
		_, err = recall.Execute(ctx, recall.SearchOptions{
			Engine: b100.eng, Scopes: b100.scopes, Query: it.Question, Mode: engine.SearchModeChunks, Limit: 10,
		})
		seqLat100c = append(seqLat100c, float64(time.Since(t2).Microseconds()))
		if err != nil {
			t.Fatalf("seq100c: %v", err)
		}
		t3 := time.Now()
		_, err = recall.Execute(ctx, recall.SearchOptions{
			Engine: b100.eng, Scopes: b100.scopes, Query: it.Question, Mode: engine.SearchModeHybrid, Limit: 10,
		})
		seqLat100h = append(seqLat100h, float64(time.Since(t3).Microseconds()))
		if err != nil {
			t.Fatalf("seq100h: %v", err)
		}
		expanded := buildDeterministicExpandedQueries(it.Question)
		t4 := time.Now()
		_, err = recall.Execute(ctx, recall.SearchOptions{
			Engine: b100.eng, Scopes: b100.scopes, Query: it.Question, Queries: expanded, Mode: engine.SearchModeChunks, Limit: 10,
		})
		seqLat100Exp = append(seqLat100Exp, float64(time.Since(t4).Microseconds()))
		if err != nil {
			t.Fatalf("seq100exp: %v", err)
		}
	}

	b50Locks := make([]sync.Mutex, len(buckets50))
	b50Index := map[*bucketSpec]int{}
	for idx, b := range buckets50 {
		b50Index[b] = idx
	}

	// Parallel evaluation partitioned by Haystack-100 bucket (zero contention on b100.eng).
	type lmeBucketMetrics struct {
		oracleTurn                          irAccumulator
		h50ChunksSess, h50HybridSess        irAccumulator
		h50ChunksTurn                       irAccumulator
		h100ChunksSess, h100HybridSess      irAccumulator
		h100HybridTurn                      irAccumulator
		h100ExpandedSess, h100ExpandedTurn  irAccumulator
		byType100                           map[string]*irAccumulator
		failures100                         failureAttributionCounts
		posCount, absCount                  int
		len50PosTrig, len50PosRel5          int
		len50AbsAbstain, len50AbsTrap       int
		str50PosTrig, str50PosRel5          int
		str50AbsAbstain, str50AbsTrap       int
		pruned50PosTrig, pruned50PosRel5    int
		pruned50AbsAbstain, pruned50AbsTrap int
		str100PosTrig, str100PosRel5        int
		str100AbsAbstain, str100AbsTrap     int
	}
	shards := make([]lmeBucketMetrics, len(buckets100))
	parallelFor(len(buckets100), func(b100Idx int) {
		b100 := buckets100[b100Idx]
		m := lmeBucketMetrics{
			byType100:   map[string]*irAccumulator{},
			failures100: newFailureAttribution(),
		}
		mapB100Turns := func(hits []engine.SearchHit) [][]string {
			out := make([][]string, len(hits))
			for i, h := range hits {
				var keys []string
				for _, eid := range h.SourceEntryIDs {
					if k := b100.entryToTurnKey[eid]; k != "" && !slices.Contains(keys, k) {
						keys = append(keys, k)
					}
				}
				out[i] = keys
			}
			return out
		}

		for _, qIdx := range b100.qIndices {
			it := items[qIdx]
			b50 := questionB50[qIdx]
			b50Lock := &b50Locks[b50Index[b50]]
			mapB50Turns := func(hits []engine.SearchHit) [][]string {
				out := make([][]string, len(hits))
				for i, h := range hits {
					var keys []string
					for _, eid := range h.SourceEntryIDs {
						if k := b50.entryToTurnKey[eid]; k != "" && !slices.Contains(keys, k) {
							keys = append(keys, k)
						}
					}
					out[i] = keys
				}
				return out
			}

			if it.IsAbstention {
				m.absCount++
				trapSess := map[string]bool{}
				for _, s := range it.HaystackSessionIDs {
					trapSess[s] = true
				}
				hitTrapSess := func(hits []engine.SearchHit) bool {
					for _, h := range hits[:min(5, len(hits))] {
						if trapSess[h.SessionID] {
							return true
						}
					}
					return false
				}

				b50Lock.Lock()
				resLen50, err1 := recall.Execute(ctx, recall.SearchOptions{
					Engine: b50.eng, Scopes: b50.scopes, Query: it.Question,
					Mode: engine.SearchModeChunks, Limit: 5, StrictHookRelevance: false,
				})
				resStr50, err2 := recall.Execute(ctx, recall.SearchOptions{
					Engine: b50.eng, Scopes: b50.scopes, Query: it.Question,
					Mode: engine.SearchModeChunks, Limit: 5, StrictHookRelevance: true,
				})
				prunedQ := pruneFunctionWordsForStrictHook(it.Question)
				resPruned50, err3 := recall.Execute(ctx, recall.SearchOptions{
					Engine: b50.eng, Scopes: b50.scopes, Query: prunedQ,
					Mode: engine.SearchModeChunks, Limit: 5, StrictHookRelevance: true,
				})
				b50Lock.Unlock()
				if err := errors.Join(err1, err2, err3); err != nil {
					recordErr(err)
					return
				}

				if len(resLen50.Hits) == 0 {
					m.len50AbsAbstain++
				} else if hitTrapSess(resLen50.Hits) {
					m.len50AbsTrap++
				}
				if len(resStr50.Hits) == 0 {
					m.str50AbsAbstain++
				} else if hitTrapSess(resStr50.Hits) {
					m.str50AbsTrap++
				}
				if len(resPruned50.Hits) == 0 {
					m.pruned50AbsAbstain++
				} else if hitTrapSess(resPruned50.Hits) {
					m.pruned50AbsTrap++
				}

				resStr100, err := recall.Execute(ctx, recall.SearchOptions{
					Engine: b100.eng, Scopes: b100.scopes, Query: it.Question,
					Mode: engine.SearchModeChunks, Limit: 5, StrictHookRelevance: true,
				})
				if err != nil {
					recordErr(err)
					return
				}
				if len(resStr100.Hits) == 0 {
					m.str100AbsAbstain++
				} else if hitTrapSess(resStr100.Hits) {
					m.str100AbsTrap++
				}
				continue
			}

			m.posCount++
			if m.byType100[it.QuestionType] == nil {
				m.byType100[it.QuestionType] = &irAccumulator{}
			}
			goldSessSet := map[string]bool{}
			for _, s := range it.AnswerSessionIDs {
				goldSessSet[s] = true
			}
			hasGoldSess5 := func(hits []engine.SearchHit) bool {
				for _, h := range hits[:min(5, len(hits))] {
					if goldSessSet[h.SessionID] {
						return true
					}
				}
				return false
			}

			oracleAllowed := map[string]bool{}
			for _, sid := range it.HaystackSessionIDs {
				oracleAllowed[sid] = true
			}
			prunedQ := pruneFunctionWordsForStrictHook(it.Question)

			b50Lock.Lock()
			tOracle := time.Now()
			resOracle, errO := recall.Execute(ctx, recall.SearchOptions{
				Engine: b50.eng, Scopes: b50.scopes, Query: it.Question,
				Mode: engine.SearchModeChunks, Limit: 1000,
				HitFilter: func(raw []engine.SearchHit) []engine.SearchHit {
					var kept []engine.SearchHit
					for _, h := range raw {
						if oracleAllowed[h.SessionID] {
							kept = append(kept, h)
						}
					}
					return kept
				},
			})
			dOracle := time.Since(tOracle)

			t50c := time.Now()
			res50c, err50c := recall.Execute(ctx, recall.SearchOptions{
				Engine: b50.eng, Scopes: b50.scopes, Query: it.Question,
				Mode: engine.SearchModeChunks, Limit: 10, StrictHookRelevance: false,
			})
			d50c := time.Since(t50c)

			t50h := time.Now()
			res50h, err50h := recall.Execute(ctx, recall.SearchOptions{
				Engine: b50.eng, Scopes: b50.scopes, Query: it.Question,
				Mode: engine.SearchModeHybrid, Limit: 10, StrictHookRelevance: false,
			})
			d50h := time.Since(t50h)

			resStr50, errS50 := recall.Execute(ctx, recall.SearchOptions{
				Engine: b50.eng, Scopes: b50.scopes, Query: it.Question,
				Mode: engine.SearchModeChunks, Limit: 5, StrictHookRelevance: true,
			})
			resPruned50, errP50 := recall.Execute(ctx, recall.SearchOptions{
				Engine: b50.eng, Scopes: b50.scopes, Query: prunedQ,
				Mode: engine.SearchModeChunks, Limit: 5, StrictHookRelevance: true,
			})
			b50Lock.Unlock()
			if err := errors.Join(errO, err50c, err50h, errS50, errP50); err != nil {
				recordErr(err)
				return
			}

			if len(it.GoldTurnKeys) > 0 {
				m.oracleTurn.recordGroundedQuery(mapB50Turns(resOracle.Hits[:min(10, len(resOracle.Hits))]), it.GoldTurnKeys, dOracle)
				m.h50ChunksTurn.recordGroundedQuery(mapB50Turns(res50c.Hits), it.GoldTurnKeys, d50c)
			}
			m.h50ChunksSess.recordGroundedQuery(mapSessions(res50c.Hits), it.AnswerSessionIDs, d50c)
			m.h50HybridSess.recordGroundedQuery(mapSessions(res50h.Hits), it.AnswerSessionIDs, d50h)

			len50Hits := res50c.Hits[:min(5, len(res50c.Hits))]
			if len(len50Hits) > 0 {
				m.len50PosTrig++
				if hasGoldSess5(len50Hits) {
					m.len50PosRel5++
				}
			}
			if len(resStr50.Hits) > 0 {
				m.str50PosTrig++
				if hasGoldSess5(resStr50.Hits) {
					m.str50PosRel5++
				}
			}
			if len(resPruned50.Hits) > 0 {
				m.pruned50PosTrig++
				if hasGoldSess5(resPruned50.Hits) {
					m.pruned50PosRel5++
				}
			}

			t100c := time.Now()
			res100c, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: b100.eng, Scopes: b100.scopes, Query: it.Question,
				Mode: engine.SearchModeChunks, Limit: 10, StrictHookRelevance: false,
			})
			d100c := time.Since(t100c)
			if err != nil {
				recordErr(err)
				return
			}
			m.h100ChunksSess.recordGroundedQuery(mapSessions(res100c.Hits), it.AnswerSessionIDs, d100c)

			t100h := time.Now()
			res100h, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: b100.eng, Scopes: b100.scopes, Query: it.Question,
				Mode: engine.SearchModeHybrid, Limit: 10, StrictHookRelevance: false,
			})
			d100h := time.Since(t100h)
			if err != nil {
				recordErr(err)
				return
			}
			any10, all10 := m.h100HybridSess.recordGroundedQuery(mapSessions(res100h.Hits), it.AnswerSessionIDs, d100h)
			m.byType100[it.QuestionType].recordGroundedQuery(mapSessions(res100h.Hits), it.AnswerSessionIDs, d100h)
			if len(it.GoldTurnKeys) > 0 {
				m.h100HybridTurn.recordGroundedQuery(mapB100Turns(res100h.Hits), it.GoldTurnKeys, d100h)
			}

			resStr100, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: b100.eng, Scopes: b100.scopes, Query: it.Question,
				Mode: engine.SearchModeChunks, Limit: 5, StrictHookRelevance: true,
			})
			if err != nil {
				recordErr(err)
				return
			}
			if len(resStr100.Hits) > 0 {
				m.str100PosTrig++
				if hasGoldSess5(resStr100.Hits) {
					m.str100PosRel5++
				}
			}

			expanded := buildDeterministicExpandedQueries(it.Question)
			tExp := time.Now()
			resExp, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: b100.eng, Scopes: b100.scopes, Query: it.Question, Queries: expanded,
				Mode: engine.SearchModeChunks, Limit: 10, StrictHookRelevance: false,
			})
			dExp := time.Since(tExp)
			if err != nil {
				recordErr(err)
				return
			}
			m.h100ExpandedSess.recordGroundedQuery(mapSessions(resExp.Hits), it.AnswerSessionIDs, dExp)
			if len(it.GoldTurnKeys) > 0 {
				m.h100ExpandedTurn.recordGroundedQuery(mapB100Turns(resExp.Hits), it.GoldTurnKeys, dExp)
			}

			staleOutranked := false
			if it.QuestionType == "knowledge-update" && !it.AsksHistorical && it.LatestSessionID != "" && it.OlderSessionID != "" {
				oldRank, newRank := 999, 999
				for rIdx, h := range res100h.Hits[:min(10, len(res100h.Hits))] {
					if h.SessionID == it.OlderSessionID && oldRank == 999 {
						oldRank = rIdx + 1
					}
					if h.SessionID == it.LatestSessionID && newRank == 999 {
						newRank = rIdx + 1
					}
				}
				if oldRank < newRank {
					staleOutranked = true
				}
			}
			var evText strings.Builder
			for _, sid := range it.AnswerSessionIDs {
				if sess, ok := sessionByID[sid]; ok {
					for _, p := range sess.Pairs {
						if p.HasAnswer {
							evText.WriteString(p.Question + " " + p.Answer + " ")
						}
					}
				}
			}
			effectiveAll10 := all10 && !staleOutranked
			flood := hasSameSessionFlooding(res100h.Hits, it.AnswerSessionIDs)
			classifyFailureReason(
				&m.failures100,
				it.QuestionID,
				it.QuestionType,
				it.Question,
				evText.String(),
				len(it.AnswerSessionIDs),
				any10, effectiveAll10, staleOutranked, flood,
			)
		}
		shards[b100Idx] = m
	})
	if firstErr != nil {
		t.Fatalf("LongMemEval bucket evaluation: %v", firstErr)
	}

	var agg lmeBucketMetrics
	agg.byType100 = map[string]*irAccumulator{}
	agg.failures100 = newFailureAttribution()
	for _, s := range shards {
		agg.oracleTurn.merge(s.oracleTurn)
		agg.h50ChunksSess.merge(s.h50ChunksSess)
		agg.h50HybridSess.merge(s.h50HybridSess)
		agg.h50ChunksTurn.merge(s.h50ChunksTurn)
		agg.h100ChunksSess.merge(s.h100ChunksSess)
		agg.h100HybridSess.merge(s.h100HybridSess)
		agg.h100HybridTurn.merge(s.h100HybridTurn)
		agg.h100ExpandedSess.merge(s.h100ExpandedSess)
		agg.h100ExpandedTurn.merge(s.h100ExpandedTurn)
		for k, acc := range s.byType100 {
			if agg.byType100[k] == nil {
				agg.byType100[k] = &irAccumulator{}
			}
			agg.byType100[k].merge(*acc)
		}
		agg.failures100.merge(s.failures100)
		agg.posCount += s.posCount
		agg.absCount += s.absCount
		agg.len50PosTrig += s.len50PosTrig
		agg.len50PosRel5 += s.len50PosRel5
		agg.len50AbsAbstain += s.len50AbsAbstain
		agg.len50AbsTrap += s.len50AbsTrap
		agg.str50PosTrig += s.str50PosTrig
		agg.str50PosRel5 += s.str50PosRel5
		agg.str50AbsAbstain += s.str50AbsAbstain
		agg.str50AbsTrap += s.str50AbsTrap
		agg.pruned50PosTrig += s.pruned50PosTrig
		agg.pruned50PosRel5 += s.pruned50PosRel5
		agg.pruned50AbsAbstain += s.pruned50AbsAbstain
		agg.pruned50AbsTrap += s.pruned50AbsTrap
		agg.str100PosTrig += s.str100PosTrig
		agg.str100PosRel5 += s.str100PosRel5
		agg.str100AbsAbstain += s.str100AbsAbstain
		agg.str100AbsTrap += s.str100AbsTrap
	}

	if len(seqLat50c) > 0 {
		if len(seqLatOracle) > 0 {
			agg.oracleTurn.LatenciesUS = seqLatOracle
		}
		agg.h50ChunksSess.LatenciesUS = seqLat50c
		agg.h50ChunksTurn.LatenciesUS = seqLat50c
		agg.h50HybridSess.LatenciesUS = seqLat50h
		agg.h100ChunksSess.LatenciesUS = seqLat100c
		agg.h100HybridSess.LatenciesUS = seqLat100h
		agg.h100HybridTurn.LatenciesUS = seqLat100h
		agg.h100ExpandedSess.LatenciesUS = seqLat100Exp
		agg.h100ExpandedTurn.LatenciesUS = seqLat100Exp
	}

	kuAblation := runKnowledgeUpdateLifecycleAblation(t, items, sessionByID)

	typeSummaries := map[string]irSummary{}
	for k, acc := range agg.byType100 {
		typeSummaries[k] = acc.summarize()
	}

	return longMemEvalReport{
		TotalQuestions:           len(items),
		PositiveQuestions:        agg.posCount,
		AbstentionQuestions:      agg.absCount,
		UniqueSessions:           len(sessions),
		IngestedQAPairs:          totalPairs,
		Haystack50TargetSize:     want50,
		Haystack100TargetSize:    want100,
		OracleTurnSummary:        agg.oracleTurn.summarize(),
		Haystack50ChunksSession:  agg.h50ChunksSess.summarize(),
		Haystack50HybridSession:  agg.h50HybridSess.summarize(),
		Haystack50ChunksTurn:     agg.h50ChunksTurn.summarize(),
		Haystack100ChunksSession: agg.h100ChunksSess.summarize(),
		Haystack100HybridSession: agg.h100HybridSess.summarize(),
		Haystack100HybridTurn:    agg.h100HybridTurn.summarize(),
		Haystack100ByTypeSession: typeSummaries,
		GroupBHookLenient50:      finalizeAbstention(agg.posCount, agg.len50PosTrig, agg.len50PosRel5, agg.absCount, agg.len50AbsAbstain, agg.len50AbsTrap),
		GroupBHookStrict50:       finalizeAbstention(agg.posCount, agg.str50PosTrig, agg.str50PosRel5, agg.absCount, agg.str50AbsAbstain, agg.str50AbsTrap),
		GroupBHookPrunedStrict50: finalizeAbstention(agg.posCount, agg.pruned50PosTrig, agg.pruned50PosRel5, agg.absCount, agg.pruned50AbsAbstain, agg.pruned50AbsTrap),
		GroupBHookStrict100:      finalizeAbstention(agg.posCount, agg.str100PosTrig, agg.str100PosRel5, agg.absCount, agg.str100AbsAbstain, agg.str100AbsTrap),
		GroupCExpanded100Session: agg.h100ExpandedSess.summarize(),
		GroupCExpanded100Turn:    agg.h100ExpandedTurn.summarize(),
		KUAblation:               kuAblation,
		Failures100:              agg.failures100,
	}
}

func runKnowledgeUpdateLifecycleAblation(t *testing.T, items []longMemEvalItem, sessionByID map[string]lmeSessionRecord) kuLifecycleAblation {
	t.Helper()
	ctx := t.Context()
	var kuItems []longMemEvalItem
	for _, it := range items {
		if it.QuestionType == "knowledge-update" && !it.IsAbstention && it.OlderSessionID != "" && it.LatestSessionID != "" {
			kuItems = append(kuItems, it)
		}
	}
	if len(kuItems) == 0 {
		return kuLifecycleAblation{}
	}

	roots := [3]string{t.TempDir(), t.TempDir(), t.TempDir()}
	type kuVariantOut struct {
		curN, histN, latestFirst, staleTop5, distilledHist5, hybridHist5 int
		err                                                              error
	}
	var outs [3]kuVariantOut
	configs := [3]struct{ withDistilled, sharedKey bool }{
		{false, false},
		{true, false},
		{true, true},
	}

	parallelFor(3, func(vIdx int) {
		cfg := configs[vIdx]
		completer := &deterministicBenchCompleter{}
		store, err := domain.OpenStore(filepath.Join(roots[vIdx], "memlane.sqlite3"))
		if err != nil {
			outs[vIdx].err = err
			return
		}
		defer func() { _ = store.Close() }()
		eng, err := native.OpenWithHandles(ctx, native.Config{
			StorePath: roots[vIdx], Location: time.UTC, Completer: completer,
		}, store.SQLiteHandles())
		if err != nil {
			outs[vIdx].err = err
			return
		}
		defer func() { _ = eng.Close() }()

		const ds = "lme-ku-ablation"
		if err := store.UpsertProject(ctx, domain.Project{ID: "p-ku", Name: "KU Ablation", DatasetID: ds}); err != nil {
			outs[vIdx].err = err
			return
		}

		ingestedSess := map[string]bool{}
		var allSessIDs []string
		seq := 0
		for _, it := range kuItems {
			stateKey := ""
			if cfg.sharedKey {
				stateKey = "ku_topic_" + it.QuestionID
			}
			for sOrd, sid := range []string{it.OlderSessionID, it.LatestSessionID} {
				sess, ok := sessionByID[sid]
				if !ok {
					continue
				}
				effDate := sess.ISODate
				if sOrd == 1 && effDate <= sessionByID[it.OlderSessionID].ISODate {
					if base, err := time.Parse(time.DateOnly, sessionByID[it.OlderSessionID].ISODate); err == nil {
						effDate = base.AddDate(0, 0, 1).Format(time.DateOnly)
					}
				}
				var matchQ string
				var statementParts []string
				if !ingestedSess[sid] {
					ingestedSess[sid] = true
					allSessIDs = append(allSessIDs, sid)
					for _, p := range sess.Pairs {
						seq++
						stamp := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(seq) * time.Second).Format(time.RFC3339)
						qText := cmp.Or(p.Question, "(empty)")
						if _, err := eng.Ingest(ctx, engine.IngestRequest{
							Scope:      engine.Scope{DatasetID: ds},
							Kind:       engine.IngestKindCaptureQA,
							SourceMeta: engine.SourceMeta{SessionID: sid, ContextDate: effDate},
							Content: map[string]any{
								"question": qText,
								"answer":   cmp.Or(p.Answer, "(empty)"),
								"time":     stamp,
							},
						}); err != nil {
							outs[vIdx].err = err
							return
						}
						if p.HasAnswer {
							if matchQ == "" {
								matchQ = strings.Join(strings.Fields(qText), " ")
							}
							statementParts = append(statementParts, p.Question+" "+p.Answer)
						}
					}
				} else {
					for _, p := range sess.Pairs {
						if p.HasAnswer {
							if matchQ == "" {
								matchQ = strings.Join(strings.Fields(cmp.Or(p.Question, "(empty)")), " ")
							}
							statementParts = append(statementParts, p.Question+" "+p.Answer)
						}
					}
				}
				if cfg.withDistilled && matchQ != "" && len(statementParts) > 0 {
					lType := "convention"
					if stateKey != "" {
						lType = "state"
					}
					completer.lessons = append(completer.lessons, scriptedWindowLesson{
						MatchQuestion: matchQ,
						Title:         "Fact update " + it.QuestionID,
						Statement:     strings.Join(statementParts, " "),
						LessonType:    lType,
						StateKey:      stateKey,
					})
				}
			}
		}

		if cfg.withDistilled {
			if _, err := eng.Extract(ctx, engine.ExtractRequest{
				Scope: engine.Scope{DatasetID: ds}, Mode: engine.ExtractModeSessions, SessionIDs: allSessIDs,
			}); err != nil {
				outs[vIdx].err = err
				return
			}
		}
		if err := eng.VerifySearchIndexIntegrity(ctx); err != nil {
			outs[vIdx].err = err
			return
		}

		scopes := []recall.AuthorizedScope{{Scope: engine.Scope{DatasetID: ds}, ProjectID: "p-ku", Kind: recall.ScopeKindProject}}
		kindFilter := ""
		if cfg.withDistilled {
			kindFilter = "distilled"
		}
		var out kuVariantOut
		for _, it := range kuItems {
			if it.AsksHistorical {
				out.histN++
				resDist, err := recall.Execute(ctx, recall.SearchOptions{
					Engine: eng, Scopes: scopes, Query: it.Question,
					Mode: engine.SearchModeChunks, Kind: kindFilter, Limit: 5,
				})
				if err != nil {
					outs[vIdx].err = err
					return
				}
				for _, h := range resDist.Hits {
					if h.SessionID == it.OlderSessionID {
						out.distilledHist5++
						break
					}
				}
				resAll, err := recall.Execute(ctx, recall.SearchOptions{
					Engine: eng, Scopes: scopes, Query: it.Question,
					Mode: engine.SearchModeHybrid, Kind: "", Limit: 5,
				})
				if err != nil {
					outs[vIdx].err = err
					return
				}
				for _, h := range resAll.Hits {
					if h.SessionID == it.OlderSessionID {
						out.hybridHist5++
						break
					}
				}
				continue
			}

			out.curN++
			res, err := recall.Execute(ctx, recall.SearchOptions{
				Engine: eng, Scopes: scopes, Query: it.Question,
				Mode: engine.SearchModeChunks, Kind: kindFilter, Limit: 5,
			})
			if err != nil {
				outs[vIdx].err = err
				return
			}
			oldRank, newRank := 999, 999
			for idx, h := range res.Hits {
				if h.SessionID == it.OlderSessionID && oldRank == 999 {
					oldRank = idx + 1
				}
				if h.SessionID == it.LatestSessionID && newRank == 999 {
					newRank = idx + 1
				}
			}
			if newRank == 1 {
				out.latestFirst++
			}
			if oldRank <= 5 {
				out.staleTop5++
			}
		}
		outs[vIdx] = out
	})

	for _, o := range outs {
		if o.err != nil {
			t.Fatalf("ku ablation error: %v", o.err)
		}
	}
	rate := func(num, den int) float64 {
		if den == 0 {
			return 0
		}
		return float64(num) / float64(den)
	}
	curN, histN := outs[0].curN, outs[0].histN
	return kuLifecycleAblation{
		CurrentStateCount:              curN,
		HistoricalStateCount:           histN,
		RawArchiveLatestFirstRate:      rate(outs[0].latestFirst, curN),
		RawArchiveStalePolluteTop5Rate: rate(outs[0].staleTop5, curN),
		RawArchiveHistoricalRecall5:    rate(outs[0].distilledHist5, histN),
		KeylessMemLatestFirstRate:      rate(outs[1].latestFirst, curN),
		KeylessMemStalePolluteTop5Rate: rate(outs[1].staleTop5, curN),
		SharedKeyLatestFirstRate:       rate(outs[2].latestFirst, curN),
		SharedKeyStalePolluteTop5Rate:  rate(outs[2].staleTop5, curN),
		SharedKeyDistilledHistRecall5:  rate(outs[2].distilledHist5, histN),
		SharedKeyHybridHistRecall5:     rate(outs[2].hybridHist5, histN),
	}
}

// --- Markdown Summary Formatter ---

func pct(v float64) string { return fmt.Sprintf("%.1f%%", v*100) }

func formatLoCoMoMarkdown(r locomoEvalReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### LoCoMo Benchmark Summary (%d convs, %d sessions, %d turns, %d distilled memories, %d concept edges; Positive N=%d, Adversarial N=%d, Unanchored skipped=%d)\n\n",
		r.Convs, r.Sessions, r.IngestedTurns, r.DistilledMemories, r.GraphEdges, r.PositiveQACount, r.AdversarialQACount, r.SkippedEmptyEvidence)
	b.WriteString("| Group / Variant | Granularity | Frac-R@1 | Frac-R@5 | Frac-R@10 | All-R@10 | MRR@10 | p50 (ms) | p95 (ms) |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	writeRow := func(label, gran string, s irSummary) {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %.3f | %.2f | %.2f |\n",
			label, gran, pct(s.FracRecall1), pct(s.FracRecall5), pct(s.FracRecall10), pct(s.AllRecall10), s.MRR10, s.LatencyP50MS, s.LatencyP95MS)
	}
	writeRow("Group C0 · Raw QA Archive (`chunks`)", "Turn (`D s:t`)", r.RawOnlyChunksTurn)
	writeRow("Group A1 · Full v30 (`Mode=chunks`, non-strict)", "Turn (`D s:t`)", r.GroupAChunksTurn)
	writeRow("Group A2 · Full v30 (`Mode=hybrid`, non-strict)", "Turn (`D s:t`)", r.GroupAHybridTurn)
	writeRow("Group C1 · Expanded Queries RRF (`Mode=chunks`)", "Turn (`D s:t`)", r.GroupCExpandedChunksTurn)
	writeRow("Group A1 · Full v30 (`Mode=chunks`, non-strict)", "Session (`D s`)", r.GroupAChunksSession)
	writeRow("Group A2 · Full v30 (`Mode=hybrid`, non-strict)", "Session (`D s`)", r.GroupAHybridSession)

	b.WriteString("\n| LoCoMo Category (`Mode=hybrid`, Turn-level) | N | Frac-R@1 | Frac-R@5 | Frac-R@10 | All-R@10 | MRR@10 |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, cat := range []int{locomoCatSingleHop, locomoCatMultiHop, locomoCatTemporal, locomoCatOpenDomain} {
		s := r.GroupAByCategoryTurn[cat]
		fmt.Fprintf(&b, "| %s | %d | %s | %s | %s | %s | %.3f |\n",
			locomoCategoryName(cat), s.Count, pct(s.FracRecall1), pct(s.FracRecall5), pct(s.FracRecall10), pct(s.AllRecall10), s.MRR10)
	}

	b.WriteString("\n| Group B · Hook Fast Path (`Limit=5`, `Kind=distilled`) | Pos Trigger | Pos Any-R@5 | Adv Abstain (Silent) | Adv False-Inject | Adv Trap-Turn Hit | Injection Precision |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, pair := range []struct {
		name string
		s    hookAbstentionSummary
	}{
		{"Lenient (`StrictHookRelevance=false`)", r.GroupBHookLenient},
		{"Production Hook (`StrictHookRelevance=true`)", r.GroupBHookStrict},
		{"Function-Word-Pruned + `StrictHookRelevance=true`", r.GroupBHookPrunedStrict},
	} {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n",
			pair.name, pct(pair.s.PositiveTriggerRate), pct(pair.s.PositiveRecall5),
			pct(pair.s.AbstentionRate), pct(pair.s.FalsePositiveInjectRate),
			pct(float64(pair.s.NegativeTrapTurnHit)/float64(max(1, pair.s.NegativeTotal))), pct(pair.s.InjectionPrecision))
	}
	return b.String()
}

func formatLongMemEvalMarkdown(r longMemEvalReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### LongMemEval Benchmark Summary (Total=%d, Positive N=%d, Abstention `_abs` N=%d; %d unique sessions / %d QA pairs)\n\n",
		r.TotalQuestions, r.PositiveQuestions, r.AbstentionQuestions, r.UniqueSessions, r.IngestedQAPairs)
	b.WriteString("| Scale / Group Variant | Granularity | Frac-R@1 | Frac-R@5 | Frac-R@10 | All-R@10 | MRR@10 | p50 (ms) | p95 (ms) |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	writeRow := func(label, gran string, s irSummary) {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %.3f | %.2f | %.2f |\n",
			label, gran, pct(s.FracRecall1), pct(s.FracRecall5), pct(s.FracRecall10), pct(s.AllRecall10), s.MRR10, s.LatencyP50MS, s.LatencyP95MS)
	}
	writeRow("Scale 0 · Oracle-Local (~2 sess/q)", "Turn (`has_answer`)", r.OracleTurnSummary)
	writeRow(fmt.Sprintf("Scale 1 · Haystack-%d (`Mode=chunks`)", r.Haystack50TargetSize), "Turn (`has_answer`)", r.Haystack50ChunksTurn)
	writeRow(fmt.Sprintf("Scale 1 · Haystack-%d (`Mode=chunks`)", r.Haystack50TargetSize), "Session", r.Haystack50ChunksSession)
	writeRow(fmt.Sprintf("Scale 1 · Haystack-%d (`Mode=hybrid`)", r.Haystack50TargetSize), "Session", r.Haystack50HybridSession)
	writeRow(fmt.Sprintf("Scale 2 · Haystack-%d (`Mode=chunks`)", r.Haystack100TargetSize), "Session", r.Haystack100ChunksSession)
	writeRow(fmt.Sprintf("Scale 2 · Haystack-%d (`Mode=hybrid`)", r.Haystack100TargetSize), "Session", r.Haystack100HybridSession)
	writeRow(fmt.Sprintf("Scale 2 · Haystack-%d (`Mode=hybrid`)", r.Haystack100TargetSize), "Turn (`has_answer`)", r.Haystack100HybridTurn)
	writeRow(fmt.Sprintf("Group C1 · Expanded RRF on Haystack-%d", r.Haystack100TargetSize), "Session", r.GroupCExpanded100Session)
	writeRow(fmt.Sprintf("Group C1 · Expanded RRF on Haystack-%d", r.Haystack100TargetSize), "Turn (`has_answer`)", r.GroupCExpanded100Turn)

	b.WriteString("\n| LongMemEval Task Type (Haystack-100 Session-level) | N | Frac-R@1 | Frac-R@5 | Frac-R@10 | All-R@10 | MRR@10 |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	types := make([]string, 0, len(r.Haystack100ByTypeSession))
	for k := range r.Haystack100ByTypeSession {
		types = append(types, k)
	}
	slices.Sort(types)
	for _, k := range types {
		s := r.Haystack100ByTypeSession[k]
		fmt.Fprintf(&b, "| `%s` | %d | %s | %s | %s | %s | %.3f |\n",
			k, s.Count, pct(s.FracRecall1), pct(s.FracRecall5), pct(s.FracRecall10), pct(s.AllRecall10), s.MRR10)
	}

	b.WriteString("\n| Group B · Hook Fast Path (`Limit=5`) | Pos Trigger | Pos Any-R@5 | `_abs` Abstain (Silent) | `_abs` False-Inject | Injection Precision |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: |\n")
	for _, pair := range []struct {
		name string
		s    hookAbstentionSummary
	}{
		{fmt.Sprintf("Haystack-%d Lenient (`StrictHookRelevance=false`)", r.Haystack50TargetSize), r.GroupBHookLenient50},
		{fmt.Sprintf("Haystack-%d Strict (`StrictHookRelevance=true`)", r.Haystack50TargetSize), r.GroupBHookStrict50},
		{fmt.Sprintf("Haystack-%d Function-Word-Pruned + Strict", r.Haystack50TargetSize), r.GroupBHookPrunedStrict50},
		{fmt.Sprintf("Haystack-%d Strict (`StrictHookRelevance=true`)", r.Haystack100TargetSize), r.GroupBHookStrict100},
	} {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n",
			pair.name, pct(pair.s.PositiveTriggerRate), pct(pair.s.PositiveRecall5),
			pct(pair.s.AbstentionRate), pct(pair.s.FalsePositiveInjectRate), pct(pair.s.InjectionPrecision))
	}

	ku := r.KUAblation
	fmt.Fprintf(&b, "\n### Group C2 · `knowledge-update` Lifecycle Ablation (Current-State N=%d, Historical-State N=%d)\n\n",
		ku.CurrentStateCount, ku.HistoricalStateCount)
	b.WriteString("| Variant | Current Latest@1 | Stale in Top-5 (Pollution) | Distilled Historical R@5 | Hybrid+Raw Historical R@5 |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: |\n")
	fmt.Fprintf(&b, "| Raw QA Archive (`capture_qa` only) | %s | %s | %s | %s |\n",
		pct(ku.RawArchiveLatestFirstRate), pct(ku.RawArchiveStalePolluteTop5Rate), pct(ku.RawArchiveHistoricalRecall5), pct(ku.RawArchiveHistoricalRecall5))
	fmt.Fprintf(&b, "| Keyless Distilled Memory (`convention`, no `state_key`) | %s | %s | — | — |\n",
		pct(ku.KeylessMemLatestFirstRate), pct(ku.KeylessMemStalePolluteTop5Rate))
	fmt.Fprintf(&b, "| Shared `state_key` Supersession (`state`) | %s | %s | %s | %s |\n",
		pct(ku.SharedKeyLatestFirstRate), pct(ku.SharedKeyStalePolluteTop5Rate), pct(ku.SharedKeyDistilledHistRecall5), pct(ku.SharedKeyHybridHistRecall5))

	return b.String()
}

// --- Tests: 100% Offline Self-Check + Opt-In External Benchmark Suites ---

func TestIndustryBenchmarkHarnessSelfCheck(t *testing.T) {
	// 1. Verify dirty evidence normalization & numeric answer decoding.
	turns, sessions := normalizeLoCoMoEvidence([]string{"D8:6; D9:17", "D:11:26", "D", "D8:6"})
	wantTurns := []string{"D8:6", "D9:17", "D11:26"}
	wantSessions := []string{"D8", "D9", "D11"}
	if !slices.Equal(turns, wantTurns) || !slices.Equal(sessions, wantSessions) {
		t.Fatalf("normalizeLoCoMoEvidence = (%v, %v), want (%v, %v)", turns, sessions, wantTurns, wantSessions)
	}

	// 2. Verify multi-turn-same-session deduplication prevents All-Recall double-counting.
	var dedupCheck irAccumulator
	_, all10 := dedupCheck.recordGroundedQuery(
		[][]string{{"S1"}, {"S1"}, {"S1"}, {"S1"}, {"S_noise"}, {"S2"}},
		[]string{"S1", "S2"},
		250*time.Microsecond,
	)
	dedupSum := dedupCheck.summarize()
	if !all10 || dedupSum.AllRecall5 != 0 || math.Abs(dedupSum.FracRecall5-0.5) > 1e-9 || dedupSum.AllRecall10 != 1.0 || dedupSum.MRR10 != 1.0 {
		t.Fatalf("same-session deduplication invariant violated: %+v", dedupSum)
	}

	// 3. End-to-end offline LoCoMo self-check through real Unified v30 store + native.Engine + recall.Execute.
	syntheticLoCoMoJSON := `[
	  {
	    "sample_id": "selfcheck-conv-1",
	    "conversation": {
	      "speaker_a": "Alice",
	      "speaker_b": "Bob",
	      "session_1_date_time": "2:00 pm on 8 May, 2023",
	      "session_1": [
	        {"speaker": "Alice", "dia_id": "D1:1", "text": "We migrated PostgreSQL connection pooling to PgBouncer yesterday."},
	        {"speaker": "Bob", "dia_id": "D1:2", "text": "Great, the p99 checkout latency dropped to 4 milliseconds."},
	        {"speaker": "Alice", "dia_id": "D1:3", "text": "I painted a mountain landscape in 2022 during sabbatical."}
	      ],
	      "session_2_date_time": "4:00 pm on 15 May, 2023",
	      "session_2": [
	        {"speaker": "Bob", "dia_id": "D2:1", "text": "Our Redis Sentinel cluster uses quorum 2 across three availability zones."},
	        {"speaker": "Alice", "dia_id": "D2:2", "text": "And snapshots write to encrypted NVMe volumes."}
	      ]
	    },
	    "observation": {
	      "session_1_observation": {
	        "Alice": [
	          ["Alice migrated PostgreSQL connection pooling to PgBouncer.", "D1:1"],
	          ["Alice painted a mountain landscape in 2022.", "[\"D1:3\"]"]
	        ]
	      },
	      "session_2_observation": {
	        "Bob": [
	          ["Bob configured Redis Sentinel cluster with quorum 2.", "D2:1"]
	        ]
	      }
	    },
	    "qa": [
	      {"question": "What tool manages PostgreSQL connection pooling?", "answer": "PgBouncer", "evidence": ["D1:1"], "category": 4},
	      {"question": "When did Alice paint a mountain landscape?", "answer": 2022, "evidence": ["D:1:3"], "category": 2},
	      {"question": "How are PostgreSQL pooling and Redis Sentinel configured?", "answer": "PgBouncer and quorum 2", "evidence": ["D1:1; D2:1"], "category": 1},
	      {"question": "Unanchored open-domain inference without turn evidence?", "answer": "yes", "evidence": [], "category": 3},
	      {"question": "pooling weather forecast tomorrow", "adversarial_answer": "PgBouncer", "evidence": ["D1:1"], "category": 5},
	      {"question": "PostgreSQL weather forecast tomorrow", "adversarial_answer": "PgBouncer", "evidence": ["D1:1"], "category": 5}
	    ]
	  }
	]`
	locomoSamples, err := parseLoCoMoSamples([]byte(syntheticLoCoMoJSON))
	if err != nil {
		t.Fatalf("parse synthetic LoCoMo: %v", err)
	}
	locomoRep := runLoCoMoBenchmark(t, locomoSamples)
	if locomoRep.PositiveQACount != 3 || locomoRep.AdversarialQACount != 2 || locomoRep.SkippedEmptyEvidence != 1 {
		t.Fatalf("denominator split mismatch: pos=%d adv=%d skip=%d",
			locomoRep.PositiveQACount, locomoRep.AdversarialQACount, locomoRep.SkippedEmptyEvidence)
	}
	if locomoRep.DistilledMemories != 3 || locomoRep.GraphEdges == 0 {
		t.Fatalf("expected 3 distilled memories and >0 concept graph edges, got mem=%d edges=%d",
			locomoRep.DistilledMemories, locomoRep.GraphEdges)
	}
	if locomoRep.GroupBHookLenient.FalsePositiveInjectRate != 1.0 || math.Abs(locomoRep.GroupBHookStrict.AbstentionRate-0.5) > 1e-9 {
		t.Fatalf("strict hook abstention control failed: lenient=%+v strict=%+v",
			locomoRep.GroupBHookLenient, locomoRep.GroupBHookStrict)
	}
	if locomoRep.GroupCExpandedChunksTurn.FracRecall10 < locomoRep.GroupAHybridTurn.FracRecall10 {
		t.Fatalf("expected expanded RRF recall >= baseline hybrid recall: exp=%v base=%v",
			locomoRep.GroupCExpandedChunksTurn.FracRecall10, locomoRep.GroupAHybridTurn.FracRecall10)
	}

	// 4. End-to-end offline LongMemEval self-check including knowledge-update state_key supersession & historical boundary.
	syntheticLMEJSON := `[
	  {
	    "question_id": "ku_cur_1",
	    "question_type": "knowledge-update",
	    "question": "What port does our internal metrics collector currently listen on?",
	    "answer": 9102,
	    "question_date": "2023/06/10 (Sat) 10:00",
	    "haystack_dates": ["2023/06/01 (Thu) 09:00", "2023/06/05 (Mon) 14:00"],
	    "haystack_session_ids": ["s_ku_v1", "s_ku_v2"],
	    "answer_session_ids": ["s_ku_v1", "s_ku_v2"],
	    "haystack_sessions": [
	      [{"role": "user", "content": "Our internal metrics collector currently listens on port 9090.", "has_answer": true},
	       {"role": "assistant", "content": "Noted port 9090 for internal metrics collector.", "has_answer": false}],
	      [{"role": "user", "content": "Update: our internal metrics collector now listens on port 9102 instead.", "has_answer": true},
	       {"role": "assistant", "content": "Updated internal metrics collector to port 9102.", "has_answer": false}]
	    ]
	  },
	  {
	    "question_id": "ku_hist_1",
	    "question_type": "knowledge-update",
	    "question": "What port did our internal metrics collector initially listen on before we updated it?",
	    "answer": 9090,
	    "question_date": "2023/06/10 (Sat) 11:00",
	    "haystack_dates": ["2023/06/01 (Thu) 09:00", "2023/06/05 (Mon) 14:00"],
	    "haystack_session_ids": ["s_ku_v1", "s_ku_v2"],
	    "answer_session_ids": ["s_ku_v1", "s_ku_v2"],
	    "haystack_sessions": [
	      [{"role": "user", "content": "Our internal metrics collector currently listens on port 9090.", "has_answer": true},
	       {"role": "assistant", "content": "Noted port 9090 for internal metrics collector.", "has_answer": false}],
	      [{"role": "user", "content": "Update: our internal metrics collector now listens on port 9102 instead.", "has_answer": true},
	       {"role": "assistant", "content": "Updated internal metrics collector to port 9102.", "has_answer": false}]
	    ]
	  },
	  {
	    "question_id": "ssu_1",
	    "question_type": "single-session-user",
	    "question": "Which serialization format did we pick for Raft snapshots?",
	    "answer": "MessagePack",
	    "question_date": "2023/06/12 (Mon) 10:00",
	    "haystack_dates": ["2023/06/08 (Thu) 10:00"],
	    "haystack_session_ids": ["s_raft_1"],
	    "answer_session_ids": ["s_raft_1"],
	    "haystack_sessions": [
	      [{"role": "user", "content": "We picked MessagePack serialization format for Raft snapshots.", "has_answer": true},
	       {"role": "assistant", "content": "MessagePack recorded for Raft snapshots.", "has_answer": false}]
	    ]
	  },
	  {
	    "question_id": "abs_1_abs",
	    "question_type": "single-session-user",
	    "question": "Raft weather forecast",
	    "answer": "Not mentioned.",
	    "question_date": "2023/06/12 (Mon) 12:00",
	    "haystack_dates": ["2023/06/08 (Thu) 10:00"],
	    "haystack_session_ids": ["s_raft_1"],
	    "answer_session_ids": ["s_raft_1"],
	    "haystack_sessions": [
	      [{"role": "user", "content": "We picked MessagePack serialization format for Raft snapshots.", "has_answer": false},
	       {"role": "assistant", "content": "MessagePack recorded for Raft snapshots.", "has_answer": false}]
	    ]
	  }
	]`
	lmeItems, lmeSessions, err := parseLongMemEvalItems([]byte(syntheticLMEJSON))
	if err != nil {
		t.Fatalf("parse synthetic LongMemEval: %v", err)
	}
	lmeRep := runLongMemEvalBenchmark(t, lmeItems, lmeSessions, 3)
	if lmeRep.PositiveQuestions != 3 || lmeRep.AbstentionQuestions != 1 {
		t.Fatalf("LME denominator mismatch: pos=%d abs=%d", lmeRep.PositiveQuestions, lmeRep.AbstentionQuestions)
	}
	ku := lmeRep.KUAblation
	if ku.SharedKeyStalePolluteTop5Rate != 0 || ku.SharedKeyLatestFirstRate != 1.0 || ku.KeylessMemStalePolluteTop5Rate != 1.0 {
		t.Fatalf("knowledge-update state_key ablation invariant failed: %+v", ku)
	}
	if ku.SharedKeyDistilledHistRecall5 != 0 || ku.SharedKeyHybridHistRecall5 != 1.0 {
		t.Fatalf("knowledge-update historical boundary invariant failed: %+v", ku)
	}

	md := formatLoCoMoMarkdown(locomoRep) + "\n" + formatLongMemEvalMarkdown(lmeRep)
	if !strings.Contains(md, "LoCoMo Benchmark Summary") || !strings.Contains(md, "LongMemEval Benchmark Summary") {
		t.Fatalf("markdown report missing sections: %s", md)
	}
}

func requireBenchFile(t *testing.T, filename string) []byte {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv(benchDataDirEnv))
	if dir == "" {
		t.Skipf("skipping external benchmark: set %s (e.g. $TMPDIR/memlane-industry-bench)", benchDataDirEnv)
	}
	full := filepath.Join(dir, filename)
	data, err := os.ReadFile(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			t.Skipf("skipping external benchmark: %s not found in %s", filename, dir)
		}
		t.Fatalf("read benchmark file %s: %v", full, err)
	}
	return data
}

func maybeAppendReport(t *testing.T, section string) {
	t.Helper()
	outPath := strings.TrimSpace(os.Getenv(benchReportOutEnv))
	if outPath == "" {
		return
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		t.Fatalf("open %s: %v", outPath, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(section + "\n"); err != nil {
		t.Fatalf("write %s: %v", outPath, err)
	}
}

func selectStratifiedLoCoMoFastSlice(samples []locomoSample) []locomoSample {
	if len(samples) == 0 {
		return nil
	}
	first := samples[0]
	posCap := 3
	advCap := 10
	catCount := map[int]int{}
	var picked []locomoQA
	for _, qa := range first.QA {
		capLimit := posCap
		if qa.Category == locomoCatAdversarial {
			capLimit = advCap
		}
		if catCount[qa.Category] < capLimit {
			catCount[qa.Category]++
			picked = append(picked, qa)
		}
	}
	first.QA = picked
	return []locomoSample{first}
}

func selectStratifiedLMEFastSlice(items []longMemEvalItem, sessions []lmeSessionRecord) ([]longMemEvalItem, []lmeSessionRecord) {
	perTypePosCap := 2
	absCap := 6
	posCount := map[string]int{}
	histPicked := 0
	absPicked := 0
	var picked []longMemEvalItem
	for _, it := range items {
		if it.IsAbstention {
			if absPicked < absCap {
				absPicked++
				picked = append(picked, it)
			}
			continue
		}
		if it.QuestionType == "knowledge-update" && it.AsksHistorical && histPicked < 2 {
			histPicked++
			picked = append(picked, it)
			continue
		}
		if posCount[it.QuestionType] < perTypePosCap {
			posCount[it.QuestionType]++
			picked = append(picked, it)
		}
	}
	keep := map[string]bool{}
	for _, it := range picked {
		for _, sid := range it.HaystackSessionIDs {
			keep[sid] = true
		}
	}
	var trimmed []lmeSessionRecord
	for _, s := range sessions {
		if keep[s.SessionID] {
			trimmed = append(trimmed, s)
		}
	}
	for _, s := range sessions {
		if len(trimmed) >= 100 {
			break
		}
		if !keep[s.SessionID] {
			keep[s.SessionID] = true
			trimmed = append(trimmed, s)
		}
	}
	return picked, trimmed
}

func TestIndustryBenchmarkLoCoMo(t *testing.T) {
	raw := requireBenchFile(t, locomoFileName)
	samples, err := parseLoCoMoSamples(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", locomoFileName, err)
	}
	fullRun := strings.TrimSpace(os.Getenv("MEMLANE_BENCH_FULL")) == "1"
	if maxConvs, err := strconv.Atoi(strings.TrimSpace(os.Getenv("MEMLANE_BENCH_MAX_CONVS"))); err == nil && maxConvs > 0 && maxConvs < len(samples) {
		samples = samples[:maxConvs]
	} else if !fullRun {
		samples = selectStratifiedLoCoMoFastSlice(samples)
	}
	rep := runLoCoMoBenchmark(t, samples)
	if rep.PositiveQACount == 0 || rep.IngestedTurns == 0 {
		t.Fatalf("unexpected empty LoCoMo benchmark run: %+v", rep)
	}
	md := formatLoCoMoMarkdown(rep)
	t.Logf("\n[full=%v]\n%s\nLoCoMo Failure Attribution (Missed All@10 = %d): Paraphrase=%d, Morph=%d, MultiHopDispersed=%d, TemporalRel=%d, StopwordDilution=%d (SameSessionFloodTop10=%d)\nSamples=%+v",
		fullRun, md, rep.Failures.TotalMissedAllAt10,
		rep.Failures.LexicalGapParaphrase, rep.Failures.LexicalGapMorphological,
		rep.Failures.MultiSessionDispersed, rep.Failures.TemporalRelativeOrUnindexed,
		rep.Failures.TokenizerStopwordDilution, rep.Failures.SameSessionFloodingInTop10,
		rep.Failures.SampleCasesByBucket)
	maybeAppendReport(t, md)
}

func TestIndustryBenchmarkLongMemEval(t *testing.T) {
	raw := requireBenchFile(t, longMemEvalFileName)
	items, sessions, err := parseLongMemEvalItems(raw)
	if err != nil {
		t.Fatalf("parse %s: %v", longMemEvalFileName, err)
	}
	fullRun := strings.TrimSpace(os.Getenv("MEMLANE_BENCH_FULL")) == "1"
	if maxQ, err := strconv.Atoi(strings.TrimSpace(os.Getenv("MEMLANE_BENCH_MAX_QUESTIONS"))); err == nil && maxQ > 0 && maxQ < len(items) {
		items = items[:maxQ]
		keep := map[string]bool{}
		for _, it := range items {
			for _, sid := range it.HaystackSessionIDs {
				keep[sid] = true
			}
		}
		var trimmed []lmeSessionRecord
		for _, s := range sessions {
			if keep[s.SessionID] || len(trimmed) < 100 {
				trimmed = append(trimmed, s)
			}
		}
		sessions = trimmed
	} else if !fullRun {
		items, sessions = selectStratifiedLMEFastSlice(items, sessions)
	}
	rep := runLongMemEvalBenchmark(t, items, sessions, 50)
	if rep.PositiveQuestions == 0 || rep.UniqueSessions == 0 {
		t.Fatalf("unexpected empty LongMemEval benchmark run: %+v", rep)
	}
	md := formatLongMemEvalMarkdown(rep)
	t.Logf("\n[full=%v]\n%s\nLongMemEval Haystack-100 Failure Attribution (Missed All@10 = %d): Paraphrase=%d, Morph=%d, KUStale=%d, MultiSessDispersed=%d, TemporalRel=%d, StopwordDilution=%d (SameSessionFloodTop10=%d)\nSamples=%+v",
		fullRun, md, rep.Failures100.TotalMissedAllAt10,
		rep.Failures100.LexicalGapParaphrase, rep.Failures100.LexicalGapMorphological,
		rep.Failures100.KnowledgeUpdateStaleInterfere, rep.Failures100.MultiSessionDispersed,
		rep.Failures100.TemporalRelativeOrUnindexed, rep.Failures100.TokenizerStopwordDilution,
		rep.Failures100.SameSessionFloodingInTop10, rep.Failures100.SampleCasesByBucket)
	maybeAppendReport(t, md)
}
