package repositories

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/hydration/models"
	hydrationdb "github.com/Rahmannugar/macro-terminal/server/internal/hydration/repositories/generated"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/cache"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct {
	pool    *pgxpool.Pool
	queries *hydrationdb.Queries
	store   *cache.JSONStore
}

func NewRepository(pool *pgxpool.Pool, store *cache.JSONStore) *Repository {
	return &Repository{pool: pool, queries: hydrationdb.New(pool), store: store}
}

func (repository *Repository) EnqueueMissingContentJobs(ctx context.Context, limit int32) (int64, error) {
	queued, err := repository.queries.EnqueueMissingContentJobs(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("enqueue missing content jobs: %w", err)
	}
	telemetry.Transition(ctx, "hydration", "enqueued", queued)
	return queued, nil
}

func (repository *Repository) ReclaimStaleContentJobs(ctx context.Context) (int64, error) {
	reclaimed, err := repository.queries.ReclaimStaleContentJobs(ctx, joblease.RecoveryGrace.Seconds())
	if err != nil {
		return 0, fmt.Errorf("reclaim stale content jobs: %w", err)
	}
	if reclaimed > 0 {
		telemetry.Transition(ctx, "hydration", "reclaimed", reclaimed)
	}
	return reclaimed, nil
}

func (repository *Repository) ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error) {
	attemptID := uuid.New()
	rows, err := repository.queries.ClaimContentBatch(ctx, hydrationdb.ClaimContentBatchParams{
		ClaimID: attemptID, BatchLimit: limit, LeaseSeconds: joblease.LeaseDuration.Seconds(), TimeoutSeconds: timeout.Seconds(),
	})
	if err != nil {
		return nil, fmt.Errorf("claim content batch: %w", err)
	}
	claimed := make([]models.ClaimedJob, 0, len(rows))
	for _, row := range rows {
		telemetry.Claimed(ctx, "hydration", row.WaitSeconds)
		claimed = append(claimed, models.ClaimedJob{
			ID:        row.ID,
			AttemptID: attemptID,
			ArticleID: row.ArticleID,
			Attempts:  row.Attempts, Deferrals: row.Deferrals,
		})
	}
	return claimed, nil
}

func (repository *Repository) Heartbeat(ctx context.Context, work models.ClaimedJob) error {
	rows, err := repository.queries.HeartbeatContentClaim(ctx, hydrationdb.HeartbeatContentClaimParams{
		ID: work.ID, ClaimID: work.AttemptID, LeaseSeconds: joblease.LeaseDuration.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("heartbeat hydration claim: %w", err)
	}
	if rows == 0 {
		return joblease.ErrLost
	}
	return nil
}

func (repository *Repository) Complete(ctx context.Context, work models.ClaimedJob) error {
	status, err := complete(ctx, repository.queries, work)
	if err != nil {
		return err
	}
	telemetry.JobResult(ctx, "hydration", status, work.ID)
	return nil
}

func complete(ctx context.Context, queries *hydrationdb.Queries, work models.ClaimedJob) (string, error) {
	status, err := queries.CompleteContentJob(ctx, hydrationdb.CompleteContentJobParams{ID: work.ID, ClaimID: work.AttemptID})
	if err != nil {
		return "", fmt.Errorf("complete content job: %w", claimError(err))
	}
	return status, nil
}

func claimError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return joblease.ErrLost
	}
	return err
}

func (repository *Repository) Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error {
	status, err := repository.queries.FailContentJob(ctx, hydrationdb.FailContentJobParams{
		ID: work.ID, ClaimID: work.AttemptID, MaxAttempts: maxAttempts, LastError: &cause,
	})
	if err != nil {
		return fmt.Errorf("fail content job: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "hydration", status, work.ID)
	return nil
}

func (repository *Repository) FailPermanently(ctx context.Context, work models.ClaimedJob, cause string) error {
	status, err := repository.queries.FailContentJobPermanently(ctx, hydrationdb.FailContentJobPermanentlyParams{
		ID: work.ID, ClaimID: work.AttemptID, LastError: &cause,
	})
	if err != nil {
		return fmt.Errorf("fail content job permanently: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "hydration", status, work.ID)
	return nil
}

func (repository *Repository) Defer(ctx context.Context, work models.ClaimedJob, delay time.Duration, cause string) error {
	_, err := repository.queries.DeferContentJob(ctx, hydrationdb.DeferContentJobParams{ID: work.ID, ClaimID: work.AttemptID, DelaySeconds: delay.Seconds(), Cause: &cause})
	if err == nil {
		telemetry.Transition(ctx, "hydration", "deferred", 1)
	}
	return claimError(err)
}

func (repository *Repository) ContentIsSufficient(ctx context.Context, id uuid.UUID) (bool, error) {
	return repository.queries.ContentIsSufficient(ctx, id)
}

func (repository *Repository) ContentTarget(ctx context.Context, id uuid.UUID) (models.ContentTarget, error) {
	row, err := repository.queries.GetContentTarget(ctx, id)
	if err != nil {
		return models.ContentTarget{}, fmt.Errorf("get content target: %w", err)
	}
	return models.ContentTarget{
		ArticleID:         row.ArticleID,
		ArticleURL:        row.ArticleUrl,
		SourceID:          row.SourceID,
		ConfigurationID:   row.ConfigurationID,
		ConfigurationType: row.ConfigurationType,
		Config:            row.Config,
		SourceName:        row.SourceName,
		SourceType:        row.SourceType,
	}, nil
}

func (repository *Repository) CommitContent(ctx context.Context, work models.ClaimedJob, content string) (int64, error) {
	var stored int64
	var status string
	err := pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
		queries := repository.queries.WithTx(tx)
		var err error
		status, err = complete(ctx, queries, work)
		if err != nil {
			return err
		}
		stored, err = queries.StoreArticleContent(ctx, hydrationdb.StoreArticleContentParams{ID: work.ArticleID, Content: &content})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("commit article content: %w", err)
	}
	telemetry.JobResult(ctx, "hydration", status, work.ID)
	if stored > 0 {
		_ = repository.store.Delete(ctx, cache.ArticleKey(work.ArticleID), cache.ExplainArticleKey(work.ArticleID))
	}
	return stored, nil
}
