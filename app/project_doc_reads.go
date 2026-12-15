package app

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type projectDocReadsState struct {
	ProjectID, DatasetID string
	LoadSeq              uint64
	Loading, Loaded      bool
	Error                string
	Resp                 api.ProjectDocReadsResponse
	RangeDays            int  // 30 or 90
	SortAsc              bool // false = 会话 ↓ (default, high→low), true = 会话 ↑ (low→high, unread first)
	TreeOpen             map[string]string
	TreeUserTouched      bool
	Stale                bool
	SilentRefreshPending bool
	SilentRetryTimer     *time.Timer
	EnterRun             uint64
	WavePending          bool
	WaveStart            time.Time
	WaveRun              uint64

	Level          int // 1 = matrix, 2 = single file, 3 = session turn
	L1Scroll       ui.ScrollState
	L2Scroll       ui.ScrollState
	L1FocusedIdx   int
	L1FlashPath    string
	L1FlashPending bool
	L1FlashStart   time.Time

	SelectedPath        string
	SelectedBucketFrom  string
	SelectedBucketTo    string
	SelectedBucketLabel string
	L2WavePending       bool
	L2WaveStart         time.Time
	L2WaveRun           uint64
	SessionsSeq         uint64
	SessionsLoading     bool
	SessionsAppending   bool
	SessionsLoaded      bool
	SessionsError       string
	SessionsTotal       int
	SessionsNextCursor  string
	Sessions            []api.ProjectDocReadSessionItem

	SelectedSession *api.ProjectDocReadSessionItem
	L3Loading       bool
	L3Error         string
	L3Seq           uint64
	L3Pane          pane
	L3AutoExpanded  bool
}

func localTZOffsetMin() int {
	_, offset := time.Now().Zone()
	return offset / 60
}

var identityParentDocNames = map[string]bool{
	"skill.md":  true,
	"agents.md": true,
	"readme.md": true,
	"claude.md": true,
}

// docIdentityNameAndDir applies the global identity-segment filename rule:
// common names (SKILL.md, AGENTS.md, README.md, CLAUDE.md) include their
// immediate parent directory when not at repo root; remaining path goes to dir
// (or "项目根目录" for root files).
func docIdentityNameAndDir(rawPath string) (name, dir string) {
	p := strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(rawPath, "\\", "/")), "./")
	if p == "" {
		return "", "项目根目录"
	}
	dirPart, base := path.Split(p)
	dirPart = strings.TrimSuffix(dirPart, "/")
	if identityParentDocNames[strings.ToLower(base)] && dirPart != "" {
		parentDir, parentName := path.Split(dirPart)
		parentDir = strings.TrimSuffix(parentDir, "/")
		name = parentName + "/" + base
		if parentDir == "" {
			return name, dirPart + "/"
		}
		return name, parentDir + "/"
	}
	if dirPart == "" {
		return base, "项目根目录"
	}
	return base, dirPart + "/"
}

func middleEllipsisPath(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes || maxRunes < 6 {
		return s
	}
	left := (maxRunes - 1) / 2
	right := maxRunes - 1 - left
	return string(r[:left]) + "…" + string(r[len(r)-right:])
}

func (a *App) docReadsStateFor(p Project) *projectDocReadsState {
	if a.docReads == nil {
		a.docReads = make(map[string]*projectDocReadsState)
	}
	st := a.docReads[p.ID]
	if st == nil || st.DatasetID != p.Dataset {
		st = &projectDocReadsState{
			ProjectID:    p.ID,
			DatasetID:    p.Dataset,
			RangeDays:    30,
			Level:        1,
			L1FocusedIdx: -1,
		}
		a.docReads[p.ID] = st
	}
	if st.RangeDays != 30 && st.RangeDays != 90 {
		st.RangeDays = 30
	}
	if st.Level < 1 || st.Level > 3 {
		st.Level = 1
	}
	return st
}

func resetDocReadsL3(st *projectDocReadsState) {
	if st == nil {
		return
	}
	cancelPaneRead(&st.L3Pane)
	st.L3Pane.readRequest++
	st.L3Seq++
	st.SelectedSession = nil
	st.L3Loading = false
	st.L3Error = ""
	st.L3AutoExpanded = false
	st.L3Pane = pane{readRequest: st.L3Pane.readRequest, Tools: map[string]bool{}}
}

func (a *App) invalidateDocReads(dataset string) {
	for id, st := range a.docReads {
		if st == nil || dataset == "" || api.SameDataset(st.DatasetID, dataset) {
			if st != nil {
				if st.SilentRetryTimer != nil {
					st.SilentRetryTimer.Stop()
					st.SilentRetryTimer = nil
				}
				resetDocReadsL3(st)
				st.LoadSeq++
				st.SessionsSeq++
			}
			delete(a.docReads, id)
		}
	}
}

func (a *App) loadProjectDocReads(p Project, force bool) {
	a.loadProjectDocReadsInternal(p, force, false)
}

func (a *App) loadProjectDocReadsSilent(p Project) {
	a.loadProjectDocReadsInternal(p, false, true)
}

func (a *App) loadProjectDocReadsInternal(p Project, forceRefresh, silent bool) {
	if p.ID == "" || p.Dataset == "" || a.Update == nil {
		return
	}
	control, hasControl := a.accessClient()
	if !hasControl {
		return
	}
	st := a.docReadsStateFor(p)
	if silent && st.Loading {
		st.SilentRefreshPending = true
		return
	}
	if !forceRefresh && !silent && (st.Loading || (st.Loaded && !st.Stale)) {
		return
	}
	st.LoadSeq++
	seq, authEpoch, projectID, datasetID, tzOff := st.LoadSeq, a.authEpoch, p.ID, p.Dataset, localTZOffsetMin()
	st.Loading = true
	st.Stale = false
	st.SilentRefreshPending = false
	if st.SilentRetryTimer != nil {
		st.SilentRetryTimer.Stop()
		st.SilentRetryTimer = nil
	}
	if !silent {
		st.Error = ""
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		resp, err := withAPIClient(control, func(cl *api.Client) (api.ProjectDocReadsResponse, error) {
			return cl.ProjectDocReadsWithRefresh(ctx, projectID, tzOff, forceRefresh)
		})
		a.Update(func() {
			cur := a.docReads[projectID]
			if cur == nil || cur.DatasetID != datasetID || cur.LoadSeq != seq || a.authEpoch != authEpoch {
				return
			}
			cur.Loading = false
			if err != nil {
				if readingAuthDenied(err) {
					a.InvalidateReading(datasetID)
					return
				}
				if !silent || !cur.Loaded {
					cur.Error = "读取文档统计失败：" + err.Error()
				}
				if cur.SilentRefreshPending {
					cur.SilentRefreshPending = false
					cur.Stale = true
					retrySeq := cur.LoadSeq
					cur.SilentRetryTimer = time.AfterFunc(2*time.Second, func() {
						if a.Update == nil {
							return
						}
						a.Update(func() {
							st2 := a.docReads[projectID]
							if st2 == nil || st2.DatasetID != datasetID || st2.LoadSeq != retrySeq || a.authEpoch != authEpoch {
								return
							}
							st2.SilentRetryTimer = nil
							if st2.Stale && !st2.Loading {
								a.refreshDocReadsIfVisible(projectID, datasetID)
							}
						})
					})
				}
				return
			}
			cur.Error = ""
			wasLoaded := cur.Loaded
			cur.Loaded = true
			cur.Resp = resp
			if !cur.TreeUserTouched {
				cur.TreeOpen = autoExpandDocReadTree(buildDocReadTree(resp, cur.RangeDays), cur.RangeDays, cur.SortAsc)
			}
			if !silent || !wasLoaded {
				cur.WavePending = true
				cur.WaveRun++
			}
			if cur.Level == 2 && cur.SelectedPath != "" && silent {
				a.loadDocReadSessions(cur, p, false)
			}
			if cur.SilentRefreshPending {
				cur.SilentRefreshPending = false
				a.loadProjectDocReadsSilent(p)
			}
		})
	}()
}

