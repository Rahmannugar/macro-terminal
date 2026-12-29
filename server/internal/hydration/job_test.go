package hydration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/hydration/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
	"github.com/Rahmannugar/macro-terminal/server/internal/ingestion"
	sourcemodels "github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type failureRecord struct {
	id          uuid.UUID
	maxAttempts int32
	cause       string
}

type fakeRepository struct {
	claimed    []models.ClaimedJob
	claimCalls int
	targets    map[uuid.UUID]models.ContentTarget
	targetErr  error
	sufficient bool
	stored     map[uuid.UUID]string
	storeErr   error
	completed  []uuid.UUID
	failures   []failureRecord
	permanents []failureRecord
	deferred   []failureRecord
}

func TestOpenPublisherCircuitDefersWithoutFailingJob(t *testing.T) {
	articleID, workID := uuid.New(), uuid.New()
	target := configuredTarget("")
	repository := &fakeRepository{claimed: []models.ClaimedJob{{ID: workID, ArticleID: articleID, Attempts: 8}}, targets: map[uuid.UUID]models.ContentTarget{articleID: target}}
	fetcher := &fakeFetcher{err: &circuitbreaker.PauseError{Scope: "publisher", Reason: "publisher_throttled", After: time.Minute}}
	job := NewJob(repository, fetcher, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if err := job.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(repository.deferred) != 1 || len(repository.failures) != 0 || len(repository.permanents) != 0 {
		t.Fatalf("deferred=%v failures=%v permanent=%v", repository.deferred, repository.failures, repository.permanents)
	}
}

func TestCycleReconcilesSufficientContentBeforeFetching(t *testing.T) {
	work := models.ClaimedJob{ID: uuid.New(), ArticleID: uuid.New(), Attempts: 2}
	repository := &fakeRepository{claimed: []models.ClaimedJob{work}, sufficient: true}
	fetcher := &fakeFetcher{}
	if err := NewJob(repository, fetcher, testLogger()).cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(fetcher.seen) != 0 || len(repository.stored) != 0 || len(repository.completed) != 1 || repository.completed[0] != work.ID {
		t.Fatal("hydration did not complete using the stored body")
	}
}

func TestCycleRefillsAnAvailableFetchSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	repository := &slotRepository{fakeRepository: fakeRepository{targets: make(map[uuid.UUID]models.ContentTarget)}}
	for range 3 {
		target := configuredTarget(".body")
		repository.targets[target.ArticleID] = target
		repository.claimed = append(repository.claimed, models.ClaimedJob{ID: uuid.New(), ArticleID: target.ArticleID, Attempts: 1})
	}
	fetcher := &slotFetcher{thirdStarted: make(chan struct{}), release: make(chan struct{})}
	job := NewJob(repository, fetcher, testLogger())
	job.Limits.Claim = 3
	job.Limits.Hydration = 2
	done := make(chan error, 1)
	go func() { done <- job.cycle(ctx) }()
	select {
	case <-fetcher.thirdStarted:
		close(fetcher.release)
	case <-ctx.Done():
		<-done
		t.Fatal("third fetch waited for the first fetch to finish")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type slotRepository struct{ fakeRepository }

func (*slotRepository) CommitContent(context.Context, models.ClaimedJob, string) (int64, error) {
	return 1, nil
}

type slotFetcher struct {
	calls        atomic.Int32
	thirdStarted chan struct{}
	release      chan struct{}
}

func (fetcher *slotFetcher) FetchArticle(ctx context.Context, _ sourcemodels.SourceConfigurationWithSource) (ingestion.Result, error) {
	switch fetcher.calls.Add(1) {
	case 1:
		select {
		case <-fetcher.release:
		case <-ctx.Done():
			return ingestion.Result{}, ctx.Err()
		}
	case 3:
		close(fetcher.thirdStarted)
	}
	return ingestion.Result{Body: []byte(`<html><body><div class="body"><p>Complete article text.</p></div></body></html>`)}, nil
}

func (repository *fakeRepository) EnqueueMissingContentJobs(context.Context, int32) (int64, error) {
	return 0, nil
}

func (repository *fakeRepository) ReclaimStaleContentJobs(context.Context) (int64, error) {
	return 0, nil
}

func (repository *fakeRepository) ClaimBatch(_ context.Context, limit int32, _ time.Duration) ([]models.ClaimedJob, error) {
	repository.claimCalls++
	count := min(len(repository.claimed), int(limit))
	claimed := repository.claimed[:count]
	repository.claimed = repository.claimed[count:]
	return claimed, nil
}

func (*fakeRepository) Heartbeat(context.Context, models.ClaimedJob) error { return nil }

func (repository *fakeRepository) ContentIsSufficient(context.Context, uuid.UUID) (bool, error) {
	return repository.sufficient, nil
}

func (repository *fakeRepository) Complete(_ context.Context, work models.ClaimedJob) error {
	repository.completed = append(repository.completed, work.ID)
	return nil
}

func (repository *fakeRepository) Fail(_ context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error {
	repository.failures = append(repository.failures, failureRecord{id: work.ID, maxAttempts: maxAttempts, cause: cause})
	return nil
}

func (repository *fakeRepository) FailPermanently(_ context.Context, work models.ClaimedJob, cause string) error {
	repository.permanents = append(repository.permanents, failureRecord{id: work.ID, cause: cause})
	return nil
}

func (repository *fakeRepository) Defer(_ context.Context, work models.ClaimedJob, _ time.Duration, cause string) error {
	repository.deferred = append(repository.deferred, failureRecord{id: work.ID, cause: cause})
	return nil
}

func (repository *fakeRepository) ContentTarget(_ context.Context, id uuid.UUID) (models.ContentTarget, error) {
	if repository.targetErr != nil {
		return models.ContentTarget{}, repository.targetErr
	}
	target, ok := repository.targets[id]
	if !ok {
		return models.ContentTarget{}, fmt.Errorf("target %s: %w", id, pgx.ErrNoRows)
	}
	return target, nil
}

func (repository *fakeRepository) CommitContent(_ context.Context, work models.ClaimedJob, content string) (int64, error) {
	if repository.storeErr != nil {
		return 0, repository.storeErr
	}
	if repository.stored == nil {
		repository.stored = map[uuid.UUID]string{}
	}
	repository.stored[work.ArticleID] = content
	repository.completed = append(repository.completed, work.ID)
	return 1, nil
}

type fakeFetcher struct {
	body []byte
	err  error
	seen []sourcemodels.SourceConfigurationWithSource
}

func (fetcher *fakeFetcher) FetchArticle(_ context.Context, configuration sourcemodels.SourceConfigurationWithSource) (ingestion.Result, error) {
	fetcher.seen = append(fetcher.seen, configuration)
	if fetcher.err != nil {
		return ingestion.Result{}, fetcher.err
	}
	return ingestion.Result{Body: fetcher.body}, nil
}

type blockedError struct{}

type statusFailure int

func (failure statusFailure) Error() string     { return fmt.Sprintf("status %d", failure) }
func (failure statusFailure) HTTPStatus() int   { return int(failure) }
func (failure statusFailure) Retryable() bool   { return failure == 429 }
func (statusFailure) RetryAfter() time.Duration { return time.Minute }

func TestPublisherErrorsRemainDistinctFromExtractionFailures(t *testing.T) {
	for _, test := range []struct {
		status  int
		reason  string
		message string
	}{
		{401, "publisher_unauthorized", "rejected the request"},
		{403, "publisher_access_denied", "denied access"},
		{429, "publisher_throttled", "throttled"},
	} {
		err := publisherFailure("https://news.example/article?token=private", statusFailure(test.status))
		var failure ingestion.Failure
		if hydrationFailureReason(err) != test.reason || !strings.Contains(err.Error(), test.message) || !strings.Contains(err.Error(), "news.example") || strings.Contains(err.Error(), "private") || !errors.As(err, &failure) || failure.Retryable() != (test.status == 429) {
			t.Fatalf("publisher error=%v reason=%s", err, hydrationFailureReason(err))
		}
	}
	if reason := hydrationFailureReason(fmt.Errorf("%w: no article text", errContentExtraction)); reason != "content_extraction_failed" {
		t.Fatalf("reason=%s", reason)
	}
}

func (blockedError) Error() string   { return "request blocked" }
func (blockedError) Retryable() bool { return false }
func (blockedError) RetryAfter() time.Duration {
	return 0
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
}

const longText = "The Federal Reserve held its benchmark interest rate steady today, " +
	"signaling that policymakers want to see more evidence that inflation is " +
	"returning to target before easing further. In the statement released " +
	"Wednesday, the committee noted that growth remains solid and the labor " +
	"market is still tight, while price pressures have continued to moderate " +
	"over the past several months. Officials reiterated their data-dependent " +
	"approach and declined to commit to the timing of any future change."

func configuredTarget(contentSelector string) models.ContentTarget {
	config := map[string]any{
		"url": "https://example.com/listing",
		"selectors": map[string]any{
			"item":  "li",
			"title": "a",
		},
	}
	if contentSelector != "" {
		config["selectors"].(map[string]any)["content"] = contentSelector
	}
	encoded, _ := json.Marshal(config)
	return models.ContentTarget{
		ArticleID:         uuid.New(),
		ArticleURL:        "https://example.com/article",
		SourceID:          uuid.New(),
		ConfigurationID:   uuid.New(),
		ConfigurationType: "web",
		Config:            encoded,
		SourceName:        "Test Source",
		SourceType:        "news",
	}
}

func TestCycleHydratesClaimedArticle(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget(".body")
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 1}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}
	fetcher := &fakeFetcher{body: []byte(`<html><body><div class="body"><p>Full story.</p></div></body></html>`)}

	err := NewJob(repository, fetcher, testLogger()).cycle(t.Context())
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if got := repository.stored[target.ArticleID]; got != "<p>Full story.</p>" {
		t.Errorf("stored content = %q, want the selected body", got)
	}
	if len(repository.completed) != 1 || repository.completed[0] != workID {
		t.Errorf("completed = %v, want job %s", repository.completed, workID)
	}
	if len(repository.failures) != 0 || len(repository.permanents) != 0 {
		t.Errorf("failures = %d, permanents = %d, want none", len(repository.failures), len(repository.permanents))
	}

	request := fetcher.seen[0]
	if request.SourceName != "Test Source" || request.Type != "web" {
		t.Errorf("fetch configuration = %+v, want the source's web configuration", request)
	}
	var document map[string]any
	if err := json.Unmarshal(request.Config, &document); err != nil {
		t.Fatalf("fetch config JSON: %v", err)
	}
	if document["url"] != target.ArticleURL {
		t.Errorf("request url = %v, want the article URL", document["url"])
	}
}

func TestCycleSelectorPicksDensestBlockAndStripsChrome(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget(".m-block--text")
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 1}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}
	body := `<html><body>
		<nav class="m-block--text"><p>Menu</p></nav>
		<div class="m-block--text"><p>` + longText + `</p><p>` + longText + `</p></div>
		<footer class="m-block--text"><p>Footer</p></footer>
	</body></html>`
	fetcher := &fakeFetcher{body: []byte(body)}

	err := NewJob(repository, fetcher, testLogger()).cycle(t.Context())
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	got := repository.stored[target.ArticleID]
	if !strings.Contains(got, longText[:40]) {
		t.Errorf("stored content = %q, want the densest block's paragraphs", got)
	}
	if strings.Contains(got, "Menu") || strings.Contains(got, "Footer") {
		t.Errorf("stored content = %q, must not include nav or footer", got)
	}
}

