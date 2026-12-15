package settings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/core/wire"
	kitui "github.com/zwhu/memlane/kit/ui"
)

// ProjectHistoryImportState tracks explicit two-step historical transcript scan
// and daemon-managed asynchronous archive-only import state for one project in the Project「管理」tab.
type ProjectHistoryImportState struct {
	ProjectID     string
	DatasetID     string
	RequestSeq    uint64
	Scanning      bool
	Importing     bool
	ScanDone      bool
	StatusChecked bool
	Preview       *wire.HistoryImportProjectPreview
	ActiveRun     *wire.HistoryImportRunSummary
	LastRun       *wire.HistoryImportRunSummary
	LastImported  *wire.HistoryImportProjectResult
	Error         string

	LegacyWatermarks int
	LegacyChecked    bool
	LegacyChecking   bool
	LegacyRetryAfter time.Time
	Enriching        bool
	EnrichSeq        uint64
	EnrichDone       bool
	EnrichedSessions int
	EnrichError      string

	pollTimer    *time.Timer
	pollGen      uint64
	pollInFlight bool
}

func (st *ProjectHistoryImportState) stopPoll() {
	if st == nil {
		return
	}
	st.pollGen++
	if st.pollTimer != nil {
		st.pollTimer.Stop()
		st.pollTimer = nil
	}
	st.pollInFlight = false
}

func (a *Controller) projectHistoryImportState(p AccessProject) *ProjectHistoryImportState {
	if a.access.HistoryImports == nil {
		a.access.HistoryImports = make(map[string]*ProjectHistoryImportState)
	}
	st := a.access.HistoryImports[p.ID]
	if st == nil || st.DatasetID != p.Dataset {
		if st != nil {
			st.stopPoll()
		}
		st = &ProjectHistoryImportState{
			ProjectID: p.ID,
			DatasetID: p.Dataset,
		}
		a.access.HistoryImports[p.ID] = st
	}
	return st
}

func formatHistoryImportError(err error, fallback string) string {
	if err == nil {
		return ""
	}
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		if apiErr.IsConflict() {
			return "已有历史会话导入任务正在执行，请稍后再试。"
		}
		if apiErr.IsUnauthorized() || apiErr.IsForbidden() {
			return "本地管理连接凭据不可用，请检查服务状态后重试。"
		}
	}
	return readableFailure(err.Error(), fallback)
}

func (a *Controller) scanProjectHistoryImport(p AccessProject) {
	if p.ID == "" || p.Dataset == "" || p.IsProtected() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	st := a.projectHistoryImportState(p)
	if st.Scanning || st.Importing || st.Enriching {
		return
	}
	st.RequestSeq++
	seq, authEpoch, projectID, datasetID := st.RequestSeq, a.authEpoch(), p.ID, p.Dataset
	st.Scanning = true
	st.Error = ""

	var scanResp wire.HistoryImportScanResponse
	a.runControl(60*time.Second, control, func(ctx context.Context, apiCl *api.Client) error {
		var err error
		scanResp, err = apiCl.ScanHistoryImports(ctx, wire.HistoryImportScanRequest{ProjectID: projectID})
		return err
	}, func(err error) {
		cur := a.access.HistoryImports[projectID]
		if cur == nil || cur.DatasetID != datasetID || cur.RequestSeq != seq {
			return
		}
		cur.Scanning = false
		if a.authEpoch() != authEpoch {
			cur.ScanDone = false
			cur.Preview = nil
			return
		}
		if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
			delete(a.access.HistoryImports, projectID)
			return
		}
		if err != nil {
			errMsg := formatHistoryImportError(err, "扫描本机历史会话失败，请稍后重试。")
			cur.ScanDone = false
			cur.Preview = nil
			if IsControlAuthDenied(err) {
				a.invalidateReading("")
				if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
					return
				}
				cur = a.projectHistoryImportState(AccessProject{ID: projectID, Name: p.Name, Dataset: datasetID})
			}
			cur.Error = errMsg
			return
		}
		cur.Error = ""
		cur.ScanDone = true
		preview := wire.HistoryImportProjectPreview{
			ProjectID:   projectID,
			ProjectName: p.Name,
			DatasetID:   datasetID,
		}
		for _, item := range scanResp.MatchedProjects {
			if item.ProjectID == projectID {
				preview = item
				break
			}
		}
		cur.Preview = &preview
	})
}

