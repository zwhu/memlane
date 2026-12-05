package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
)

type (
	CommonDraft       = reading.CommonDraft
	commonEditorState = reading.CommonEditorState[Document, Project, CommonWriteReceipt]
)

func commonCategory(d Document) string { return reading.CommonCategory(d.Metadata) }

func (c Client) commonAPI() (reading.CommonController, bool, error) {
	control, ok := c.controlClient()
	if !ok {
		return reading.CommonController{}, false, nil
	}
	client, err := newAppAPIClient(control)
	return reading.CommonController{Client: client}, true, err
}

type CommonWriteReceipt struct {
	Gateway          bool     `json:"-"`
	Status           string   `json:"status"`
	DatasetID        string   `json:"dataset_id"`
	DataID           string   `json:"data_id"`
	PipelineRunID    string   `json:"pipeline_run_id"`
	ContentHash      string   `json:"content_hash"`
	HTTPStatus       int      `json:"-"`
	OutcomeUnknown   bool     `json:"-"`
	ExpectedSHA256   [32]byte `json:"-"`
	HasExpectedSHA   bool     `json:"-"`
	ExpectedCategory string   `json:"-"`
}

func (c Client) writeCommon(ctx context.Context, p Project, draft CommonDraft, existing *Document) (CommonWriteReceipt, error) {
	var receipt CommonWriteReceipt
	body, err := draft.FormatDocument()
	if err != nil {
		return receipt, err
	}
	controller, managed, err := c.commonAPI()
	if err != nil {
		return receipt, err
	}
	if !managed {
		return receipt, fmt.Errorf("本地网关尚未配置")
	}
	var out api.SaveCommonMemoryResponse
	title := draft.Title
	if existing == nil {
		cat := draft.Category
		out, err = controller.Client.CreateCommonMemory(ctx, api.SaveCommonMemoryRequest{Category: &cat, Title: &title, Content: &body})
	} else {
		if existing.Dataset != p.Dataset || commonCategory(*existing) == "" || commonCategory(*existing) != draft.Category {
			return receipt, fmt.Errorf("原记忆归属或分类发生变化，请重新读取；分类在创建时确定")
		}
		if orig, _ := existing.Metadata["source"].(string); strings.TrimSpace(draft.Source) != orig {
			return receipt, fmt.Errorf("此版本仅编辑标题和正文；分类与原始来源在创建时确定")
		}
		out, err = controller.Client.UpdateCommonMemory(ctx, existing.ID, api.SaveCommonMemoryRequest{Title: &title, Content: &body})
	}
	if err != nil {
		receipt.OutcomeUnknown = true
		return receipt, err
	}
	docID := out.DocumentID
	if docID == "" {
		docID = out.DocID
	}
	receipt = CommonWriteReceipt{Gateway: true, Status: "completed", DatasetID: out.DatasetID, DataID: docID}
	if !out.OK || docID == "" || out.DatasetID != p.Dataset {
		receipt.OutcomeUnknown = true
		return receipt, fmt.Errorf("通用记忆保存归属未确认")
	}
	return receipt, nil
}

func (c Client) deleteCommon(ctx context.Context, p Project, d Document) error {
	if d.Dataset != p.Dataset || commonCategory(d) == "" {
		return fmt.Errorf("请选择当前数据组的通用记忆")
	}
	controller, managed, err := c.commonAPI()
	if err != nil {
		return err
	}
	if !managed {
		return fmt.Errorf("本地网关尚未配置")
	}
	return controller.Delete(ctx, d.ID)
}

func (a *App) withdrawCommonEditor(dataset string) {
	e := &a.commonEdit
	if e.Delete != nil && (dataset == "" || api.SameDataset(e.Delete.Dataset, dataset) || api.SameDataset(e.DeleteTarget.Dataset, dataset)) {
		e.Delete, e.DeleteTarget, e.DeleteSubmitted = nil, Project{}, false
	}
	existingMatches := e.Existing != nil && (dataset == "" || api.SameDataset(e.Target.Dataset, dataset) || api.SameDataset(e.Existing.Dataset, dataset))
	hasUnsaved := e.Open || strings.TrimSpace(e.Draft.Title+e.Draft.Body+e.Draft.Applicability+e.Draft.Source) != ""
	if existingMatches || (hasUnsaved && (dataset == "" || api.SameDataset(e.Target.Dataset, dataset))) {
		e.Open, e.Existing, e.Draft, e.Baseline = false, nil, CommonDraft{}, [32]byte{}
		e.Message = "原记忆已失效或无权读取，编辑内容已撤下；在途操作仍按实际回执核对。"
	}
}

func commonDraftFor(i Item) CommonDraft {
	source, _ := i.Document.Metadata["source"].(string)
	return reading.ParseDocument(i.Title, i.Body, commonCategory(*i.Document), source)
}

