package controlplane

import (
	"context"
	"net/http"
)

func (c *Client) RuntimeMonitor(ctx context.Context, includeLogs bool) (ServiceMonitorSnapshot, error) {
	path := "/api/runtime/monitor"
	if includeLogs {
		path += "?include_logs=1"
	}
	var result ServiceMonitorSnapshot
	err := c.Request(ctx, http.MethodGet, path, nil, &result)
	return result, err
}
