package repositories

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/clustering/models"
	clusteringdb "github.com/Rahmannugar/macro-terminal/server/internal/clustering/repositories/generated"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/cache"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct {
	created *models.StoryCluster
	inTx    bool
	pool    *pgxpool.Pool
	queries *clusteringdb.Queries
	store   *cache.JSONStore
}

func NewRepository(pool *pgxpool.Pool, store *cache.JSONStore) *Repository {
	return &Repository{pool: pool, queries: clusteringdb.New(pool), store: store}
}

func (repository *Repository) EnqueueMissingClusterJobs(ctx context.Context, limit int32) (int64, error) {
	queued, err := repository.queries.EnqueueMissingClusterJobs(ctx, limit)
	if err != nil {
		return 0, fmt.Errorf("enqueue missing cluster jobs: %w", err)
	}
	telemetry.Transition(ctx, "clustering", "enqueued", queued)
	return queued, nil
}

func (repository *Repository) ReclaimStaleClusterJobs(ctx context.Context) (int64, error) {
	reclaimed, err := repository.queries.ReclaimStaleClusterJobs(ctx, joblease.RecoveryGrace.Seconds())
	if err != nil {
		return 0, fmt.Errorf("reclaim stale cluster jobs: %w", err)
	}
	if reclaimed > 0 {
		telemetry.Transition(ctx, "clustering", "reclaimed", reclaimed)
	}
	return reclaimed, nil
}

func (repository *Repository) ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error) {
	attemptID := uuid.New()
	rows, err := repository.queries.ClaimClusterBatch(ctx, clusteringdb.ClaimClusterBatchParams{
		ClaimID: attemptID, BatchLimit: limit, LeaseSeconds: joblease.LeaseDuration.Seconds(), TimeoutSeconds: timeout.Seconds(),
	})
	if err != nil {
		return nil, fmt.Errorf("claim cluster batch: %w", err)
	}
	claimed := make([]models.ClaimedJob, 0, len(rows))
	for _, row := range rows {
		telemetry.Claimed(ctx, "clustering", row.WaitSeconds)
		claimed = append(claimed, models.ClaimedJob{
			ID:        row.ID,
			AttemptID: attemptID,
			ArticleID: row.ArticleID,
			Attempts:  row.Attempts,
		})
	}
	return claimed, nil
}

