package app

import (
	"net/http"

	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
)

type ControlResponseError = settings.ControlResponseError

func isControlInvalidCursor(err error) bool {
	return reading.InvalidCursor(err) || settings.IsControlErrorCode(err, http.StatusBadRequest, "invalid_cursor")
}
