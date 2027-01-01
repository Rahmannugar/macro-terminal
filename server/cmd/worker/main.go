package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/ai"
	articlemodels "github.com/Rahmannugar/macro-terminal/server/internal/articles/models"
	articlerepositories "github.com/Rahmannugar/macro-terminal/server/internal/articles/repositories"
	calendarmodels "github.com/Rahmannugar/macro-terminal/server/internal/calendar/models"
	calendarepositories "github.com/Rahmannugar/macro-terminal/server/internal/calendar/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/clustering"
	clusteringrepositories "github.com/Rahmannugar/macro-terminal/server/internal/clustering/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/config"
	"github.com/Rahmannugar/macro-terminal/server/internal/enrichment"
	enrichmentrepositories "github.com/Rahmannugar/macro-terminal/server/internal/enrichment/repositories"
	entityrepositories "github.com/Rahmannugar/macro-terminal/server/internal/entities/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/events"
	"github.com/Rahmannugar/macro-terminal/server/internal/hydration"
	hydrationrepositories "github.com/Rahmannugar/macro-terminal/server/internal/hydration/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/indexing"
	indexingrepositories "github.com/Rahmannugar/macro-terminal/server/internal/indexing/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/cache"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database"
	emaildelivery "github.com/Rahmannugar/macro-terminal/server/internal/infra/emaildelivery"
	emaildeliveryrepositories "github.com/Rahmannugar/macro-terminal/server/internal/infra/emaildelivery/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/Rahmannugar/macro-terminal/server/internal/ingestion"
	"github.com/Rahmannugar/macro-terminal/server/internal/mapping"
	marketmodels "github.com/Rahmannugar/macro-terminal/server/internal/market/models"
	marketrepositories "github.com/Rahmannugar/macro-terminal/server/internal/market/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/notification"
	notificationrepositories "github.com/Rahmannugar/macro-terminal/server/internal/notification/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/notification/webhook"
	"github.com/Rahmannugar/macro-terminal/server/internal/retention"
	retentionrepositories "github.com/Rahmannugar/macro-terminal/server/internal/retention/repositories"
	sourcesrepositories "github.com/Rahmannugar/macro-terminal/server/internal/sources/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/vector"
	"github.com/jackc/pgx/v5"
)

const (
	databaseTimeout      = 10 * time.Second
	redisTimeout         = 5 * time.Second
	shutdownTimeout      = 15 * time.Second
	providerFetchTimeout = 30 * time.Second
	// databasePoolDefault stays modest because ingestion slots wait on
	// providers, not PostgreSQL.
	databasePoolDefault int32 = 22
	// scheduleChangeChannel must match the channel the database trigger
	// notifies on configuration changes.
	scheduleChangeChannel = "macro_terminal_source_configurations"
	// outboxChannel must match the channel the database trigger notifies on.
	outboxChannel = "macro_terminal_outbox"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)
	if err := run(); err != nil {
		logger.Error("worker stopped", "error", err)
		os.Exit(1)
	}
}