func (a *App) markDocReadsStale(projectID, datasetID string) {
	for _, st := range a.docReads {
		if st == nil {
			continue
		}
		if (projectID == "" && datasetID == "") ||
			(projectID != "" && st.ProjectID == projectID) ||
			(datasetID != "" && api.SameDataset(st.DatasetID, datasetID)) {
			st.Stale = true
		}
	}
}

func (a *App) refreshDocReadsIfVisible(projectID, datasetID string) {
	if a.page != "知识" || a.kind != "文档读取" {
		return
	}
	p, ok := a.current()
	if !ok {
		return
	}
	if (projectID == "" && datasetID == "") ||
		(projectID != "" && p.ID == projectID) ||
		(datasetID != "" && api.SameDataset(p.Dataset, datasetID)) {
		st := a.docReadsStateFor(p)
		if st.Loading {
			st.SilentRefreshPending = true
			return
		}
		if st.Loaded {
			a.loadProjectDocReadsSilent(p)
		} else {
			a.loadProjectDocReads(p, false)
		}
	}
}

func (a *App) loadDocReadSessions(st *projectDocReadsState, p Project, appendMore bool) {
	if st == nil || st.SelectedPath == "" || p.ID == "" || a.Update == nil {
		return
	}
	control, hasControl := a.accessClient()
	if !hasControl {
		return
	}
	if appendMore && (st.SessionsLoading || st.SessionsAppending || st.SessionsNextCursor == "") {
		return
	}
	st.SessionsSeq++
	seq, authEpoch, projectID, datasetID := st.SessionsSeq, a.authEpoch, p.ID, p.Dataset
	opts := api.ProjectDocReadSessionsOptions{
		Path:        st.SelectedPath,
		From:        st.SelectedBucketFrom,
		To:          st.SelectedBucketTo,
		TZOffsetMin: localTZOffsetMin(),
		Limit:       30,
	}
	if opts.From == "" && opts.To == "" {
		today := parseDocReadsToday(st.Resp.TodayDate)
		opts.To = today.Format(time.DateOnly)
		opts.From = today.AddDate(0, 0, -(st.RangeDays - 1)).Format(time.DateOnly)
	}
	if appendMore {
		opts.Cursor = st.SessionsNextCursor
		st.SessionsAppending = true
	} else {
		st.SessionsLoading = true
		st.SessionsAppending = false
		st.SessionsError = ""
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		resp, err := withAPIClient(control, func(cl *api.Client) (api.ProjectDocReadSessionsResponse, error) {
			return cl.ProjectDocReadSessions(ctx, projectID, opts)
		})
		a.Update(func() {
			cur := a.docReads[projectID]
			if cur == nil || cur.DatasetID != datasetID || cur.SessionsSeq != seq || a.authEpoch != authEpoch {
				return
			}
			cur.SessionsLoading = false
			cur.SessionsAppending = false
			if err != nil {
				if readingAuthDenied(err) {
					a.InvalidateReading(datasetID)
					return
				}
				cur.SessionsError = "读取会话列表失败：" + err.Error()
				return
			}
			cur.SessionsError = ""
			cur.SessionsLoaded = true
			cur.SessionsTotal = resp.Total
			cur.SessionsNextCursor = resp.NextCursor
			if appendMore {
				cur.Sessions = append(cur.Sessions, resp.Items...)
			} else {
				cur.Sessions = resp.Items
			}
		})
	}()
}

func (a *App) openDocReadLevel2(p Project, filePath, from, to, bucketLabel string) {
	st := a.docReadsStateFor(p)
	resetDocReadsL3(st)
	st.Level = 2
	st.EnterRun++
	st.SelectedPath = filePath
	st.SelectedBucketFrom = from
	st.SelectedBucketTo = to
	st.SelectedBucketLabel = bucketLabel
	st.L2Scroll.Y = 0
	st.L2WavePending = true
	st.L2WaveRun++
	st.Sessions = nil
	st.SessionsLoaded = false
	st.SessionsNextCursor = ""
	st.SessionsTotal = 0
	a.loadDocReadSessions(st, p, false)
}

func (a *App) openDocReadLevel3(st *projectDocReadsState, p Project, sess api.ProjectDocReadSessionItem) {
	if st == nil || a.Update == nil {
		return
	}
	control, hasControl := a.accessClient()
	if !hasControl {
		return
	}
	resetDocReadsL3(st)
	sessCopy := sess
	st.Level = 3
	st.EnterRun++
	st.SelectedSession = &sessCopy
	st.L3Seq++
	seq, authEpoch, projectID, datasetID := st.L3Seq, a.authEpoch, p.ID, p.Dataset
	st.L3Loading = true
	st.L3Error = ""

	reqItem := Item{
		ID:      sess.SessionID,
		Dataset: orDefault(sess.DatasetID, p.Dataset),
		Kind:    "会话",
		Title:   sess.Title,
		Session: &Session{
			ID:              sess.SessionID,
			Dataset:         orDefault(sess.DatasetID, p.Dataset),
			User:            sess.UserID,
			Agent:           sess.AgentID,
			AgentKind:       sess.Agent,
			ArchiveBacked:   true,
			IsSubagent:      sess.IsSubagent,
			ParentSessionID: sess.ParentSessionID,
		},
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		item, page, err := fetchSessionHistoryPage(ctx, control, true, a.Client, reqItem)
		a.Update(func() {
			cur := a.docReads[projectID]
			if cur == nil || cur.DatasetID != datasetID || cur.L3Seq != seq || a.authEpoch != authEpoch {
				return
			}
			cur.L3Loading = false
			if err != nil {
				if readingAuthDenied(err) {
					a.InvalidateReading(datasetID)
					return
				}
				cur.L3Error = "读取会话详情失败：" + err.Error()
				return
			}
			cur.L3Error = ""
			cur.L3Pane.Selected = &item
			cur.L3Pane.SourcePage = page
			cur.L3Pane.HighlightReadPath = cur.SelectedPath
			if cur.L3Pane.Tools == nil {
				cur.L3Pane.Tools = map[string]bool{}
			}
			// Auto-expand turns that read target path (or top reads summary if via subagent only).
			directMatched := false
			targetLower := strings.ToLower(strings.TrimSpace(cur.SelectedPath))
			seen := map[string]int{}
			for _, q := range page.QAs {
				base := "q:" + q.ID
				n := seen[base]
				seen[base] = n + 1
				qBase := base
				if n > 0 {
					qBase = fmt.Sprintf("%s#%d", base, n)
				}
				for _, rp := range q.ReadPaths {
					if strings.ToLower(strings.TrimSpace(rp)) == targetLower {
						cur.L3Pane.Tools[item.Key()+"/rp/"+qBase] = true
						directMatched = true
						break
					}
				}
			}
			if !directMatched {
				cur.L3Pane.Tools["__session_reads__/"+item.Key()] = true
			}
			cur.L3Pane.RevealItem = "__highlight_read__"
			cur.L3AutoExpanded = true
		})
	}()
}

// openDocReadsForPath switches to the project's 「文档读取」 tab and drills directly into Level 2 for filePath.
func (a *App) openDocReadsForPath(datasetID, filePath string) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return
	}
	for idx, p := range a.Config.Projects {
		if api.SameDataset(p.Dataset, datasetID) {
			a.navigateKind("知识", idx, "文档读取")
			st := a.docReadsStateFor(p)
			if !st.Loaded && !st.Loading {
				a.loadProjectDocReads(p, false)
			}
			a.openDocReadLevel2(p, filePath, "", "", "")
			return
		}
	}
}

func (a *App) docReadsReturnToL1() bool {
	if a.page != "知识" || a.kind != "文档读取" {
		return false
	}
	p, ok := a.current()
	if !ok {
		return false
	}
	st := a.docReadsStateFor(p)
	if st.Level <= 1 {
		return false
	}
	resetDocReadsL3(st)
	st.L1FlashPath = st.SelectedPath
	st.L1FlashPending = st.L1FlashPath != ""
	st.Level = 1
	st.EnterRun++
	st.SelectedPath = ""
	return true
}