func formatHistoryRunStatusError(run wire.HistoryImportRunSummary) string {
	switch strings.TrimSpace(run.Status) {
	case "failed":
		return "导入历史会话失败，源文件不可读或写入中断，请稍后重试。"
	case "aborted_unbind":
		return "当前项目已解除关联或状态变更，导入已中止。"
	case "cancelled", "interrupted":
		return "历史会话导入已中断，请稍后重试。"
	default:
		return ""
	}
}

func (a *Controller) runProjectHistoryImport(p AccessProject) {
	if p.ID == "" || p.Dataset == "" || p.IsProtected() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	st := a.projectHistoryImportState(p)
	if st.Scanning || st.Importing || st.Enriching {
		return
	}
	st.stopPoll()
	st.RequestSeq++
	seq, authEpoch, projectID, datasetID := st.RequestSeq, a.authEpoch(), p.ID, p.Dataset
	st.Importing = true
	st.StatusChecked = true
	st.ActiveRun = nil
	st.Error = ""

	var runResp wire.HistoryImportRunResponse
	a.runControl(30*time.Second, control, func(ctx context.Context, apiCl *api.Client) error {
		var err error
		runResp, err = apiCl.RunHistoryImport(ctx, wire.HistoryImportRunRequest{
			ProjectID: projectID,
			Async:     true,
			Trigger:   "desktop_ui",
		})
		return err
	}, func(err error) {
		cur := a.access.HistoryImports[projectID]
		if cur == nil || cur.DatasetID != datasetID || cur.RequestSeq != seq {
			return
		}
		if a.authEpoch() != authEpoch {
			cur.Importing = false
			cur.ActiveRun = nil
			cur.ScanDone = false
			cur.Preview = nil
			return
		}
		if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
			cur.stopPoll()
			delete(a.access.HistoryImports, projectID)
			return
		}
		if err != nil {
			cur.Importing = false
			cur.ActiveRun = nil
			errMsg := formatHistoryImportError(err, "导入历史会话失败，请稍后重试。")
			cur.ScanDone = false
			cur.Preview = nil
			if IsControlAuthDenied(err) {
				a.invalidateReading("")
				if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
					return
				}
				cur = a.projectHistoryImportState(AccessProject{ID: projectID, Name: p.Name, Dataset: datasetID})
			}
			cur.Error = errMsg
			return
		}
		runCopy := runResp.Run
		if runResp.Accepted || runCopy.Status == "running" {
			cur.Importing = true
			cur.ScanDone = false
			cur.Preview = nil
			cur.ActiveRun = &runCopy
			cur.Error = ""
			a.scheduleProjectHistoryImportPoll(projectID, datasetID, seq, 1500*time.Millisecond)
			return
		}
		cur.Importing = false
		cur.ActiveRun = nil
		var projRes *wire.HistoryImportProjectResult
		for i := range runResp.Projects {
			if runResp.Projects[i].ProjectID == projectID {
				matched := runResp.Projects[i]
				projRes = &matched
				break
			}
		}
		runErrMsg := formatHistoryRunStatusError(runCopy)
		if a.host.InvalidateDataset != nil && datasetID != "" && (runCopy.ImportedQACount > 0 || runCopy.ImportedTraceCount > 0 || runErrMsg == "") {
			a.host.InvalidateDataset(datasetID)
		}
		cur = a.projectHistoryImportState(AccessProject{ID: projectID, Name: p.Name, Dataset: datasetID})
		cur.StatusChecked = true
		cur.ScanDone = false
		cur.Preview = nil
		cur.LastRun = &runCopy
		cur.LastImported = projRes
		cur.Error = runErrMsg
		a.RefreshProjectDirectory()
	})
}