func run() (runError error) {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	telemetryRuntime, err := telemetry.New(context.Background(), "macro-terminal-worker", string(cfg.Environment))
	if err != nil {
		return fmt.Errorf("initialize telemetry: %w", err)
	}
	logger := telemetryRuntime.Logger()
	slog.SetDefault(logger)
	// Telemetry starts before infrastructure and stops after it so shutdown
	// failures retain their trace and log correlation.
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := telemetryRuntime.Shutdown(ctx); err != nil {
			runError = errors.Join(runError, fmt.Errorf("shutdown telemetry: %w", err))
		}
	}()

	databaseContext, cancelDatabase := context.WithTimeout(context.Background(), databaseTimeout)
	databasePool, err := database.Open(databaseContext, cfg.Database.ConnectionString(), cfg.Database.WorkerPoolOr(databasePoolDefault))
	cancelDatabase()
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer databasePool.Close()

	redisClient, err := cache.Open(cfg.Redis.URL)
	if err != nil {
		return fmt.Errorf("connect Redis: %w", err)
	}
	defer func() {
		if err := redisClient.Close(); err != nil {
			runError = errors.Join(runError, fmt.Errorf("close Redis client: %w", err))
		}
	}()
	redisContext, cancelRedis := context.WithTimeout(context.Background(), redisTimeout)
	err = redisClient.Ping(redisContext).Err()
	cancelRedis()
	if err != nil {
		return fmt.Errorf("ping Redis: %w", err)
	}
	resourceStore := cache.NewJSONStore(redisClient)
	dependencyCircuits := circuitbreaker.New(redisClient, logger)

	sourceRepository := sourcesrepositories.NewSourceRepository(databasePool)
	entityRepository := entityrepositories.NewEntityRepository(databasePool)
	candleRepository := marketrepositories.NewCandleRepository(databasePool)
	sourceFetcher := ingestion.NewFetcher(
		telemetry.NewHTTPClient(providerFetchTimeout),
		dependencyCircuits,
		logger,
	)
	articleRepository := articlerepositories.NewArticleRepository(databasePool, resourceStore)
	calendarRepository := calendarepositories.NewEventRepository(databasePool, resourceStore)
	ingestionRunner := ingestion.NewRunner(
		sourceRepository,
		sourceFetcher,
		mapping.NewLoader(entityRepository),
		func(tx pgx.Tx, afterCommit func(func(context.Context))) ingestion.RunWriters {
			return ingestion.RunWriters{
				Articles: func(ctx context.Context, entries []articlemodels.PersistEntry) (articlemodels.PersistStats, error) {
					return articleRepository.PersistArticlesInTx(ctx, tx, entries, afterCommit)
				},
				Events: func(ctx context.Context, entries []calendarmodels.PersistEntry) (calendarmodels.PersistStats, error) {
					return calendarRepository.PersistEventsInTx(ctx, tx, entries, afterCommit)
				},
				Candles: func(ctx context.Context, candles []marketmodels.PersistCandle) (int64, error) {
					return candleRepository.UpsertCandlesInTx(ctx, tx, candles)
				},
			}
		},
		cfg.Worker.IngestionTimeout,
		entityRepository,
		logger,
		ingestion.DefaultCadences(),
		events.NewFeedSignaler(redisClient),
		cfg.Retention.ArticleDays,
	)

	signalContext, stopSignals := signal.NotifyContext(
		context.Background(), syscall.SIGINT, syscall.SIGTERM,
	)
	defer stopSignals()

	enrichmentJob := enrichment.NewJob(
		enrichmentrepositories.NewOutboxRepository(databasePool, resourceStore),
		entityRepository,
		ai.NewClient(ai.WithBackupKey(ai.WithProviderCircuit(telemetry.NewHTTPClient(providerFetchTimeout), dependencyCircuits), cfg.AI.APIKey, cfg.AI.BackupAPIKey), cfg.AI.APIKey, cfg.AI.Model),
		cfg.AI.Model,
		cfg.AI.APIKey != "",
		logger,
	)

	vectorEnabled := cfg.Ahnlich.AIAddr != "" && cfg.Ahnlich.DBAddr != ""
	var articleVectors vector.Client
	if vectorEnabled {
		articleVectors, err = vector.NewClient(
			cfg.Ahnlich.DBAddr,
			cfg.Ahnlich.AIAddr,
			dependencyCircuits,
		)
		if err != nil {
			return fmt.Errorf("configure article vectors: %w", err)
		}
	}
	indexingJob := indexing.NewJob(
		indexingrepositories.NewOutboxRepository(databasePool),
		articleVectors,
		vectorEnabled,
		logger,
	)
	clusteringJob := clustering.NewJob(
		clusteringrepositories.NewRepository(databasePool, resourceStore),
		articleVectors,
		vectorEnabled,
		logger,
	)
	notificationCipher, err := webhook.NewCipher(cfg.Auth.OTPHMACSecret)
	if err != nil {
		return fmt.Errorf("configure notification webhooks: %w", err)
	}
	notificationJob := notification.NewJob(
		notificationrepositories.NewRepository(databasePool),
		logger,
		telemetry.NewHTTPClient(providerFetchTimeout),
		notificationCipher,
		cfg.Auth.ClientBaseURL,
	)
	notificationJob.FanOutTimeout = cfg.Worker.NotificationFanOutTimeout
	notificationJob.WebhookTimeout = cfg.Worker.WebhookDeliveryTimeout
	hydrationJob := hydration.NewJob(
		hydrationrepositories.NewRepository(databasePool, resourceStore),
		sourceFetcher,
		logger,
	)
	emailQueue, err := emaildelivery.NewQueue(databasePool, cfg.Auth.OTPHMACSecret)
	if err != nil {
		return fmt.Errorf("configure email delivery queue: %w", err)
	}
	emailSender, err := emaildelivery.NewResendSender(
		telemetry.NewHTTPClient(providerFetchTimeout),
		cfg.Resend.APIKey,
		cfg.Resend.NoReplyFrom,
	)
	if err != nil {
		return fmt.Errorf("configure email delivery sender: %w", err)
	}
	emailJob := emaildelivery.NewJob(
		emaildeliveryrepositories.NewRepository(databasePool),
		emailQueue,
		emailSender,
		logger,
	)
	emailJob.Timeout = cfg.Worker.EmailDeliveryTimeout
	backfillJob := ingestion.NewBackfillJob(
		sourceRepository,
		entityRepository,
		candleRepository,
		sourceFetcher,
		cfg.Backfill.DailyDays,
		cfg.Backfill.MinuteDays,
		cfg.Worker.BackfillTimeout,
		logger,
	)
	// Retention only touches the vector index when it is configured; the
	// relational rows are flushed either way.
	var retentionVectors retention.VectorStore
	if vectorEnabled {
		retentionVectors = articleVectors
	}
	retentionJob := retention.NewJob(
		retentionrepositories.NewRepository(databasePool),
		retentionVectors,
		cfg.Retention.ArticleDays,
		cfg.Worker.RetentionTimeout,
		logger,
	)

	notificationJob.FanOutParallel = cfg.Worker.FanOutParallel
	notificationJob.WebhookParallel = cfg.Worker.WebhookParallel
	emailJob.EmailParallel = cfg.Worker.EmailParallel
	ingestionRunner.Parallel = cfg.Worker.SourceParallel
	backfillJob.Parallel = cfg.Worker.BackfillParallel
	pressure := &queuePressure{high: int64(cfg.Worker.QueueHighWater), set: ingestionRunner.SetArticlePressure}
	hydrationJob.Limits = cfg.Worker
	clusteringJob.Limits = cfg.Worker
	enrichmentJob.Limits = cfg.Worker
	indexingJob.Limits = cfg.Worker
	tasks := []workerTask{
		{name: "circuit-monitor", run: dependencyCircuits.Monitor},
		{name: "database-monitor", run: func(ctx context.Context) error { return database.Monitor(ctx, databasePool) }},
		{name: "queue-monitor", run: func(ctx context.Context) error { return monitorQueues(ctx, databasePool, logger, pressure) }},
		{name: "ingestion-runner", run: ingestionRunner.Run},
		{name: "schedule-listener", run: func(ctx context.Context) error {
			return database.Listen(ctx, logger, cfg.Database.ConnectionString(), scheduleChangeChannel, ingestionRunner.Wake)
		}},
		{name: "outbox-listener", run: func(ctx context.Context) error {
			return database.Listen(ctx, logger, cfg.Database.ConnectionString(), outboxChannel, func() {
				enrichmentJob.Wake()
				indexingJob.Wake()
				clusteringJob.Wake()
				notificationJob.Wake()
				hydrationJob.Wake()
				emailJob.Wake()
			})
		}},
		{name: "enrichment-job", run: enrichmentJob.Run},
		{name: "indexing-job", run: indexingJob.Run},
		{name: "clustering-job", run: clusteringJob.Run},
		{name: "notification-job", run: notificationJob.Run},
		{name: "hydration-job", run: hydrationJob.Run},
		{name: "email-delivery-job", run: emailJob.Run},
		{name: "backfill-job", run: backfillJob.Run},
		{name: "retention-job", run: retentionJob.Run},
	}
	return serveWorker(signalContext, cfg.HTTP.Address(), tasks, databasePool, shutdownTimeout, logger)
}