func (a *App) docReadsStepBack() bool {
	if a.page != "知识" || a.kind != "文档读取" {
		return false
	}
	p, ok := a.current()
	if !ok {
		return false
	}
	st := a.docReadsStateFor(p)
	switch st.Level {
	case 3:
		if st.L3Pane.SubagentParent != nil {
			a.returnToParentSession(&st.L3Pane)
			return true
		}
		resetDocReadsL3(st)
		st.Level = 2
		st.EnterRun++
		return true
	case 2:
		if st.SelectedBucketFrom != "" {
			st.SelectedBucketFrom, st.SelectedBucketTo, st.SelectedBucketLabel = "", "", ""
			a.loadDocReadSessions(st, p, false)
			return true
		}
		return a.docReadsReturnToL1()
	}
	return false
}

func parseDocReadsToday(todayStr string) time.Time {
	if t, err := time.ParseInLocation(time.DateOnly, strings.TrimSpace(todayStr), time.Local); err == nil {
		return t
	}
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

type docReadBucket struct {
	From, To string
	Label    string
	Tick     string
	Count    int
}

func buildDocReadBuckets(daily []int, today time.Time, rangeDays int) []docReadBucket {
	// Pad/truncate to 91 days (index 0 = today-90, index 90 = today).
	days := make([]int, 91)
	if len(daily) >= 91 {
		copy(days, daily[len(daily)-91:])
	} else if len(daily) > 0 {
		copy(days[91-len(daily):], daily)
	}
	if rangeDays == 90 {
		buckets := make([]docReadBucket, 13)
		for w := range 13 {
			startIdx := w * 7
			endIdx := startIdx + 6
			sum := 0
			for i := startIdx; i <= endIdx; i++ {
				sum += days[i]
			}
			fromDay := today.AddDate(0, 0, -(90 - startIdx))
			toDay := today.AddDate(0, 0, -(90 - endIdx))
			tick := ""
			if w == 12 {
				tick = "本周"
			} else if w%3 == 0 && w <= len(buckets)-4 {
				tick = fromDay.Format("01-02")
			}
			buckets[w] = docReadBucket{
				From:  fromDay.Format(time.DateOnly),
				To:    toDay.Format(time.DateOnly),
				Label: fmt.Sprintf("%s ~ %s", fromDay.Format("1月2日"), toDay.Format("1月2日")),
				Tick:  tick,
				Count: sum,
			}
		}
		return buckets
	}
	// 30-day daily buckets: indices 61..90 (30 days).
	buckets := make([]docReadBucket, 30)
	weekdays := [...]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}
	for i := range 30 {
		idx := 61 + i
		day := today.AddDate(0, 0, -(90 - idx))
		tick := ""
		if i == 29 {
			tick = "今天"
		} else if i%7 == 0 && i <= len(buckets)-6 {
			tick = day.Format("01-02")
		}
		buckets[i] = docReadBucket{
			From:  day.Format(time.DateOnly),
			To:    day.Format(time.DateOnly),
			Label: fmt.Sprintf("%d月%d日 %s", int(day.Month()), day.Day(), weekdays[day.Weekday()]),
			Tick:  tick,
			Count: days[idx],
		}
	}
	return buckets
}

func docReadHeatLevel(count, rangeDays int) int {
	if count <= 0 {
		return 0
	}
	if rangeDays == 90 {
		switch {
		case count <= 2:
			return 1
		case count <= 5:
			return 2
		case count <= 9:
			return 3
		default:
			return 4
		}
	}
	if count >= 4 {
		return 4
	}
	return count
}

func itemRangeStats(item api.ProjectDocReadItem, rangeDays int) (sessions int, lastRead string) {
	if rangeDays == 90 {
		return item.Sessions90d, item.LastReadAt90d
	}
	return item.Sessions30d, item.LastReadAt30d
}

func (a *App) docReadsPage(c *ui.Context) {
	p, ok := a.current()
	if !ok {
		return
	}
	if !a.searchUI.Open && !a.projectCreate.Open && !a.coachMarksActive() && c.Shortcut(0, ui.KeyEscape) {
		a.docReadsStepBack()
	}
	st := a.docReadsStateFor(p)
	if !st.Loaded && !st.Loading && st.Error == "" {
		a.loadProjectDocReads(p, false)
	} else if st.Loaded && st.Stale && !st.Loading && st.SilentRetryTimer == nil {
		a.loadProjectDocReadsSilent(p)
	}
	body := ui.Column(c.Key(fmt.Sprintf("doc-reads-body-%s-L%d-%d", p.ID, st.Level, st.EnterRun))).Grow(1).MinHeight(0).FillWidth()
	a.poseEnter.PageEnter(c, body, "doc-reads-body-"+p.ID, st.EnterRun)
	body.Children(func() {
		switch st.Level {
		case 3:
			a.renderDocReadsL3(c, p, st)
		case 2:
			a.renderDocReadsL2(c, p, st)
		default:
			a.renderDocReadsL1(c, p, st)
		}
	})
}

func sortDocReadMatrixItems(items []api.ProjectDocReadItem, rangeDays int, sortAsc bool) {
	slices.SortFunc(items, func(x, y api.ProjectDocReadItem) int {
		cx, lx := itemRangeStats(x, rangeDays)
		cy, ly := itemRangeStats(y, rangeDays)
		if !sortAsc {
			if d := cmp.Compare(cy, cx); d != 0 {
				return d
			}
			if d := cmp.Compare(ly, lx); d != 0 {
				return d
			}
			return cmp.Compare(x.Path, y.Path)
		}
		if d := cmp.Compare(cx, cy); d != 0 {
			return d
		}
		if cx == 0 {
			ux := x.RootSessionCount == 0 && x.Sessions90d == 0 && x.LastReadAt90d == ""
			uy := y.RootSessionCount == 0 && y.Sessions90d == 0 && y.LastReadAt90d == ""
			if ux != uy {
				if ux {
					return -1
				}
				return 1
			}
			return cmp.Compare(x.Path, y.Path)
		}
		if d := cmp.Compare(lx, ly); d != 0 {
			return d
		}
		return cmp.Compare(x.Path, y.Path)
	})
}

