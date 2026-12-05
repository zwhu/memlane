package gateway

import (
	"context"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/mcp"
)

// ReadArchive exposes the gateway's read-only slow-query archive readback service
// directly to in-process callers (such as MCP) without loopback HTTP.
func (s *Server) ReadArchive(ctx context.Context, agent domain.Agent, req mcp.ReadArchiveRequest) (mcp.ReadArchiveResponse, error) {
	return mcp.NewDefaultArchiveService(s.cfg.Store, s.cfg.Engine).ReadArchive(ctx, agent, req)
}
