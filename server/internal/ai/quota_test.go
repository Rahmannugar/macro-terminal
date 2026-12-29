package ai

import (
	"net/http"
	"testing"
	"time"
)

type providerRoundTrip func(*http.Request) (*http.Response, error)

func (roundTrip providerRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestQuotaDeferralDistinguishesDailyReset(t *testing.T) {
	now := time.Date(2026, 11, 2, 8, 10, 0, 0, time.UTC)
	for _, test := range []struct {
		message string
		reason  string
		delay   time.Duration
	}{
		{"Embed content tokens per minute limit exceeded", "provider_token_quota", time.Minute},
		{"Embed content requests per day limit exceeded", "provider_daily_quota", 23*time.Hour + 50*time.Minute + time.Second},
	} {
		err := quotaFailure(429, test.message, now)
		deferred, ok := ProviderDeferral(err)
		if !ok || deferred.Reason != test.reason || deferred.Delay != test.delay {
			t.Fatalf("message=%s error=%v", test.message, err)
		}
	}
	if delay := providerRetryAfter("120", []byte(`{"error":{"details":[{"retryDelay":"180s"}]}}`)); delay != 3*time.Minute {
		t.Fatalf("retry delay=%s", delay)
	}
}