func (a *Controller) syncProjectHistoryImportStatusOnce(p AccessProject) {
	if p.ID == "" || p.Dataset == "" || p.IsProtected() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	st := a.projectHistoryImportState(p)
	if st.StatusChecked || st.Scanning || st.Importing {
		return
	}
	st.StatusChecked = true
	seq, authEpoch, projectID, datasetID := st.RequestSeq, a.authEpoch(), p.ID, p.Dataset

	var status wire.HistoryImportStatusResponse
	a.runControl(10*time.Second, control, func(ctx context.Context, apiCl *api.Client) error {
		var err error
		status, err = apiCl.GetHistoryImportStatus(ctx, projectID)
		return err
	}, func(err error) {
		cur := a.access.HistoryImports[projectID]
		if cur == nil || cur.DatasetID != datasetID || cur.RequestSeq != seq || a.authEpoch() != authEpoch {
			return
		}
		if err != nil || cur.Scanning || cur.Importing {
			return
		}
		if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
			cur.stopPoll()
			delete(a.access.HistoryImports, projectID)
			return
		}
		if status.Running && status.ActiveRun != nil {
			activeCopy := *status.ActiveRun
			cur.Importing = true
			cur.ActiveRun = &activeCopy
			cur.Error = ""
			a.scheduleProjectHistoryImportPoll(projectID, datasetID, seq, 1500*time.Millisecond)
		}
	})
}

func (a *Controller) scheduleProjectHistoryImportPoll(projectID, datasetID string, seq uint64, delay time.Duration) {
	cur := a.access.HistoryImports[projectID]
	if cur == nil || cur.DatasetID != datasetID || cur.RequestSeq != seq || !cur.Importing || !a.canDispatch() || a.windowIsHidden() {
		return
	}
	if delay < 1500*time.Millisecond {
		delay = 1500 * time.Millisecond
	}
	if cur.pollTimer != nil {
		cur.pollTimer.Stop()
		cur.pollTimer = nil
	}
	cur.pollGen++
	gen := cur.pollGen
	cur.pollTimer = time.AfterFunc(delay, func() {
		if !a.canDispatch() {
			return
		}
		a.dispatch(func() {
			st := a.access.HistoryImports[projectID]
			if st == nil || st.DatasetID != datasetID || st.RequestSeq != seq || st.pollGen != gen {
				return
			}
			st.pollTimer = nil
			a.pollProjectHistoryImportStatus(projectID, datasetID, seq, gen)
		})
	})
}