func (a *App) commonCategoryFilter() string {
	switch a.commonEdit.Category {
	case "个人偏好":
		return "preference"
	case "通用经验":
		return "experience"
	}
	return ""
}

func (a *App) deleteCommonKnowledge(document Document) {
	p, ok := a.current()
	if !ok || a.commonEdit.Busy || a.commonEdit.DeleteSubmitted {
		return
	}
	if document.Dataset != p.Dataset || commonCategory(document) == "" {
		a.commonEdit.Message = "请选择当前记忆库的有效通用记忆"
		return
	}
	if !a.syncReadingIdentity() {
		return
	}
	a.commonEdit.Busy, a.commonEdit.DeleteSubmitted, a.commonEdit.Delete, a.commonEdit.DeleteTarget = true, true, &document, p
	deletedItem := Item{ID: document.ID, Dataset: p.Dataset, Kind: "知识", Date: documentDate(document), Document: &document}
	op, authEpoch, client := a.commonEdit.Generation, a.authEpoch, a.Client
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		controller, managed, err := client.commonAPI()
		if err == nil && !managed {
			err = fmt.Errorf("本地网关尚未配置")
		}
		if err == nil {
			err = controller.Delete(ctx, document.ID)
		}
		a.Update(func() {
			if op != a.commonEdit.Generation {
				return
			}
			a.commonEdit.Busy = false
			if authEpoch != a.authEpoch || !a.syncReadingIdentity() {
				return
			}
			if err != nil {
				if readingUnavailable(err) {
					a.withdrawCommonEditor(p.Dataset)
					a.InvalidateReading(p.Dataset)
				}
				a.commonEdit.Message = err.Error()
				return
			}
			a.commonEdit.Delete, a.commonEdit.DeleteSubmitted = nil, false
			if a.commonEdit.Existing != nil && a.commonEdit.Existing.ID == document.ID {
				a.withdrawCommonEditor(p.Dataset)
			}
			a.commonEdit.Message = "官方已确认删除"
			a.applyKnowledgeDocumentDeleted(deletedItem, true)
			if current, ok := a.current(); ok && current.Dataset == p.Dataset && a.page == "通用知识" {
				a.load(a.state())
			}
		})
	}()
}

func (a *App) saveCommonKnowledge() {
	e := &a.commonEdit
	if !a.syncReadingIdentity() || !e.StartSave() {
		return
	}
	formatted, _ := e.Draft.FormatDocument()
	expectedSHA, expectedCategory := reading.BaselineSHA256(strings.TrimSuffix(formatted, "\n")), e.Draft.Category
	op, authEpoch := e.Generation, a.authEpoch
	client, p, draft, existing, baseline := a.Client, e.Target, e.Draft, e.Existing, e.Baseline
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 125*time.Second)
		defer cancel()
		receipt, err := saveCommonDraft(ctx, client, p, draft, existing, baseline)
		receipt.ExpectedSHA256, receipt.HasExpectedSHA, receipt.ExpectedCategory = expectedSHA, true, expectedCategory
		if errors.Is(err, reading.ErrCommonChanged) {
			a.Update(func() {
				if op == a.commonEdit.Generation {
					e.Busy = false
					if authEpoch == a.authEpoch && a.syncReadingIdentity() {
						e.Message = "原记忆已变化或无法读取，请刷新后重新编辑；本次未提交修改。"
					}
				}
			})
			return
		}
		a.Update(func() {
			if op != a.commonEdit.Generation {
				return
			}
			e.Busy, e.Receipt, e.Submitted = false, receipt, true
			if authEpoch != a.authEpoch || !a.syncReadingIdentity() {
				return
			}
			if err != nil {
				if readingUnavailable(err) {
					a.withdrawCommonEditor(p.Dataset)
					a.InvalidateReading(p.Dataset)
				}
				e.Message = err.Error()
				return
			}
			e.Message = "官方已接收本次操作；正文保存和提炼终态尚待核对。"
			if existing != nil {
				a.unavailableReadingItem(Item{ID: existing.ID, Dataset: p.Dataset, Kind: "知识", Document: existing})
			}
		})
	}()
}

func saveCommonDraft(ctx context.Context, client Client, p Project, draft CommonDraft, existing *Document, baseline [32]byte) (CommonWriteReceipt, error) {
	controller, managed, err := client.commonAPI()
	if err != nil {
		return CommonWriteReceipt{}, err
	}
	if !managed {
		return CommonWriteReceipt{}, fmt.Errorf("本地网关尚未配置")
	}
	id := ""
	if existing != nil {
		id = existing.ID
	}
	out, err := controller.Save(ctx, id, draft, baseline)
	receipt := CommonWriteReceipt{Gateway: true, DatasetID: p.Dataset, DataID: out.DocumentID}
	if err == nil && (!out.OK || out.DocumentID == "" || out.DatasetID != p.Dataset) {
		err = fmt.Errorf("保存回执不完整，请核对原操作")
	}
	return receipt, err
}

