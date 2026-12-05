package app

import (
	"net/http"
	"time"

	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/internal/controlplane"
)

var sharedHTTPTransport = controlplane.NewLoopbackTransport()

type OfficialHTTPError = settings.OfficialHTTPError

func newHTTPClient(override *http.Client, timeout time.Duration) *http.Client {
	c := controlplane.NewLoopbackHTTPClient(override, timeout)
	if override == nil || override.Transport == nil {
		c.Transport = sharedHTTPTransport
	}
	return c
}

func httpStatusCode(err error) (int, bool) { return settings.HTTPStatusCode(err) }

func readCachedToken(path string, minLen int, requirePrivate bool) (string, error) {
	return settings.ReadCredential(path, minLen, requirePrivate)
}
