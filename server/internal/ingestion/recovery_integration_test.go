//go:build integration

package ingestion

import (
	"context"
	"errors"
	"testing"
	"time"

	articlemodels "github.com/Rahmannugar/macro-terminal/server/internal/articles/models"
	articlerepositories "github.com/Rahmannugar/macro-terminal/server/internal/articles/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database/testdb"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	sourcerepositories "github.com/Rahmannugar/macro-terminal/server/internal/sources/repositories"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestSourceRunRecovery(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	ctx := t.Context()
	sources := sourcerepositories.NewSourceRepository(pool)
	source, err := sources.UpsertSource(ctx, models.Source{ID: uuid.New(), Name: "Recovery Test News", Type: "news"})
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := sources.CreateSourceConfiguration(ctx, models.SourceConfiguration{
		ID: uuid.New(), SourceID: source.ID, Type: "rss", Config: []byte(`{"url":"https://example.com/feed"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	const timeout = 2 * time.Minute
	dispatch := time.Now().UTC().Truncate(time.Microsecond)
	type claimResult struct {
		attempt            uuid.UUID
		claimed, reclaimed bool
		err                error
	}
	claim := func() claimResult {
		attempt := uuid.New()
		claimed, reclaimed, err := sources.ClaimSourceRun(ctx, configuration.ID, attempt, dispatch,
			dispatch.Add(-DefaultCadences().News), timeout)
		return claimResult{attempt: attempt, claimed: claimed, reclaimed: reclaimed, err: err}
	}
	start := make(chan struct{})
	results := make(chan claimResult, 2)
	for range 2 {
		go func() {
			<-start
			results <- claim()
		}()
	}
	close(start)
	var initial uuid.UUID
	for range 2 {
		result := <-results
		if result.err != nil || result.reclaimed {
			t.Fatalf("first claim returned %+v", result)
		}
		if result.claimed {
			if initial != uuid.Nil {
				t.Fatal("two workers claimed the same source")
			}
			initial = result.attempt
		}
	}
	if initial == uuid.Nil {
		t.Fatal("no worker claimed the source")
	}
	if err := sources.RenewSourceRun(ctx, configuration.ID, initial); err != nil {
		t.Fatalf("renew current claim: %v", err)
	}

	expire := func(query string) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, configuration.ID); err != nil {
			t.Fatal(err)
		}
	}
	expire(`UPDATE source_configurations SET run_lease_until = clock_timestamp() - interval '1 second' WHERE id = $1`)
	if result := claim(); result.err != nil || result.claimed {
		t.Fatalf("claim during missed-heartbeat grace returned %+v", result)
	}
	expire(`UPDATE source_configurations SET run_lease_until = clock_timestamp() - interval '20 seconds' WHERE id = $1`)
	replacement := claim()
	if replacement.err != nil || !replacement.claimed || !replacement.reclaimed {
		t.Fatalf("expired heartbeat claim returned %+v", replacement)
	}
	if err := sources.RenewSourceRun(ctx, configuration.ID, initial); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("stale heartbeat = %v, want lost claim", err)
	}
	articles := articlerepositories.NewArticleRepository(pool, nil)
	err = sources.FinishSourceRun(ctx, configuration.ID, initial, func(ctx context.Context, tx pgx.Tx) error {
		_, err := articles.PersistArticlesInTx(ctx, tx, []articlemodels.PersistEntry{
			{SourceID: source.ID, Title: "Stale result", URL: "https://example.com/news"},
		}, func(func(context.Context)) {})
		return err
	})
	if !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("stale completion = %v, want lost claim", err)
	}
	assertArticles := func(want int) {
		t.Helper()
		var count int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM articles WHERE source_id = $1", source.ID).Scan(&count); err != nil || count != want {
			t.Fatalf("articles = %d, want %d, error = %v", count, want, err)
		}
	}
	assertArticles(0)

	expire(`UPDATE source_configurations SET run_deadline = clock_timestamp() - interval '1 second' WHERE id = $1`)
	if result := claim(); result.err != nil || result.claimed {
		t.Fatalf("claim during deadline grace returned %+v", result)
	}
	expire(`UPDATE source_configurations SET run_deadline = clock_timestamp() - interval '20 seconds' WHERE id = $1`)
	fetcher := &fakeSourceFetcher{byID: map[uuid.UUID]fakeFetchResult{
		configuration.ID: {result: Result{Items: []Item{{Title: "Recovered article", URL: "https://example.com/news"}}}},
	}}
	bind := func(tx pgx.Tx, afterCommit func(func(context.Context))) RunWriters {
		return RunWriters{Articles: func(ctx context.Context, entries []articlemodels.PersistEntry) (articlemodels.PersistStats, error) {
			return articles.PersistArticlesInTx(ctx, tx, entries, afterCommit)
		}}
	}
	run := func() {
		runner := NewRunner(sources, fetcher, &fakeDictionaryLoader{}, bind, timeout, nil,
			discardLogger(), DefaultCadences(), nil, 183)
		runner.now = func() time.Time { return dispatch.Add(time.Minute) }
		runner.runDue(ctx)
	}
	run()
	assertArticles(1)
	completed, err := sources.SourceConfigurationByID(ctx, configuration.ID)
	if err != nil || completed.LastRunAt == nil || !completed.LastRunAt.Equal(dispatch) {
		t.Fatalf("recovered run failed to checkpoint its original dispatch: %+v, error = %v", completed, err)
	}

	run()
	if fetcher.fetchCount() != 1 {
		t.Fatalf("fetched %d times, want one fetch across restart", fetcher.fetchCount())
	}
}