func (a *Controller) pollProjectHistoryImportStatus(projectID, datasetID string, seq, gen uint64) {
	cur := a.access.HistoryImports[projectID]
	if cur == nil || cur.DatasetID != datasetID || cur.RequestSeq != seq || cur.pollGen != gen || !cur.Importing || cur.pollInFlight || a.windowIsHidden() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	authEpoch := a.authEpoch()
	cur.pollInFlight = true
	var status wire.HistoryImportStatusResponse
	a.runControl(10*time.Second, control, func(ctx context.Context, apiCl *api.Client) error {
		var err error
		status, err = apiCl.GetHistoryImportStatus(ctx, projectID)
		return err
	}, func(err error) {
		st := a.access.HistoryImports[projectID]
		if st == nil || st.DatasetID != datasetID || st.RequestSeq != seq || st.pollGen != gen {
			return
		}
		st.pollInFlight = false
		if a.authEpoch() != authEpoch {
			st.Importing = false
			st.ActiveRun = nil
			return
		}
		if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
			st.stopPoll()
			delete(a.access.HistoryImports, projectID)
			return
		}
		if !st.Importing {
			return
		}
		if err != nil {
			if !a.windowIsHidden() {
				a.scheduleProjectHistoryImportPoll(projectID, datasetID, seq, 2*time.Second)
			}
			return
		}
		if status.Running && status.ActiveRun != nil {
			activeCopy := *status.ActiveRun
			st.ActiveRun = &activeCopy
			if !a.windowIsHidden() {
				a.scheduleProjectHistoryImportPoll(projectID, datasetID, seq, 1500*time.Millisecond)
			}
			return
		}

		// Daemon background import finished.
		prevRunID := ""
		if st.ActiveRun != nil {
			prevRunID = st.ActiveRun.RunID
		}
		st.stopPoll()
		var finished *wire.HistoryImportRunSummary
		for i := range status.LatestRuns {
			if prevRunID != "" && status.LatestRuns[i].RunID == prevRunID {
				r := status.LatestRuns[i]
				finished = &r
				break
			}
		}
		if finished == nil && prevRunID == "" && len(status.LatestRuns) > 0 {
			r := status.LatestRuns[0]
			finished = &r
		}
		var (
			projRes   *wire.HistoryImportProjectResult
			runErrMsg string
		)
		if finished != nil {
			runErrMsg = formatHistoryRunStatusError(*finished)
			for i := range finished.Projects {
				if finished.Projects[i].ProjectID == projectID {
					matched := finished.Projects[i]
					projRes = &matched
					break
				}
			}
			if projRes == nil && finished.ProjectID != projectID {
				projRes = &wire.HistoryImportProjectResult{
					ProjectID: projectID,
					DatasetID: datasetID,
				}
			}
		}
		// InvalidateDataset triggers ClearProjectQueues(datasetID) which prunes HistoryImports[projectID].
		// Always invalidate first, then re-hydrate HistoryImports[projectID] with the final receipt.
		if a.host.InvalidateDataset != nil && datasetID != "" {
			a.host.InvalidateDataset(datasetID)
		}
		st = a.projectHistoryImportState(AccessProject{ID: projectID, Dataset: datasetID})
		st.StatusChecked = true
		st.Importing = false
		st.ActiveRun = nil
		st.ScanDone = false
		st.Preview = nil
		st.LastRun = finished
		st.LastImported = projRes
		st.Error = runErrMsg
		a.RefreshProjectDirectory()
	})
}

func formatHistoryPreviewSummary(preview wire.HistoryImportProjectPreview) string {
	totalSessions := preview.NewSessions + preview.UpdatedSessions
	if preview.NewQACount <= 0 && preview.NewTraceCount <= 0 {
		return "未发现可导入的新增历史问答（已是最新）"
	}
	var parts []string
	switch {
	case preview.NewSessions > 0 && preview.UpdatedSessions > 0:
		parts = append(parts, fmt.Sprintf("发现 %d 个会话（新增 %d · 增量 %d）", totalSessions, preview.NewSessions, preview.UpdatedSessions))
	case preview.UpdatedSessions > 0:
		parts = append(parts, fmt.Sprintf("发现 %d 个会话有增量记录", preview.UpdatedSessions))
	default:
		parts = append(parts, fmt.Sprintf("发现 %d 个可导入会话", max(1, totalSessions)))
	}
	parts = append(parts, fmt.Sprintf("共 %d 条问答", preview.NewQACount))
	if preview.NewTraceCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 条工具轨迹", preview.NewTraceCount))
	}
	return strings.Join(parts, "，")
}

