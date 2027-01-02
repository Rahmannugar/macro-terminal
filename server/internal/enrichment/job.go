package enrichment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/Rahmannugar/macro-terminal/server/internal/ai"
	"github.com/Rahmannugar/macro-terminal/server/internal/config"
	"github.com/Rahmannugar/macro-terminal/server/internal/enrichment/models"
	entitymodels "github.com/Rahmannugar/macro-terminal/server/internal/entities/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	cycleInterval  = 30 * time.Second
	maxAttempts    = 8
	maxCauseLength = 500
)

type Repository interface {
	EnqueueMissingArticles(ctx context.Context, limit int32) (int64, error)
	ReclaimStaleEnrichmentJobs(ctx context.Context) (int64, error)
	ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error)
	Heartbeat(ctx context.Context, attemptID uuid.UUID) error
	Complete(ctx context.Context, work models.ClaimedJob) error
	Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error
	Defer(ctx context.Context, work models.ClaimedJob, delay time.Duration, cause string) error
	FailPermanently(ctx context.Context, work models.ClaimedJob, cause string) error
	Article(ctx context.Context, id uuid.UUID) (models.Article, error)
	ArticleEnrichment(ctx context.Context, articleID uuid.UUID) (models.StoredEnrichment, bool, error)
	CommitEnrichment(ctx context.Context, work models.ClaimedJob, model string, result json.RawMessage) (bool, error)
}

type EntityLister interface {
	ListEntities(ctx context.Context) ([]entitymodels.Entity, error)
}

type Job struct {
	Limits     config.Worker
	repository Repository
	entities   EntityLister
	enricher   ai.Enricher
	model      string
	enabled    bool
	logger     *slog.Logger
	wake       chan struct{}
}

func NewJob(
	repository Repository,
	entities EntityLister,
	enricher ai.Enricher,
	model string,
	enabled bool,
	logger *slog.Logger,
) *Job {
	return &Job{
		Limits:     config.DefaultWorker(),
		repository: repository,
		entities:   entities,
		enricher:   enricher,
		model:      model,
		enabled:    enabled,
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
	if !job.enabled {
		job.logger.InfoContext(ctx,
			"AI enrichment disabled until an API key is configured",
			"event", "ai.enrichment.skipped",
			"reason", "missing_secret",
		)
		<-ctx.Done()
		return ctx.Err()
	}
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
				"AI enrichment cycle failed",
				"event", "ai.enrichment.cycle_failed",
				"error", err,
			)
		}
	}
}

type cycleStats struct {
	reclaimed       int64
	enqueued        int64
	claimed         int
	enriched        int
	skippedExisting int
	failedBackoff   int
	failedPermanent int
	deferred        int
}

func (job *Job) cycle(ctx context.Context) error {
	stats := cycleStats{}

	reclaimed, err := job.repository.ReclaimStaleEnrichmentJobs(ctx)
	if err != nil {
		return err
	}
	stats.reclaimed = reclaimed

	enqueued, err := job.repository.EnqueueMissingArticles(ctx, job.Limits.Enqueue)
	if err != nil {
		return err
	}
	stats.enqueued = enqueued
	if enqueued == int64(job.Limits.Enqueue) {
		job.Wake()
	}
	if enqueued > 0 {
		job.logger.InfoContext(ctx,
			"Queued articles awaiting enrichment",
			"event", "ai.enrichment.backfilled",
			"enqueued", enqueued,
		)
	}

	known, codes, err := job.entityUniverse(ctx)
	if err != nil {
		return err
	}

	total, err := joblease.DrainBatches(ctx, int(job.Limits.Claim), job.Limits.Enrichment, func() int { return job.Limits.EnrichmentParallel },
		func(ctx context.Context, limit int32) ([]models.ClaimedJob, error) {
			return job.repository.ClaimBatch(ctx, limit, job.Limits.EnrichmentTimeout)
		}, func(ctx context.Context, claimed []models.ClaimedJob, first bool) error {
			var local cycleStats
			if first {
				local = stats
			}
			local.claimed = len(claimed)
			started := time.Now()
			err := joblease.Run(ctx, job.Limits.EnrichmentTimeout, func(ctx context.Context) error {
				return job.repository.Heartbeat(ctx, claimed[0].AttemptID)
			}, func(ctx context.Context) error {
				return job.processBatch(ctx, claimed, known, codes, &local)
			})
			telemetry.Processed(ctx, "enrichment", started, len(claimed))
			return err
		})
	if total == 0 && stats.reclaimed > 0 {
		job.logCycle(ctx, &stats)
	}
	if total == int(job.Limits.Claim) {
		job.Wake()
	}
	return err
}

