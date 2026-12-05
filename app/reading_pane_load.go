package app

import (
	"context"
	"fmt"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
)

func (a *App) load(s *pane) {
	update := a.Update
	if update == nil {
		return
	}
	a.syncReadingIdentity()
	if a.page == "知识" && a.kind == "知识" && s.Knowledge.Initialized && s.HomeAnchor == nil && s.Query == "" {
		a.loadKnowledgeFeed(s)
		return
	}
	if s.HomeAnchor != nil && len(s.History) == 0 {
		if a.page == "通用知识" && s.HomeCategory != a.commonCategoryFilter() {
			s.HomeAnchor = nil
		}
	}
	if s.HomeAnchor != nil && len(s.History) == 0 {
		if s.Offset == s.HomeOffset && (s.Selected == nil || s.Selected.Key() == s.HomeAnchor.Key()) {
			a.locateOverviewItem(s, *s.HomeAnchor)
			return
		}
		s.HomeAnchor = nil
	}
	a.cancelTitles(s)
	ctx, cancel, request, epoch, authEpoch := a.beginPaneLoad(s, 45*time.Second)
	refreshing := s.Loaded
	s.Loading, s.Error = true, ""
	p, ok := a.current()
	page, kind, offset, q := a.page, a.kind, s.Offset, s.Query
	rawFeed := page == "知识" && isRawRecordKind(kind) && q == ""
	category, commonPageIdx := a.commonCategoryFilter(), s.CommonPageIndex
	var commonOpts api.KnowledgePageOptions
	if commonPageIdx >= 0 && commonPageIdx < len(s.CommonNav) {
		commonOpts = s.CommonNav[commonPageIdx]
	} else if commonPageIdx > 0 && commonPageIdx < len(s.CommonCursors) {
		commonOpts = api.KnowledgePageOptions{Cursor: s.CommonCursors[commonPageIdx]}
	}
	commonOpts.RecallAgentID, commonOpts.RecallEventID = s.Knowledge.RecallAgentID, s.Knowledge.RecallEventID
	recallStartedAt := a.overviewState.V2RecallStartedAt
	filter := "原始材料"
	if kind == "知识" {
		filter = "知识"
	}
	client := a.Client
	control, hasControl := a.accessClient()
	go func() {
		defer cancel()
		var rows []Item
		var rawCacheReady, usedV2Raw, usedV2Common, v2CommonHasPrev, v2CommonCursorReset, more bool
		var v2RawNextCursor, v2CommonNextCursor, v2CommonPrevCursor string
		var v2CommonTotal int
		var err error
		switch {
		case q != "":
			rows, err = client.search(ctx, []Project{p}, q, filter)
			if page == "通用知识" {
				filtered := []Item{}
				for _, row := range rows {
					if row.CommonCategory != "" && (category == "" || row.CommonCategory == category) {
						filtered = append(filtered, row)
					}
				}
				rows = filtered
			}
		case !ok:
			rows = []Item{}
		case p.Dataset == "":
			err = fmt.Errorf("项目正在登记，内容归属尚未确认")
		case page == "通用知识":
			if !hasControl {
				err = fmt.Errorf("控制面服务不可用，无法加载通用知识")
				break
			}
			usedV2Common = true
			v2Resp, v2Err := control.commonPage(ctx, p.Dataset, category, 30, commonOpts)
			if v2Err != nil && isControlInvalidCursor(v2Err) && (commonOpts.Cursor != "" || commonOpts.AnchorDocID != "") {
				v2CommonCursorReset = true
				v2Resp, v2Err = control.commonPage(ctx, p.Dataset, category, 30, api.KnowledgePageOptions{
					RecallAgentID: commonOpts.RecallAgentID, RecallEventID: commonOpts.RecallEventID,
				})
			}
			if v2Err == nil {
				v2CommonNextCursor, v2CommonPrevCursor, v2CommonHasPrev, v2CommonTotal, more = v2Resp.NextCursor, v2Resp.PrevCursor, v2Resp.HasPrev, v2Resp.TotalFiltered, v2Resp.HasMore
				rows = mapKnowledgePage(v2Resp.Items, recallStartedAt)
			} else {
				err = v2Err
			}
		case page == "知识" && isRawRecordKind(kind):
			if !hasControl {
				err = fmt.Errorf("控制面服务不可用，无法加载原始记录")
				break
			}
			usedV2Raw = true
			if resp, readErr := control.rawPage(ctx, p.ID, kind, ""); readErr != nil {
				err = readErr
			} else {
				rows, err = rawRecordsToItems(p.Dataset, resp)
				more, rawCacheReady, v2RawNextCursor = resp.HasMore, true, resp.NextCursor
			}
		case kind == "会话":
			rows, more, err = client.sessions(ctx, p, offset)
		default:
			rows, more, err = client.documents(ctx, p, offset, kind == "文档")
		}
		update(func() {
			if a.epoch != epoch || a.authEpoch != authEpoch || s.request != request {
				return
			}
			s.Loading = false
			if err != nil {
				s.Error = settings.ControlUserError(err)
				if readingUnavailable(err) {
					a.InvalidateReading(p.Dataset)
				} else if recall := s.RawRecall; recall != nil && !recall.UnavailableOnly && sessionMatchesRawRecall(recall, s.Selected) {
					if s.Reading && s.readCancel != nil {
						cancelPaneRead(s)
						s.readRequest++
						s.Reading = false
					}
					withdrawRawRecallBody(s)
				}
				return
			}
			if a.searchPane == s && a.searchAnchor != nil && !containsReadingItem(rows, a.searchAnchor.Key()) {
				rows = append([]Item{*a.searchAnchor}, rows...)
			}
			if s.SourceReturn != nil && sourceSession(s) && !containsReadingItem(rows, s.Selected.Key()) {
				rows = append([]Item{*s.Selected}, rows...)
			}
			var recalledSession *Item
			recall := s.RawRecall
			initialRecallLoad := recall != nil && request == recall.InitialListRequest
			if recall != nil && !recall.UnavailableOnly &&
				(sessionMatchesRawRecall(recall, s.Selected) || (s.Selected == nil && recall.SessionID != "")) {
				for i := range rows {
					if sessionMatchesRawRecall(recall, &rows[i]) && (s.Selected == nil || matchesSessionItem(*s.Selected, rows[i])) {
						recalledSession = &rows[i]
						if initialRecallLoad {
							s.RevealItem = rows[i].Key()
						}
						break
					}
				}
				if recalledSession == nil {
					target := rawRecallSessionItem(recall)
					if s.Selected != nil {
						target = *s.Selected
						if initialRecallLoad {
							target.Body, target.Detail = "", nil
						} else {
							clearUnavailableItem(&target)
							target.Title = "会话"
						}
					}
					recalledSession = &target
					if initialRecallLoad {
						rows = append([]Item{target}, rows...)
						recalledSession = &rows[0]
					}
				}
			}
			if refreshing && !rawCacheReady && !usedV2Common {
				preserveResolvedReadingTitles(rows, s.Items)
			}
			a.withdrawChangedReadingBody(s, rows)
			s.Items = rows
			if page == "通用知识" {
				s.CommonV2Mode = usedV2Common
				if usedV2Common {
					if v2CommonCursorReset || len(s.CommonNav) == 0 {
						s.CommonNav, s.CommonCursors, s.CommonPageIndex, s.Offset = []api.KnowledgePageOptions{{}}, []string{""}, 0, 0
					}
					s.CommonNextCursor, s.CommonPrevCursor, s.CommonHasPrev, s.CommonTotalFiltered = v2CommonNextCursor, v2CommonPrevCursor, v2CommonHasPrev, v2CommonTotal
				} else {
					resetCommonPagination(s)
					s.CommonTotalFiltered = 0
				}
			}
			if rawFeed {
				s.RawV2Mode, s.RawNextCursor, s.RawAppending, s.RawCatalog, s.Offset = usedV2Raw, v2RawNextCursor, false, nil, 0
				if !refreshing && len(rows) > 0 && a.page == "知识" && a.kind == kind {
					a.motionRuns.rawPage++
					a.motionRuns.rawList++
				}
			}
			s.More, s.Loaded = more, true
			if !usedV2Common {
				a.startTitles(s)
			}
			if len(s.History) > 0 {
				return
			}
			if recalledSession != nil {
				if !initialRecallLoad {
					s.Selected = nil
					a.selectReadingItem(s, rawRecallReadTarget(recall, *recalledSession), false)
				}
				return
			}
			if s.Selected != nil {
				targetKey := s.Selected.Key()
				if s.SubagentParent != nil {
					targetKey = s.SubagentParent.Key()
				}
				for _, i := range rows {
					if i.Key() == targetKey {
						if refreshing && s.SubagentParent == nil && (!s.Selected.BodyLoaded || s.Selected.Session != nil) {
							a.selectReadingItem(s, i, false)
						}
						return
					}
				}
				if q == "" && (!refreshing || !s.Selected.BodyLoaded) {
					s.Selected, s.SubagentParent, s.SubagentParentPage, s.SessionSubagents = nil, nil, nil, false
					s.Error = "选中内容已不在当前官方页面，请重新选择"
				}
			} else if rawFeed && len(s.Items) > 0 && !s.Locating && usedV2Raw && (s.RawRecall == nil || !s.RawRecall.UnavailableOnly) {
				a.selectReadingItem(s, s.Items[0], false)
			}
		})
	}()
}

