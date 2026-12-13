package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
)

type httpStatusError struct {
	code   int
	detail string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("openai_compat returned HTTP %d: %s", e.code, e.detail)
}

// execFailure keeps stderr intact for classification while bounding diagnostics.
type execFailure struct {
	cause  error
	stderr string
}

func (e *execFailure) Unwrap() error { return e.cause }

func (e *execFailure) Error() string {
	detail := e.stderr
	if len(detail) > 2048 {
		detail = detail[:2048] + "...(truncated)"
	}
	return fmt.Sprintf("llm exec command failed: %v (stderr: %s)", e.cause, detail)
}

var (
	transientCue      = regexp.MustCompile(`(?i)\b(?:429|resource_exhausted|rate[ _-]limit(?:ed|[ _-](?:exceeded|error))?|insufficient[ _-]quota|quota[ _-](?:exceeded|exhausted)|too many requests|overloaded|503 service unavailable|http\s+(?:502|503|504)|llm exec timed out)\b`)
	invalidRequestCue = regexp.MustCompile(`(?i)\b(?:http\s+400|400 bad request|invalid[ _-]request(?:[ _-]error)?|schema[ _-]validation|(?:invalid|malformed) json|not a valid json)\b`)
)

// IsTransientOrQuotaError reports failures that should stop this pass without
// charging an episode retry. A real HTTP status takes precedence over body text.
func IsTransientOrQuotaError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var status *httpStatusError
	if errors.As(err, &status) {
		switch status.code {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	// CLI wrappers report HTTP and RPC errors in stderr.
	var failure *execFailure
	var msg string
	if errors.As(err, &failure) {
		msg = failure.stderr
	} else {
		msg = err.Error()
	}
	return transientCue.MatchString(msg) && !invalidRequestCue.MatchString(msg)
}