func confirmGatewayCommon(ctx context.Context, client Client, p Project, receipt CommonWriteReceipt, draft CommonDraft) (Document, string, error) {
	controller, ok, err := client.commonAPI()
	if err != nil {
		return Document{}, "", err
	}
	if !ok || receipt.DataID == "" {
		return Document{}, "正文保存待核对", nil
	}
	detail, err := controller.Get(ctx, receipt.DataID)
	if err != nil {
		return Document{}, "正文保存待核对", err
	}
	body, err := draft.FormatDocument()
	if err != nil {
		if !receipt.HasExpectedSHA {
			return Document{}, "", err
		}
		if detail.DatasetID != p.Dataset || reading.BaselineSHA256(strings.TrimSuffix(detail.Content, "\n")) != receipt.ExpectedSHA256 {
			return Document{}, "正文保存待核对", reading.ErrCommonChanged
		}
	} else if detail.DatasetID != p.Dataset || detail.Content != body {
		return Document{}, "正文保存待核对", reading.ErrCommonChanged
	}
	doc := catalogItemToItem(detail.CatalogItem, "").Document
	if doc == nil || doc.ID != receipt.DataID {
		return Document{}, "", fmt.Errorf("通用记忆回执不完整")
	}
	return *doc, reading.CommonSaveStatus(detail.PipelineStatus), nil
}

func (a *App) confirmCommonKnowledge() {
	e := &a.commonEdit
	if e.Busy || !e.Submitted {
		return
	}
	a.syncReadingIdentity()
	e.Busy = true
	op, authEpoch := e.Generation, a.authEpoch
	client, p, receipt, draft := a.Client, e.Target, e.Receipt, e.Draft
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		document, message, err := confirmGatewayCommon(ctx, client, p, receipt, draft)
		a.Update(func() {
			if op != a.commonEdit.Generation {
				return
			}
			if authEpoch != a.authEpoch || !a.syncReadingIdentity() {
				e.Busy = false
				return
			}
			if document.ID != "" {
				e.Receipt.DataID = document.ID
			}
			e.ApplyVerification(document.ID != "", message)
			if err != nil {
				if readingUnavailable(err) {
					a.withdrawCommonEditor(p.Dataset)
					a.InvalidateReading(p.Dataset)
				}
				e.Message = fmt.Sprint(message, "；", err)
				return
			}
			e.Existing, e.Receipt.DataID = &document, document.ID
			a.unavailableReadingItem(Item{ID: document.ID, Dataset: p.Dataset, Kind: "知识", Document: &document})
			if current, ok := a.current(); ok && current.Dataset == p.Dataset && a.page == "通用知识" {
				a.load(a.state())
			}
		})
	}()
}

func (a *App) stepCommonKnowledge(s *pane, delta int) {
	if s == nil || !s.CommonV2Mode || s.Loading {
		return
	}
	s.HomeAnchor = nil
	if delta < 0 {
		if s.CommonPageIndex > 0 {
			s.CommonPageIndex--
			s.Offset = s.CommonPageIndex * 30
			a.load(s)
			return
		}
		if !s.CommonHasPrev {
			return
		}
		prevOpts := api.KnowledgePageOptions{Cursor: s.CommonPrevCursor, Direction: "prev"}
		if prevOpts.Cursor == "" && len(s.Items) > 0 {
			prevOpts.AnchorDocID = s.Items[0].ID
		}
		if len(s.CommonNav) == 0 {
			s.CommonNav = []api.KnowledgePageOptions{{}}
		}
		s.CommonNav = append([]api.KnowledgePageOptions{prevOpts}, s.CommonNav...)
		s.CommonCursors = append([]string{prevOpts.Cursor}, s.CommonCursors...)
		s.CommonPageIndex, s.Offset = 0, 0
		a.load(s)
		return
	}
	if delta > 0 && s.More && s.CommonNextCursor != "" {
		if len(s.CommonNav) == 0 {
			s.CommonNav = []api.KnowledgePageOptions{{}}
		}
		if len(s.CommonCursors) == 0 {
			s.CommonCursors = []string{""}
		}
		nextOpts, nextIdx := api.KnowledgePageOptions{Cursor: s.CommonNextCursor, Direction: "next"}, s.CommonPageIndex+1
		if nextIdx < len(s.CommonNav) {
			s.CommonNav[nextIdx] = nextOpts
		} else {
			s.CommonNav = append(s.CommonNav, nextOpts)
		}
		if nextIdx < len(s.CommonCursors) {
			s.CommonCursors[nextIdx] = s.CommonNextCursor
		} else {
			s.CommonCursors = append(s.CommonCursors, s.CommonNextCursor)
		}
		s.CommonPageIndex, s.Offset = nextIdx, nextIdx*30
		a.load(s)
	}
}