func (repository *Repository) Heartbeat(ctx context.Context, work models.ClaimedJob) error {
	rows, err := repository.queries.HeartbeatClusterClaim(ctx, clusteringdb.HeartbeatClusterClaimParams{
		ID: work.ID, ClaimID: work.AttemptID, LeaseSeconds: joblease.LeaseDuration.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("heartbeat clustering claim: %w", err)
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
	telemetry.JobResult(ctx, "clustering", status, work.ID)
	return nil
}

func complete(ctx context.Context, queries *clusteringdb.Queries, work models.ClaimedJob) (string, error) {
	status, err := queries.CompleteOutboxJob(ctx, clusteringdb.CompleteOutboxJobParams{ID: work.ID, ClaimID: work.AttemptID})
	if err != nil {
		return "", fmt.Errorf("complete cluster job: %w", claimError(err))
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
	status, err := repository.queries.FailOutboxJob(ctx, clusteringdb.FailOutboxJobParams{
		ID: work.ID, ClaimID: work.AttemptID, MaxAttempts: maxAttempts, LastError: &cause,
	})
	if err != nil {
		return fmt.Errorf("fail cluster job: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "clustering", status, work.ID)
	return nil
}

func (repository *Repository) FailPermanently(ctx context.Context, work models.ClaimedJob, cause string) error {
	status, err := repository.queries.FailOutboxJobPermanently(ctx, clusteringdb.FailOutboxJobPermanentlyParams{
		ID: work.ID, ClaimID: work.AttemptID, LastError: &cause,
	})
	if err != nil {
		return fmt.Errorf("fail cluster job permanently: %w", claimError(err))
	}
	telemetry.JobResult(ctx, "clustering", status, work.ID)
	return nil
}

func (repository *Repository) Defer(ctx context.Context, work models.ClaimedJob, delay time.Duration, cause string) error {
	_, err := repository.queries.DeferClusteringJob(ctx, clusteringdb.DeferClusteringJobParams{ID: work.ID, ClaimID: work.AttemptID, DelaySeconds: delay.Seconds(), Cause: &cause})
	if err == nil {
		telemetry.Transition(ctx, "clustering", "deferred", 1)
	}
	return claimError(err)
}

func (repository *Repository) Article(ctx context.Context, id uuid.UUID) (models.Article, error) {
	row, err := repository.queries.GetArticleForClustering(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.Article{}, fmt.Errorf("article %s: %w", id, pgx.ErrNoRows)
	}
	if err != nil {
		return models.Article{}, fmt.Errorf("get article for clustering: %w", err)
	}
	return models.Article{
		ID:          row.ID,
		Title:       row.Title,
		Content:     row.Content,
		PublishedAt: timeValue(row.PublishedAt),
	}, nil
}

func (repository *Repository) ClusterOfArticle(ctx context.Context, articleID uuid.UUID) (uuid.UUID, error) {
	clusterID, err := repository.queries.ClusterOfArticle(ctx, articleID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("clusters of article %s: %w", articleID, pgx.ErrNoRows)
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("get cluster of article: %w", err)
	}
	return clusterID, nil
}

func (repository *Repository) ClusterIDsForArticles(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	rows, err := repository.queries.ClusterIDsForArticles(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("get cluster ids for articles: %w", err)
	}
	memberships := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		memberships[row.ArticleID] = row.StoryClusterID
	}
	return memberships, nil
}

func (repository *Repository) CreateStoryCluster(ctx context.Context, id uuid.UUID, title string) error {
	if _, err := repository.queries.CreateStoryCluster(ctx, clusteringdb.CreateStoryClusterParams{
		ID:    id,
		Title: title,
	}); err != nil {
		return fmt.Errorf("create story cluster: %w", err)
	}
	value := models.StoryCluster{ID: id, Title: title}
	if repository.inTx {
		repository.created = &value
	} else if repository.store != nil {
		_ = repository.store.Set(ctx, cache.StoryClusterKey(id), value)
	}
	return nil
}

func (repository *Repository) LinkArticleToCluster(ctx context.Context, articleID, clusterID uuid.UUID) (int64, error) {
	linked, err := repository.queries.LinkArticleToCluster(ctx, clusteringdb.LinkArticleToClusterParams{
		ArticleID:      articleID,
		StoryClusterID: clusterID,
	})
	if err != nil {
		return 0, fmt.Errorf("link article to cluster: %w", err)
	}
	return linked, nil
}

func (repository *Repository) StoryClusterForArticle(ctx context.Context, articleID uuid.UUID) (models.StoryCluster, bool, error) {
	row, err := repository.queries.GetStoryClusterForArticle(ctx, articleID)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.StoryCluster{}, false, nil
	}
	if err != nil {
		return models.StoryCluster{}, false, fmt.Errorf("get story cluster for article: %w", err)
	}
	return models.StoryCluster{ID: row.ID, Title: row.Title}, true, nil
}

func (repository *Repository) MembersOfClusterForArticle(ctx context.Context, articleID uuid.UUID, limit int32) ([]uuid.UUID, error) {
	limit = max(1, min(limit, 100))
	members, err := repository.queries.MembersOfClusterForArticle(ctx, clusteringdb.MembersOfClusterForArticleParams{ArticleID: articleID, PageSize: limit})
	if err != nil {
		return nil, fmt.Errorf("get members of article's cluster: %w", err)
	}
	return members, nil
}

func (repository *Repository) TouchStoryCluster(ctx context.Context, clusterID uuid.UUID) error {
	if err := repository.queries.TouchStoryCluster(ctx, clusterID); err != nil {
		return fmt.Errorf("touch story cluster: %w", err)
	}
	return nil
}

func (repository *Repository) ArticleTitles(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := repository.queries.GetArticleTitles(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("get article titles: %w", err)
	}
	titles := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		titles[row.ID] = row.Title
	}
	return titles, nil
}

func timeValue(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	return &value.Time
}

func (repository *Repository) CommitMemberships(ctx context.Context, work models.ClaimedJob, ids []uuid.UUID, fn func(models.Memberships) error) error {
	var scoped Repository
	var status string
	err := pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
		queries := repository.queries.WithTx(tx)
		// Use the same lock order as retention and serialize overlapping article sets.
		if _, err := queries.LockClusterClaim(ctx, clusteringdb.LockClusterClaimParams{ID: work.ID, ClaimID: work.AttemptID}); err != nil {
			return claimError(err)
		}
		if _, err := tx.Exec(ctx, "SELECT id FROM articles WHERE id=ANY($1::uuid[]) ORDER BY id FOR UPDATE", ids); err != nil {
			return err
		}
		scoped = Repository{queries: queries, inTx: true}
		if err := fn(&scoped); err != nil {
			return err
		}
		var err error
		status, err = complete(ctx, queries, work)
		return err
	})
	if err != nil {
		return err
	}
	telemetry.JobResult(ctx, "clustering", status, work.ID)
	if scoped.created != nil && repository.store != nil {
		_ = repository.store.Set(ctx, cache.StoryClusterKey(scoped.created.ID), *scoped.created)
	}
	return nil
}
