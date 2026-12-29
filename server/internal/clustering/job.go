package clustering

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/clustering/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/config"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/Rahmannugar/macro-terminal/server/internal/vector"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	cycleInterval  = 30 * time.Second
	maxAttempts    = 8
	maxCauseLength = 500
	neighborLimit  = 50
	minSimilarity  = 0.6
	monthsInWindow = 6
)

type Repository interface {
	EnqueueMissingClusterJobs(ctx context.Context, limit int32) (int64, error)
	ReclaimStaleClusterJobs(ctx context.Context) (int64, error)
	ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error)
	Heartbeat(ctx context.Context, work models.ClaimedJob) error
	Complete(ctx context.Context, work models.ClaimedJob) error
	Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error
	Defer(ctx context.Context, work models.ClaimedJob, delay time.Duration, cause string) error
	FailPermanently(ctx context.Context, work models.ClaimedJob, cause string) error
	Article(ctx context.Context, id uuid.UUID) (models.Article, error)
	models.Memberships
	CommitMemberships(context.Context, models.ClaimedJob, []uuid.UUID, func(models.Memberships) error) error
}

type Job struct {
	Limits     config.Worker
	repository Repository
	searcher   VectorSearcher
	enabled    bool
	logger     *slog.Logger
	wake       chan struct{}
}

func NewJob(
	repository Repository,
	searcher VectorSearcher,
	enabled bool,
	logger *slog.Logger,
) *Job {
	return &Job{
		Limits:     config.DefaultWorker(),
		repository: repository,
		searcher:   searcher,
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
			"Story clustering disabled until Ahnlich is configured",
			"event", "clustering.skipped",
			"reason", "missing_config",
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
				"Story clustering cycle failed",
				"event", "clustering.cycle_failed",
				"error", err,
			)
		}
	}
}

type cycleStats struct {
	reclaimed       int64
	enqueued        int64
	claimed         int
	clustered       int
	unclustered     int
	skipped         int
	failedBackoff   int
	failedPermanent int
	deferred        int
}

