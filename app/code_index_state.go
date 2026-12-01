package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/settings"
)

var (
	errOfficialCodeActive   = errors.New("official code index already active")
	errCodeIndexUnsupported = errors.New("当前引擎暂不支持静态代码索引")
)

type codeActivityState struct {
	Active                                          bool
	Status, Run                                     string
	LatestCreatedAt, LatestStartedAt, LatestEndedAt string
}

func (c Client) codeActivity(ctx context.Context, p Project) (codeActivityState, error) {
	state := codeActivityState{}
	control, ok := c.controlClient()
	if !ok {
		return state, fmt.Errorf("本地网关尚未配置")
	}
	if p.ID == "" {
		return state, fmt.Errorf("项目身份缺失，无法读取代码索引状态")
	}
	res, err := control.projectCodeActivityV2(ctx, p.ID)
	if err == nil {
		if p.CodeDataset != "" && res.CodeDatasetID != "" && res.CodeDatasetID != p.CodeDataset {
			return state, fmt.Errorf("官方索引运行归属不匹配")
		}
		return codeActivityState{
			Active:          res.Active,
			Status:          res.Status,
			Run:             res.RunID,
			LatestCreatedAt: res.LatestCreatedAt,
			LatestStartedAt: res.LatestStartedAt,
			LatestEndedAt:   res.LatestEndedAt,
		}, nil
	}
	if settings.IsControlAuthDenied(err) {
		return state, err
	}
	if settings.IsControlErrorCode(err, http.StatusConflict, "code_dataset_not_configured") ||
		settings.IsControlErrorCode(err, http.StatusNotFound, "code_dataset_not_found") {
		return state, err
	}
	return state, err
}

func formatCodeActivityTimestamp(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		parsed, err := time.Parse(layout, trimmed)
		if err != nil {
			continue
		}
		if !strings.ContainsAny(trimmed, "Zz+") && !strings.HasSuffix(trimmed, ":00") {
			parsed = time.Date(parsed.Year(), parsed.Month(), parsed.Day(), parsed.Hour(), parsed.Minute(), parsed.Second(), parsed.Nanosecond(), time.UTC)
		}
		return parsed.In(time.Local).Format("2006-01-02 15:04")
	}
	return ""
}

func formatCodeActivityStatus(state codeActivityState) string {
	rawTime := state.LatestEndedAt
	if rawTime == "" {
		rawTime = state.LatestStartedAt
	}
	if rawTime == "" {
		rawTime = state.LatestCreatedAt
	}
	ts := formatCodeActivityTimestamp(rawTime)
	normalized := strings.ToUpper(strings.TrimSpace(state.Status))
	switch {
	case state.Active || strings.Contains(normalized, "STARTED") || strings.Contains(normalized, "RUNNING") || strings.Contains(normalized, "PENDING") || strings.Contains(normalized, "QUEUED"):
		if ts != "" {
			return "代码图谱正在更新中（开始于 " + ts + "）· 完成后将自动刷新"
		}
		return "代码图谱正在更新中… 完成后将自动刷新"
	case normalized == "":
		return "尚未生成代码图谱 · 点击右上角「更新代码图谱」手动构建"
	case strings.Contains(normalized, "COMPLETED") || strings.Contains(normalized, "SUCCEEDED"):
		if ts != "" {
			return "代码图谱已就绪 · 最近更新：" + ts + " · 代码变更后需手动点击「更新代码图谱」刷新"
		}
		return "代码图谱已就绪 · 代码变更后需手动点击「更新代码图谱」刷新"
	case strings.Contains(normalized, "ERROR") || strings.Contains(normalized, "FAIL"):
		if ts != "" {
			return "上次代码图谱更新失败（" + ts + "）· 可点击右上角「更新代码图谱」重试"
		}
		return "上次代码图谱更新失败 · 可点击右上角「更新代码图谱」重试"
	default:
		if ts != "" {
			return "代码图谱状态：" + strings.TrimSpace(state.Status) + " · 最近更新：" + ts + " · 需手动点击「更新代码图谱」刷新"
		}
		return "代码图谱状态：" + strings.TrimSpace(state.Status) + " · 需手动点击「更新代码图谱」刷新"
	}
}

func (a *App) restoreCodeState() {
	if !a.codeSearchSupported() {
		return
	}
	var targets []Project
	if cur, ok := a.current(); ok && cur.CodeEnabled && cur.CodeDataset != "" {
		targets = []Project{cur}
	} else {
		for _, p := range a.Config.Projects {
			if p.CodeEnabled && p.CodeDataset != "" {
				targets = append(targets, p)
			}
		}
	}
	if len(targets) == 0 {
		return
	}
	client := a.Client
	go func() {
		for _, p := range targets {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			state, err := client.codeActivity(ctx, p)
			cancel()
			a.Update(func() {
				if a.graphController.CodeBusy {
					return
				}
				if cur, ok := a.current(); ok && cur.ID != "" && cur.ID != p.ID && cur.CodeEnabled {
					return
				}
				if err != nil {
					if errors.Is(err, errCodeIndexUnsupported) {
						a.graphController.CodeUnknown = false
						a.graphController.CodeStatus = errCodeIndexUnsupported.Error()
						return
					}
					a.graphController.CodeUnknown = true
					a.graphController.CodeStatus = "代码图谱状态读取失败（未发起新扫描）：" + err.Error()
					return
				}
				a.graphController.CodeRemoteActive = state.Active
				a.graphController.CodeUnknown = false
				a.graphController.CodeStatus = formatCodeActivityStatus(state)
			})
		}
	}()
}