type pendingWork struct {
	work    models.ClaimedJob
	article models.Article
}

// processBatch fetches every claimed article, enriches them in a single
// provider call, then stores each result and completes its outbox row.
func (job *Job) processBatch(
	ctx context.Context,
	claimed []models.ClaimedJob,
	known map[string]struct{},
	codes []string,
	stats *cycleStats,
) error {
	articles := make([]pendingWork, 0, len(claimed))
	for _, work := range claimed {
		_, exists, err := job.repository.ArticleEnrichment(ctx, work.ArticleID)
		if err != nil {
			return err
		}
		if exists {
			if err := job.repository.Complete(ctx, work); err != nil {
				return err
			}
			stats.skippedExisting++
			telemetry.Transition(ctx, "enrichment", "reconciled", 1)
			continue
		}
		if work.Attempts > maxAttempts {
			if err := job.repository.FailPermanently(ctx, work, "enrichment attempt budget exhausted after interrupted execution"); err != nil {
				return err
			}
			stats.failedPermanent++
			continue
		}
		article, err := job.repository.Article(ctx, work.ArticleID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				stats.failedPermanent++
				job.logger.WarnContext(ctx,
					"Enrichment payload references a missing article",
					"event", "ai.enrichment.failed",
					"outbox_id", work.ID,
					"article_id", work.ArticleID,
					"reason", "article_missing",
				)
				if err := job.repository.FailPermanently(ctx, work, "article not found"); err != nil {
					return err
				}
				continue
			}
			stats.failedBackoff++
			loadErr := err
			if err := job.repository.Fail(ctx, work, maxAttempts, truncate(loadErr.Error(), maxCauseLength)); err != nil {
				return err
			}
			return loadErr
		}
		articles = append(articles, pendingWork{work: work, article: article})
	}

	if len(articles) == 0 {
		job.logCycle(ctx, stats)
		return nil
	}

	inputs := make([]ai.EnrichInput, len(articles))
	for i, item := range articles {
		inputs[i] = ai.EnrichInput{Title: item.article.Title, Content: item.article.Content}
	}

	started := time.Now()
	codes, known = boundedCodes(inputs, codes, known)
	results, err := job.enricher.BatchEnrich(ctx, ai.BatchEnrichInput{
		Articles:    inputs,
		EntityCodes: codes,
	})
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		return job.failBatch(ctx, articles, stats, err)
	}
	if len(results) != len(articles) {
		err := fmt.Errorf("provider returned %d results for %d articles", len(results), len(articles))
		return job.failBatch(ctx, articles, stats, err)
	}

	var processErr error
	for i, item := range articles {
		clean, report := sanitize(results[i], known)
		result, err := json.Marshal(clean)
		if err != nil {
			stats.failedBackoff++
			if err := job.repository.Fail(ctx, item.work, maxAttempts, truncate(err.Error(), maxCauseLength)); err != nil && processErr == nil {
				processErr = err
			}
			continue
		}
		stored, err := job.repository.CommitEnrichment(ctx, item.work, job.model, result)
		if err != nil {
			processErr = errors.Join(processErr, err)
			if !errors.Is(err, joblease.ErrLost) && ctx.Err() == nil {
				processErr = errors.Join(processErr, job.repository.Fail(ctx, item.work, maxAttempts, truncate(err.Error(), maxCauseLength)))
			}
			continue
		}
		if stored {
			stats.enriched++
		} else {
			stats.skippedExisting++
		}
		job.logger.InfoContext(ctx,
			"Article enriched",
			"event", "ai.enrichment.completed",
			"outbox_id", item.work.ID,
			"article_id", item.article.ID,
			"model", job.model,
			"entities", len(clean.Entities),
			"topics", len(clean.Topics),
			"concepts", len(clean.Concepts),
			"unknown_entities", report.UnknownEntities,
			"dropped_values", report.Dropped,
			"stored", stored,
		)
	}

	job.logger.InfoContext(ctx,
		"Batch enrichment completed",
		"event", "ai.enrichment.batch_completed",
		"batch_size", len(articles),
		"duration_ms", time.Since(started).Milliseconds(),
	)
	job.logCycle(ctx, stats)
	return processErr
}

