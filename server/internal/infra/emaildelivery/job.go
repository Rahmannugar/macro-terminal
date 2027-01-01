package emaildelivery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/config"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/emaildelivery/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	cycleInterval  = 5 * time.Second
	batchSize      = 8
	maxAttempts    = 5
	maxCauseLength = 500
)

type Repository interface {
	ReclaimStaleJobs(ctx context.Context) (int64, error)
	ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error)
	Heartbeat(ctx context.Context, work models.ClaimedJob) error
	Complete(ctx context.Context, work models.ClaimedJob) error
	Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string, retryAfterSeconds float64) error
	FailPermanently(ctx context.Context, work models.ClaimedJob, status, cause string) error
	Delivery(ctx context.Context, id uuid.UUID) (models.Delivery, error)
	CommitDelivered(ctx context.Context, work models.ClaimedJob, providerID string) error
}

type Job struct {
	EmailParallel int
	Timeout       time.Duration
	repository    Repository
	queue         *Queue
	sender        *ResendSender
	logger        *slog.Logger
	wake          chan struct{}
}

func NewJob(repository Repository, queue *Queue, sender *ResendSender, logger *slog.Logger) *Job {
	return &Job{
		EmailParallel: config.DefaultWorker().EmailParallel,
		Timeout:       config.DefaultWorker().EmailDeliveryTimeout,
		repository:    repository,
		queue:         queue,
		sender:        sender,
		logger:        logger,
		wake:          make(chan struct{}, 1),
	}
}

func (job *Job) Wake() {
	select {
	case job.wake <- struct{}{}:
	default:
	}
}

func (job *Job) Run(ctx context.Context) error {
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
				"Email delivery cycle failed",
				"event", "emaildelivery.cycle_failed",
				"error", err,
			)
		}
	}
}

type cycleStats struct {
	reclaimed   int64
	claimed     int
	delivered   int64
	failedRetry int
	failedFinal int
}

func (job *Job) cycle(ctx context.Context) error {
	stats := cycleStats{}

	reclaimed, err := job.repository.ReclaimStaleJobs(ctx)
	if err != nil {
		return err
	}
	stats.reclaimed = reclaimed

	count, processErr := joblease.Drain(ctx, batchSize, job.EmailParallel,
		func(ctx context.Context, n int32) ([]models.ClaimedJob, error) {
			return job.repository.ClaimBatch(ctx, n, job.Timeout)
		},
		func(ctx context.Context, work models.ClaimedJob) (cycleStats, error) {
			var item cycleStats
			started := time.Now()
			err := joblease.Run(ctx, job.Timeout, func(ctx context.Context) error {
				return job.repository.Heartbeat(ctx, work)
			}, func(ctx context.Context) error {
				return job.process(ctx, work, &item)
			})
			telemetry.Processed(ctx, "email_delivery", started, 1)
			if err != nil {
				job.logger.ErrorContext(ctx,
					"Email delivery job handling failed",
					"event", "emaildelivery.job_error",
					"outbox_id", work.ID,
					"error", err,
				)
			}
			return item, err
		}, func(item cycleStats) {
			stats.delivered += item.delivered
			stats.failedRetry += item.failedRetry
			stats.failedFinal += item.failedFinal
		})
	stats.claimed = count

	if stats.claimed > 0 || stats.reclaimed > 0 {
		job.logCycle(ctx, stats)
	}
	return processErr
}

