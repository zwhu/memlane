package profiles

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

var (
	ErrSaveUnconfirmed   = errors.New("profile_save_unconfirmed")
	ErrCancelUnavailable = errors.New("profile_cancel_unavailable")
	ErrImportUnavailable = errors.New("profile_automatic_unavailable")
	ErrInvalidDocument   = errors.New("invalid_profile_document")
	ErrOutputPipeOpen    = errors.New("output_pipe_open")
	errInterrupted       = errors.New("profile_interrupted")
)

type AgentFailure struct {
	ExitCode *int
	Reason   string
	Detail   string
}

func (e *AgentFailure) Error() string { return "profile_agent_failed" }
func (e *AgentFailure) Unwrap() error {
	if e.Reason == ErrOutputPipeOpen.Error() {
		return ErrOutputPipeOpen
	}
	return nil
}

func agentFailure(code *int, stderr []byte) error {
	return &AgentFailure{ExitCode: code, Reason: ClassifyFailureReason(string(stderr)), Detail: SanitizeFailureDetail(string(stderr))}
}

var ansi = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))`)
var errorLine = regexp.MustCompile(`(?i)\b(error|fatal|failed|unavailable|invalid|cannot|unsupported|could not|not supported|no complete|unexpected argument)\b`)
var redactions = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s<>]+`),
	regexp.MustCompile(`(?i)\bbearer\s+[^\s,;]+`),
	regexp.MustCompile(`(?i)["']?(?:api[_ -]?key|token|secret|password|authorization)["']?\s*[=:]\s*(?:"[^"]*"|'[^']*'|[^\s,;]+)`),
	regexp.MustCompile(`\b(?:sk-|ghp_|github_pat_)[A-Za-z0-9_-]+`),
	regexp.MustCompile(`(?i)\b(?:SECRET|PRIVATE|API_KEY|TOKEN)[A-Za-z0-9_-]*\b`),
	regexp.MustCompile(`[\w.+-]+@[\w.-]+\.[a-zA-Z]{2,}`),
	regexp.MustCompile(`(?:/Users/|/private/|/var/|/tmp/|/home/)[^\r\n"'<> ,;]+(?: [^\r\n"'<> ,;]+)*`),
}

func SanitizeFailureDetail(stderr string) string {
	for _, line := range slices.Backward(strings.Split(ansi.ReplaceAllString(stderr, ""), "\n")) {
		line = strings.TrimSpace(line)
		if !errorLine.MatchString(line) {
			continue
		}
		for _, pattern := range redactions {
			line = pattern.ReplaceAllString(line, "<redacted>")
		}
		runes := []rune(line)
		return string(runes[:min(400, len(runes))])
	}
	return ""
}

var failureReasons = []struct {
	code    string
	pattern *regexp.Regexp
}{
	{"arguments_rejected", regexp.MustCompile("unexpected argument|unrecognized argument|unknown option")},
	{"authentication_required", regexp.MustCompile("unauthorized|authentication failed|authentication required|not logged in|please log in")},
	{"quota_unavailable", regexp.MustCompile("rate limit|quota exceeded|usage limit")},
	{"connection_failed", regexp.MustCompile("connection refused|failed to connect|network is unreachable")},
}

func ClassifyFailureReason(stderr string) string {
	text := strings.ToLower(ansi.ReplaceAllString(stderr, ""))
	for _, rule := range failureReasons {
		if rule.pattern.MatchString(text) {
			return rule.code
		}
	}
	return "agent_exited"
}

// The code and HTTP status have independent precedence for errors joined
// with underlying engine or store failures. Keep both orders in one table.
var profileErrors = []struct {
	target     error
	code       string
	statusRank int
}{
	{ErrOutputPipeOpen, "", 4}, {ErrSaveUnconfirmed, "", 0},
	{ErrCancelUnavailable, "", 2}, {ErrImportUnavailable, "", 2},
	{ErrInvalidDocument, "", 3}, {errInterrupted, "", 4},
	{nil, "profile_agent_failed", 4},
	{context.Canceled, "profile_cancelled", 2},
	{domain.ErrNotFound, "profile_not_found", 1}, {engine.ErrNotFound, "profile_not_found", 1},
	{domain.ErrConflict, "profile_conflict", 2}, {domain.ErrInvalidArgument, "profile_invalid_request", 3},
}

func profileError(err error) (string, int) {
	statuses := [...]int{http.StatusServiceUnavailable, http.StatusNotFound, http.StatusConflict, http.StatusBadRequest, http.StatusServiceUnavailable}
	rank := len(statuses) - 1
	var code string
	for _, rule := range profileErrors {
		if rule.target == nil {
			if _, ok := errors.AsType[*AgentFailure](err); ok {
				code = cmp.Or(code, rule.code)
			}
		} else if errors.Is(err, rule.target) {
			code = cmp.Or(code, rule.code, rule.target.Error())
			rank = min(rank, rule.statusRank)
		}
	}
	return cmp.Or(code, "profile_unavailable"), statuses[rank]
}
