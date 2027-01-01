package notification

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/config"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/safehttp"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/Rahmannugar/macro-terminal/server/internal/notification/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/notification/webhook"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	cycleInterval  = 30 * time.Second
	enqueueLimit   = 16
	batchSize      = 16
	maxAttempts    = 8
	maxCauseLength = 500

	webhookEnqueueLimit  = 16
	webhookBatchSize     = 16
	webhookMaxAttempts   = 8
	webhookResponseLimit = 512

	subjectArticle       = "article"
	subjectCalendarEvent = "calendar_event"
)

type Repository interface {
	EnqueueMissingArticleNotifications(ctx context.Context, limit int32) (int64, error)
	EnqueueMissingCalendarEventNotifications(ctx context.Context, limit int32) (int64, error)
	ReclaimStaleNotificationJobs(ctx context.Context) (int64, error)
	ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error)
	Heartbeat(ctx context.Context, work models.ClaimedJob) error
	Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error
	FailPermanently(ctx context.Context, work models.ClaimedJob, cause string) error
	CommitFanOut(ctx context.Context, work models.ClaimedJob) (models.FanOutResult, error)
	EnqueueWebhookDeliveries(ctx context.Context, limit int32) (int64, error)
	ReclaimStaleWebhookJobs(ctx context.Context) (int64, error)
	ClaimWebhookBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.WebhookClaim, error)
	HeartbeatWebhook(ctx context.Context, work models.WebhookClaim) error
	CompleteWebhookJob(ctx context.Context, work models.WebhookClaim) error
	FailWebhookJob(ctx context.Context, work models.WebhookClaim, maxAttempts int32, cause string) error
	FailWebhookJobPermanently(ctx context.Context, work models.WebhookClaim, cause string) error
	GetWebhookDelivery(ctx context.Context, notificationID uuid.UUID) (models.WebhookDelivery, error)
}

type Job struct {
	destinations    safehttp.DestinationSlots
	WebhookParallel int
	FanOutParallel  int
	WebhookTimeout  time.Duration
	FanOutTimeout   time.Duration
	repository      Repository
	logger          *slog.Logger
	httpClient      *http.Client
	cipher          *webhook.Cipher
	clientBaseURL   string
	wake            chan struct{}
}

// NewJob builds the notification job. A nil cipher (or nil httpClient)
// disables the webhook delivery phase; in-app fan-out keeps working.
func NewJob(repository Repository, logger *slog.Logger, httpClient *http.Client, cipher *webhook.Cipher, clientBaseURL string) *Job {
	return &Job{
		WebhookParallel: config.DefaultWorker().WebhookParallel,
		FanOutParallel:  config.DefaultWorker().FanOutParallel,
		WebhookTimeout:  config.DefaultWorker().WebhookDeliveryTimeout,
		FanOutTimeout:   config.DefaultWorker().NotificationFanOutTimeout,
		repository:      repository,
		logger:          logger,
		httpClient:      httpClient,
		cipher:          cipher,
		clientBaseURL:   strings.TrimRight(clientBaseURL, "/"),
		wake:            make(chan struct{}, 1),
	}
}

// pageURL is the Macro Terminal link a webhook message points at: the
// article page for articles, the calendar for events.
func (job *Job) pageURL(delivery models.WebhookDelivery) string {
	if delivery.SubjectType == subjectArticle {
		return job.clientBaseURL + "/articles/" + delivery.SubjectID.String()
	}
	return job.clientBaseURL + "/calendar"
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
				"Notification cycle failed",
				"event", "notification.cycle_failed",
				"error", err,
			)
		}
	}
}

type cycleStats struct {
	reclaimed       int64
	enqueuedArticle int64
	enqueuedEvent   int64
	claimed         int
	fannedOut       int
	created         int64
	reused          int64
	failedBackoff   int
	failedPermanent int

	webhookReclaimed       int64
	webhookEnqueued        int64
	webhookClaimed         int
	webhookSent            int
	webhookDisconnected    int
	webhookFailedBackoff   int
	webhookFailedPermanent int
}