func TestCycleSelectorMissFallsBackToGeneric(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget(".gone")
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 1}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}
	body := `<html><body><article><p>` + longText + `</p></article></body></html>`
	fetcher := &fakeFetcher{body: []byte(body)}

	err := NewJob(repository, fetcher, testLogger()).cycle(t.Context())
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	got := repository.stored[target.ArticleID]
	if !strings.Contains(got, longText[:40]) {
		t.Errorf("stored content = %q, want the generic article body after a selector miss", got)
	}
	if len(repository.completed) != 1 {
		t.Errorf("completed = %v, want the claimed job", repository.completed)
	}
}

func TestCyclePermanentlyFailsMissingArticle(t *testing.T) {
	workID := uuid.New()
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: uuid.New(), Attempts: 1}},
	}

	err := NewJob(repository, &fakeFetcher{}, testLogger()).cycle(t.Context())
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if len(repository.permanents) != 1 || repository.permanents[0].id != workID {
		t.Fatalf("permanents = %+v, want the claimed job", repository.permanents)
	}
	if len(repository.failures) != 0 {
		t.Errorf("failures = %+v, want none", repository.failures)
	}
}

func TestCycleHydratesWithoutContentSelector(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget("")
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 1}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}
	fetcher := &fakeFetcher{body: []byte(
		`<html><body><article><p>` + longText + `</p></article></body></html>`,
	)}

	err := NewJob(repository, fetcher, testLogger()).cycle(t.Context())
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if got := repository.stored[target.ArticleID]; !strings.Contains(got, longText) {
		t.Errorf("stored content = %q, want it to contain the article text", got)
	}
	if len(repository.completed) != 1 {
		t.Errorf("completed = %v, want the claimed job", repository.completed)
	}
	if len(repository.failures) != 0 || len(repository.permanents) != 0 {
		t.Errorf("failures = %d, permanents = %d, want none", len(repository.failures), len(repository.permanents))
	}
}

