//go:build integration

package integration_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/common/ids"
	enrichmentrepositories "github.com/Rahmannugar/macro-terminal/server/internal/enrichment/repositories"
	hydrationrepositories "github.com/Rahmannugar/macro-terminal/server/internal/hydration/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database/testdb"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	sourcemodels "github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	sourcerepositories "github.com/Rahmannugar/macro-terminal/server/internal/sources/repositories"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const listingConfig = `{"url":"https://example.test/listing","selectors":{"item":"li","title":"a","content":".body"}}`

func TestHydrationClaimRecovery(t *testing.T) {
	ctx := t.Context()
	pool := testdb.OpenMigratedDatabase(t)
	repository := hydrationrepositories.NewRepository(pool, nil)
	sourceID := seedHydrationSource(t, pool, sourcerepositories.NewSourceRepository(pool), "Recovery Source", "web", listingConfig)
	seedHydratableArticle(t, pool, sourceID, "First article", "https://example.test/first")
	seedHydratableArticle(t, pool, sourceID, "Second article", "https://example.test/second")
	if n, err := repository.EnqueueMissingContentJobs(ctx, 2); err != nil || n != 2 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}
	claimed, err := repository.ClaimBatch(ctx, 2, 2*time.Minute)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	expired, sibling := claimed[0], claimed[1]
	if _, err := pool.Exec(ctx, `UPDATE outbox SET lease_until=now()-interval '1 minute' WHERE id=$1`, expired.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.Heartbeat(ctx, expired); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("expired heartbeat = %v", err)
	}
	if err := repository.Heartbeat(ctx, sibling); err != nil {
		t.Fatalf("sibling heartbeat = %v", err)
	}
	if n, err := repository.ReclaimStaleContentJobs(ctx); err != nil || n != 1 {
		t.Fatalf("reclaim = %d, %v", n, err)
	}
	recovered, err := repository.ClaimBatch(ctx, 2, time.Minute)
	if err != nil || len(recovered) != 1 || recovered[0].ID != expired.ID || recovered[0].AttemptID == expired.AttemptID {
		t.Fatalf("recovered claim = %v, %v", recovered, err)
	}
	body := strings.Repeat("retained article body ", 30)
	if changed, err := repository.CommitContent(ctx, expired, body); changed != 0 || !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("superseded commit = %d, %v", changed, err)
	}
	if sufficient, err := repository.ContentIsSufficient(ctx, expired.ArticleID); err != nil || sufficient {
		t.Fatalf("content after stale commit = %v, %v", sufficient, err)
	}
	if changed, err := repository.CommitContent(ctx, recovered[0], body); err != nil || changed != 1 {
		t.Fatalf("current commit = %d, %v", changed, err)
	}
	if sufficient, err := repository.ContentIsSufficient(ctx, expired.ArticleID); err != nil || !sufficient {
		t.Fatalf("content after successful commit = %v, %v", sufficient, err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM outbox WHERE id=$1`, expired.ID).Scan(&status); err != nil || status != "done" {
		t.Fatalf("hydration status = %q, %v", status, err)
	}
}

func TestContentEnqueueGuards(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	repository := hydrationrepositories.NewRepository(pool, nil)
	sourceRepository := sourcerepositories.NewSourceRepository(pool)

	hydratedSource := seedHydrationSource(t, pool, sourceRepository, "Content Source", "web", listingConfig)
	selectorlessSource := seedHydrationSource(t, pool, sourceRepository, "Selectorless Source", "web",
		`{"url":"https://example.test/other","selectors":{"item":"li","title":"a"}}`)
	apiSource := seedHydrationSource(t, pool, sourceRepository, "API Source", "api",
		`{"url":"https://api.example.test/articles"}`)
	configlessSource := seedConfiglessHydrationSource(t, pool, sourceRepository, "Configless Source")

	seedHydratableArticle(t, pool, hydratedSource, "Missing body", "https://example.test/a")
	existing := "<p>Existing.</p>"
	seedHydrationArticle(t, pool, hydratedSource, "Already has body", "https://example.test/b", &existing)
	seedHydratableArticle(t, pool, selectorlessSource, "No selector source", "https://example.test/c")
	seedHydratableArticle(t, pool, apiSource, "API source", "https://example.test/d")
	seedHydratableArticle(t, pool, configlessSource, "Configless source", "https://example.test/e")

	queued, err := repository.EnqueueMissingContentJobs(t.Context(), 16)
	if err != nil {
		t.Fatalf("enqueue content jobs: %v", err)
	}
	if queued != 4 {
		t.Fatalf("first enqueue = %d, want 4 (a missing body or a body under the length floor, when the source has a configuration)", queued)
	}
	queued, err = repository.EnqueueMissingContentJobs(t.Context(), 16)
	if err != nil {
		t.Fatalf("repeat enqueue: %v", err)
	}
	if queued != 0 {
		t.Fatalf("repeat enqueue = %d, want 0 (the queued rows block requeueing)", queued)
	}
}

func TestContentClaimStoreComplete(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	repository := hydrationrepositories.NewRepository(pool, nil)
	sourceRepository := sourcerepositories.NewSourceRepository(pool)

	sourceID := seedHydrationSource(t, pool, sourceRepository, "Lifecycle Source", "web", listingConfig)
	articleID := seedHydratableArticle(t, pool, sourceID, "Lifecycle article", "https://example.test/lifecycle")

	if _, err := repository.EnqueueMissingContentJobs(t.Context(), 16); err != nil {
		t.Fatalf("enqueue content jobs: %v", err)
	}
	claimed, err := repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim batch: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed = %d, want 1", len(claimed))
	}
	work := claimed[0]
	if work.ArticleID != articleID || work.Attempts != 1 {
		t.Fatalf("claimed = %+v, want the article on attempt 1", work)
	}
	if err := repository.Defer(t.Context(), work, time.Minute, "publisher paused"); err != nil {
		t.Fatal(err)
	}
	var attempts int32
	var available time.Time
	if err := pool.QueryRow(t.Context(), `SELECT attempts,available_at FROM outbox WHERE id=$1`, work.ID).Scan(&attempts, &available); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || !available.After(time.Now().Add(50*time.Second)) {
		t.Fatalf("deferral attempts=%d available=%s", attempts, available)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE outbox SET available_at=now() WHERE id=$1`, work.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err = repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Attempts != 1 {
		t.Fatalf("claim after deferral=%v error=%v", claimed, err)
	}

	target, err := repository.ContentTarget(t.Context(), work.ArticleID)
	if err != nil {
		t.Fatalf("content target: %v", err)
	}
	if target.ArticleURL != "https://example.test/lifecycle" {
		t.Errorf("article URL = %q", target.ArticleURL)
	}
	if target.SourceName != "Lifecycle Source" {
		t.Errorf("source name = %q", target.SourceName)
	}
	if target.ConfigurationType != "web" {
		t.Errorf("configuration type = %q", target.ConfigurationType)
	}

	work = claimed[0]
	for i, tc := range []struct {
		body string
		want int64
	}{
		{"<p>Hydrated body.</p>", 1},
		{"<p>Short.</p>", 0},
		{"<p>Hydrated body with considerably more text than before.</p>", 1},
	} {
		if i > 0 {
			if _, err := pool.Exec(t.Context(), `UPDATE outbox SET status='pending', available_at=now() WHERE id=$1`, work.ID); err != nil {
				t.Fatal(err)
			}
			claimed, err := repository.ClaimBatch(t.Context(), 1, time.Minute)
			if err != nil || len(claimed) != 1 {
				t.Fatalf("claim replay = %v, %v", claimed, err)
			}
			work = claimed[0]
		}
		stored, err := repository.CommitContent(t.Context(), work, tc.body)
		if err != nil || stored != tc.want {
			t.Fatalf("commit %d stored = %d, error = %v, want %d", i, stored, err, tc.want)
		}
	}
	claimed, err = repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim after complete: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("claimed after complete = %d, want 0", len(claimed))
	}
}

