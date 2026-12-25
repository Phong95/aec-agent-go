package claudeagent

import (
	"fmt"
	"strings"
	"time"

	"github.com/Phong95/aec-agent-go/kernel"
)

const signIn = "Claude Code is not signed in. Run `claude auth login` in a terminal, then try again."

func notInstalled(path string) *kernel.ModelError {
	where := ""
	if path != "" {
		where = " at " + path
	}
	return kernel.NewModelError("Claude Code was not found"+where+
		". Install it (https://code.claude.com/docs/en/setup), then run `claude auth login`.",
		kernel.ModelCodeInvalidRequest, false)
}

func tooOld(version string) *kernel.ModelError {
	have := "Claude Code did not report its version"
	if version != "" {
		have = "Claude Code " + version + " is too old"
	}
	return kernel.NewModelError(have+": version "+MinimumVersion+" or later is needed. Run `claude update`.",
		kernel.ModelCodeInvalidRequest, false)
}

func stoppedEarly(detail string) *kernel.ModelError {
	text := "Claude Code stopped before it finished its reply"
	if why := strings.TrimSpace(detail); why != "" {
		text += ": " + why
	}
	return kernel.NewModelError(text, kernel.ModelCodeProvider, true)
}

// turnError is the error of a turn claude ended with a failure. kind is the error field of
// the assistant message it wrote, limit the last plan limit it reported. Claude Code
// already retried what can be retried, so a reached plan limit is not retryable here.
func turnError(kind, text string, limit *rateLimit) *kernel.ModelError {
	text = strings.TrimSpace(text)
	if text == "" {
		text = "Claude Code reported an error"
	}
	switch kind {
	case "authentication_failed", "oauth_org_not_allowed":
		if strings.Contains(strings.ToLower(text), "not logged in") {
			text = signIn
		} else {
			text += " (Claude Code sign-in: `claude auth login`)"
		}
		return kernel.NewModelError(text, kernel.ModelCodeAuth, false)
	case "rate_limit":
		return kernel.NewModelError(limitMessage(text, limit), kernel.ModelCodeRateLimit, false)
	case "billing_error", "invalid_request", "model_not_found":
		return kernel.NewModelError(text, kernel.ModelCodeInvalidRequest, false)
	case "server_error", "overloaded":
		return kernel.NewModelError(text, kernel.ModelCodeProvider, true)
	}
	if limit != nil && limit.Status == "rejected" {
		return kernel.NewModelError(limitMessage(text, limit), kernel.ModelCodeRateLimit, false)
	}
	return kernel.NewModelError(text, kernel.ModelCodeProvider, false)
}

func limitMessage(text string, limit *rateLimit) string {
	if limit == nil || limit.Status != "rejected" {
		return text
	}
	window := map[string]string{"five_hour": "5-hour ", "seven_day": "weekly "}[limit.RateLimitType]
	out := fmt.Sprintf("Your Claude plan's %susage limit is reached.", window)
	if limit.ResetsAt > 0 {
		out += " It resets at " + time.Unix(limit.ResetsAt, 0).UTC().Format("2006-01-02T15:04:05.000Z") + "."
	}
	return out
}