func (job *Job) process(
	ctx context.Context,
	work models.ClaimedJob,
	stats *cycleStats,
) error {
	delivery, err := job.repository.Delivery(ctx, work.DeliveryID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			stats.failedFinal++
			return job.repository.FailPermanently(ctx, work, "failed", "email delivery row missing")
		}
		return job.backoff(ctx, work, stats, err, 0)
	}

	// A delivery that already reached a terminal state owns no more sends; the
	// outbox row is simply closed behind it.
	if delivery.Status != "pending" {
		if err := job.repository.Complete(ctx, work); err != nil {
			return err
		}
		telemetry.Transition(ctx, "email_delivery", "reconciled", 1)
		return nil
	}

	if !time.Now().UTC().Before(delivery.ExpiresAt) {
		stats.failedFinal++
		job.logger.WarnContext(ctx,
			"Email delivery expired before it was sent",
			"event", "emaildelivery.failed",
			"outbox_id", work.ID,
			"delivery_id", work.DeliveryID,
			"reason", "expired",
		)
		return job.repository.FailPermanently(ctx, work, "expired", "verification expired before delivery")
	}

	if work.Attempts > maxAttempts {
		stats.failedFinal++
		return job.repository.FailPermanently(ctx, work, "failed", "email delivery attempt budget exhausted")
	}

	payload, err := job.queue.Decrypt(delivery.ID, delivery.Nonce, delivery.Ciphertext)
	if err != nil {
		stats.failedFinal++
		return job.repository.FailPermanently(ctx, work, "failed", "email payload could not be decrypted")
	}

	subject, text, ok := render(delivery.Template, payload)
	if !ok {
		stats.failedFinal++
		return job.repository.FailPermanently(ctx, work, "failed",
			truncate(fmt.Sprintf("unknown email template %q", delivery.Template), maxCauseLength))
	}

	providerID, err := job.sender.Send(
		ctx,
		payload.Recipient,
		subject,
		text,
		"email-delivery/"+work.DeliveryID.String(),
	)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cause := truncate(err.Error(), maxCauseLength)
		var failure SendFailure
		if errors.As(err, &failure) && !failure.Retryable() {
			stats.failedFinal++
			job.logger.WarnContext(ctx,
				"Email delivery rejected permanently",
				"event", "emaildelivery.failed",
				"outbox_id", work.ID,
				"delivery_id", work.DeliveryID,
				"reason", cause,
			)
			return job.repository.FailPermanently(ctx, work, "failed", cause)
		}
		retryAfter := 0.0
		if errors.As(err, &failure) {
			retryAfter = float64(failure.RetryAfter().Seconds())
		}
		return job.backoff(ctx, work, stats, err, retryAfter)
	}

	if err := job.repository.CommitDelivered(ctx, work, providerID); err != nil {
		return job.backoff(ctx, work, stats, err, 0)
	}
	stats.delivered++

	job.logger.InfoContext(ctx,
		"Email delivered",
		"event", "emaildelivery.delivered",
		"outbox_id", work.ID,
		"delivery_id", work.DeliveryID,
		"attempt", work.Attempts,
	)
	return nil
}

func (job *Job) backoff(
	ctx context.Context,
	work models.ClaimedJob,
	stats *cycleStats,
	cause error,
	retryAfterSeconds float64,
) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if errors.Is(cause, joblease.ErrLost) {
		return cause
	}
	if work.Attempts >= maxAttempts {
		stats.failedFinal++
	} else {
		stats.failedRetry++
	}
	job.logger.WarnContext(ctx,
		"Email delivery attempt failed",
		"event", "emaildelivery.failed",
		"outbox_id", work.ID,
		"delivery_id", work.DeliveryID,
		"attempts", work.Attempts,
		"error", truncate(cause.Error(), maxCauseLength),
	)
	failErr := job.repository.Fail(ctx, work, maxAttempts, truncate(cause.Error(), maxCauseLength), retryAfterSeconds)
	return errors.Join(cause, failErr)
}

func (job *Job) logCycle(ctx context.Context, stats cycleStats) {
	job.logger.InfoContext(ctx,
		"Email delivery cycle finished",
		"event", "emaildelivery.cycle",
		"reclaimed", stats.reclaimed,
		"claimed", stats.claimed,
		"delivered", stats.delivered,
		"failed_retry", stats.failedRetry,
		"failed_final", stats.failedFinal,
	)
}

func render(templateName string, payload Payload) (string, string, bool) {
	// Resend compares the body as well as the key. The expiry text must survive a retry unchanged.
	expiry := payload.ExpiresAt.UTC().Format("15:04:05 UTC on 2 Jan 2006")
	switch templateName {
	case TemplateVerification:
		return "Your Macro Terminal sign-up code", fmt.Sprintf(
			"Your Macro Terminal sign-up code is %s.\n\nIt expires at %s. If you did not request this code, you can ignore this email.",
			payload.Code, expiry), true
	case TemplatePasswordReset:
		return "Reset your Macro Terminal password", fmt.Sprintf(
			"Reset your Macro Terminal password:\n%s\n\nThis link expires at %s. If you did not request this reset, you can ignore this email.",
			payload.URL, expiry), true
	default:
		return "", "", false
	}
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
