package app

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/internal/controlplane"
)

var sharedHTTPTransport = controlplane.NewLoopbackTransport()

func noRedirectFunc(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func newHTTPClient(override *http.Client, timeout time.Duration) *http.Client {
	if override != nil {
		cloned := *override
		cloned.CheckRedirect = noRedirectFunc
		if cloned.Transport == nil {
			cloned.Transport = sharedHTTPTransport
		}
		return &cloned
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     sharedHTTPTransport,
		CheckRedirect: noRedirectFunc,
	}
}

type OfficialHTTPError struct {
	Status int
	Body   string
}

func (e *OfficialHTTPError) Error() string {
	return fmt.Sprintf("official HTTP %d", e.Status)
}

func httpStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var gateway *api.APIError
	if errors.As(err, &gateway) {
		return gateway.Status, true
	}
	var official *OfficialHTTPError
	if errors.As(err, &official) {
		return official.Status, true
	}
	var control *ControlResponseError
	if errors.As(err, &control) {
		return control.Status, true
	}
	var shared *controlplane.ControlError
	if errors.As(err, &shared) {
		return shared.Status, true
	}
	msg := err.Error()
	for _, code := range []int{400, 401, 403, 404, 409, 500, 503} {
		if strings.Contains(msg, fmt.Sprintf("HTTP %d", code)) {
			return code, true
		}
	}
	return 0, false
}

func readCachedToken(path string, minLen int, requirePrivate bool) (string, error) {
	return settings.ReadCredential(path, minLen, requirePrivate)
}