func (a *App) renderDocReadsL1(c *ui.Context, p Project, st *projectDocReadsState) {
	today := parseDocReadsToday(st.Resp.TodayDate)
	rangeDays := st.RangeDays
	reduceMotion := c.Preferences().ReduceMotion
	if st.WavePending {
		st.WavePending = false
		if reduceMotion {
			st.WaveStart = time.Time{}
		} else {
			st.WaveStart = c.Now()
		}
	}
	if st.L1FlashPending {
		st.L1FlashPending = false
		if reduceMotion {
			st.L1FlashPath = ""
			st.L1FlashStart = time.Time{}
		} else {
			st.L1FlashStart = c.Now()
		}
	}
	if st.L1FlashPath != "" {
		if reduceMotion || st.L1FlashStart.IsZero() || c.Now().Sub(st.L1FlashStart) >= 700*time.Millisecond {
			st.L1FlashPath = ""
		}
	}

	root := buildDocReadTree(st.Resp, rangeDays)
	if st.Loaded && !st.TreeUserTouched && st.TreeOpen == nil {
		st.TreeOpen = autoExpandDocReadTree(root, rangeDays, st.SortAsc)
	}
	if st.TreeOpen == nil {
		st.TreeOpen = map[string]string{"": "all"}
	}
	rows := flattenDocReadTree(root, st.TreeOpen, rangeDays, st.SortAsc)

	totalDocs := root.TotalDocs
	activeCount := root.ReadDocs
	activeSess := st.Resp.ActiveSessions30d
	if rangeDays == 90 {
		activeSess = st.Resp.ActiveSessions90d
	}

	const heatBandW float32 = 417
	const rightColW float32 = 160

	ui.Column(c.Key("doc-reads-l1-"+p.ID)).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).Children(func() {
		// Header row (.fx-head: Padding 20, 24, 12, 24)
		ui.Row(c).FillWidth().Shrink(0).Padding(sp5, sp6, sp3, sp6).AlignItems(ui.Center).Gap(sp3).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
				ui.Text(c, "项目文档与 Skill").Font(fontUI).FontSize(fsBody).FontWeight(600).TextColor(tok.Text1).SingleLine().Shrink(0)
				ui.Box(c).Size(16, 16).AlignItems(ui.Center).Justify(ui.Center).Shrink(0).
					Tooltip("同一场会话多次读取同一文档计 1 次；涵盖项目内的 Markdown 文档、Agent 规则与 Skill 文件").
					Children(func() {
						ui.Icon(c, readingInfo).FontSize(13).TextColor(tok.Text4)
					})
			})
			caption := fmt.Sprintf("近 %d 天 · %d 篇中 %d 篇被读取", rangeDays, totalDocs, activeCount)
			if st.Loading && !st.Loaded {
				caption = "正在加载文档读取矩阵…"
			}
			ui.Text(c, caption).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text3).FontFeatures("tnum").SingleLine().Shrink(0)
			ui.Spacer(c)
			// Legend: 少 ▢▢▢▢▢ 多
			ui.Row(c).AlignItems(ui.Center).Gap(3).Shrink(0).Margin(0, sp2, 0, 0).Children(func() {
				ui.Text(c, "少").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).SingleLine().Margin(0, sp1, 0, 0)
				for lvl := range 5 {
					ui.Box(c).Size(9, 9).Radius(2).Background(tok.Heat[lvl]).Shrink(0)
				}
				ui.Text(c, "多").Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).SingleLine().Margin(0, 0, 0, sp1)
			})
			segIdx := 0
			if rangeDays == 90 {
				segIdx = 1
			}
			kitui.Segmented(c, &tok.Tokens, "doc-reads-range-"+p.ID, "时间范围", &segIdx, []string{"30 天", "90 天"}, func() {
				next := 30
				if segIdx == 1 {
					next = 90
				}
				if st.RangeDays != next {
					st.RangeDays = next
					if !st.TreeUserTouched && st.Loaded {
						st.TreeOpen = autoExpandDocReadTree(buildDocReadTree(st.Resp, next), next, st.SortAsc)
					}
					st.WavePending = true
					st.WaveRun++
				}
			})
		})

		// Axis row (.fx-axis: outer horizontal padding sp6, inner padding 0 sp3 6 sp3, inset divider)
		axisBuckets := buildDocReadBuckets(nil, today, rangeDays)
		ui.Column(c).FillWidth().Shrink(0).Padding(0, sp6, 0, sp6).Children(func() {
			ui.Row(c).FillWidth().Height(26).Padding(0, sp3, 6, sp3).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.End).Gap(sp6).Children(func() {
				ui.Text(c, "文档").Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text3).SingleLine().Grow(1).MinWidth(180)
				ui.Box(c).Width(heatBandW).Height(13).Shrink(0).Children(func() {
					step := float32(14)
					if rangeDays == 90 {
						step = 32
					}
					for i, b := range axisBuckets {
						if b.Tick == "" {
							continue
						}
						lbl := ui.Text(c, b.Tick).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).FontFeatures("tnum").Absolute().Top(0).SingleLine()
						if i == len(axisBuckets)-1 {
							lbl.Right(0)
						} else {
							lbl.Left(float32(i) * step)
						}
					}
				})
				ui.Row(c).Width(rightColW).Shrink(0).Justify(ui.End).Padding(0, 22, 0, 0).Children(func() {
					sortLabel := "会话 ↓"
					if st.SortAsc {
						sortLabel = "会话 ↑"
					}
					sortBtn := ui.ButtonBase(c.Key("doc-reads-sort-"+p.ID)).Role(ui.RoleButton).Label(sortLabel).
						Tooltip("切换按会话数正排 / 倒排").Cursor(ui.CursorPointer).
						Padding(2, sp2).Radius(radiusSmall).BorderWidth(0).Shrink(0)
					sortBtn.Background(kitui.HoverColor(sortBtn, "doc-reads-sort-bg-"+p.ID, ui.Transparent, tok.Hover))
					sortBtn.Children(func() {
						col := tok.Text3
						if sortBtn.Hovered() {
							col = tok.Text1
						}
						ui.Text(c, sortLabel).Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(col).SingleLine()
					}).OnClick(func() {
						st.SortAsc = !st.SortAsc
						st.L1Scroll.Y = 0
					})
				})
			})
		})

		// Body scroll (.fx-scroll: Padding sp1 sp6 sp4 sp6)
		ui.Scroll(c.Key("doc-reads-l1-scroll-"+p.ID)).Grow(1).MinHeight(0).FillWidth().TrackScroll(&st.L1Scroll).Children(func() {
			ui.Column(c).FillWidth().Padding(sp1, sp6, sp4, sp6).Children(func() {
				if st.Error != "" {
					ui.Column(c).FillWidth().Padding(sp6).Gap(sp2).Children(func() {
						ui.Text(c, st.Error).Font(fontUI).FontSize(fsFootnote).TextColor(tok.Danger)
					})
					return
				}
				if st.Loaded && len(rows) == 0 {
					kitui.EmptyState(c, &tok.Tokens, "doc-reads-empty-"+p.ID, "暂无项目文档读取记录", "Agent 在编码会话中读取仓库文档、规则或 Skill 文件后，将在此处展示读取热力矩阵。")
					return
				}

				drawTopDivider := func(row ui.Element, idx int, r docReadTreeRow, prev docReadTreeRow, prevHovered bool) {
					if idx == 0 {
						return
					}
					insetLeft := float32(sp3)
					if prev.Kind == docRowFile && (r.Kind == docRowFile || r.Kind == docRowTailZero || r.Kind == docRowTailMore) {
						insetLeft += float32(r.Depth * 16)
					}
					divCol := tok.Border
					row.Draw(func(painter *ui.Painter, rect ui.Rect) {
						if !row.Hovered() && !prevHovered && rect.W > insetLeft+sp3 {
							painter.Fill(ui.Rect{X: rect.X + insetLeft, Y: rect.Y, W: rect.W - insetLeft - sp3, H: 1}, divCol, 0)
						}
					})
				}

				renderHeatAndCount := func(rowIdx int, row ui.Element, rowKey string, n *docReadTreeNode, isFolder bool) (hoverIdxOut int, bucketsOut []docReadBucket) {
					cnt := docTreeNodeSessions(n, rangeDays)
					isZero := cnt == 0
					buckets := buildDocReadBuckets(n.DailySessions, today, rangeDays)

					// Col 2: Self-drawn heatmap strip Painter
					canvas := ui.Box(c.Key("doc-heat-"+rowKey)).Size(heatBandW, 20).Shrink(0).Cursor(ui.CursorPointer)
					step, cellW := float32(14), float32(11)
					if rangeDays == 90 {
						step, cellW = 32, 29
					}
					hoverIdx := -1
					if px, py, ok := canvas.PointerPosition(); ok && px >= 0 && py >= 0 && py <= 20 {
						idx := int(px / step)
						if idx >= 0 && idx < len(buckets) && px-float32(idx)*step <= cellW {
							hoverIdx = idx
						}
					}
					if hoverIdx >= 0 {
						b := buckets[hoverIdx]
						tipName := n.Name
						if isFolder {
							tipName += "/"
						}
						canvas.Tooltip(fmt.Sprintf("%s\n%s · %d 场会话读取", tipName, b.Label, b.Count))
					}
					waveStart := st.WaveStart
					canvas.Draw(func(painter *ui.Painter, rect ui.Rect) {
						rowDelay := float64(min(rowIdx, 12)) * 0.014
						totalDur := time.Duration(len(buckets))*7*time.Millisecond + 450*time.Millisecond + time.Duration(min(rowIdx, 12))*14*time.Millisecond
						elapsed, waving := float64(0), false
						if !reduceMotion {
							elapsed, waving = kitui.HeatmapWaveElapsed(c, painter, waveStart, totalDur)
						}
						cy := rect.Y + (rect.H-11)/2
						for i, b := range buckets {
							scale := float32(1)
							if waving {
								t := elapsed - rowDelay - float64(i)*0.007
								if t <= 0 {
									continue
								}
								scale = kitui.BouncyScale(t)
							}
							if scale <= 0.02 {
								continue
							}
							x := rect.X + float32(i)*step
							lvl := docReadHeatLevel(b.Count, rangeDays)
							sw, sh := cellW*scale, 11*scale
							sx, sy := x+(cellW-sw)/2, cy+(11-sh)/2
							painter.Fill(ui.Rect{X: sx, Y: sy, W: sw, H: sh}, tok.Heat[lvl], 2)
							if i == hoverIdx {
								painter.Stroke(ui.Rect{X: x - 1, Y: cy - 1, W: cellW + 2, H: 13}, tok.Accent, 3, 1.5)
							}
						}
					})

					// Col 3: Coverage bar (nodeSessions / activeSess) + right-aligned count + hover chevron
					denom := max(1, activeSess)
					cov := min(1.0, float64(cnt)/float64(denom))
					pct := int(cov*100 + 0.5)
					covTip := fmt.Sprintf("%d 场会话中有 %d 场读过（%d%%）", activeSess, cnt, pct)
					barArea := ui.Row(c).Width(rightColW).Shrink(0).AlignItems(ui.Center).Gap(10).Tooltip(covTip)
					barArea.Children(func() {
						barMaxW := float32(84)
						barW := float32(0)
						if cnt > 0 {
							barW = max(3, barMaxW*float32(cov))
						}
						ui.Box(c).Width(barMaxW).Height(4).Shrink(0).Children(func() {
							if barW > 0 {
								barColor := tok.Accent.Alpha(0.5)
								if row.Hovered() {
									barColor = tok.Accent.Alpha(0.85)
								}
								ui.Box(c).Width(barW).Height(4).Radius(2).Background(barColor)
							}
						})
						cntColor, cntWeight := tok.Text1, 500
						if isZero {
							cntColor, cntWeight = tok.Text4, 400
						}
						ui.Row(c).Grow(1).MinWidth(0).Justify(ui.End).AlignItems(ui.Center).Children(func() {
							ui.Text(c, fmt.Sprintf("%d", cnt)).Font(fontUI).FontSize(fsBody).FontWeight(cntWeight).TextColor(cntColor).FontFeatures("tnum").SingleLine()
						})
						if !isFolder && row.Hovered() {
							ui.Icon(c, kitui.IconChev).FontSize(12).TextColor(tok.Text4).Shrink(0)
						} else {
							ui.Box(c).Size(12, 12).Shrink(0)
						}
					})
					return hoverIdx, buckets
				}

				prevHovered := false
				for idx, r := range rows {
					var prev docReadTreeRow
					if idx > 0 {
						prev = rows[idx-1]
					}
					indent := float32(r.Depth * 16)
					switch r.Kind {
					case docRowFolder:
						n := r.Node
						cnt := docTreeNodeSessions(n, rangeDays)
						isZero := cnt == 0
						isOpen := st.TreeOpen[n.Path] != ""
						rowKey := fmt.Sprintf("doc-tree-dir-%s-%s", p.ID, n.Path)
						row := ui.Row(c.Key(rowKey)).FillWidth().Height(46).Padding(0, sp3).Radius(radius).
							AlignItems(ui.Center).Gap(sp6).Cursor(ui.CursorPointer)
						if row.Hovered() {
							row.Background(tok.Hover)
						}
						drawTopDivider(row, idx, r, prev, prevHovered)
						prevHovered = row.Hovered()
						dirPath := n.Path
						toggleDir := func() {
							st.TreeUserTouched = true
							if st.TreeOpen[dirPath] != "" {
								delete(st.TreeOpen, dirPath)
							} else {
								st.TreeOpen[dirPath] = "normal"
							}
						}
						row.OnClick(toggleDir)
						row.Children(func() {
							ui.Row(c).Grow(1).MinWidth(0).Clip().FillHeight().Padding(0, 0, 0, indent).AlignItems(ui.Center).Gap(6).Children(func() {
								ico := kitui.IconChev
								if isOpen {
									ico = kitui.IconDown
								}
								ui.Icon(c, ico).FontSize(12).TextColor(tok.Text3).Shrink(0)
								ui.Column(c).Grow(1).MinWidth(0).Gap(2).Tooltip(n.Path + "/").Children(func() {
									nameColor, nameWeight := tok.Text1, 600
									if isZero {
										nameColor, nameWeight = tok.Text2, 500
									}
									ui.Text(c, n.Name+"/").Font(fontMono).FontSize(12.5).FontWeight(nameWeight).TextColor(nameColor).SingleLine().MinWidth(0)
									ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
										ui.Text(c, fmt.Sprintf("%d / %d 篇被读取", n.ReadDocs, n.TotalDocs)).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text3).FontFeatures("tnum").SingleLine()
										if n.GitIgnored {
											ui.Text(c, "· Git 忽略").Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text4).SingleLine()
										}
									})
								})
							})
							renderHeatAndCount(idx, row, rowKey, n, true)
						})

					case docRowFile:
						n := r.Node
						cnt := docTreeNodeSessions(n, rangeDays)
						isZero := cnt == 0
						rowKey := fmt.Sprintf("doc-tree-file-%s-%s", p.ID, n.Path)
						row := ui.Row(c.Key(rowKey)).FillWidth().Height(34).Padding(0, sp3).Radius(radius).
							AlignItems(ui.Center).Gap(sp6).Cursor(ui.CursorPointer)
						if row.Hovered() {
							row.Background(tok.Hover)
						}
						drawTopDivider(row, idx, r, prev, prevHovered)
						prevHovered = row.Hovered()
						if st.L1FlashPath == n.Path && !reduceMotion && !st.L1FlashStart.IsZero() {
							flashStart := st.L1FlashStart
							flashCol := tok.AccentSofter
							row.Draw(func(painter *ui.Painter, rect ui.Rect) {
								elapsed, active := kitui.HeatmapWaveElapsed(c, painter, flashStart, 700*time.Millisecond)
								if active {
									alpha := max(0, 1-float32(elapsed/0.7))
									if alpha > 0.01 {
										painter.Fill(rect, flashCol.Alpha(alpha), radius)
									}
								}
							})
						}
						filePath := n.Path
						hoverIdx := -1
						var rowBuckets []docReadBucket
						row.Children(func() {
							nameColor, nameWeight := tok.Text1, 500
							if isZero {
								nameColor, nameWeight = tok.Text2, 400
							}
							lineBudget := max(18, 30-r.Depth*2)
							if n.Item != nil && !n.Item.ExistsOnDisk {
								lineBudget = max(14, lineBudget-7)
							}
							nameDisplay := n.Name
							preDisplay := ""
							if n.Pre == "" {
								nameDisplay = middleEllipsisPath(n.Name, lineBudget)
							} else {
								if len([]rune(n.Name)) > lineBudget-10 {
									nameDisplay = middleEllipsisPath(n.Name, max(12, lineBudget-10))
								}
								preBudget := max(10, lineBudget-len([]rune(nameDisplay)))
								preDisplay = fitPrefixSegments(n.Pre, preBudget)
							}
							nameShrink := float32(1)
							if len([]rune(nameDisplay)) <= 16 {
								nameShrink = 0
							}
							ui.Row(c).Grow(1).MinWidth(0).Clip().FillHeight().Padding(0, 0, 0, indent+18).AlignItems(ui.Center).Gap(0).Tooltip(filePath).Children(func() {
								if preDisplay != "" {
									ui.Text(c, preDisplay).Font(fontMono).FontSize(12.5).FontWeight(400).TextColor(tok.Text3).SingleLine().Shrink(1).MinWidth(0)
								}
								ui.Text(c, nameDisplay).Font(fontMono).FontSize(12.5).FontWeight(nameWeight).TextColor(nameColor).SingleLine().Shrink(nameShrink).MinWidth(0)
								if n.Item != nil && !n.Item.ExistsOnDisk {
									ui.Text(c, " · 已不在仓库").Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text4).SingleLine().Shrink(0)
								}
							})
							hoverIdx, rowBuckets = renderHeatAndCount(idx, row, rowKey, n, false)
						})
						row.OnClick(func() {
							if hoverIdx >= 0 && hoverIdx < len(rowBuckets) {
								b := rowBuckets[hoverIdx]
								a.openDocReadLevel2(p, filePath, b.From, b.To, b.Label)
								return
							}
							a.openDocReadLevel2(p, filePath, "", "", "")
						})

					case docRowTailZero:
						parentPath := r.ParentPath
						label := fmt.Sprintf("%d 篇未被读取", r.ZeroCount)
						rowKey := fmt.Sprintf("doc-tree-zero-%s-%s", p.ID, parentPath)
						row := ui.ButtonBase(c.Key(rowKey)).Role(ui.RoleButton).Label(label).
							FillWidth().Height(30).Padding(0, sp3).Radius(radius).BorderWidth(0).
							AlignItems(ui.Center).Justify(ui.Start).Cursor(ui.CursorPointer)
						if row.Hovered() {
							row.Background(tok.Hover)
						}
						drawTopDivider(row, idx, r, prev, prevHovered)
						prevHovered = row.Hovered()
						row.Children(func() {
							col := tok.Text3
							if row.Hovered() {
								col = tok.Text1
							}
							ui.Row(c).Padding(0, 0, 0, indent+18).AlignItems(ui.Center).Gap(4).Children(func() {
								ui.Icon(c, kitui.IconChev).FontSize(11).TextColor(col).Shrink(0)
								ui.Text(c, label).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(col).FontFeatures("tnum").SingleLine()
							})
						}).OnClick(func() {
							st.TreeUserTouched = true
							st.TreeOpen[parentPath+"#zero"] = "open"
						})

					case docRowTailMore:
						parentPath := r.ParentPath
						label := fmt.Sprintf("其余 %d 项 · 均未被读取", r.MoreCount)
						if r.MoreReadCount > 0 {
							label = fmt.Sprintf("其余 %d 项 · %d 项被读取", r.MoreCount, r.MoreReadCount)
						}
						rowKey := fmt.Sprintf("doc-tree-more-%s-%s", p.ID, parentPath)
						row := ui.ButtonBase(c.Key(rowKey)).Role(ui.RoleButton).Label(label).
							FillWidth().Height(30).Padding(0, sp3).Radius(radius).BorderWidth(0).
							AlignItems(ui.Center).Justify(ui.Start).Cursor(ui.CursorPointer)
						if row.Hovered() {
							row.Background(tok.Hover)
						}
						drawTopDivider(row, idx, r, prev, prevHovered)
						prevHovered = row.Hovered()
						row.Children(func() {
							col := tok.Text3
							if row.Hovered() {
								col = tok.Text1
							}
							ui.Row(c).Padding(0, 0, 0, indent+18).AlignItems(ui.Center).Gap(4).Children(func() {
								ui.Icon(c, kitui.IconChev).FontSize(11).TextColor(col).Shrink(0)
								ui.Text(c, label).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(col).FontFeatures("tnum").SingleLine()
							})
						}).OnClick(func() {
							st.TreeUserTouched = true
							st.TreeOpen[parentPath] = "all"
						})
					}
				}
			})
		})

		// Footer (48px)
		ui.Row(c).FillWidth().Height(48).Shrink(0).Padding(0, sp6).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).AlignItems(ui.Center).Gap(sp3).Children(func() {
			footerSummary := fmt.Sprintf("%d / %d 篇被读取 · 来自 %d 场会话 · 当前显示 %d 行", activeCount, totalDocs, activeSess, len(rows))
			ui.Text(c, footerSummary).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text3).FontFeatures("tnum").SingleLine()
			ui.Spacer(c)
			if st.Resp.LegacyWatermarksWithoutReadPaths > 0 {
				linkLabel := fmt.Sprintf("%d 场历史会话尚未补齐读取记录 ›", st.Resp.LegacyWatermarksWithoutReadPaths)
				kitui.TextButton(c, &tok.Tokens, linkLabel, func() { a.openProjectSettings(a.project) }).FontSize(fsCaption).Shrink(0)
			}
			kitui.RefreshAction(c, &tok.Tokens, "刷新文档读取统计", func() { a.loadProjectDocReads(p, true) }).Disabled(st.Loading)
		})
	})
}