func (job *Job) cycle(ctx context.Context) error {
	stats := cycleStats{}

	reclaimed, err := job.repository.ReclaimStaleNotificationJobs(ctx)
	if err != nil {
		return err
	}
	stats.reclaimed = reclaimed

	enqueued, err := job.repository.EnqueueMissingArticleNotifications(ctx, enqueueLimit)
	if err != nil {
		return err
	}
	stats.enqueuedArticle = enqueued

	enqueuedEvents, err := job.repository.EnqueueMissingCalendarEventNotifications(ctx, enqueueLimit)
	if err != nil {
		return err
	}
	stats.enqueuedEvent = enqueuedEvents
	if enqueued+enqueuedEvents > 0 {
		job.logger.InfoContext(ctx,
			"Queued mapped subjects awaiting notification fan-out",
			"event", "notification.backfilled",
			"articles", enqueued,
			"calendar_events", enqueuedEvents,
		)
	}

	count, processErr := joblease.Drain(ctx, batchSize, job.FanOutParallel,
		func(ctx context.Context, n int32) ([]models.ClaimedJob, error) {
			return job.repository.ClaimBatch(ctx, n, job.FanOutTimeout)
		},
		func(ctx context.Context, work models.ClaimedJob) (cycleStats, error) {
			var item cycleStats
			started := time.Now()
			err := joblease.Run(ctx, job.FanOutTimeout, func(ctx context.Context) error {
				return job.repository.Heartbeat(ctx, work)
			}, func(ctx context.Context) error {
				return job.process(ctx, work, &item)
			})
			telemetry.Processed(ctx, "notification_fanout", started, 1)
			if err != nil {
				job.logger.ErrorContext(ctx,
					"Notification job handling failed",
					"event", "notification.job_error",
					"outbox_id", work.ID,
					"error", err,
				)
			}
			return item, err
		}, func(item cycleStats) {
			stats.fannedOut += item.fannedOut
			stats.created += item.created
			stats.reused += item.reused
			stats.failedBackoff += item.failedBackoff
			stats.failedPermanent += item.failedPermanent
		})
	stats.claimed = count

	if err := job.webhookCycle(ctx, &stats); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		processErr = errors.Join(processErr, err)
	}

	job.logCycle(ctx, stats)
	return processErr
}

// webhookCycle claims Slack/Discord deliveries from the shared outbox and
// POSTs them. Without a cipher or HTTP client the phase is skipped, leaving
// in-app delivery untouched.
func (job *Job) webhookCycle(ctx context.Context, stats *cycleStats) error {
	if job.cipher == nil || job.httpClient == nil {
		return nil
	}

	reclaimed, err := job.repository.ReclaimStaleWebhookJobs(ctx)
	if err != nil {
		return err
	}
	stats.webhookReclaimed = reclaimed

	enqueued, err := job.repository.EnqueueWebhookDeliveries(ctx, webhookEnqueueLimit)
	if err != nil {
		return err
	}
	stats.webhookEnqueued = enqueued

	count, processErr := joblease.Drain(ctx, webhookBatchSize, job.WebhookParallel,
		func(ctx context.Context, n int32) ([]models.WebhookClaim, error) {
			return job.repository.ClaimWebhookBatch(ctx, n, job.WebhookTimeout)
		},
		func(ctx context.Context, work models.WebhookClaim) (cycleStats, error) {
			var item cycleStats
			started := time.Now()
			err := joblease.Run(ctx, job.WebhookTimeout, func(ctx context.Context) error {
				return job.repository.HeartbeatWebhook(ctx, work)
			}, func(ctx context.Context) error {
				return job.deliverWebhook(ctx, work, &item)
			})
			telemetry.Processed(ctx, "webhook_delivery", started, 1)
			if err != nil {
				job.logger.ErrorContext(ctx,
					"Webhook delivery handling failed",
					"event", "notification.webhook_job_error",
					"outbox_id", work.ID,
					"error", err,
				)
			}
			return item, err
		}, func(item cycleStats) {
			stats.webhookSent += item.webhookSent
			stats.webhookDisconnected += item.webhookDisconnected
			stats.webhookFailedBackoff += item.webhookFailedBackoff
			stats.webhookFailedPermanent += item.webhookFailedPermanent
		})
	stats.webhookClaimed = count

	return processErr
}