func formatHistoryCompletedSummary(run wire.HistoryImportRunSummary, proj *wire.HistoryImportProjectResult, tok *kitui.Tokens) (string, ui.Color) {
	sessions := run.SessionsTouched
	qas := run.ImportedQACount
	traces := run.ImportedTraceCount
	if proj != nil {
		sessions = proj.SessionsTouched
		qas = proj.ImportedQACount
		traces = proj.ImportedTraceCount
	}
	switch strings.TrimSpace(run.Status) {
	case "failed", "aborted_unbind", "cancelled", "interrupted":
		if qas <= 0 && traces <= 0 {
			return "", tok.Text3
		}
		if traces > 0 {
			return fmt.Sprintf("中断前已归档 %d 个会话 · %d 条问答 · %d 条工具轨迹", max(1, sessions), qas, traces), tok.Warning
		}
		return fmt.Sprintf("中断前已归档 %d 个会话 · %d 条问答", max(1, sessions), qas), tok.Warning
	case "partial_failed":
		skipped := run.FailedSourceCount + run.MalformedCount
		if skipped <= 0 {
			skipped = max(1, run.FilteredCount)
		}
		if qas <= 0 && traces <= 0 {
			return fmt.Sprintf("已完成核对，跳过 %d 项异常源或隐私拦截记录", skipped), tok.Warning
		}
		if traces > 0 {
			return fmt.Sprintf("已归档 %d 个会话 · %d 条问答 · %d 条工具轨迹（跳过 %d 项异常或拦截记录）", max(1, sessions), qas, traces, skipped), tok.Warning
		}
		return fmt.Sprintf("已归档 %d 个会话 · %d 条问答（跳过 %d 项异常或拦截记录）", max(1, sessions), qas, skipped), tok.Warning
	default:
		if qas <= 0 && traces <= 0 {
			return "已完成核对，当前项目没有新增历史记录需要归档", tok.Text3
		}
		if traces > 0 {
			return fmt.Sprintf("已归档 %d 个会话 · %d 条问答 · %d 条工具轨迹", max(1, sessions), qas, traces), tok.OK
		}
		return fmt.Sprintf("已归档 %d 个会话 · %d 条问答", max(1, sessions), qas), tok.OK
	}
}

func (a *Controller) checkLegacyDocReadsOnce(p AccessProject) {
	if p.ID == "" || p.Dataset == "" || p.IsProtected() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	st := a.projectHistoryImportState(p)
	if st.LegacyChecked || st.LegacyChecking || (!st.LegacyRetryAfter.IsZero() && time.Now().Before(st.LegacyRetryAfter)) {
		return
	}
	st.LegacyChecking = true
	seq, authEpoch, projectID, datasetID := st.RequestSeq, a.authEpoch(), p.ID, p.Dataset
	_, tzOffSec := time.Now().Zone()
	tzOffsetMin := tzOffSec / 60
	var resp api.ProjectDocReadsResponse
	a.runControl(15*time.Second, control, func(ctx context.Context, apiCl *api.Client) error {
		var err error
		resp, err = apiCl.ProjectDocReads(ctx, projectID, tzOffsetMin)
		return err
	}, func(err error) {
		cur := a.access.HistoryImports[projectID]
		if cur == nil || cur.DatasetID != datasetID || cur.RequestSeq != seq {
			return
		}
		cur.LegacyChecking = false
		if a.authEpoch() != authEpoch {
			return
		}
		if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
			cur.stopPoll()
			delete(a.access.HistoryImports, projectID)
			return
		}
		if err != nil {
			var apiErr *api.APIError
			if errors.As(err, &apiErr) && apiErr.Status == 404 {
				cur.LegacyChecked = true
				return
			}
			cur.LegacyRetryAfter = time.Now().Add(10 * time.Second)
			if IsControlAuthDenied(err) {
				a.invalidateReading("")
			}
			return
		}
		cur.LegacyChecked = true
		cur.LegacyRetryAfter = time.Time{}
		cur.LegacyWatermarks = resp.LegacyWatermarksWithoutReadPaths
	})
}

