package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/config"
	indexingrepositories "github.com/Rahmannugar/macro-terminal/server/internal/indexing/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/cache"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database"
	"github.com/Rahmannugar/macro-terminal/server/internal/vector"
	"github.com/google/uuid"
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
	verify := flag.Bool("verify-bge", false, "Check BGE coverage without writing vectors or jobs")
	release := flag.Bool("release-gemini", false, "Make pending Gemini embedding pauses eligible now")
	flag.Parse()
	if flag.NArg() != 0 || (*prepare && (*verify || *release)) || (*verify && *release) {
		return fmt.Errorf("choose one reindex operation")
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
		return checkBGE(root, cfg, repository, *verify)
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

func checkBGE(ctx context.Context, cfg config.Config, repo *indexingrepositories.OutboxRepository, verifyOnly bool) error {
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
	var indexed, reused, missing int
	for {
		rows, err := repo.ArticlesForRebuild(ctx, cursor, int32(cfg.Worker.Indexing))
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		batch := make([]vector.Article, 0, len(rows))
		for _, row := range rows {
			article := vector.Article{ID: row.ID, Title: row.Title, Content: row.Content}
			if row.PublishedAt != nil {
				article.PublishedAt = *row.PublishedAt
			}
			current, err := client.HasCurrentVector(ctx, article)
			if err != nil {
				return fmt.Errorf("check prepared vector for article %s: %w", article.ID, err)
			}
			if current {
				reused++
				continue
			}
			if verifyOnly {
				missing++
				continue
			}
			batch = append(batch, article)
		}
		if len(batch) > 0 {
			failures, err := client.StoreArticles(ctx, batch)
			if err != nil {
				return err
			}
			for i, failure := range failures {
				if failure != nil {
					return fmt.Errorf("prepare vector for article %s: %w", batch[i].ID, failure)
				}
			}
			indexed += len(batch)
		}
		cursor = rows[len(rows)-1].ID
	}
	if verifyOnly {
		slog.InfoContext(ctx, "Checked BGE vectors for enriched articles", "articles", reused+missing, "current", reused, "missing", missing)
		if missing > 0 {
			return fmt.Errorf("%d retained enriched articles lack a current BGE vector", missing)
		}
		return nil
	}
	slog.InfoContext(ctx, "Prepared BGE vectors for enriched articles", "articles", indexed+reused, "indexed", indexed, "reused", reused)
	return nil
}