func (job *Job) failBatch(
	ctx context.Context,
	articles []pendingWork,
	stats *cycleStats,
	cause error,
) error {
	for _, item := range articles {
		if deferred, ok := ai.ProviderDeferral(cause); ok {
			stats.deferred++
			job.logger.InfoContext(ctx, "AI enrichment waiting for provider", "event", "ai.enrichment.deferred", "outbox_id", item.work.ID.String(), "article_id", item.article.ID.String(), "reason", deferred.Reason, "retry_after_seconds", deferred.Delay.Seconds())
			if err := job.repository.Defer(ctx, item.work, deferred.Delay, truncate(cause.Error(), maxCauseLength)); err != nil {
				return err
			}
			continue
		}
		if item.work.Attempts >= maxAttempts {
			stats.failedPermanent++
		} else {
			stats.failedBackoff++
		}
		job.logger.WarnContext(ctx,
			"Enrichment attempt failed",
			"event", "ai.enrichment.failed",
			"outbox_id", item.work.ID,
			"article_id", item.article.ID,
			"attempts", item.work.Attempts,
			"error", truncate(cause.Error(), maxCauseLength),
		)
		if err := job.repository.Fail(ctx, item.work, maxAttempts, truncate(cause.Error(), maxCauseLength)); err != nil {
			return err
		}
	}
	return nil
}

// Reserve the first slots for explicitly mentioned codes if the catalog
// grows beyond the per-batch byte budget. Validate against the same shortlist.
func boundedCodes(inputs []ai.EnrichInput, codes []string, known map[string]struct{}) ([]string, map[string]struct{}) {
	const budget = 1024
	size := 0
	for _, code := range codes {
		size += len(code) + 2
	}
	if size <= budget {
		return codes, known
	}
	mentions := map[string]bool{}
	for _, a := range inputs {
		for _, word := range strings.FieldsFunc(strings.ToUpper(a.Title+" "+a.Content), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			mentions[word] = true
		}
	}
	subset := map[string]struct{}{}
	var list []string
	size = 0
	for _, priority := range []bool{true, false} {
		for _, code := range codes {
			if mentions[code] != priority || size+len(code)+2 > budget {
				continue
			}
			list = append(list, code)
			subset[code] = struct{}{}
			size += len(code) + 2
		}
	}
	return list, subset
}

func (job *Job) entityUniverse(ctx context.Context) (map[string]struct{}, []string, error) {
	entities, err := job.entities.ListEntities(ctx)
	if err != nil {
		return nil, nil, err
	}
	known := make(map[string]struct{}, len(entities))
	codes := make([]string, 0, len(entities))
	for _, entity := range entities {
		if _, exists := known[entity.Code]; exists {
			continue
		}
		known[entity.Code] = struct{}{}
		codes = append(codes, entity.Code)
	}
	return known, codes, nil
}

func (job *Job) logCycle(ctx context.Context, stats *cycleStats) {
	job.logger.InfoContext(ctx,
		"AI enrichment cycle finished",
		"event", "ai.enrichment.cycle",
		"reclaimed", stats.reclaimed,
		"enqueued", stats.enqueued,
		"claimed", stats.claimed,
		"enriched", stats.enriched,
		"skipped_existing", stats.skippedExisting,
		"failed_backoff", stats.failedBackoff,
		"failed_permanent", stats.failedPermanent,
		"deferred", stats.deferred,
	)
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