func TestCycleBacksOffWhenGenericExtractionIsThin(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget("")
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 1}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}

	err := NewJob(repository, &fakeFetcher{body: []byte("<html></html>")}, testLogger()).cycle(t.Context())
	if err == nil {
		t.Fatal("cycle error = nil, want the thin-extraction cause joined with the backoff record")
	}
	if len(repository.failures) != 1 {
		t.Fatalf("failures = %+v, want one (a heuristic miss may succeed on retry)", repository.failures)
	}
	if len(repository.permanents) != 0 {
		t.Errorf("permanents = %+v, want none", repository.permanents)
	}
	if len(repository.completed) != 0 || len(repository.stored) != 0 {
		t.Errorf("completed = %v stored = %v, want none", repository.completed, repository.stored)
	}
}

func TestCycleFetchesArticlePageAsWebEvenFromRSSConfig(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget("")
	target.ConfigurationType = "rss"
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 1}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}
	fetcher := &fakeFetcher{body: []byte(
		`<html><body><article><p>` + longText + `</p></article></body></html>`,
	)}

	err := NewJob(repository, fetcher, testLogger()).cycle(t.Context())
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if request := fetcher.seen[0]; request.Type != "web" {
		t.Errorf("fetch type = %q, want web (the article page is fetched as a page, not parsed as a feed)", request.Type)
	}
}

