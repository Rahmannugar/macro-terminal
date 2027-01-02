package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/enrichment/models"
	enrichmentdb "github.com/Rahmannugar/macro-terminal/server/internal/enrichment/repositories/generated"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/cache"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type OutboxRepository struct {
	pool    *pgxpool.Pool
	queries *enrichmentdb.Queries
	store   *cache.JSONStore
}

func NewOutboxRepository(pool *pgxpool.Pool, store *cache.JSONStore) *OutboxRepository {
	return &OutboxRepository{pool: pool, queries: enrichmentdb.New(pool), store: store}
}

func (repository *OutboxRepository) EnqueueMissingArticles(ctx context.Context, limit int32) (int64, error) {
	queued, err := repository.queries.EnqueueMissingArticles(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("enqueue missing articles: %w", err)
	}
	telemetry.Transition(ctx, "enrichment", "enqueued", queued)
	return queued, nil
}

func (repository *OutboxRepository) ReclaimStaleEnrichmentJobs(ctx context.Context) (int64, error) {
	reclaimed, err := repository.queries.ReclaimStaleEnrichmentJobs(ctx, joblease.RecoveryGrace.Seconds())
	if err != nil {
		return 0, fmt.Errorf("reclaim stale enrichment jobs: %w", err)
	}
	if reclaimed > 0 {
		telemetry.Transition(ctx, "enrichment", "reclaimed", reclaimed)
	}
	return reclaimed, nil
}

func (repository *OutboxRepository) ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error) {
	attemptID := uuid.New()
	rows, err := repository.queries.ClaimEnrichmentBatch(ctx, enrichmentdb.ClaimEnrichmentBatchParams{
		ClaimID: attemptID, BatchLimit: limit, LeaseSeconds: joblease.LeaseDuration.Seconds(), TimeoutSeconds: timeout.Seconds(),
	})
	if err != nil {
		return nil, fmt.Errorf("claim enrichment batch: %w", err)
	}
	claimed := make([]models.ClaimedJob, 0, len(rows))
	for _, row := range rows {
		telemetry.Claimed(ctx, "enrichment", row.WaitSeconds)
		claimed = append(claimed, models.ClaimedJob{
			ID:        row.ID,
			AttemptID: attemptID,
			ArticleID: row.ArticleID,
			Attempts:  row.Attempts,
		})
	}
	return claimed, nil
}

func (repository *OutboxRepository) Heartbeat(ctx context.Context, attemptID uuid.UUID) error {
	rows, err := repository.queries.HeartbeatEnrichmentClaim(ctx, enrichmentdb.HeartbeatEnrichmentClaimParams{
		ClaimID: attemptID, LeaseSeconds: joblease.LeaseDuration.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("heartbeat enrichment claim: %w", err)
	}
	if rows == 0 {
		return joblease.ErrLost
	}
	return nil
}

func (repository *OutboxRepository) Complete(ctx context.Context, work models.ClaimedJob) error {
	status, err := complete(ctx, repository.queries, work)
	if err != nil {
		return err
	}
	telemetry.JobResult(ctx, "enrichment", status, work.ID)
	return nil
}

func complete(ctx context.Context, queries *enrichmentdb.Queries, work models.ClaimedJob) (string, error) {
	status, err := queries.CompleteOutboxJob(ctx, enrichmentdb.CompleteOutboxJobParams{ID: work.ID, ClaimID: work.AttemptID})
	if err != nil {
		return "", fmt.Errorf("complete enrichment job: %w", claimError(err))
	}
	return status, nil
}

func claimError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return joblease.ErrLost
	}
	return err
}