func (a *App) renderDocReadsL2(c *ui.Context, p Project, st *projectDocReadsState) {
	today := parseDocReadsToday(st.Resp.TodayDate)
	rangeDays := st.RangeDays
	if st.L2WavePending {
		st.L2WavePending = false
		if c.Preferences().ReduceMotion {
			st.L2WaveStart = time.Time{}
		} else {
			st.L2WaveStart = c.Now()
		}
	}
	var matchedItem api.ProjectDocReadItem
	for _, it := range st.Resp.Items {
		if it.Path == st.SelectedPath {
			matchedItem = it
			break
		}
	}
	if matchedItem.Path == "" {
		matchedItem.Path = st.SelectedPath
		matchedItem.ExistsOnDisk = true
	}
	name, dir := docIdentityNameAndDir(matchedItem.Path)
	sessionsCount, lastRead := itemRangeStats(matchedItem, rangeDays)
	buckets := buildDocReadBuckets(matchedItem.DailySessions, today, rangeDays)
	maxBar := 0
	for _, b := range buckets {
		if b.Count > maxBar {
			maxBar = b.Count
		}
	}

	ui.Column(c.Key("doc-reads-l2-"+p.ID+"-"+st.SelectedPath)).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).Children(func() {
		// 36px Breadcrumb
		ui.Row(c).FillWidth().Height(listHeaderH).Shrink(0).Padding(0, sp4, 0, 10).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.Center).Gap(2).Children(func() {
			kitui.GhostButton(c, &tok.Tokens, "‹ 文档读取", nil, func() {
				a.docReadsReturnToL1()
			}).FontWeight(400).TextColor(tok.Text2)
			ui.Text(c, "/").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text4).Padding(0, 2).SingleLine()
			ui.Text(c, name).Font(fontMono).FontSize(12.5).FontWeight(600).TextColor(tok.Text1).Padding(0, 6).SingleLine().MinWidth(0)
			ui.Spacer(c)
		})

		// Centered 680px reading column
		ui.Scroll(c.Key("doc-reads-l2-scroll-"+p.ID+"-"+st.SelectedPath)).Grow(1).MinHeight(0).FillWidth().TrackScroll(&st.L2Scroll).Children(func() {
			ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(sp6, sp6, sp8, sp6).Children(func() {
				ui.Column(c).FillWidth().MaxWidth(readerMaxW).Gap(sp4).Children(func() {
					// Title + full path + Copy Path button
					ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(sp3).Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Gap(sp1).Children(func() {
							ui.Text(c, name).Font(fontMono).FontSize(fsHeading).FontWeight(600).TextColor(tok.Text1).SingleLine()
							subPath := matchedItem.Path
							subFont := fontMono
							if dir == "项目根目录" {
								subPath = "项目根目录"
								subFont = fontUI
							}
							if !matchedItem.ExistsOnDisk {
								subPath += " · 已不在仓库"
							}
							ui.Text(c, subPath).Font(subFont).FontSize(fsCaption).TextColor(tok.Text3).SingleLine()
						})
						pathCopy := matchedItem.Path
						kitui.OutlineButton(c, &tok.Tokens, "复制路径", readingCopy, func() {
							c.WriteClipboard(pathCopy)
							a.copyFeedback("路径")
						}).Shrink(0)
					})

					// Single-line meta (NO KPI boxes; bold session count matching Opus V4 .fd-meta b)
					ui.Row(c).FillWidth().Padding(0, 0, sp4, 0).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.Center).Gap(0).Children(func() {
						ui.Text(c, fmt.Sprintf("近 %d 天被", rangeDays)).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).FontFeatures("tnum").SingleLine()
						ui.Text(c, fmt.Sprintf("%d", sessionsCount)).Font(fontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Text1).FontFeatures("tnum").Padding(0, 3).SingleLine()
						ui.Text(c, "场会话读取").Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).SingleLine()
						if lastRead != "" {
							ui.Text(c, "·").Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text4).Padding(0, 5).SingleLine()
							ui.Text(c, "最近一次 "+displayDate(lastRead)).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).FontFeatures("tnum").SingleLine()
						}
					})

					if sessionsCount == 0 && len(st.Sessions) == 0 && !st.SessionsLoading {
						var action func()
						hint := "当前时间范围内没有会话读取过这个文件。"
						if rangeDays == 30 {
							hint = "切换到 90 天可查看更早的记录。"
							action = func() {
								st.RangeDays = 90
								st.SelectedBucketFrom, st.SelectedBucketTo, st.SelectedBucketLabel = "", "", ""
								a.loadDocReadSessions(st, p, false)
							}
						}
						ui.Column(c).FillWidth().AlignItems(ui.Center).Gap(sp3).Children(func() {
							kitui.EmptyState(c, &tok.Tokens, "doc-l2-empty-"+matchedItem.Path, fmt.Sprintf("近 %d 天没有会话读取过它", rangeDays), hint)
							if action != nil {
								kitui.OutlineButton(c, &tok.Tokens, "切换到 90 天", nil, action)
							}
						})
						return
					}

					// 112px self-drawn Bar Chart (peak label sits cleanly in topPad=18px top-right)
					chartBox := ui.Box(c.Key("doc-l2-bars-"+matchedItem.Path)).FillWidth().Height(112).Cursor(ui.CursorPointer)
					if maxBar > 0 {
						chartBox.Children(func() {
							ui.Text(c, fmt.Sprintf("%d 场", maxBar)).Font(fontUI).FontSize(fsCaption).FontWeight(400).TextColor(tok.Text4).FontFeatures("tnum").Absolute().Top(0).Right(0).SingleLine()
						})
					}
					barBounds := chartBox.Bounds()
					hoverBar := -1
					if px, py, ok := chartBox.PointerPosition(); ok && barBounds.W > 0 && px >= 0 && py >= 0 && py <= 112 && len(buckets) > 0 {
						colW := barBounds.W / float32(len(buckets))
						idx := int(px / colW)
						if idx >= 0 && idx < len(buckets) {
							hoverBar = idx
						}
					}
					if hoverBar >= 0 {
						b := buckets[hoverBar]
						chartBox.Tooltip(fmt.Sprintf("%s\n%d 场会话读取 · 点击筛选", b.Label, b.Count))
					}
					chartBox.OnClick(func() {
						if hoverBar < 0 || hoverBar >= len(buckets) {
							return
						}
						b := buckets[hoverBar]
						if st.SelectedBucketFrom == b.From && st.SelectedBucketTo == b.To {
							st.SelectedBucketFrom, st.SelectedBucketTo, st.SelectedBucketLabel = "", "", ""
						} else {
							st.SelectedBucketFrom, st.SelectedBucketTo, st.SelectedBucketLabel = b.From, b.To, b.Label
						}
						a.loadDocReadSessions(st, p, false)
					})
					l2WaveStart := st.L2WaveStart
					reduceMotion := c.Preferences().ReduceMotion
					selFrom, selTo := st.SelectedBucketFrom, st.SelectedBucketTo
					chartBox.Draw(func(painter *ui.Painter, r ui.Rect) {
						if len(buckets) == 0 || r.W <= 0 {
							return
						}
						totalDur := time.Duration(len(buckets))*9*time.Millisecond + 420*time.Millisecond
						elapsed, waving := float64(0), false
						if !reduceMotion {
							elapsed, waving = kitui.HeatmapWaveElapsed(c, painter, l2WaveStart, totalDur)
						}
						topPad := float32(18)
						botY := r.Y + r.H - 4
						usableH := botY - (r.Y + topPad)
						// Top reference hairline
						painter.Fill(ui.Rect{X: r.X, Y: r.Y + topPad, W: r.W, H: 1}, tok.Border, 0)
						colW := r.W / float32(len(buckets))
						gap := float32(4)
						if colW < 10 {
							gap = 2
						}
						barW := max(2, colW-gap)
						hasFilter := selFrom != ""
						for i, b := range buckets {
							scale := float32(1)
							if waving {
								t := elapsed - float64(i)*0.009
								if t <= 0 {
									continue
								}
								scale = kitui.BouncyScale(t)
							}
							x := r.X + float32(i)*colW + gap/2
							if b.Count <= 0 {
								painter.Fill(ui.Rect{X: x, Y: botY - 2, W: barW, H: 2}, tok.Fill2, 1)
								continue
							}
							h := usableH
							if maxBar > 0 {
								h = max(4, usableH*float32(b.Count)/float32(maxBar))
							}
							h *= scale
							col := tok.Heat[3]
							isSel := hasFilter && b.From == selFrom && b.To == selTo
							if i == hoverBar || isSel {
								col = tok.Accent
							} else if hasFilter {
								col = tok.Heat[1]
							}
							painter.Fill(ui.Rect{X: x, Y: botY - h, W: barW, H: h}, col, 2)
						}
					})
					// Bar chart top max label & X-axis labels
					ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
						firstTick, midTick, lastTick := "", "", ""
						if len(buckets) > 0 {
							firstTick = buckets[0].From[5:]
							midTick = buckets[len(buckets)/2].From[5:]
							lastTick = "今天"
							if rangeDays == 90 {
								lastTick = "本周"
							}
						}
						ui.Text(c, firstTick).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).FontFeatures("tnum")
						ui.Spacer(c)
						ui.Text(c, midTick).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).FontFeatures("tnum")
						ui.Spacer(c)
						ui.Text(c, lastTick).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).FontFeatures("tnum")
					})

					// Sessions section header + date filter pill
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Padding(sp2, 0, 0, 0).Children(func() {
						ui.Text(c, "读取它的会话").Font(fontUI).FontSize(fsFootnote).FontWeight(600).TextColor(tok.Text1).SingleLine()
						ui.Text(c, fmt.Sprintf("%d 场", st.SessionsTotal)).Font(fontUI).FontSize(fsFootnote).FontWeight(400).TextColor(tok.Text3).FontFeatures("tnum").SingleLine()
						if st.SelectedBucketLabel != "" {
							pill := ui.ButtonBase(c.Key("doc-l2-filter-pill")).Role(ui.RoleButton).Label(st.SelectedBucketLabel + " ×").
								Cursor(ui.CursorPointer).Height(24).Padding(0, sp2).Radius(radiusSmall).BorderWidth(1).BorderColor(tok.Accent).Background(tok.AccentSofter).
								AlignItems(ui.Center).Shrink(0)
							pill.Children(func() {
								ui.Text(c, st.SelectedBucketLabel+" ×").Font(fontUI).FontSize(fsCaption).FontWeight(500).TextColor(tok.Accent).SingleLine()
							}).OnClick(func() {
								st.SelectedBucketFrom, st.SelectedBucketTo, st.SelectedBucketLabel = "", "", ""
								a.loadDocReadSessions(st, p, false)
							})
						}
						ui.Spacer(c)
					})

					if st.SessionsError != "" {
						ui.Text(c, st.SessionsError).Font(fontUI).FontSize(fsFootnote).TextColor(tok.Danger)
					} else if st.SessionsLoading && !st.SessionsLoaded {
						ui.Text(c, "正在加载会话列表…").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3)
					} else if len(st.Sessions) == 0 {
						ui.Text(c, "该日期范围内没有读取记录。").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3)
					} else {
						ui.Column(c).FillWidth().Children(func() {
							for _, sItem := range st.Sessions {
								sess := sItem
								title := orDefault(strings.TrimSpace(sess.Title), "未命名会话")
								meta := formatDocReadSessionMeta(sess)
								rowKey := "doc-l2-sess-" + sess.SessionID + "-" + sess.AgentID + "-" + sess.UserID
								row := ui.ButtonBase(c.Key(rowKey)).Role(ui.RoleButton).Label(title).
									Cursor(ui.CursorPointer).FillWidth().Height(54).Padding(sp2, sp2).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).
									AlignItems(ui.Center).Gap(sp3)
								row.Background(kitui.HoverColor(row, "doc-l2-sess-bg-"+rowKey, ui.Transparent, tok.Hover))
								row.Children(func() {
									agentLogo(c, agentLogoForKind(sess.Agent), 20).Shrink(0)
									ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
										ui.Text(c, title).Font(fontUI).FontSize(fsBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
										ui.Text(c, meta).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).SingleLine()
									})
									if sess.LastReadAt != "" {
										ui.Text(c, displayDate(sess.LastReadAt)).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).FontFeatures("tnum").SingleLine().Shrink(0)
									}
									if row.Hovered() {
										ui.Icon(c, kitui.IconChev).FontSize(12).TextColor(tok.Text3).Shrink(0)
									}
								}).OnClick(func() {
									a.openDocReadLevel3(st, p, sess)
								})
							}
						})
						if st.SessionsNextCursor != "" {
							ui.Row(c).FillWidth().Padding(sp2, 0).Children(func() {
								kitui.TextButton(c, &tok.Tokens, ternaryString(st.SessionsAppending, "正在加载…", "再显示 30 场"), func() {
									a.loadDocReadSessions(st, p, true)
								}).Disabled(st.SessionsAppending)
							})
						}
					}
				})
			})
		})
	})
}

