package cognee

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

const maxToolGraphDocumentBytes = 24 * 1024

type toolGraphBatchCommand struct {
	Scope         engine.Scope                   `json:"scope"`
	Action        string                         `json:"action"`
	Token         string                         `json:"token"`
	Review        engine.ToolGraphSessionPreview `json:"review"`
	Start         int                            `json:"start"`
	Offset        int                            `json:"offset"`
	DocumentID    string                         `json:"document_id,omitempty"`
	Cleanup       bool                           `json:"cleanup,omitempty"`
	ContentMD5    string                         `json:"content_md5,omitempty"`
	ContentSHA256 string                         `json:"content_sha256,omitempty"`
}

type toolGraphTraceEvidence struct {
	Prefix string `json:"prefix"`
	Text   string `json:"text"`
	More   bool   `json:"more"`
}

type toolGraphBatchEvidence struct {
	Token              string                   `json:"token"`
	DatasetID          string                   `json:"dataset_id"`
	Index              int                      `json:"index"`
	Traces             []toolGraphTraceEvidence `json:"traces"`
	NodeSet            []string                 `json:"node_set"`
	DocumentID         string                   `json:"document_id"`
	Owned              bool                     `json:"owned"`
	Deleted            bool                     `json:"deleted"`
	Completed          bool                     `json:"completed"`
	WatermarkConfirmed bool                     `json:"watermark_confirmed"`
	Receipt            json.RawMessage          `json:"receipt"`
}

func (a *Adapter) toolGraphEvidence(ctx context.Context, cmd toolGraphBatchCommand) (toolGraphBatchEvidence, error) {
	var res toolGraphBatchEvidence
	err := a.client.request(ctx, http.MethodPost, "/tool-graph/batch", nil, cmd, &res)
	if err == nil && (cmd.Token != res.Token || cmd.Scope.DatasetID != res.DatasetID) {
		err = errors.New("tool_graph_batch_receipt_mismatch")
	}
	return res, err
}

func prepareToolGraphDocument(req engine.ToolGraphBatchRequest, evidence toolGraphBatchEvidence) (engine.ToolGraphBatchResult, error) {
	res := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: req.Scope.DatasetID, Outcome: "exhausted"}
	if len(evidence.Traces) == 0 {
		if evidence.Index < req.Review.Total {
			return res, errors.New("tool_graph_source_changed")
		}
		return res, nil
	}
	batch := &engine.ToolGraphBatch{SessionID: req.Review.SessionID, Start: evidence.Index, Offset: req.Offset, End: evidence.Index}
	if evidence.Index < req.Start || req.Offset != 0 && (evidence.Index != req.Start || evidence.Traces[0].Text == "") {
		return res, errors.New("tool_graph_source_changed")
	}
	header := fmt.Sprintf("Session ID: %s\n\n", req.Review.SessionID)
	available := maxToolGraphDocumentBytes - len(header)
	if available < utf8.UTFMax {
		return res, errors.New("tool_graph_batch_header_too_large")
	}
	var parts []string
	for _, trace := range evidence.Traces {
		size := len(trace.Text)
		delimiter := 0
		if len(parts) > 0 && size > 0 {
			delimiter = 1
		}
		if size+delimiter > available || trace.More {
			if batch.End == batch.Start {
				limit := min(available, size)
				for limit < size && !utf8.RuneStart(trace.Text[limit]) {
					limit--
				}
				part := trace.Text[:limit]
				parts = append(parts, part)
				batch.Prefix, batch.NextOffset = trace.Prefix, req.Offset+utf8.RuneCountInString(part)
			}
			break
		}
		if size > 0 {
			parts = append(parts, trace.Text)
			available -= size + delimiter
		}
		batch.End++
		batch.Prefix = trace.Prefix
		if req.Offset != 0 {
			break
		}
	}
	if len(parts) > 0 {
		res.Text = header + strings.Join(parts, "\n")
		sum, contentMD5 := sha256.Sum256([]byte(res.Text)), md5.Sum([]byte(res.Text))
		batch.ContentSHA256, batch.ContentMD5 = hex.EncodeToString(sum[:]), hex.EncodeToString(contentMD5[:])
		key := fmt.Sprintf("memlane-tool-graph/v1/%s/%s/%s/%d/%d/%s", req.Scope.DatasetID, req.Scope.UserID, batch.Prefix, batch.Start, req.Offset, batch.ContentSHA256)
		batch.DocumentID = uuid.NewSHA1(uuid.NameSpaceURL, []byte(key)).String()
	}
	res.Outcome, res.Batch, res.NodeSet = "prepared", batch, evidence.NodeSet
	return res, nil
}

