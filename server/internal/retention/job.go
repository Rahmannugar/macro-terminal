// Package retention removes expired articles, their vectors, and aged job and notification history.
package retention

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/google/uuid"
)

const (
	cycleInterval          = 24 * time.Hour
	recoveryPoll           = time.Minute
	batchLimit             = 500
	doneOutboxRetention    = 14 * 24 * time.Hour
	failedOutboxRetention  = 90 * 24 * time.Hour
	readNotificationRetain = 90 * 24 * time.Hour
)

type Kind string

const (
	Articles          Kind = "articles"
	DoneOutbox        Kind = "done_outbox"
	FailedOutbox      Kind = "failed_outbox"
	ReadNotifications Kind = "read_notifications"
)

type Claim struct {
	Kind      Kind
	AttemptID uuid.UUID
	Cutoff    time.Time
	Reclaimed bool
}

type Repository interface {
	ClaimRetentionStep(context.Context, Kind, time.Time, time.Time, time.Time, bool, time.Duration) (Claim, bool, error)
	RenewRetentionStep(context.Context, Claim) error
	ListExpiredArticleIDs(context.Context, time.Time, int32) ([]uuid.UUID, error)
	CompleteRetentionStep(context.Context, Claim, []uuid.UUID) (int64, error)
}

type VectorStore interface {
	ExistingArticleVectors(context.Context, []uuid.UUID) ([]uuid.UUID, error)
	DeleteArticles(context.Context, []uuid.UUID) error
}

type Job struct {
	repository  Repository
	vectors     VectorStore
	articleDays int
	timeout     time.Duration
	logger      *slog.Logger
	now         func() time.Time
}

func NewJob(repository Repository, vectors VectorStore, articleDays int, timeout time.Duration, logger *slog.Logger) *Job {
	return &Job{
		repository: repository, vectors: vectors, articleDays: articleDays,
		timeout: timeout, logger: logger, now: time.Now,
	}
}

func (job *Job) Run(ctx context.Context) error {
	if job.articleDays <= 0 {
		job.logger.InfoContext(ctx, "Retention disabled because the article window is not positive",
			"event", "retention.skipped", "reason", "disabled")
		<-ctx.Done()
		return ctx.Err()
	}
	ticker := time.NewTicker(recoveryPoll)
	defer ticker.Stop()
	job.cycle(ctx, true)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			job.cycle(ctx, false)
		}
	}
}

func (job *Job) cycle(ctx context.Context, startNow bool) {
	now := job.now()
	done := job.purgeHistory(ctx, DoneOutbox, now, now.Add(-doneOutboxRetention), startNow)
	failed := job.purgeHistory(ctx, FailedOutbox, now, now.Add(-failedOutboxRetention), startNow)
	read := job.purgeHistory(ctx, ReadNotifications, now, now.Add(-readNotificationRetain), startNow)
	deleted, ranArticles := job.expireArticles(ctx, now, startNow)
	if !ranArticles && done+failed+read == 0 {
		return
	}
	job.logger.InfoContext(ctx, "Retention cycle finished",
		"event", "retention.cycle",
		"articles_deleted", deleted,
		"outbox_done_purged", done,
		"outbox_failed_purged", failed,
		"notifications_purged", read,
	)
}

func (job *Job) purgeHistory(ctx context.Context, kind Kind, now, cutoff time.Time, startNow bool) int64 {
	claim, claimed := job.claim(ctx, kind, now, cutoff, startNow)
	if !claimed {
		return 0
	}
	var count int64
	job.runStep(ctx, claim, func(ctx context.Context) (err error) {
		count, err = job.repository.CompleteRetentionStep(ctx, claim, nil)
		return err
	})
	return count
}

// expireArticles picks only one batch at a time. The persisted cutoff stays fixed
// across attempts, while each batch gets its own deadline.
func (job *Job) expireArticles(ctx context.Context, now time.Time, startNow bool) (deleted int64, ran bool) {
	cutoff := now.AddDate(0, 0, -job.articleDays)
	for ctx.Err() == nil {
		claim, claimed := job.claim(ctx, Articles, now, cutoff, startNow)
		if !claimed {
			break
		}
		ran, startNow = true, false
		if claim.Cutoff.After(cutoff) {
			claim.Cutoff = cutoff
		}
		var count int64
		var empty, reconciled bool
		completed := job.runStep(ctx, claim, func(ctx context.Context) error {
			ids, err := job.repository.ListExpiredArticleIDs(ctx, claim.Cutoff, batchLimit)
			if err != nil {
				return err
			}
			empty = len(ids) == 0
			if !empty && job.vectors != nil {
				pending := ids
				if claim.Reclaimed {
					pending, err = job.vectors.ExistingArticleVectors(ctx, ids)
					if err != nil {
						return err
					}
					reconciled = len(pending) < len(ids)
				}
				if len(pending) > 0 {
					if err := job.vectors.DeleteArticles(ctx, pending); err != nil {
						return err
					}
				}
			}
			count, err = job.repository.CompleteRetentionStep(ctx, claim, ids)
			return err
		})
		if !completed {
			break
		}
		deleted += count
		if reconciled {
			telemetry.Transition(ctx, "retention", "reconciled", 1)
		}
		if empty {
			break
		}
	}
	return deleted, ran
}

func (job *Job) claim(ctx context.Context, kind Kind, now, cutoff time.Time, startNow bool) (Claim, bool) {
	if ctx.Err() != nil {
		return Claim{}, false
	}
	claim, claimed, err := job.repository.ClaimRetentionStep(ctx, kind, now, cutoff, now.Add(-cycleInterval), startNow, job.timeout)
	if err != nil {
		job.logFailure(ctx, kind, "claim", err)
		return Claim{}, false
	}
	return claim, claimed
}

func (job *Job) runStep(ctx context.Context, claim Claim, work func(context.Context) error) bool {
	const stage = "retention"
	started := time.Now()
	telemetry.Transition(ctx, stage, "claimed", 1)
	if claim.Reclaimed {
		telemetry.Transition(ctx, stage, "reclaimed", 1)
	}
	var committed bool
	err := joblease.Run(ctx, job.timeout, func(ctx context.Context) error {
		return job.repository.RenewRetentionStep(ctx, claim)
	}, func(ctx context.Context) error {
		err := work(ctx)
		committed = err == nil
		return err
	})
	telemetry.Processed(ctx, stage, started, 1)
	if !committed {
		job.logFailure(ctx, claim.Kind, "execute", err)
		telemetry.Transition(ctx, stage, "interrupted", 1)
		return false
	}
	telemetry.Transition(ctx, stage, "done", 1)
	return true
}

func (job *Job) logFailure(ctx context.Context, kind Kind, phase string, err error) {
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return
	}
	job.logger.ErrorContext(ctx, "Retention step failed",
		"event", "retention.step_failed",
		"step", kind,
		"phase", phase,
		"error", err,
	)
}