func formatDocReadSessionMeta(sess api.ProjectDocReadSessionItem) string {
	agentName := settings.AgentLabel(strings.TrimSpace(sess.Agent))
	if agentName == "" {
		agentName = "Agent"
	}
	var turnDesc string
	if len(sess.ReadTurns) > 0 {
		parts := make([]string, 0, len(sess.ReadTurns))
		for _, n := range sess.ReadTurns {
			parts = append(parts, fmt.Sprintf("%d", n))
		}
		turnDesc = "第 " + strings.Join(parts, "、") + " 轮读取"
	} else if sess.ViaSubagent {
		turnDesc = "由子会话读取"
	} else {
		turnDesc = "已读取"
	}
	out := agentName + " · " + turnDesc
	if sess.IsSubagent {
		out += " · 子会话"
	}
	return out
}

func agentLogoForKind(kind string) *ui.SVG {
	return recentAgentIcon(Item{SourceAgentKind: kind, Session: &Session{AgentKind: kind}})
}

func ternaryString(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func (a *App) renderDocReadsL3(c *ui.Context, p Project, st *projectDocReadsState) {
	name, _ := docIdentityNameAndDir(st.SelectedPath)
	l3Pane := &st.L3Pane
	sessTitle := "会话详情"
	if l3Pane.Selected != nil {
		if t := projectDisplayTitle(*l3Pane.Selected); t != "" {
			sessTitle = t
		}
	} else if st.SelectedSession != nil && strings.TrimSpace(st.SelectedSession.Title) != "" {
		sessTitle = strings.TrimSpace(st.SelectedSession.Title)
	}
	ui.Column(c.Key("doc-reads-l3-"+p.ID)).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).Children(func() {
		// 36px Breadcrumb + "在原始记录中打开 ›"
		ui.Row(c).FillWidth().Height(listHeaderH).Shrink(0).Padding(0, sp6).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(ui.Center).Gap(sp2).Children(func() {
			kitui.GhostButton(c, &tok.Tokens, "‹ 文档读取", nil, func() {
				a.docReadsReturnToL1()
			})
			ui.Text(c, "/").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3).SingleLine()
			kitui.GhostButton(c, &tok.Tokens, name, nil, func() {
				resetDocReadsL3(st)
				st.Level = 2
				st.EnterRun++
			})
			ui.Text(c, "/").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3).SingleLine()
			ui.Text(c, sessTitle).Font(fontUI).FontSize(fsFootnote).FontWeight(500).TextColor(tok.Text1).SingleLine().Grow(1).MinWidth(0)
			if l3Pane.Selected != nil && l3Pane.SourcePage != nil {
				itemCopy := *l3Pane.Selected
				pageCopy := l3Pane.SourcePage
				var parentCopy *Item
				if l3Pane.SubagentParent != nil {
					pc := *l3Pane.SubagentParent
					parentCopy = &pc
				}
				parentPageCopy := l3Pane.SubagentParentPage
				highlightPath := st.SelectedPath
				kitui.TextButton(c, &tok.Tokens, "在原始记录中打开 ›", func() {
					a.navigateKind("知识", a.project, "原始记录")
					rawPane := a.state()
					cancelPaneRead(rawPane)
					rawPane.readRequest++
					rawPane.Reading = false
					rawPane.Selected = &itemCopy
					rawPane.SourcePage = pageCopy
					rawPane.SubagentParent = parentCopy
					rawPane.SubagentParentPage = parentPageCopy
					rawPane.HighlightReadPath = highlightPath
					rawPane.SessionTools = l3Pane.SessionTools
					rawPane.SessionSubagents = l3Pane.SessionSubagents
					rawPane.Error = ""
					if rawPane.Tools == nil {
						rawPane.Tools = map[string]bool{}
					}
					for k, v := range l3Pane.Tools {
						if v {
							rawPane.Tools[k] = true
						}
					}
					pinItem := itemCopy
					if parentCopy != nil {
						pinItem = *parentCopy
					}
					if !containsReadingItem(rawPane.Items, pinItem.Key()) {
						rawPane.Items = append([]Item{pinItem}, rawPane.Items...)
					}
					rawPane.RevealItem = "__highlight_read__"
				}).FontSize(fsCaption).Shrink(0)
			}
		})

		if st.L3Error != "" {
			ui.Column(c).FillWidth().Padding(sp6).Children(func() {
				ui.Text(c, st.L3Error).Font(fontUI).FontSize(fsFootnote).TextColor(tok.Danger)
			})
			return
		}
		if st.L3Loading || l3Pane.Selected == nil || l3Pane.SourcePage == nil {
			ui.Column(c).FillWidth().Padding(sp6).Children(func() {
				ui.Text(c, "正在加载会话原文…").Font(fontUI).FontSize(fsFootnote).TextColor(tok.Text3)
			})
			return
		}
		item := *l3Pane.Selected
		ui.Column(c).Grow(1).MinHeight(0).FillWidth().AlignItems(ui.Center).Padding(sp5, sp6, 0, sp6).Children(func() {
			ui.Column(c).Grow(1).MinHeight(0).FillWidth().MaxWidth(readerMaxW).Children(func() {
				a.subagentContext(c, l3Pane, item)
				// Session header meta + title + two summary rows + QA/Trace controls
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(sp2).Padding(0, 0, sp2, 0).Children(func() {
					agentLogo(c, recentAgentIcon(item), 18).Shrink(0)
					status := sessionSourceAgentDisplay(item)
					if p.Name != "" {
						status += " · " + p.Name
					}
					if item.Date != "" {
						status += " · " + displayDate(item.Date)
					}
					homeText(c, status, homeBody).SingleLine()
				})
				if title := projectDisplayTitle(item); title != "" {
					homeText(c, title, homeHeading).FontSize(fsTitle).LineHeight(1.35).Margin(0, 0, sp2, 0)
				}
				if l3Pane.Error != "" {
					homeText(c, "内容未刷新 · "+l3Pane.Error, homeMeta).Margin(0, 0, sp2, 0)
				}
				if !sessionHistoryMissing(item) || len(item.Subagents) > 0 {
					a.sessionHistoryControls(c, l3Pane, item)
				}
				if sessionHistoryMissing(item) && !l3Pane.SessionSubagents {
					ui.Column(c).FillWidth().Padding(sp4, 0, 0, 0).Gap(sp2).Children(func() {
						homeText(c, sessionHistoryUnavailable(item.Detail.HistoryMissingReason), homeBody)
					})
					return
				}
				scrollKey := item.Key()
				if l3Pane.SessionSubagents {
					scrollKey += "/subagents"
				} else if l3Pane.SessionTools {
					scrollKey += "/tools"
				}
				scroll := projectDetailScroll(l3Pane, scrollKey)
				a.checkSessionAutoLoad(l3Pane, item, scroll)
				rows := buildSessionDetailRows(a, l3Pane, item, true)
				a.renderDetailRowList(c, l3Pane, item, scrollKey, scroll, rows)
			})
		})
	})
}
