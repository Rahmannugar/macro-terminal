package hydration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/Rahmannugar/macro-terminal/server/internal/config"
	"github.com/Rahmannugar/macro-terminal/server/internal/hydration/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/Rahmannugar/macro-terminal/server/internal/ingestion"
	"github.com/Rahmannugar/macro-terminal/server/internal/normalization"
	sourcemodels "github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	cycleInterval  = 30 * time.Second
	maxAttempts    = 8
	maxCauseLength = 500
)

var errContentExtraction = errors.New("article content extraction failed")

type Repository interface {
	EnqueueMissingContentJobs(ctx context.Context, limit int32) (int64, error)
	ReclaimStaleContentJobs(ctx context.Context) (int64, error)
	ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error)
	Heartbeat(ctx context.Context, work models.ClaimedJob) error
	Complete(ctx context.Context, work models.ClaimedJob) error
	Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error
	Defer(ctx context.Context, work models.ClaimedJob, delay time.Duration, cause string) error
	FailPermanently(ctx context.Context, work models.ClaimedJob, cause string) error
	ContentIsSufficient(ctx context.Context, id uuid.UUID) (bool, error)
	ContentTarget(ctx context.Context, id uuid.UUID) (models.ContentTarget, error)
	CommitContent(ctx context.Context, work models.ClaimedJob, content string) (int64, error)
}

type Fetcher interface {
	FetchArticle(ctx context.Context, configuration sourcemodels.SourceConfigurationWithSource) (ingestion.Result, error)
}

type Job struct {
	Limits     config.Worker
	repository Repository
	fetcher    Fetcher
	logger     *slog.Logger
	wake       chan struct{}
}

func NewJob(repository Repository, fetcher Fetcher, logger *slog.Logger) *Job {
	return &Job{
		Limits:     config.DefaultWorker(),
		repository: repository,
		fetcher:    fetcher,
		logger:     logger,
		wake:       make(chan struct{}, 1),
	}
}

func (job *Job) Wake() {
	select {
	case job.wake <- struct{}{}:
	default:
	}
}

func (job *Job) Run(ctx context.Context) error {
	job.Wake()
	ticker := time.NewTicker(cycleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-job.wake:
		}
		if err := job.cycle(ctx); err != nil && !errors.Is(err, context.Canceled) {
			job.logger.ErrorContext(ctx,
				"Content hydration cycle failed",
				"event", "hydration.cycle_failed",
				"error", err,
			)
		}
	}
}

type cycleStats struct {
	reclaimed       int64
	enqueued        int64
	claimed         int
	hydrated        int64
	failedBackoff   int
	failedPermanent int
	deferred        int
}

func (job *Job) cycle(ctx context.Context) error {
	stats := cycleStats{}

	reclaimed, err := job.repository.ReclaimStaleContentJobs(ctx)
	if err != nil {
		return err
	}
	stats.reclaimed = reclaimed

	enqueued, err := job.repository.EnqueueMissingContentJobs(ctx, job.Limits.Enqueue)
	if err != nil {
		return err
	}
	stats.enqueued = enqueued
	if enqueued == int64(job.Limits.Enqueue) {
		job.Wake()
	}
	if enqueued > 0 {
		job.logger.InfoContext(ctx,
			"Queued articles awaiting content hydration",
			"event", "hydration.backfilled",
			"articles", enqueued,
		)
	}

	stats.claimed, err = joblease.Drain(ctx, int(job.Limits.Claim), job.Limits.Hydration,
		func(ctx context.Context, limit int32) ([]models.ClaimedJob, error) {
			return job.repository.ClaimBatch(ctx, limit, job.Limits.HydrationTimeout)
		}, job.runClaim, func(item cycleStats) {
			stats.hydrated += item.hydrated
			stats.failedBackoff += item.failedBackoff
			stats.failedPermanent += item.failedPermanent
			stats.deferred += item.deferred
		})
	if stats.claimed == int(job.Limits.Claim) {
		job.Wake()
	}
	if stats.claimed > 0 || stats.reclaimed > 0 {
		job.logCycle(ctx, stats)
	}
	return err
}

