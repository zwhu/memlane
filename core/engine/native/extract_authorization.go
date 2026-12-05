package native

import (
	"context"

	"github.com/zwhu/memlane/core/engine"
)

func authorizeExtractWork(ctx context.Context, req engine.ExtractRequest) error {
	if req.AuthorizeWork != nil {
		return req.AuthorizeWork(ctx)
	}
	if req.AuthorizeSessionWork != nil {
		return req.AuthorizeSessionWork(ctx)
	}
	return nil
}

func authorizeExtractResult(ctx context.Context, req engine.ExtractRequest) error {
	if req.AuthorizeResult != nil {
		return req.AuthorizeResult(ctx)
	}
	if req.AuthorizeSessionResult != nil {
		return req.AuthorizeSessionResult(ctx)
	}
	return authorizeExtractWork(ctx, req)
}
