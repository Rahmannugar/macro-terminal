package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/config"
	indexingrepositories "github.com/Rahmannugar/macro-terminal/server/internal/indexing/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/cache"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database"
	"github.com/Rahmannugar/macro-terminal/server/internal/vector"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	reindexTimeout = 60 * time.Second
	enqueueBatch   = 500
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	if err := run(); err != nil {
		logger.Error("reindex failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	prepare := flag.Bool("prepare-bge", false, "Populate the BGE store without changing jobs")
	parallel := flag.Int("prepare-parallel", 1, "Concurrent BGE preparation pages (1–4)")
	verify := flag.Bool("verify-bge", false, "Check BGE coverage without writing vectors or jobs")
	release := flag.Bool("release-gemini", false, "Make pending Gemini embedding pauses eligible now")
	flag.Parse()
	if flag.NArg() != 0 || (*prepare && (*verify || *release)) || (*verify && *release) {
		return fmt.Errorf("choose one reindex operation")
	}
	if *parallel < 1 || *parallel > 4 || (!*prepare && *parallel != 1) {
		return fmt.Errorf("prepare-parallel requires prepare-bge and a value from 1 to 4")
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}

	root, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(root, reindexTimeout)
	defer cancel()

	pool, err := database.Open(ctx, cfg.Database.ConnectionString(), 5)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	repository := indexingrepositories.NewOutboxRepository(pool)
	if *prepare || *verify {
		return checkBGE(root, cfg, repository, *verify, *parallel)
	}
	if *release {
		n, err := repository.ReleaseEmbeddingPauses(ctx)
		if err == nil {
			slog.InfoContext(ctx, "Released Gemini embedding pauses", "jobs", n)
		}
		return err
	}
	reopened, err := repository.ReopenIndexJobs(ctx)
	if err != nil {
		return err
	}

	var enqueued int64
	for {
		queued, err := repository.EnqueueMissingIndexJobs(ctx, enqueueBatch)
		if err != nil {
			return err
		}
		enqueued += queued
		if queued == 0 {
			break
		}
	}

	logger := slog.Default()
	logger.InfoContext(ctx,
		"Article index work reset for rebuild",
		"event", "indexing.reindex",
		"reopened", reopened,
		"enqueued", enqueued,
	)
	return nil
}

func checkBGE(ctx context.Context, cfg config.Config, repo *indexingrepositories.OutboxRepository, verifyOnly bool, parallel int) error {
	if cfg.Ahnlich.AIAddr == "" || cfg.Ahnlich.DBAddr == "" {
		return fmt.Errorf("both Ahnlich addresses are required")
	}
	redis, err := cache.Open(cfg.Redis.URL)
	if err != nil {
		return err
	}
	defer func() { _ = redis.Close() }()
	client, err := vector.NewClient(cfg.Ahnlich.DBAddr, cfg.Ahnlich.AIAddr, circuitbreaker.New(redis, slog.Default()))
	if err != nil {
		return err
	}
	var cursor uuid.UUID
	var inspected, pending atomic.Int64
	group, pageCtx := errgroup.WithContext(ctx)
	group.SetLimit(parallel)
	var scanErr error
	for {
		rows, err := repo.ArticlesForRebuild(pageCtx, cursor, int32(min(cfg.Worker.Indexing, 50)))
		if err != nil {
			scanErr = err
			break
		}
		if len(rows) == 0 {
			break
		}
		page := make([]vector.Article, 0, len(rows))
		for _, row := range rows {
			article := vector.Article{ID: row.ID, Title: row.Title, Content: row.Content}
			if row.PublishedAt != nil {
				article.PublishedAt = *row.PublishedAt
			}
			page = append(page, article)
		}
		group.Go(func() error {
			if err := pageCtx.Err(); err != nil {
				return err
			}
			count, err := checkPage(pageCtx, client, page, verifyOnly)
			if err == nil {
				inspected.Add(int64(len(page)))
				pending.Add(int64(count))
			}
			return err
		})
		cursor = rows[len(rows)-1].ID
	}
	if err := group.Wait(); err != nil {
		return err
	}
	if scanErr != nil {
		return scanErr
	}
	total, count := inspected.Load(), pending.Load()
	reused := total - count
	if verifyOnly {
		slog.InfoContext(ctx, "Checked BGE vectors for published articles", "articles", total, "current", reused, "missing", count)
		if count > 0 {
			return fmt.Errorf("%d retained published articles lack a current BGE vector", count)
		}
		return nil
	}
	slog.InfoContext(ctx, "Prepared BGE vectors for published articles", "articles", total, "indexed", count, "reused", reused)
	return nil
}

func checkPage(ctx context.Context, client vector.Client, page []vector.Article, verifyOnly bool) (int, error) {
	pending := -1
	for attempt := 1; ; attempt++ {
		current, err := client.CurrentArticleVectors(ctx, page)
		if err == nil {
			batch := make([]vector.Article, 0, len(page))
			for _, article := range page {
				if !current[article.ID] {
					batch = append(batch, article)
				}
			}
			if pending < 0 {
				pending = len(batch)
			}
			if verifyOnly || len(batch) == 0 {
				return pending, nil
			}
			var failures []error
			failures, _, err = client.StoreArticles(ctx, batch)
			for _, failure := range failures {
				if failure == nil {
					continue
				}
				if _, retry := retryDelay(failure); !retry {
					return 0, failure
				}
				err = failure
			}
			if err == nil {
				return pending, nil
			}
		}
		delay, retry := retryDelay(err)
		if !retry {
			return 0, err
		}
		if attempt >= 8 {
			return 0, fmt.Errorf("BGE page failed after %d attempts: %w", attempt, err)
		}
		delay = max(delay, time.Duration(attempt)*time.Second)
		slog.WarnContext(ctx, "Retrying BGE page", "attempt", attempt, "delay_seconds", delay.Seconds())
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func retryDelay(err error) (time.Duration, bool) {
	if pause, ok := circuitbreaker.Paused(err); ok {
		return pause.After, true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return 0, true
	}
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.Unavailable, codes.Internal:
		return 0, true
	}
	return 0, false
}