func TestPermanentContentFailureBlocksRequeue(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	repository := hydrationrepositories.NewRepository(pool, nil)
	sourceRepository := sourcerepositories.NewSourceRepository(pool)

	sourceID := seedHydrationSource(t, pool, sourceRepository, "Failing Source", "web", listingConfig)
	body := "Publisher-supplied teaser."
	articleID := seedHydrationArticle(t, pool, sourceID, "Failing article", "https://example.test/fail", &body)

	if _, err := repository.EnqueueMissingContentJobs(t.Context(), 16); err != nil {
		t.Fatalf("enqueue content jobs: %v", err)
	}
	claimed, err := repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim batch: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed = %d, want 1", len(claimed))
	}
	if err := repository.FailPermanently(t.Context(), claimed[0], "publisher denied access"); err != nil {
		t.Fatalf("fail permanently: %v", err)
	}

	queued, err := repository.EnqueueMissingContentJobs(t.Context(), 16)
	if err != nil {
		t.Fatalf("enqueue after failure: %v", err)
	}
	if queued != 0 {
		t.Fatalf("enqueue after failure = %d, want 0 (the failed row blocks requeueing)", queued)
	}
	claimed, err = repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim after failure: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("claimed after failure = %d, want 0", len(claimed))
	}

	enrichment := enrichmentrepositories.NewOutboxRepository(pool, nil)
	queued, err = enrichment.EnqueueMissingArticles(t.Context(), 16)
	if err != nil || queued != 1 {
		t.Fatalf("enqueue enrichment after hydration failure = %d, error = %v, want 1 job", queued, err)
	}
	jobs, err := enrichment.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil || len(jobs) != 1 || jobs[0].ArticleID != articleID {
		t.Fatalf("claim enrichment after hydration failure = %+v, error = %v, want article %s", jobs, err, articleID)
	}
	article, err := enrichment.Article(t.Context(), articleID)
	if err != nil || article.Content != body {
		t.Fatalf("enrichment content = %q, error = %v, want %q", article.Content, err, body)
	}
}

