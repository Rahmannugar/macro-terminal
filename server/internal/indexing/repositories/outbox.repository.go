package repositories

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/indexing/models"
	indexingdb "github.com/Rahmannugar/macro-terminal/server/internal/indexing/repositories/generated"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type OutboxRepository struct {
	pool    *pgxpool.Pool
	queries *indexingdb.Queries
}

func NewOutboxRepository(pool *pgxpool.Pool) *OutboxRepository {
	return &OutboxRepository{pool: pool, queries: indexingdb.New(pool)}
}

func (repository *OutboxRepository) EnqueueMissingIndexJobs(ctx context.Context, limit int32) (int64, error) {
	queued, err := repository.queries.EnqueueMissingIndexJobs(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("enqueue missing index jobs: %w", err)
	}
	telemetry.Transition(ctx, "indexing", "enqueued", queued)
	return queued, nil
}

func (repository *OutboxRepository) ReclaimStaleIndexJobs(ctx context.Context) (int64, error) {
	reclaimed, err := repository.queries.ReclaimStaleIndexJobs(ctx, joblease.RecoveryGrace.Seconds())
	if err != nil {
		return 0, fmt.Errorf("reclaim stale index jobs: %w", err)
	}
	if reclaimed > 0 {
		telemetry.Transition(ctx, "indexing", "reclaimed", reclaimed)
	}
	return reclaimed, nil
}

func (repository *OutboxRepository) ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error) {
	attemptID := uuid.New()
	rows, err := repository.queries.ClaimIndexBatch(ctx, indexingdb.ClaimIndexBatchParams{
		ClaimID: attemptID, BatchLimit: limit, LeaseSeconds: joblease.LeaseDuration.Seconds(), TimeoutSeconds: timeout.Seconds(),
	})
	if err != nil {
		return nil, fmt.Errorf("claim index batch: %w", err)
	}
	claimed := make([]models.ClaimedJob, 0, len(rows))
	for _, row := range rows {
		telemetry.Claimed(ctx, "indexing", row.WaitSeconds)
		claimed = append(claimed, models.ClaimedJob{
			ID:        row.ID,
			AttemptID: attemptID,
			ArticleID: row.ArticleID,
			Attempts:  row.Attempts,
			StartedAt: row.ClaimStartedAt.Time,
		})
	}
	return claimed, nil
}

func (repository *OutboxRepository) Heartbeat(ctx context.Context, attemptID uuid.UUID) error {
	rows, err := repository.queries.HeartbeatIndexClaim(ctx, indexingdb.HeartbeatIndexClaimParams{
		ClaimID: attemptID, LeaseSeconds: joblease.LeaseDuration.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("heartbeat index claim: %w", err)
	}
	if rows == 0 {
		return joblease.ErrLost
	}
	return nil
}

func (repository *OutboxRepository) Complete(ctx context.Context, work models.ClaimedJob) error {
	status, err := repository.queries.CompleteOutboxJob(ctx, indexingdb.CompleteOutboxJobParams{ID: work.ID, ClaimID: work.AttemptID})
	if err != nil {
		return fmt.Errorf("complete index job: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "indexing", status, work.ID)
	return nil
}

func claimError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return joblease.ErrLost
	}
	return err
}

func (repository *OutboxRepository) Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error {
	status, err := repository.queries.FailOutboxJob(ctx, indexingdb.FailOutboxJobParams{
		ID: work.ID, ClaimID: work.AttemptID, MaxAttempts: maxAttempts, LastError: &cause,
	})
	if err != nil {
		return fmt.Errorf("fail index job: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "indexing", status, work.ID)
	return nil
}

func (repository *OutboxRepository) FailPermanently(ctx context.Context, work models.ClaimedJob, cause string) error {
	status, err := repository.queries.FailOutboxJobPermanently(ctx, indexingdb.FailOutboxJobPermanentlyParams{
		ID: work.ID, ClaimID: work.AttemptID, LastError: &cause,
	})
	if err != nil {
		return fmt.Errorf("fail index job permanently: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "indexing", status, work.ID)
	return nil
}

func (repository *OutboxRepository) Defer(ctx context.Context, work models.ClaimedJob, delay time.Duration, cause string) error {
	_, err := repository.queries.DeferIndexJob(ctx, indexingdb.DeferIndexJobParams{ID: work.ID, ClaimID: work.AttemptID, DelaySeconds: delay.Seconds(), Cause: &cause})
	if err == nil {
		telemetry.Transition(ctx, "indexing", "deferred", 1)
	}
	return claimError(err)
}

func (repository *OutboxRepository) Article(ctx context.Context, id uuid.UUID) (models.Article, error) {
	row, err := repository.queries.GetArticleForIndexing(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.Article{}, fmt.Errorf("article %s: %w", id, pgx.ErrNoRows)
	}
	if err != nil {
		return models.Article{}, fmt.Errorf("get article for indexing: %w", err)
	}
	return models.Article{
		ID:          row.ID,
		Title:       row.Title,
		Content:     row.Content,
		PublishedAt: timeValue(row.PublishedAt),
	}, nil
}

func (repository *OutboxRepository) ReopenIndexJobs(ctx context.Context) (int64, error) {
	reopened, err := repository.queries.ReopenIndexJobs(ctx)
	if err != nil {
		return 0, fmt.Errorf("reopen index jobs: %w", err)
	}
	return reopened, nil
}

func timeValue(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	return &value.Time
}

func (repository *OutboxRepository) ArticlesForRebuild(ctx context.Context, after uuid.UUID, size int32) ([]models.Article, error) {
	rows, err := repository.queries.ArticlesForRebuild(ctx, indexingdb.ArticlesForRebuildParams{AfterID: after, PageSize: size})
	if err != nil {
		return nil, err
	}
	articles := make([]models.Article, 0, len(rows))
	for _, row := range rows {
		articles = append(articles, models.Article{ID: row.ID, Title: row.Title, Content: row.Content, PublishedAt: timeValue(row.PublishedAt)})
	}
	return articles, nil
}

func (repository *OutboxRepository) ReleaseEmbeddingPauses(ctx context.Context) (int64, error) {
	return repository.queries.ReleaseEmbeddingPauses(ctx)
}