func (a *Adapter) ToolGraphBatch(ctx context.Context, req engine.ToolGraphBatchRequest) (engine.ToolGraphBatchResult, error) {
	cmd := toolGraphBatchCommand{Scope: req.Scope, Token: req.Token, Review: req.Review, Start: req.Start, Offset: req.Offset}
	res := engine.ToolGraphBatchResult{Token: req.Token, DatasetID: req.Scope.DatasetID}
	if req.Action == "prepare" {
		cmd.Action = "prepare"
		evidence, err := a.toolGraphEvidence(ctx, cmd)
		if err != nil {
			return res, err
		}
		return prepareToolGraphDocument(req, evidence)
	}
	batch := req.Batch
	if batch == nil {
		return res, engine.ErrInvalidArgument
	}
	cmd.DocumentID, res.DocumentID = batch.DocumentID, batch.DocumentID
	cmd.ContentMD5, cmd.ContentSHA256 = batch.ContentMD5, batch.ContentSHA256
	isRun := req.Action == "run"
	if isRun && batch.DocumentID != "" {
		cmd.Action = "check"
		current, err := a.toolGraphEvidence(ctx, cmd)
		if err != nil {
			return res, err
		}
		if current.DocumentID == "" {
			var staged engine.IngestResult
			payload := struct {
				Scope      engine.Scope      `json:"scope"`
				Kind       engine.IngestKind `json:"kind"`
				Content    string            `json:"content"`
				SourceMeta struct {
					engine.SourceMeta
					DocumentID string `json:"document_id"`
					Token      string `json:"tool_graph_token"`
				} `json:"source_meta"`
			}{Scope: req.Scope, Kind: engine.IngestKindDocument, Content: req.Text}
			payload.SourceMeta.NodeSet = req.NodeSet
			payload.SourceMeta.DocumentID = batch.DocumentID
			payload.SourceMeta.Token = req.Token
			payload.SourceMeta.ExternalMetadata = map[string]any{"memlane_tool_graph_owner": req.Token, "memlane_tool_graph_sha256": batch.ContentSHA256}
			err := a.client.request(ctx, http.MethodPost, "/ingest", nil, payload, &staged)
			if err != nil || !staged.OK || staged.DocumentID != batch.DocumentID {
				return res, errors.Join(err, errors.New("tool_graph_stage_unconfirmed"))
			}
		}
		if !current.Completed {
			var extracted engine.ExtractResult
			payload := struct {
				engine.ExtractRequest
				Token string `json:"tool_graph_token"`
			}{ExtractRequest: engine.ExtractRequest{Scope: req.Scope, Mode: engine.ExtractModeDocuments,
				DocIDs: []string{batch.DocumentID}, ExpectedModelDigest: req.ExpectedModelDigest,
				OutputLanguage: req.OutputLanguage}, Token: req.Token}
			err := a.client.request(ctx, http.MethodPost, "/extract", nil, payload, &extracted)
			if err != nil || !extracted.OK {
				return res, errors.Join(err, errors.New("tool_graph_extract_unconfirmed"))
			}
			res.PipelineRunID = extracted.PipelineRunID
		}
	}
	cmd.Action, cmd.Start, cmd.Cleanup = "finish", 0, !isRun
	if batch.End > batch.Start {
		cmd.Start, cmd.Review.Total, cmd.Review.Prefix, cmd.Review.Persisted = batch.End, batch.End, batch.Prefix, batch.Start
	}
	final, err := a.toolGraphEvidence(ctx, cmd)
	if err != nil {
		return res, err
	}
	switch {
	case final.Deleted:
		var receipt struct {
			Status        string `json:"status"`
			DatasetID     string `json:"dataset_id"`
			DataID        string `json:"data_id"`
			DataRemaining *bool  `json:"data_remaining"`
		}
		if isRun || json.Unmarshal(final.Receipt, &receipt) != nil || receipt.Status != "success" ||
			receipt.DatasetID != req.Scope.DatasetID || receipt.DataID != batch.DocumentID ||
			receipt.DataRemaining == nil || *receipt.DataRemaining {
			return res, errors.New("tool_graph_cleanup_receipt_unverified")
		}
		res.Outcome, res.CleanupReceipt = "deleted", final.Receipt
	case final.Completed || isRun && batch.DocumentID == "":
		res.Outcome = "completed"
	case isRun:
		return res, errors.New("tool_graph_extract_unconfirmed")
	case final.DocumentID == "":
		res.Outcome = "absent"
	case !final.Owned:
		res.Outcome = "shared"
	default:
		return res, errors.New("tool_graph_cleanup_receipt_unverified")
	}
	res.WatermarkConfirmed = final.WatermarkConfirmed
	return res, nil
}