func TestCyclePermanentlyFailsWhenSelectorMatchesNothing(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget(".body")
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 1}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}

	err := NewJob(repository, &fakeFetcher{body: []byte(`<html><body><p>Markup changed.</p></body></html>`)}, testLogger()).cycle(t.Context())
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if len(repository.permanents) != 1 {
		t.Fatalf("permanents = %+v, want one", repository.permanents)
	}
	if len(repository.completed) != 0 {
		t.Errorf("completed = %v, want none", repository.completed)
	}
}

func TestCycleSendsFetchFailureBackWithBackoff(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget(".body")
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 2}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}

	err := NewJob(repository, &fakeFetcher{err: errors.New("provider returned status 503")}, testLogger()).cycle(t.Context())
	if err == nil {
		t.Fatal("cycle error = nil, want the fetch failure joined with the backoff record")
	}
	if len(repository.failures) != 1 {
		t.Fatalf("failures = %+v, want one", repository.failures)
	}
	if repository.failures[0].maxAttempts != maxAttempts {
		t.Errorf("maxAttempts = %d, want %d", repository.failures[0].maxAttempts, maxAttempts)
	}
	if len(repository.permanents) != 0 {
		t.Errorf("permanents = %+v, want none", repository.permanents)
	}
}

func TestCycleFailsBlockedFetchPermanently(t *testing.T) {
	workID := uuid.New()
	target := configuredTarget(".body")
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: target.ArticleID, Attempts: 1}},
		targets: map[uuid.UUID]models.ContentTarget{target.ArticleID: target},
	}

	err := NewJob(repository, &fakeFetcher{err: blockedError{}}, testLogger()).cycle(t.Context())
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if len(repository.permanents) != 1 {
		t.Fatalf("permanents = %+v, want one", repository.permanents)
	}
	if len(repository.failures) != 0 {
		t.Errorf("failures = %+v, want none", repository.failures)
	}
}

func TestWakeNeverBlocksWhenACycleIsAlreadyPending(t *testing.T) {
	job := NewJob(&fakeRepository{}, &fakeFetcher{}, testLogger())
	job.Wake()
	job.Wake()
}

func TestRunStopsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := NewJob(&fakeRepository{}, &fakeFetcher{}, testLogger()).Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error = %v, want context.Canceled", err)
	}
}

func TestPublisherPauseTerminalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		reason    string
		deferrals int32
	}{{"publisher_access_blocked", 0}, {"publisher_throttled", maxAttempts - 1}} {
		work := models.ClaimedJob{ID: uuid.New(), ArticleID: uuid.New(), Attempts: 1, Deferrals: tc.deferrals}
		repository := &fakeRepository{}
		stats := cycleStats{}
		err := NewJob(repository, &fakeFetcher{}, testLogger()).backoff(t.Context(), work, &stats, &circuitbreaker.PauseError{Reason: tc.reason, After: time.Minute})
		if err != nil || stats.failedPermanent != 1 || len(repository.permanents) != 1 || len(repository.deferred) != 0 {
			t.Fatalf("pause %s: %+v err=%v", tc.reason, stats, err)
		}
	}
}
