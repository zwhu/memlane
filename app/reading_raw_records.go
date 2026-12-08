package app

import (
	"context"
	"errors"

	"github.com/zwhu/memlane/app/api"
)

const RawBatchSize = 30

type RawTransport interface {
	ListRawRecords(context.Context, api.RawRecordsOptions) (api.RawRecordsPage, error)
	ListSessionChildren(context.Context, string, string, api.RawRecordsOptions) (api.RawRecordsPage, error)
}

type RawRecordsController struct {
	Client    *api.Client
	Transport RawTransport
}

func RawKind(kind string) string {
	switch kind {
	case "会话", "session":
		return "session"
	case "文档", "document":
		return "document"
	default:
		return "all"
	}
}

func NearRawListEnd(y, maxY float32) bool { return maxY > 0 && y >= maxY-160 }

func InvalidCursor(err error) bool {
	var e *api.APIError
	return errors.As(err, &e) && (e.Status == 400 || e.Status == 409) && (e.Code == "invalid_cursor" || e.Code == "invalid_argument")
}

func FetchRawPage[T any](ctx context.Context, opts api.RawRecordsOptions, fetch func(context.Context, api.RawRecordsOptions) (T, error)) (T, error) {
	opts.Kind, opts.Limit = RawKind(opts.Kind), RawBatchSize
	return fetch(ctx, opts)
}

func (c RawRecordsController) Page(ctx context.Context, session string, opts api.RawRecordsOptions) (api.RawRecordsPage, error) {
	transport := c.Transport
	if transport == nil {
		if c.Client == nil {
			return api.RawRecordsPage{}, errors.New("原始记录服务不可用")
		}
		transport = c.Client
	}
	if session != "" {
		opts.Kind = "session"
	}
	return FetchRawPage(ctx, opts, func(ctx context.Context, opts api.RawRecordsOptions) (api.RawRecordsPage, error) {
		if session != "" {
			return transport.ListSessionChildren(ctx, opts.ProjectID, session, opts)
		}
		return transport.ListRawRecords(ctx, opts)
	})
}
