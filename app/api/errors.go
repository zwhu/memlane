package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/zwhu/memlane/internal/controlplane"
)

const ReadingContract = "catalog-cursor-v1"

type OfficialHTTPError struct {
	Status int
	Body   string
}

func (e *OfficialHTTPError) Error() string { return fmt.Sprintf("official HTTP %d", e.Status) }

type ReceiptError = controlplane.ReceiptError

var (
	ParseControlError            = controlplane.ParseControlError
	FormatControlConflictMessage = controlplane.FormatControlConflictMessage
)

func ControlUserError(err error) string {
	if err == nil {
		return ""
	}
	status, code, phase, ok := controlErrorParts(err)
	if ok {
		if status == http.StatusConflict {
			return controlplane.FormatControlConflictMessage(code, phase)
		}
		if msg, found := controlplane.LookupControlUserError(code); found {
			return msg
		}
	}
	return err.Error()
}

func controlErrorParts(err error) (status int, code, phase string, ok bool) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status, apiErr.Code, apiErr.Phase, true
	}
	var ctrlErr *controlplane.ControlError
	if errors.As(err, &ctrlErr) {
		return ctrlErr.Status, ctrlErr.Code, ctrlErr.Phase, true
	}
	return 0, "", "", false
}

func HTTPStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	if status, _, _, ok := controlErrorParts(err); ok {
		return status, true
	}
	var official *OfficialHTTPError
	if errors.As(err, &official) {
		return official.Status, true
	}
	for _, code := range []int{400, 401, 403, 404, 409, 500, 503} {
		if strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", code)) {
			return code, true
		}
	}
	return 0, false
}

func IsAuthDenied(err error) bool {
	status, _, _, ok := controlErrorParts(err)
	return ok && (status == http.StatusUnauthorized || status == http.StatusForbidden)
}

func IsErrorCode(err error, status int, code string) bool {
	gotStatus, gotCode, _, ok := controlErrorParts(err)
	return ok && gotStatus == status && (code == "" || gotCode == code)
}

func ReadingAuthDenied(err error) bool {
	if err == nil {
		return false
	}
	if IsAuthDenied(err) {
		return true
	}
	if status, ok := HTTPStatusCode(err); ok && (status == 401 || status == 403) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "identity changed") || strings.Contains(s, "dataset changed") || strings.Contains(s, "credential unavailable")
}

func ReadingUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if status, ok := HTTPStatusCode(err); ok && slices.Contains([]int{401, 403, 404, 413}, status) {
		return true
	}
	return ReadingAuthDenied(err) || IsErrorCode(err, 503, "reading_contract_mismatch")
}