func (job *Job) runClaim(ctx context.Context, work models.ClaimedJob) (cycleStats, error) {
	var stats cycleStats
	defer telemetry.Processed(ctx, "hydration", time.Now(), 1)
	err := joblease.Run(ctx, job.Limits.HydrationTimeout, func(ctx context.Context) error {
		return job.repository.Heartbeat(ctx, work)
	}, func(ctx context.Context) error {
		return job.process(ctx, work, &stats)
	})
	if err != nil && ctx.Err() == nil {
		job.logger.ErrorContext(ctx, "Article job handling failed", "event", "hydration.job_error", "outbox_id", work.ID.String(), "error", err)
	}
	return stats, err
}

func (job *Job) process(
	ctx context.Context,
	work models.ClaimedJob,
	stats *cycleStats,
) error {
	if work.Attempts > 1 {
		sufficient, err := job.repository.ContentIsSufficient(ctx, work.ArticleID)
		if err != nil {
			return job.backoff(ctx, work, stats, err)
		}
		if sufficient {
			if err := job.repository.Complete(ctx, work); err != nil {
				return err
			}
			telemetry.Transition(ctx, "hydration", "reconciled", 1)
			return nil
		}
	}
	if work.Attempts > maxAttempts {
		if err := job.repository.FailPermanently(ctx, work, "hydration attempt budget exhausted after interrupted execution"); err != nil {
			return err
		}
		stats.failedPermanent++
		return nil
	}
	target, err := job.repository.ContentTarget(ctx, work.ArticleID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			stats.failedPermanent++
			job.logger.WarnContext(ctx,
				"Content job references a missing article",
				"event", "hydration.failed",
				"outbox_id", work.ID.String(),
				"article_id", work.ArticleID.String(),
				"reason", "article_missing",
			)
			return job.repository.FailPermanently(ctx, work,
				truncate(fmt.Sprintf("article %s not found", work.ArticleID), maxCauseLength))
		}
		return job.backoff(ctx, work, stats, err)
	}

	selector := normalization.ParseSelectors(target.Config).Content

	request, err := articleRequest(target)
	if err != nil {
		stats.failedPermanent++
		return job.repository.FailPermanently(ctx, work,
			truncate(err.Error(), maxCauseLength))
	}

	result, err := job.fetcher.FetchArticle(ctx, request)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		err = publisherFailure(target.ArticleURL, err)
		if _, paused := circuitbreaker.Paused(err); paused {
			return job.backoff(ctx, work, stats, err)
		}
		var failure ingestion.Failure
		if errors.As(err, &failure) && !failure.Retryable() {
			stats.failedPermanent++
			job.logger.WarnContext(ctx,
				"Article page fetch is not retryable",
				"event", "hydration.failed",
				"reason", hydrationFailureReason(err),
				"outbox_id", work.ID.String(),
				"article_id", work.ArticleID.String(),
				"error", truncate(err.Error(), maxCauseLength),
			)
			return job.repository.FailPermanently(ctx, work,
				truncate(err.Error(), maxCauseLength))
		}
		return job.backoff(ctx, work, stats, err)
	}

	content, err := extractContent(result.Body, selector, target.ArticleURL)
	if err != nil {
		err = fmt.Errorf("%w: %w", errContentExtraction, err)
		if selector == "" {
			// Generic extraction is a heuristic: a thin or badly marked-up
			// page may extract better on a later attempt.
			return job.backoff(ctx, work, stats, err)
		}
		stats.failedPermanent++
		job.logger.WarnContext(ctx,
			"Article page content could not be extracted",
			"event", "hydration.failed",
			"outbox_id", work.ID.String(),
			"article_id", work.ArticleID.String(),
			"selector", selector,
			"reason", "content_extraction_failed",
			"error", truncate(err.Error(), maxCauseLength),
		)
		return job.repository.FailPermanently(ctx, work,
			truncate(err.Error(), maxCauseLength))
	}

	stored, err := job.repository.CommitContent(ctx, work, content)
	if err != nil {
		return job.backoff(ctx, work, stats, err)
	}
	stats.hydrated += stored

	job.logger.InfoContext(ctx,
		"Article content hydrated",
		"event", "hydration.completed",
		"outbox_id", work.ID.String(),
		"article_id", work.ArticleID.String(),
		"stored", stored,
	)
	return nil
}