// Appending uses server cursor pagination in v2 mode (bounded by the 300-item
// sliding window) or reveals metadata from the last successful legacy catalog.
func (a *App) appendRawRecords(s *pane) {
	if s.Loading || !s.Loaded || !s.More {
		return
	}
	if s.RawV2Mode {
		p, ok := a.current()
		control, hasControl := a.accessClient()
		if s.RawAppending || s.RawNextCursor == "" || a.Update == nil || !ok || !hasControl || p.ID == "" {
			return
		}
		s.RawAppending = true
		fence, cursor, kind := a.captureLoadFence(s), s.RawNextCursor, a.kind
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			resp, err := control.rawPage(ctx, p.ID, kind, cursor)
			var mapped []Item
			if err == nil {
				mapped, err = rawRecordsToItems(p.Dataset, resp)
			}
			a.Update(func() {
				if !fence.valid(a, s) {
					return
				}
				s.RawAppending = false
				if err != nil {
					if isControlInvalidCursor(err) {
						s.RawNextCursor, s.More, s.Error = "", false, ""
						a.load(s)
						return
					}
					s.Error = settings.ControlUserError(err)
					if readingUnavailable(err) {
						a.InvalidateReading(p.Dataset)
					}
					return
				}
				s.Items = reading.AppendDistinct(s.Items, mapped, Item.Key)
				enforceListSlidingWindow(s)
				s.RawNextCursor, s.More = resp.NextCursor, resp.HasMore
				a.startTitles(s)
			})
		}()
		return
	}
	if len(s.RawCatalog) <= len(s.Items) {
		return
	}
	end := min(len(s.Items)+reading.RawBatchSize, len(s.RawCatalog))
	s.Items, s.More = append(s.Items, s.RawCatalog[len(s.Items):end]...), end < len(s.RawCatalog)
	a.startTitles(s)
}

func (a *App) rawRecordsAutoLoad(s *pane) {
	if s.SourceReturn == nil && s.Query == "" && reading.NearRawListEnd(s.ListScroll.Y, s.ListScroll.MaxY) {
		a.appendRawRecords(s)
	}
}