func (a *Controller) runEnrichReadPaths(p AccessProject) {
	if p.ID == "" || p.Dataset == "" || p.IsProtected() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	st := a.projectHistoryImportState(p)
	if a.access.Busy || st.Scanning || st.Importing || st.Enriching {
		return
	}
	st.EnrichSeq++
	seq, authEpoch, projectID, datasetID := st.EnrichSeq, a.authEpoch(), p.ID, p.Dataset
	st.Enriching = true
	st.EnrichDone = false
	st.EnrichError = ""

	_, tzOffSec := time.Now().Zone()
	tzOffsetMin := tzOffSec / 60
	var (
		runResp         wire.HistoryImportRunResponse
		recheckResp     api.ProjectDocReadsResponse
		recheckDone     bool
	)
	a.runControl(120*time.Second, control, func(ctx context.Context, apiCl *api.Client) error {
		var err error
		runResp, err = apiCl.RunHistoryImport(ctx, wire.HistoryImportRunRequest{
			ProjectID:       projectID,
			EnrichReadPaths: true,
			Async:           false,
			Trigger:         "desktop_ui",
		})
		if err != nil || formatHistoryRunStatusError(runResp.Run) != "" {
			return err
		}
		if dr, drErr := apiCl.ProjectDocReads(ctx, projectID, tzOffsetMin); drErr == nil {
			recheckResp = dr
			recheckDone = true
		}
		return nil
	}, func(err error) {
		cur := a.access.HistoryImports[projectID]
		if cur == nil || cur.DatasetID != datasetID || cur.EnrichSeq != seq {
			return
		}
		cur.Enriching = false
		if a.authEpoch() != authEpoch {
			return
		}
		if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
			cur.stopPoll()
			delete(a.access.HistoryImports, projectID)
			return
		}
		if err != nil {
			errMsg := formatHistoryImportError(err, "补齐历史会话的文件读取失败，请稍后重试。")
			if IsControlAuthDenied(err) {
				a.invalidateReading("")
				if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
					return
				}
				cur = a.projectHistoryImportState(AccessProject{ID: projectID, Name: p.Name, Dataset: datasetID})
			}
			cur.EnrichError = errMsg
			return
		}
		if runErr := formatHistoryRunStatusError(runResp.Run); runErr != "" {
			cur.EnrichError = runErr
			return
		}
		enriched := runResp.Run.EnrichedSessions
		for _, pr := range runResp.Projects {
			if pr.ProjectID == projectID {
				enriched = pr.EnrichedSessions
				break
			}
		}
		remaining := cur.LegacyWatermarks
		if recheckDone {
			remaining = recheckResp.LegacyWatermarksWithoutReadPaths
		}
		if a.host.InvalidateDataset != nil && datasetID != "" {
			a.host.InvalidateDataset(datasetID)
		}
		cur = a.projectHistoryImportState(AccessProject{ID: projectID, Name: p.Name, Dataset: datasetID})
		cur.LegacyChecked = recheckDone
		cur.LegacyWatermarks = remaining
		cur.EnrichedSessions = enriched
		if enriched == 0 && remaining > 0 {
			cur.EnrichDone = false
			cur.EnrichError = fmt.Sprintf("未找到本机原始转录文件，仍有 %d 场历史会话无法补齐。", remaining)
			return
		}
		cur.EnrichDone = enriched > 0 || remaining == 0
		cur.EnrichError = ""
	})
}