func (job *Job) deliverWebhook(
	ctx context.Context,
	work models.WebhookClaim,
	stats *cycleStats,
) error {
	if work.Attempts > webhookMaxAttempts {
		stats.webhookFailedPermanent++
		return job.repository.FailWebhookJobPermanently(ctx, work, "webhook delivery attempt budget exhausted")
	}
	delivery, err := job.repository.GetWebhookDelivery(ctx, work.NotificationID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			stats.webhookFailedPermanent++
			return job.repository.FailWebhookJobPermanently(ctx, work,
				truncate("notification not found", maxCauseLength))
		}
		stats.webhookFailedBackoff++
		return errors.Join(err, job.repository.FailWebhookJob(ctx, work, webhookMaxAttempts,
			truncate(err.Error(), maxCauseLength)))
	}
	if delivery.Channel == nil {
		if err := job.repository.CompleteWebhookJob(ctx, work); err != nil {
			return err
		}
		stats.webhookDisconnected++
		job.logger.InfoContext(ctx,
			"Webhook delivery skipped, channel disconnected",
			"event", "notification.webhook_disconnected",
			"outbox_id", work.ID,
			"notification_id", work.NotificationID,
		)
		return nil
	}

	endpoint, err := job.cipher.Decrypt(delivery.Nonce, delivery.Ciphertext)
	if err != nil {
		stats.webhookFailedPermanent++
		return job.repository.FailWebhookJobPermanently(ctx, work,
			truncate(err.Error(), maxCauseLength))
	}
	imageURL := ""
	if delivery.ImageURL != nil {
		imageURL = *delivery.ImageURL
	}
	body, err := webhook.Message(*delivery.Channel, delivery.AlertType, delivery.Title, delivery.PairSymbol, job.pageURL(delivery), imageURL)
	if err != nil {
		stats.webhookFailedPermanent++
		return job.repository.FailWebhookJobPermanently(ctx, work,
			truncate(err.Error(), maxCauseLength))
	}

	if err := job.post(ctx, endpoint, body); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		var rejected *webhookRejectedError
		if errors.As(err, &rejected) {
			stats.webhookFailedPermanent++
			job.logger.WarnContext(ctx,
				"Webhook rejected the delivery",
				"event", "notification.webhook_rejected",
				"outbox_id", work.ID,
				"notification_id", work.NotificationID,
				"channel", *delivery.Channel,
				"error", truncate(err.Error(), maxCauseLength),
			)
			return job.repository.FailWebhookJobPermanently(ctx, work,
				truncate(err.Error(), maxCauseLength))
		}
		stats.webhookFailedBackoff++
		return errors.Join(err, job.repository.FailWebhookJob(ctx, work, webhookMaxAttempts,
			truncate(err.Error(), maxCauseLength)))
	}

	if err := job.repository.CompleteWebhookJob(ctx, work); err != nil {
		return err
	}
	stats.webhookSent++
	job.logger.InfoContext(ctx,
		"Webhook delivered",
		"event", "notification.webhook_sent",
		"outbox_id", work.ID,
		"notification_id", work.NotificationID,
		"channel", *delivery.Channel,
	)
	return nil
}

// webhookRejectedError marks a response that no retry can fix (4xx other
// than 429): the endpoint rejected the payload or no longer exists.
type webhookRejectedError struct {
	status int
	cause  string
}

func (err *webhookRejectedError) Error() string {
	return fmt.Sprintf("webhook rejected (%d): %s", err.status, err.cause)
}