func TestContentTargetPrefersWebConfig(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	repository := hydrationrepositories.NewRepository(pool, nil)
	sourceRepository := sourcerepositories.NewSourceRepository(pool)

	sourceID := seedHydrationSource(t, pool, sourceRepository, "Mixed Source", "rss", `{"url":"https://example.test/feed"}`)
	if _, err := sourceRepository.CreateSourceConfiguration(t.Context(), sourcemodels.SourceConfiguration{
		ID:       testID(t),
		SourceID: sourceID,
		Type:     "web",
		Config:   []byte(`{"url":"https://example.test/listing","selectors":{"item":"li","title":"a"}}`),
	}); err != nil {
		t.Fatalf("create web configuration: %v", err)
	}
	articleID := seedHydratableArticle(t, pool, sourceID, "Mixed article", "https://example.test/mixed")

	target, err := repository.ContentTarget(t.Context(), articleID)
	if err != nil {
		t.Fatalf("content target: %v", err)
	}
	if target.ConfigurationType != "web" {
		t.Errorf("configuration type = %q, want web (preferred over the rss configuration)", target.ConfigurationType)
	}
}

func TestContentTargetUsesOnlyConfigForRSSSource(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	repository := hydrationrepositories.NewRepository(pool, nil)
	sourceRepository := sourcerepositories.NewSourceRepository(pool)

	sourceID := seedHydrationSource(t, pool, sourceRepository, "RSS Source", "rss", `{"url":"https://example.test/feed"}`)
	articleID := seedHydratableArticle(t, pool, sourceID, "RSS article", "https://example.test/rss-article")

	target, err := repository.ContentTarget(t.Context(), articleID)
	if err != nil {
		t.Fatalf("content target: %v", err)
	}
	if target.ConfigurationType != "rss" {
		t.Errorf("configuration type = %q, want rss (the source's only configuration)", target.ConfigurationType)
	}
}

func seedHydrationSource(
	t *testing.T,
	pool *pgxpool.Pool,
	sourceRepository *sourcerepositories.SourceRepository,
	name string,
	kind string,
	config string,
) uuid.UUID {
	t.Helper()
	source, err := sourceRepository.UpsertSource(t.Context(), sourcemodels.Source{
		ID: testID(t), Name: name, Type: "news",
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	if _, err := sourceRepository.CreateSourceConfiguration(t.Context(), sourcemodels.SourceConfiguration{
		ID:       testID(t),
		SourceID: source.ID,
		Type:     kind,
		Config:   []byte(config),
	}); err != nil {
		t.Fatalf("create source configuration: %v", err)
	}
	return source.ID
}

func seedConfiglessHydrationSource(
	t *testing.T,
	pool *pgxpool.Pool,
	sourceRepository *sourcerepositories.SourceRepository,
	name string,
) uuid.UUID {
	t.Helper()
	source, err := sourceRepository.UpsertSource(t.Context(), sourcemodels.Source{
		ID: testID(t), Name: name, Type: "news",
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	return source.ID
}

func seedHydratableArticle(t *testing.T, pool *pgxpool.Pool, sourceID uuid.UUID, title, url string) uuid.UUID {
	t.Helper()
	return seedHydrationArticle(t, pool, sourceID, title, url, nil)
}

func seedHydrationArticle(t *testing.T, pool *pgxpool.Pool, sourceID uuid.UUID, title, url string, content *string) uuid.UUID {
	t.Helper()
	id := testID(t)
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO articles (id, source_id, title, content, url, published_at)
		 VALUES ($1, $2, $3, $4, $5, now() - interval '1 hour')`,
		id, sourceID, title, content, url); err != nil {
		t.Fatalf("insert article: %v", err)
	}
	return id
}

func testID(t *testing.T) uuid.UUID {
	t.Helper()
	id, err := ids.New()
	if err != nil {
		t.Fatalf("generate ID: %v", err)
	}
	return id
}