func (a *Controller) projectHistoryImportSection(c *ui.Context, p AccessProject) {
	tok := a.tokens()
	st := a.projectHistoryImportState(p)
	_, hasControl := a.accessClient()
	if hasControl && !st.StatusChecked && !st.Scanning && !st.Importing && !a.windowIsHidden() {
		a.syncProjectHistoryImportStatusOnce(p)
	}
	if hasControl && !st.LegacyChecked && !st.LegacyChecking && !a.windowIsHidden() {
		a.checkLegacyDocReadsOnce(p)
	}
	if st.Importing && st.pollTimer == nil && !st.pollInFlight && !a.windowIsHidden() {
		a.scheduleProjectHistoryImportPoll(st.ProjectID, st.DatasetID, st.RequestSeq, 1500*time.Millisecond)
	}

	var statusText string
	statusColor := tok.Text3
	switch {
	case st.Scanning:
		statusText = "正在扫描本机历史会话…"
	case st.Importing:
		if st.ActiveRun != nil {
			statusText = fmt.Sprintf("正在后台归档：已处理 %d 个会话 · %d 条问答（会话较多时约需几分钟，关掉窗口也会继续）…",
				st.ActiveRun.SessionsTouched, st.ActiveRun.ImportedQACount)
		} else {
			statusText = "正在后台归档会话原文并建立全文索引（会话较多时约需几分钟，关掉窗口也会继续）…"
		}
		statusColor = tok.Accent
	case st.ScanDone && st.Preview != nil:
		statusText = formatHistoryPreviewSummary(*st.Preview)
		if st.Preview.NewQACount > 0 || st.Preview.NewTraceCount > 0 {
			statusColor = tok.Text2
		}
	case st.LastRun != nil:
		statusText, statusColor = formatHistoryCompletedSummary(*st.LastRun, st.LastImported, tok)
	}

	var descExtra func()
	if statusText != "" {
		descExtra = func() {
			kitui.Text(c, tok, statusText, kitui.RoleMeta).FontFeatures("tnum").TextColor(statusColor)
		}
	}

	hasImportable := st.ScanDone && st.Preview != nil && (st.Preview.NewQACount > 0 || st.Preview.NewTraceCount > 0)

	kitui.Group(c, tok, "历史对话导入", "", nil, func() {
		kitui.Row(c, tok, kitui.RowOptions{
			Key:       "project-history-import-row-" + p.ID,
			Title:     "从本机 Agent 导入历史记录",
			Desc:      "仅归档至本项目原始记录并支持全文搜索，不触发模型提炼",
			DescExtra: descExtra,
			Error:     st.Error,
			Control: func() {
				switch {
				case st.Scanning:
					kitui.SmallButton(c, tok, "扫描中…", nil, nil).Disabled(true)
				case st.Importing:
					kitui.SmallPrimaryButton(c, tok, "导入中…", nil).Disabled(true)
				case hasImportable:
					ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
						kitui.SmallButton(c, tok, "重新扫描", nil, func() {
							a.scanProjectHistoryImport(p)
						}).Disabled(!hasControl || a.access.Busy || st.Enriching)
						kitui.SmallPrimaryButton(c, tok, "导入归档", func() {
							a.runProjectHistoryImport(p)
						}).Disabled(!hasControl || a.access.Busy || st.Enriching)
					})
				case st.ScanDone || st.LastRun != nil:
					kitui.SmallButton(c, tok, "重新扫描", kitui.IconRefresh, func() {
						a.scanProjectHistoryImport(p)
					}).Disabled(!hasControl || a.access.Busy || st.Enriching)
				default:
					kitui.SmallButton(c, tok, "扫描本机记录", kitui.IconRefresh, func() {
						a.scanProjectHistoryImport(p)
					}).Disabled(!hasControl || a.access.Busy || st.Enriching)
				}
			},
		})
		if st.LegacyWatermarks > 0 || st.Enriching || st.EnrichDone {
			enrichDesc := fmt.Sprintf("%d 场早前导入的会话还没有读取记录，补齐后计入「文档读取」。", st.LegacyWatermarks)
			if st.EnrichDone {
				if st.LegacyWatermarks > 0 {
					enrichDesc = fmt.Sprintf("已补齐 %d 场历史会话并计入「文档读取」，另有 %d 场未找到本机原始转录文件。", st.EnrichedSessions, st.LegacyWatermarks)
				} else {
					enrichDesc = "已完成早前导入会话的文件读取记录补齐，并计入「文档读取」。"
				}
			}
			kitui.Row(c, tok, kitui.RowOptions{
				Key:   "project-history-enrich-read-paths-row-" + p.ID,
				Title: "补齐历史会话的文件读取",
				Desc:  enrichDesc,
				Error: st.EnrichError,
				Control: func() {
					switch {
					case st.Enriching:
						kitui.SmallPrimaryButton(c, tok, "正在补齐…", nil).Disabled(true)
					case st.EnrichDone:
						ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Shrink(0).Children(func() {
							ui.Box(c).Size(7, 7).Radius(4).Background(tok.OK).Shrink(0)
							ui.Text(c, fmt.Sprintf("已补齐 %d 场", st.EnrichedSessions)).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.OK).FontFeatures("tnum").SingleLine()
						})
					default:
						kitui.SmallButton(c, tok, "开始补齐", nil, func() {
							a.runEnrichReadPaths(p)
						}).Disabled(!hasControl || a.access.Busy || st.Scanning || st.Importing)
					}
				},
			})
		}
	})
}
