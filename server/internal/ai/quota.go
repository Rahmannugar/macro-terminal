package ai

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"net/http"
	"strings"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
)

type DeferredError struct {
	Reason string
	Delay  time.Duration
	Detail string
}

func (failure *DeferredError) Error() string {
	if failure.Detail != "" {
		return fmt.Sprintf("provider deferred: %s; retry after %s: %s", failure.Reason, failure.Delay.Round(time.Second), failure.Detail)
	}
	return fmt.Sprintf("provider deferred: %s; retry after %s", failure.Reason, failure.Delay.Round(time.Second))
}

func ProviderDeferral(err error) (*DeferredError, bool) {
	var failure *DeferredError
	ok := errors.As(err, &failure)
	if !ok {
		if pause, paused := circuitbreaker.Paused(err); paused {
			return &DeferredError{Reason: pause.Reason, Delay: pause.After}, true
		}
	}
	return failure, ok
}

func quotaFailure(status int, message string, now time.Time) error {
	if status != 429 {
		return fmt.Errorf("provider returned %d: %s", status, message)
	}
	delay, reason := time.Minute, "provider_quota"
	lower := strings.ToLower(message)
	if strings.Contains(lower, "token") {
		reason = "provider_token_quota"
	}
	if strings.Contains(lower, "per day") || strings.Contains(lower, "per_day") {
		// Daily Gemini quotas reset at midnight in Pacific time.
		location, err := time.LoadLocation("America/Los_Angeles")
		if err == nil {
			local := now.In(location)
			delay = time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 1, 0, location).Sub(now)
		} else {
			delay = 24 * time.Hour
		}
		reason = "provider_daily_quota"
	}
	return &DeferredError{Reason: reason, Delay: delay, Detail: "provider returned 429: " + message}
}
func providerRetryAfter(header string, body []byte) time.Duration {
	var envelope struct {
		Error struct {
			Details []struct {
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	var delay time.Duration
	if seconds, err := strconv.Atoi(header); err == nil && seconds > 0 {
		delay = time.Duration(seconds) * time.Second
	} else if date, err := http.ParseTime(header); err == nil {
		delay = time.Until(date)
	}
	if json.Unmarshal(body, &envelope) == nil {
		for _, detail := range envelope.Error.Details {
			if parsed, err := time.ParseDuration(detail.RetryDelay); err == nil && parsed > delay {
				delay = parsed
			}
		}
	}
	return delay
}