func (job *Job) cycle(ctx context.Context) error {
	stats := cycleStats{}

	reclaimed, err := job.repository.ReclaimStaleClusterJobs(ctx)
	if err != nil {
		return err
	}
	stats.reclaimed = reclaimed

	enqueued, err := job.repository.EnqueueMissingClusterJobs(ctx, job.Limits.Enqueue)
	if err != nil {
		return err
	}
	stats.enqueued = enqueued
	if enqueued == int64(job.Limits.Enqueue) {
		job.Wake()
	}
	if enqueued > 0 {
		job.logger.InfoContext(ctx,
			"Queued articles awaiting clustering",
			"event", "clustering.backfilled",
			"enqueued", enqueued,
		)
	}

	stats.claimed, err = joblease.Drain(ctx, int(job.Limits.Claim), job.Limits.Clustering,
		func(ctx context.Context, limit int32) ([]models.ClaimedJob, error) {
			return job.repository.ClaimBatch(ctx, limit, job.Limits.ClusteringTimeout)
		}, job.runClaim, func(item cycleStats) {
			stats.clustered += item.clustered
			stats.unclustered += item.unclustered
			stats.skipped += item.skipped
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
	defer telemetry.Processed(ctx, "clustering", time.Now(), 1)
	err := joblease.Run(ctx, job.Limits.ClusteringTimeout, func(ctx context.Context) error {
		return job.repository.Heartbeat(ctx, work)
	}, func(ctx context.Context) error {
		return job.process(ctx, work, &stats)
	})
	if err != nil && ctx.Err() == nil {
		job.logger.ErrorContext(ctx, "Article job handling failed", "event", "clustering.job_error", "outbox_id", work.ID.String(), "error", err)
	}
	return stats, err
}

func (job *Job) process(ctx context.Context, work models.ClaimedJob, stats *cycleStats) error {
	article, err := job.repository.Article(ctx, work.ArticleID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			stats.failedPermanent++
			job.logger.WarnContext(ctx,
				"Clustering payload references a missing article",
				"event", "clustering.failed",
				"outbox_id", work.ID,
				"article_id", work.ArticleID,
				"reason", "article_missing",
			)
			return job.repository.FailPermanently(ctx, work, "article not found")
		}
		stats.failedBackoff++
		return errors.Join(err, job.repository.Fail(ctx, work, maxAttempts, truncate(err.Error(), maxCauseLength)))
	}

	if article.PublishedAt == nil {
		if err := job.repository.Complete(ctx, work); err != nil {
			return err
		}
		stats.skipped++
		job.logger.InfoContext(ctx,
			"Article without a publish date cannot join a story window",
			"event", "clustering.article_skipped",
			"outbox_id", work.ID,
			"article_id", article.ID,
			"reason", "missing_publish_date",
		)
		return nil
	}

	alreadyClustered, err := job.repository.ClusterOfArticle(ctx, article.ID)
	switch {
	case err == nil:
		if err := job.repository.Complete(ctx, work); err != nil {
			return err
		}
		stats.skipped++
		telemetry.Transition(ctx, "clustering", "reconciled", 1)
		job.logger.InfoContext(ctx,
			"Article already belongs to a story cluster",
			"event", "clustering.article_skipped",
			"outbox_id", work.ID,
			"article_id", article.ID,
			"story_cluster_id", alreadyClustered,
			"reason", "already_clustered",
		)
		return nil
	case errors.Is(err, pgx.ErrNoRows):
	default:
		stats.failedBackoff++
		return errors.Join(err, job.repository.Fail(ctx, work, maxAttempts, truncate(err.Error(), maxCauseLength)))
	}
	if work.Attempts > maxAttempts {
		if err := job.repository.FailPermanently(ctx, work, "clustering attempt budget exhausted after interrupted execution"); err != nil {
			return err
		}
		stats.failedPermanent++
		return nil
	}

	started := time.Now()
	neighbors, err := job.searcher.FindSimilarArticles(ctx, vector.Article{
		ID:          article.ID,
		PublishedAt: *article.PublishedAt,
		Title:       article.Title,
		Content:     article.Content,
	}, neighborLimit)
	if err != nil {
		return job.fail(ctx, work, stats, err)
	}

	qualifying := make([]vector.Neighbor, 0, len(neighbors))
	for _, neighbor := range neighbors {
		if neighbor.ID == article.ID || neighbor.Score < minSimilarity || neighbor.PublishedAt == nil {
			continue
		}
		if !withinWindow(*article.PublishedAt, *neighbor.PublishedAt) {
			continue
		}
		qualifying = append(qualifying, neighbor)
	}
	if len(qualifying) == 0 {
		if err := job.repository.Complete(ctx, work); err != nil {
			return err
		}
		stats.unclustered++
		job.logger.InfoContext(ctx,
			"No qualifying story neighbours found",
			"event", "clustering.article_unclustered",
			"outbox_id", work.ID,
			"article_id", article.ID,
			"considered", len(neighbors),
		)
		return nil
	}

	neighborIDs := make([]uuid.UUID, 0, len(qualifying))
	for _, neighbor := range qualifying {
		neighborIDs = append(neighborIDs, neighbor.ID)
	}
	var clusterID uuid.UUID
	var outcome string
	err = job.repository.CommitMemberships(ctx, work, append(neighborIDs, article.ID), func(tx models.Memberships) error {
		memberships, err := tx.ClusterIDsForArticles(ctx, append(neighborIDs, article.ID))
		if err != nil {
			return err
		}
		if current, ok := memberships[article.ID]; ok {
			clusterID = current
			outcome = "already_clustered"
			return nil
		}
		clusterID, outcome, err = job.resolveCluster(ctx, tx, article, qualifying, memberships)
		return err
	})
	if err != nil {
		return job.fail(ctx, work, stats, err)
	}
	if outcome == "already_clustered" {
		stats.skipped++
		telemetry.Transition(ctx, "clustering", "reconciled", 1)
		return nil
	}
	stats.clustered++

	job.logger.InfoContext(ctx,
		"Article assigned to a story cluster",
		"event", "clustering.article_clustered",
		"outbox_id", work.ID,
		"article_id", article.ID,
		"story_cluster_id", clusterID,
		"outcome", outcome,
		"considered", len(neighbors),
		"qualifying", len(qualifying),
		"duration_ms", time.Since(started).Milliseconds(),
	)
	return nil
}

// resolveCluster creates a cluster when no neighbour belongs to one, otherwise joins the closest neighbour's cluster.
func (job *Job) resolveCluster(
	ctx context.Context, tx models.Memberships,
	article models.Article,
	qualifying []vector.Neighbor,
	memberships map[uuid.UUID]uuid.UUID,
) (uuid.UUID, string, error) {
	clusters := make(map[uuid.UUID]struct{})
	var closest uuid.UUID
	for _, neighbor := range qualifying {
		clusterID, ok := memberships[neighbor.ID]
		if !ok {
			continue
		}
		clusters[clusterID] = struct{}{}
		if closest == uuid.Nil {
			closest = neighbor.ID
		}
	}

	if closest == uuid.Nil {
		clusterID := uuid.New()
		titles, err := job.articleTitles(ctx, tx, article, qualifying)
		if err != nil {
			return uuid.Nil, "", err
		}
		if err := tx.CreateStoryCluster(ctx, clusterID, mostRecentTitle(article, qualifying, titles)); err != nil {
			return uuid.Nil, "", err
		}
		if _, err := tx.LinkArticleToCluster(ctx, article.ID, clusterID); err != nil {
			return uuid.Nil, "", err
		}
		for _, neighbor := range qualifying {
			if _, err := tx.LinkArticleToCluster(ctx, neighbor.ID, clusterID); err != nil {
				return uuid.Nil, "", err
			}
		}
		if err := tx.TouchStoryCluster(ctx, clusterID); err != nil {
			return uuid.Nil, "", err
		}
		return clusterID, "created", nil
	}

	clusterID := memberships[closest]
	if len(clusters) > 1 {
		job.logger.WarnContext(ctx,
			"Qualifying neighbours span multiple story clusters",
			"event", "clustering.multi_cluster",
			"article_id", article.ID,
			"story_cluster_id", clusterID,
			"clusters_found", len(clusters),
		)
	}
	if _, err := tx.LinkArticleToCluster(ctx, article.ID, clusterID); err != nil {
		return uuid.Nil, "", err
	}
	for _, neighbor := range qualifying {
		if _, linked := memberships[neighbor.ID]; linked {
			continue
		}
		if _, err := tx.LinkArticleToCluster(ctx, neighbor.ID, clusterID); err != nil {
			return uuid.Nil, "", err
		}
	}
	if err := tx.TouchStoryCluster(ctx, clusterID); err != nil {
		return uuid.Nil, "", err
	}
	if len(clusters) > 1 {
		return clusterID, "conflict", nil
	}
	return clusterID, "joined", nil
}

func (job *Job) articleTitles(ctx context.Context, tx models.Memberships, article models.Article, qualifying []vector.Neighbor) (map[uuid.UUID]string, error) {
	ids := make([]uuid.UUID, 0, len(qualifying)+1)
	ids = append(ids, article.ID)
	for _, neighbor := range qualifying {
		ids = append(ids, neighbor.ID)
	}
	titles, err := tx.ArticleTitles(ctx, ids)
	if err != nil {
		return nil, err
	}
	if _, ok := titles[article.ID]; !ok {
		titles[article.ID] = article.Title
	}
	return titles, nil
}

func mostRecentTitle(article models.Article, qualifying []vector.Neighbor, titles map[uuid.UUID]string) string {
	mostRecent := *article.PublishedAt
	title := article.Title
	for _, neighbor := range qualifying {
		if neighbor.PublishedAt != nil && neighbor.PublishedAt.After(mostRecent) {
			mostRecent = *neighbor.PublishedAt
			title = titles[neighbor.ID]
		}
	}
	if title == "" {
		return article.Title
	}
	return title
}

func withinWindow(anchor, other time.Time) bool {
	return !other.Before(anchor.AddDate(0, -monthsInWindow, 0)) &&
		!other.After(anchor.AddDate(0, monthsInWindow, 0))
}

func (job *Job) fail(ctx context.Context, work models.ClaimedJob, stats *cycleStats, cause error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if errors.Is(cause, joblease.ErrLost) {
		return cause
	}
	if paused, ok := circuitbreaker.Paused(cause); ok {
		stats.deferred++
		job.logger.InfoContext(ctx, "Story clustering waiting for vector service", "event", "clustering.deferred", "outbox_id", work.ID.String(), "article_id", work.ArticleID.String(), "reason", paused.Reason, "retry_after_seconds", paused.After.Seconds())
		return job.repository.Defer(ctx, work, paused.After, truncate(cause.Error(), maxCauseLength))
	}
	if work.Attempts >= maxAttempts {
		stats.failedPermanent++
	} else {
		stats.failedBackoff++
	}
	job.logger.WarnContext(ctx,
		"Clustering attempt failed",
		"event", "clustering.failed",
		"outbox_id", work.ID,
		"article_id", work.ArticleID,
		"attempts", work.Attempts,
		"error", truncate(cause.Error(), maxCauseLength),
	)
	return job.repository.Fail(ctx, work, maxAttempts, truncate(cause.Error(), maxCauseLength))
}

func (job *Job) logCycle(ctx context.Context, stats cycleStats) {
	job.logger.InfoContext(ctx,
		"Story clustering cycle finished",
		"event", "clustering.cycle",
		"reclaimed", stats.reclaimed,
		"enqueued", stats.enqueued,
		"claimed", stats.claimed,
		"clustered", stats.clustered,
		"unclustered", stats.unclustered,
		"skipped", stats.skipped,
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