func (job *Job) post(ctx context.Context, endpoint string, body []byte) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return &webhookRejectedError{status: 0, cause: err.Error()}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "MacroTerminal/1.0")

	release, err := job.destinations.Acquire(ctx, endpoint, 1)
	if err != nil {
		return err
	}
	defer release()
	response, err := job.httpClient.Do(request)
	if err != nil {
		telemetry.Transition(ctx, "webhook_delivery", "unconfirmed", 1)
		return errors.New("webhook response was not received")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, webhookResponseLimit))
		_ = response.Body.Close()
	}()

	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	payload, _ := io.ReadAll(io.LimitReader(response.Body, webhookResponseLimit))
	cause := strings.TrimSpace(string(payload))
	if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
		return fmt.Errorf("webhook responded %d: %s", response.StatusCode, cause)
	}
	return &webhookRejectedError{status: response.StatusCode, cause: cause}
}

func (job *Job) process(
	ctx context.Context,
	work models.ClaimedJob,
	stats *cycleStats,
) error {
	if work.SubjectType != subjectArticle && work.SubjectType != subjectCalendarEvent {
		stats.failedPermanent++
		job.logger.WarnContext(ctx,
			"Notification payload references an unknown subject type",
			"event", "notification.failed",
			"outbox_id", work.ID,
			"subject_type", work.SubjectType,
			"reason", "unknown_subject_type",
		)
		return job.repository.FailPermanently(ctx, work,
			truncate(fmt.Sprintf("unknown subject type %q", work.SubjectType), maxCauseLength))
	}
	if work.Attempts > maxAttempts {
		stats.failedPermanent++
		return job.repository.FailPermanently(ctx, work, "notification fan-out attempt budget exhausted after interrupted execution")
	}

	result, err := job.repository.CommitFanOut(ctx, work)
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if errors.Is(err, joblease.ErrLost) {
			return err
		}
		if errors.Is(err, pgx.ErrNoRows) {
			stats.failedPermanent++
			job.logger.WarnContext(ctx,
				"Notification payload references a missing subject",
				"event", "notification.failed",
				"outbox_id", work.ID,
				"subject_type", work.SubjectType,
				"subject_id", work.SubjectID,
				"reason", "subject_missing",
			)
			return job.repository.FailPermanently(ctx, work,
				truncate(fmt.Sprintf("%s not found", work.SubjectType), maxCauseLength))
		}
		if work.Attempts >= maxAttempts {
			stats.failedPermanent++
		} else {
			stats.failedBackoff++
		}
		job.logger.WarnContext(ctx,
			"Notification attempt failed",
			"event", "notification.failed",
			"outbox_id", work.ID,
			"subject_type", work.SubjectType,
			"subject_id", work.SubjectID,
			"attempts", work.Attempts,
			"error", truncate(err.Error(), maxCauseLength),
		)
		return errors.Join(err, job.repository.Fail(ctx, work, maxAttempts, truncate(err.Error(), maxCauseLength)))
	}

	stats.fannedOut++
	stats.created += result.Created
	stats.reused += result.Reused

	job.logger.InfoContext(ctx,
		"Notifications fanned out",
		"event", "notification.fanned_out",
		"outbox_id", work.ID,
		"subject_type", work.SubjectType,
		"subject_id", work.SubjectID,
		"created", result.Created,
		"reused", result.Reused,
	)
	return nil
}

func (job *Job) logCycle(ctx context.Context, stats cycleStats) {
	job.logger.InfoContext(ctx,
		"Notification cycle finished",
		"event", "notification.cycle",
		"reclaimed", stats.reclaimed,
		"enqueued_articles", stats.enqueuedArticle,
		"enqueued_calendar_events", stats.enqueuedEvent,
		"claimed", stats.claimed,
		"fanned_out", stats.fannedOut,
		"created", stats.created,
		"reused", stats.reused,
		"failed_backoff", stats.failedBackoff,
		"failed_permanent", stats.failedPermanent,
		"webhook_reclaimed", stats.webhookReclaimed,
		"webhook_enqueued", stats.webhookEnqueued,
		"webhook_claimed", stats.webhookClaimed,
		"webhook_sent", stats.webhookSent,
		"webhook_disconnected", stats.webhookDisconnected,
		"webhook_failed_backoff", stats.webhookFailedBackoff,
		"webhook_failed_permanent", stats.webhookFailedPermanent,
	)
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