func (job *Job) backoff(
	ctx context.Context,
	work models.ClaimedJob,
	stats *cycleStats,
	cause error,
) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if errors.Is(cause, joblease.ErrLost) {
		return cause
	}
	if pause, ok := circuitbreaker.Paused(cause); ok {
		if pause.Reason == "publisher_access_blocked" || ((pause.Reason == "publisher_throttled" || pause.Reason == "provider_unavailable") && work.Deferrals >= maxAttempts-1) {
			stats.failedPermanent++
			job.logger.WarnContext(ctx, "Stopped article fetching for unavailable publisher", "event", "hydration.failed", "reason", pause.Reason, "outbox_id", work.ID.String(), "article_id", work.ArticleID.String(), "deferrals", work.Deferrals)
			return job.repository.FailPermanently(ctx, work, truncate(cause.Error(), maxCauseLength))
		}
		stats.deferred++
		job.logger.InfoContext(ctx, "Article fetching paused for publisher", "event", "hydration.deferred", "outbox_id", work.ID.String(), "article_id", work.ArticleID.String(), "reason", pause.Reason, "dependency_scope", pause.Scope, "retry_after_seconds", pause.After.Seconds())
		return job.repository.Defer(ctx, work, pause.After, truncate(cause.Error(), maxCauseLength))
	}
	if work.Attempts >= maxAttempts {
		stats.failedPermanent++
	} else {
		stats.failedBackoff++
	}
	job.logger.WarnContext(ctx,
		"Content hydration attempt failed",
		"event", "hydration.failed",
		"reason", hydrationFailureReason(cause),
		"outbox_id", work.ID.String(),
		"article_id", work.ArticleID.String(),
		"attempts", work.Attempts,
		"error", truncate(cause.Error(), maxCauseLength),
	)
	return errors.Join(cause, job.repository.Fail(ctx, work, maxAttempts, truncate(cause.Error(), maxCauseLength)))
}

type publisherError struct {
	cause  error
	host   string
	status int
	reason string
}

func (failure *publisherError) Error() string {
	action := "returned an HTTP error"
	switch failure.status {
	case 401:
		action = "rejected the request"
	case 403:
		action = "denied access"
	case 429:
		action = "throttled the request"
	}
	if failure.reason == "publisher_browser_challenge" {
		action = "requires a browser check"
	}
	if failure.reason == "publisher_authentication_required" {
		action = "requires authentication"
	}
	return fmt.Sprintf("publisher %s %s (HTTP %d)", failure.host, action, failure.status)
}

func (failure *publisherError) Unwrap() error { return failure.cause }

func publisherFailure(articleURL string, cause error) error {
	var status interface{ HTTPStatus() int }
	if !errors.As(cause, &status) || status.HTTPStatus() == 0 {
		return cause
	}
	reason := "publisher_error"
	switch status.HTTPStatus() {
	case 401:
		reason = "publisher_unauthorized"
	case 403:
		reason = "publisher_access_denied"
	case 429:
		reason = "publisher_throttled"
	}
	var classified interface{ FailureReason() string }
	if errors.As(cause, &classified) && classified.FailureReason() != "" {
		reason = classified.FailureReason()
	}
	parsed, _ := url.Parse(articleURL)
	host := "unknown"
	if parsed != nil {
		host = parsed.Hostname()
	}
	return &publisherError{cause: cause, host: host, status: status.HTTPStatus(), reason: reason}
}