func (repository *OutboxRepository) Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error {
	status, err := repository.queries.FailOutboxJob(ctx, enrichmentdb.FailOutboxJobParams{
		ID: work.ID, ClaimID: work.AttemptID, MaxAttempts: maxAttempts, LastError: &cause,
	})
	if err != nil {
		return fmt.Errorf("fail enrichment job: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "enrichment", status, work.ID)
	return nil
}

func (repository *OutboxRepository) FailPermanently(ctx context.Context, work models.ClaimedJob, cause string) error {
	status, err := repository.queries.FailOutboxJobPermanently(ctx, enrichmentdb.FailOutboxJobPermanentlyParams{
		ID: work.ID, ClaimID: work.AttemptID, LastError: &cause,
	})
	if err != nil {
		return fmt.Errorf("fail enrichment job permanently: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "enrichment", status, work.ID)
	return nil
}

func (repository *OutboxRepository) Article(ctx context.Context, id uuid.UUID) (models.Article, error) {
	row, err := repository.queries.GetArticleForEnrichment(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.Article{}, fmt.Errorf("article %s: %w", id, pgx.ErrNoRows)
	}
	if err != nil {
		return models.Article{}, fmt.Errorf("get article for enrichment: %w", err)
	}
	return models.Article{ID: row.ID, Title: row.Title, Content: row.Content}, nil
}

func (repository *OutboxRepository) ArticleEnrichment(ctx context.Context, articleID uuid.UUID) (models.StoredEnrichment, bool, error) {
	row, err := repository.queries.GetArticleEnrichment(ctx, articleID)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.StoredEnrichment{}, false, nil
	}
	if err != nil {
		return models.StoredEnrichment{}, false, fmt.Errorf("get article enrichment: %w", err)
	}
	return models.StoredEnrichment{
		ID:        row.ID,
		ArticleID: row.ArticleID,
		Model:     row.Model,
		Result:    row.Result,
	}, true, nil
}

func (repository *OutboxRepository) StoreEnrichment(
	ctx context.Context,
	articleID uuid.UUID,
	model string,
	result json.RawMessage,
) (bool, error) {
	record := models.StoredEnrichment{ID: uuid.New(), ArticleID: articleID, Model: model, Result: result}
	stored, err := store(ctx, repository.queries, record)
	if stored {
		repository.cacheEnrichment(ctx, record)
	}
	return stored, err
}

func (repository *OutboxRepository) CommitEnrichment(ctx context.Context, work models.ClaimedJob, model string, result json.RawMessage) (bool, error) {
	record := models.StoredEnrichment{ID: uuid.New(), ArticleID: work.ArticleID, Model: model, Result: result}
	var stored bool
	var status string
	err := pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
		queries := repository.queries.WithTx(tx)
		var err error
		status, err = complete(ctx, queries, work)
		if err != nil {
			return err
		}
		stored, err = store(ctx, queries, record)
		if err == nil && stored {
			err = queries.LinkEnrichment(ctx, work.ArticleID)
		}
		return err
	})
	if err != nil {
		return false, err
	}
	telemetry.JobResult(ctx, "enrichment", status, work.ID)
	if stored {
		repository.cacheEnrichment(ctx, record)
	}
	return stored, nil
}

func store(ctx context.Context, queries *enrichmentdb.Queries, record models.StoredEnrichment) (bool, error) {
	rows, err := queries.StoreArticleEnrichment(ctx, enrichmentdb.StoreArticleEnrichmentParams(record))
	if err != nil {
		return false, fmt.Errorf("store article enrichment: %w", err)
	}
	return rows > 0, nil
}

func (repository *OutboxRepository) cacheEnrichment(ctx context.Context, record models.StoredEnrichment) {
	_ = repository.store.Set(ctx, cache.ArticleEnrichmentKey(record.ArticleID), record)
}

func (repository *OutboxRepository) Defer(ctx context.Context, work models.ClaimedJob, delay time.Duration, cause string) error {
	_, err := repository.queries.DeferEnrichmentJob(ctx, enrichmentdb.DeferEnrichmentJobParams{ID: work.ID, ClaimID: work.AttemptID, DelaySeconds: delay.Seconds(), Cause: &cause})
	if err == nil {
		telemetry.Transition(ctx, "enrichment", "deferred", 1)
	}
	return claimError(err)
}