func hydrationFailureReason(err error) string {
	var publisher *publisherError
	if errors.As(err, &publisher) {
		return publisher.reason
	}
	if errors.Is(err, ingestion.ErrCircuitOpen) {
		return "publisher_circuit_open"
	}
	if errors.Is(err, errContentExtraction) {
		return "content_extraction_failed"
	}
	return "content_processing_failed"
}

func (job *Job) logCycle(ctx context.Context, stats cycleStats) {
	job.logger.InfoContext(ctx,
		"Content hydration cycle finished",
		"event", "hydration.cycle",
		"reclaimed", stats.reclaimed,
		"enqueued", stats.enqueued,
		"claimed", stats.claimed,
		"hydrated", stats.hydrated,
		"failed_backoff", stats.failedBackoff,
		"failed_permanent", stats.failedPermanent,
		"deferred", stats.deferred,
	)
}

// articleRequest points the shared ingestion fetcher at the article's own
// page: the source's configuration supplies spacing and headers, with the
// request URL swapped for the article's. The page is fetched as a web page
// whatever the configuration's listing type is.
func articleRequest(target models.ContentTarget) (sourcemodels.SourceConfigurationWithSource, error) {
	var document map[string]any
	if err := json.Unmarshal(target.Config, &document); err != nil {
		return sourcemodels.SourceConfigurationWithSource{}, fmt.Errorf("decode source configuration: %w", err)
	}
	document["url"] = target.ArticleURL
	merged, err := json.Marshal(document)
	if err != nil {
		return sourcemodels.SourceConfigurationWithSource{}, fmt.Errorf("encode article request configuration: %w", err)
	}
	return sourcemodels.SourceConfigurationWithSource{
		SourceConfiguration: sourcemodels.SourceConfiguration{
			ID:       target.ConfigurationID,
			SourceID: target.SourceID,
			Type:     "web",
			Config:   merged,
		},
		SourceName: target.SourceName,
		SourceType: target.SourceType,
	}, nil
}

// extractContent pulls the article body in layers: the configured content
// selector when the source has one, then Readability (the Firefox Reader
// View algorithm), then the generic container heuristic. Each layer strips
// chrome before storing; a layer that produces nothing falls through to the
// next so a bad page shape never blocks hydration.
func extractContent(body []byte, selector string, pageURL string) (string, error) {
	if selector != "" {
		document, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
		if err == nil {
			if content, err := selectorContent(document, selector); err == nil {
				return content, nil
			}
		}
	}
	if content, err := readabilityContent(body, pageURL); err == nil {
		return content, nil
	}
	document, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("parse article page: %w", err)
	}
	return extractGenericContent(document)
}

// selectorContent extracts from the configured content selector. Chrome is
// stripped, but the text floor is not applied — the source explicitly
// configured this selector, so its length is trusted. A miss or an empty
// after-chrome result is rejected so the caller can fall back.
func selectorContent(document *goquery.Document, selector string) (string, error) {
	matches := document.Find(selector)
	if matches.Length() == 0 {
		return "", fmt.Errorf("no element matches content selector %q", selector)
	}
	var best *goquery.Selection
	matches.Each(func(_ int, node *goquery.Selection) {
		if paragraphTextLength(node) > paragraphTextLength(best) {
			best = node
		}
	})
	clone := best.Clone()
	clone.Find(chromeSelectors).Remove()
	html, err := clone.Html()
	if err != nil {
		return "", fmt.Errorf("read content element: %w", err)
	}
	content := strings.TrimSpace(html)
	if content == "" {
		return "", fmt.Errorf("content selector %q matched only page chrome", selector)
	}
	return content, nil
}

// paragraphTextLength sums the plain text inside direct paragraph elements.
// Scoring by paragraph text — rather than total text — keeps link lists,
// nav blocks, and dialog shells from outscoring the real article body.
func paragraphTextLength(node *goquery.Selection) int {
	if node == nil || node.Length() == 0 {
		return 0
	}
	total := 0
	node.Find("p").Each(func(_ int, paragraph *goquery.Selection) {
		total += len(strings.TrimSpace(paragraph.Text()))
	})
	return total
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
