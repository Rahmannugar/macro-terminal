//go:build integration

package integration_test

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/common/ids"
	"github.com/Rahmannugar/macro-terminal/server/internal/enrichment/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/enrichment/repositories"
	entityrepos "github.com/Rahmannugar/macro-terminal/server/internal/entities/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/cache"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database/testdb"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	sourcemodels "github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	sourcerepositories "github.com/Rahmannugar/macro-terminal/server/internal/sources/repositories"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestEnrichmentClaimRecovery(t *testing.T) {
	ctx := t.Context()
	pool := testdb.OpenMigratedDatabase(t)
	repository := repositories.NewOutboxRepository(pool, nil)
	source, err := sourcerepositories.NewSourceRepository(pool).UpsertSource(ctx, sourcemodels.Source{
		ID: testID(t), Name: "Enrichment Recovery Test Source", Type: "news",
	})
	if err != nil {
		t.Fatal(err)
	}
	articleID := seedArticle(t, pool, source.ID, "Recovered article", "https://example.test/recovered")
	if n, err := repository.EnqueueMissingArticles(ctx, 1); err != nil || n != 1 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}
	claim := func() models.ClaimedJob {
		t.Helper()
		rows, err := repository.ClaimBatch(ctx, 1, 2*time.Minute)
		if err != nil || len(rows) != 1 {
			t.Fatalf("claim = %v, %v", rows, err)
		}
		return rows[0]
	}
	age := func(work models.ClaimedJob, lease, deadline time.Duration) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE outbox SET lease_until=now()+make_interval(secs=>$2), execution_deadline=now()+make_interval(secs=>$3) WHERE id=$1`,
			work.ID, lease.Seconds(), deadline.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	reclaim := func(want int64) {
		t.Helper()
		if count, err := repository.ReclaimStaleEnrichmentJobs(ctx); err != nil || count != want {
			t.Fatalf("reclaim = %d, %v, want %d", count, err, want)
		}
	}

	old := claim()
	if err := repository.Heartbeat(ctx, old.AttemptID); err != nil {
		t.Fatal(err)
	}
	age(old, -time.Second, time.Minute)
	if err := repository.Heartbeat(ctx, old.AttemptID); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("expired heartbeat = %v", err)
	}
	reclaim(0)
	age(old, -time.Minute, time.Minute)
	reclaim(1)

	type result struct {
		rows []models.ClaimedJob
		err  error
	}
	var contenders sync.WaitGroup
	results := make(chan result, 2)
	for range 2 {
		contenders.Go(func() {
			rows, err := repository.ClaimBatch(ctx, 1, 2*time.Minute)
			results <- result{rows, err}
		})
	}
	contenders.Wait()
	close(results)
	var winners []models.ClaimedJob
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		winners = append(winners, result.rows...)
	}
	if len(winners) != 1 || winners[0].ID != old.ID || winners[0].AttemptID == old.AttemptID {
		t.Fatalf("competing claims = %v", winners)
	}
	current := winners[0]
	for _, err := range []error{
		repository.Heartbeat(ctx, old.AttemptID),
		repository.Complete(ctx, old),
		repository.Fail(ctx, old, 8, "old failure"),
		repository.Defer(ctx, old, time.Minute, "old deferral"),
		repository.FailPermanently(ctx, old, "old failure"),
	} {
		if !errors.Is(err, joblease.ErrLost) {
			t.Fatalf("superseded operation = %v", err)
		}
	}
	if stored, err := repository.CommitEnrichment(ctx, old, "old", json.RawMessage(`{}`)); stored || !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("superseded store = %v, %v", stored, err)
	}
	if _, found, err := repository.ArticleEnrichment(ctx, articleID); err != nil || found {
		t.Fatalf("result after superseded write = %v, %v", found, err)
	}
	if err := repository.Heartbeat(ctx, current.AttemptID); err != nil {
		t.Fatal(err)
	}
	age(current, time.Minute, -time.Second)
	if err := repository.Heartbeat(ctx, current.AttemptID); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("heartbeat past deadline = %v", err)
	}
	reclaim(0)
	age(current, time.Minute, -time.Minute)
	reclaim(1)
	current = claim()
	if stored, err := repository.CommitEnrichment(ctx, current, "valid", json.RawMessage(`[]`)); stored || err == nil {
		t.Fatalf("invalid result = %v, %v", stored, err)
	}
	if status, _, _, _ := outboxRow(t, pool, current.ID); status != "processing" {
		t.Fatalf("status after rejected result = %s", status)
	}
	if stored, err := repository.CommitEnrichment(ctx, current, "valid", json.RawMessage(`{}`)); !stored || err != nil {
		t.Fatalf("replacement commit = %v, %v", stored, err)
	}
	if status, _, _, _ := outboxRow(t, pool, current.ID); status != "done" {
		t.Fatalf("status after valid result = %s", status)
	}

	legacyArticle := seedArticle(t, pool, source.ID, "Legacy partial result", "https://example.test/legacy")
	if n, err := repository.EnqueueMissingArticles(ctx, 1); err != nil || n != 1 {
		t.Fatalf("enqueue legacy work = %d, %v", n, err)
	}
	interrupted := claim()
	if stored, err := repository.StoreEnrichment(ctx, legacyArticle, "legacy", json.RawMessage(`{}`)); !stored || err != nil {
		t.Fatalf("seed result before the job completes = %v, %v", stored, err)
	}
	age(interrupted, -time.Minute, time.Minute)
	reclaim(1)
	replacement := claim()
	if saved, exists, err := repository.ArticleEnrichment(ctx, replacement.ArticleID); err != nil || !exists || saved.Model != "legacy" {
		t.Fatalf("recovery lookup = %v, %v, %v", saved, exists, err)
	}
	if err := repository.Complete(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _ := outboxRow(t, pool, replacement.ID); status != "done" {
		t.Fatalf("status after reconciling legacy result = %s", status)
	}
}

func TestEnrichmentOutboxLifecycle(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	repository := repositories.NewOutboxRepository(pool, nil)

	sourceRepository := sourcerepositories.NewSourceRepository(pool)
	source, err := sourceRepository.UpsertSource(t.Context(), sourcemodels.Source{
		ID: testID(t), Name: "Enrichment Outbox Test Source", Type: "news",
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	articleA := seedArticle(t, pool, source.ID, "Fed holds rates steady", "https://example.test/a")
	articleB := seedArticle(t, pool, source.ID, "ECB signals a cut", "https://example.test/b")

	queued, err := repository.EnqueueMissingArticles(t.Context(), 16)
	if err != nil {
		t.Fatalf("enqueue missing articles: %v", err)
	}
	if queued != 2 {
		t.Fatalf("first enqueue = %d, want 2", queued)
	}
	queued, err = repository.EnqueueMissingArticles(t.Context(), 16)
	if err != nil {
		t.Fatalf("enqueue repeat: %v", err)
	}
	if queued != 0 {
		t.Fatalf("repeat enqueue = %d, want 0 (already queued)", queued)
	}

	claimed, err := repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim batch: %v", err)
	}
	if len(claimed) != 2 {
		t.Fatalf("claimed = %d, want 2", len(claimed))
	}
	for _, work := range claimed {
		if work.Attempts != 1 {
			t.Errorf("attempts = %d, want 1 after the first claim", work.Attempts)
		}
	}
	if got := outboxCount(t, pool, "status = 'processing'"); got != 2 {
		t.Fatalf("processing rows = %d, want 2", got)
	}

	var completed models.ClaimedJob
	for _, work := range claimed {
		if work.ArticleID == articleA {
			completed = work
		}
	}
	if completed.ID == uuid.Nil {
		t.Fatal("article A row was not claimed")
	}
	if err := repository.Defer(t.Context(), completed, time.Minute, "provider paused"); err != nil {
		t.Fatal(err)
	}
	deferredStatus, deferredAttempts, deferredCause, deferredUntil := outboxRow(t, pool, completed.ID)
	if deferredStatus != "pending" || deferredAttempts != 0 || deferredCause != "provider paused" || !deferredUntil.After(time.Now().Add(50*time.Second)) {
		t.Fatalf("deferred row = %s/%d/%q/%s", deferredStatus, deferredAttempts, deferredCause, deferredUntil)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE outbox SET available_at=now() WHERE id=$1`, completed.ID); err != nil {
		t.Fatal(err)
	}
	resumed, err := repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil || len(resumed) != 1 || resumed[0].ID != completed.ID || resumed[0].Attempts != 1 {
		t.Fatalf("claim after deferral = %v error=%v", resumed, err)
	}
	if err := repository.Complete(t.Context(), resumed[0]); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got := outboxCount(t, pool, "status = 'done'"); got != 1 {
		t.Fatalf("done rows = %d, want 1", got)
	}

	var backoff models.ClaimedJob
	for _, work := range claimed {
		if work.ArticleID == articleB {
			backoff = work
		}
	}
	if backoff.ID == uuid.Nil {
		t.Fatal("article B row was not claimed")
	}
	if err := repository.Fail(t.Context(), backoff, 8, "provider unavailable"); err != nil {
		t.Fatalf("fail: %v", err)
	}
	status, attempts, lastError, availableAt := outboxRow(t, pool, backoff.ID)
	if status != "pending" || attempts != 1 || lastError != "provider unavailable" {
		t.Fatalf("row = status %s attempts %d error %q, want pending/1/provider unavailable",
			status, attempts, lastError)
	}
	if !availableAt.After(time.Now().Add(20 * time.Second)) {
		t.Fatalf("available_at = %s, want backoff into the future", availableAt)
	}

	queued, err = repository.EnqueueMissingArticles(t.Context(), 16)
	if err != nil {
		t.Fatalf("enqueue after claim: %v", err)
	}
	if queued != 0 {
		t.Fatalf("enqueue after claim = %d, want 0", queued)
	}

	claimed, err = repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim while backing off: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("claimed during backoff = %d, want 0", len(claimed))
	}

	stale, err := pool.Exec(t.Context(),
		`UPDATE outbox SET status = 'processing', updated_at = now() - interval '11 minutes' WHERE id = $1`,
		backoff.ID)
	if err != nil {
		t.Fatalf("age the row: %v", err)
	}
	if stale.RowsAffected() != 1 {
		t.Fatalf("aged rows = %d, want 1", stale.RowsAffected())
	}
	reclaimed, err := repository.ReclaimStaleEnrichmentJobs(t.Context())
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if reclaimed != 1 {
		t.Fatalf("reclaimed = %d, want 1", reclaimed)
	}
	status, _, _, availableAt = outboxRow(t, pool, backoff.ID)
	if status != "pending" || availableAt.After(time.Now()) {
		t.Fatalf("row = %s available %s, want pending and due now", status, availableAt)
	}

	if _, err := pool.Exec(t.Context(),
		`UPDATE outbox SET attempts = 7, status = 'pending', available_at = now() WHERE id = $1`,
		backoff.ID); err != nil {
		t.Fatalf("prime the attempt budget: %v", err)
	}
	claimed, err = repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim final attempt: %v", err)
	}
	if len(claimed) != 1 || claimed[0].Attempts != 8 {
		t.Fatalf("claimed = %+v, want one row on attempt 8", claimed)
	}
	if err := repository.Fail(t.Context(), claimed[0], 8, "exhausted"); err != nil {
		t.Fatalf("fail final attempt: %v", err)
	}
	status, attempts, _, _ = outboxRow(t, pool, backoff.ID)
	if status != "failed" || attempts != 8 {
		t.Fatalf("row = %s attempts %d, want failed/8", status, attempts)
	}

	orphanID := uuid.New()
	_, err = pool.Exec(t.Context(),
		`INSERT INTO outbox (id, type, payload) VALUES ($1, 'article_enrichment', jsonb_build_object('article_id', $2::text))`,
		orphanID, uuid.New().String())
	if err != nil {
		t.Fatalf("insert orphan payload: %v", err)
	}
	claimed, err = repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim orphan: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed = %d, want the orphan row", len(claimed))
	}
	if _, err := repository.Article(t.Context(), claimed[0].ArticleID); err == nil {
		t.Fatal("Article succeeded for a missing article, want an error")
	}
	if err := repository.FailPermanently(t.Context(), claimed[0], "article not found"); err != nil {
		t.Fatalf("fail permanently: %v", err)
	}
	status, _, lastError, _ = outboxRow(t, pool, claimed[0].ID)
	if status != "failed" || lastError != "article not found" {
		t.Fatalf("orphan row = %s error %q, want failed/article not found", status, lastError)
	}

	stored, err := repository.StoreEnrichment(t.Context(), articleA, "gemini-3.1-flash-lite",
		[]byte(`{"entities":["USD"],"topics":["monetary_policy"],"concepts":["rate decision"]}`))
	if err != nil || !stored {
		t.Fatalf("first store = %v, %v, want written", stored, err)
	}
	stored, err = repository.StoreEnrichment(t.Context(), articleA, "gemini-3.1-flash-lite",
		[]byte(`{"entities":[],"topics":[],"concepts":[]}`))
	if err != nil {
		t.Fatalf("replay store: %v", err)
	}
	if stored {
		t.Fatal("replay store wrote a second row, want a no-op")
	}
	if got := outboxCount(t, pool, "true"); got != 3 {
		t.Fatalf("outbox rows = %d, want 3 (done, failed, orphan failed)", got)
	}
}

func seedArticle(t *testing.T, pool *pgxpool.Pool, sourceID uuid.UUID, title, url string) uuid.UUID {
	t.Helper()
	id := testID(t)
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO articles (id, source_id, title, content, url) VALUES ($1, $2, $3, $4, $5)`,
		id, sourceID, title, "Article body for enrichment tests.", url); err != nil {
		t.Fatalf("insert article: %v", err)
	}
	return id
}

func outboxRow(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) (status string, attempts int32, lastError string, availableAt time.Time) {
	t.Helper()
	var nullableError *string
	err := pool.QueryRow(t.Context(),
		`SELECT status, attempts, last_error, available_at FROM outbox WHERE id = $1`, id,
	).Scan(&status, &attempts, &nullableError, &availableAt)
	if err != nil {
		t.Fatalf("read outbox row: %v", err)
	}
	if nullableError != nil {
		lastError = *nullableError
	}
	return status, attempts, lastError, availableAt
}

func outboxCount(t *testing.T, pool *pgxpool.Pool, condition string) int64 {
	t.Helper()
	var count int64
	if err := pool.QueryRow(t.Context(),
		`SELECT count(*) FROM outbox WHERE `+condition).Scan(&count); err != nil {
		t.Fatalf("count outbox rows: %v", err)
	}
	return count
}

func testID(t *testing.T) uuid.UUID {
	t.Helper()
	id, err := ids.New()
	if err != nil {
		t.Fatalf("generate ID: %v", err)
	}
	return id
}

func TestEnrichmentCacheWriteThrough(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)

	sourceRepository := sourcerepositories.NewSourceRepository(pool)
	source, err := sourceRepository.UpsertSource(t.Context(), sourcemodels.Source{
		ID: testID(t), Name: "Enrichment Cache Test Source", Type: "news",
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	articleID := seedArticle(t, pool, source.ID, "Cache enriched article", "https://example.test/cache-enrichment")

	server, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	t.Cleanup(server.Close)
	store := cache.NewJSONStore(redis.NewClient(&redis.Options{Addr: server.Addr()}))
	repository := repositories.NewOutboxRepository(pool, store)

	result := json.RawMessage(`{"topics":["rates"]}`)
	stored, err := repository.StoreEnrichment(t.Context(), articleID, "cache-test-model", result)
	if err != nil {
		t.Fatalf("store enrichment: %v", err)
	}
	if !stored {
		t.Fatal("first store = false, want true")
	}

	raw, err := server.Get(cache.ArticleEnrichmentKey(articleID))
	if err != nil {
		t.Fatalf("read cached enrichment: %v", err)
	}
	var cached models.StoredEnrichment
	if err := json.Unmarshal([]byte(raw), &cached); err != nil {
		t.Fatalf("decode cached enrichment %q: %v", raw, err)
	}
	if cached.ArticleID != articleID || cached.Model != "cache-test-model" || string(cached.Result) != string(result) {
		t.Fatalf("cached enrichment = %+v, want the stored record", cached)
	}

	stored, err = repository.StoreEnrichment(t.Context(), articleID, "cache-test-model", result)
	if err != nil {
		t.Fatalf("replay store: %v", err)
	}
	if stored {
		t.Fatal("replay store = true, want false for an already stored enrichment")
	}
	if raw, err := server.Get(cache.ArticleEnrichmentKey(articleID)); err != nil || !json.Valid([]byte(raw)) {
		t.Fatalf("cache after replay = (%q, %v), want the untouched record", raw, err)
	}
}

func TestFeedContextAndArticleRefresh(t *testing.T) {
	ctx := t.Context()
	pool := testdb.OpenMigratedDatabase(t)
	repo := repositories.NewOutboxRepository(pool, nil)
	source, err := sourcerepositories.NewSourceRepository(pool).UpsertSource(ctx, sourcemodels.Source{ID: testID(t), Name: "Context", Type: "news"})
	if err != nil {
		t.Fatal(err)
	}
	id := seedArticle(t, pool, source.ID, "Inflation report", "https://example.test/context")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO entities(id,code,name,type) VALUES(gen_random_uuid(),'USD','Dollar','currency'),(gen_random_uuid(),'JPY','Yen','currency') ON CONFLICT DO NOTHING")
	exec("INSERT INTO article_context SELECT $1,id,'fallback' FROM entities WHERE code='USD'", id)
	check := func(want string) {
		t.Helper()
		var code string
		var alerts int
		err := pool.QueryRow(ctx, `SELECT coalesce(string_agg(e.code,','),''),(SELECT count(*) FROM article_entities WHERE article_id=$1) FROM feed_entities f JOIN entities e ON f.entity_id=e.id WHERE f.article_id=$1`, id).Scan(&code, &alerts)
		if err != nil || code != want || alerts != 0 {
			t.Fatalf("feed=%s alerts=%d err=%v want %s", code, alerts, err, want)
		}
	}
	check("USD")
	if _, err := repo.EnqueueMissingArticles(ctx, 1); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.ClaimBatch(ctx, 1, time.Minute)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if ok, err := repo.CommitEnrichment(ctx, rows[0], "test", json.RawMessage(`{"entities":["JPY","UNKNOWN"]}`)); err != nil || !ok {
		t.Fatal(err)
	}
	check("JPY")
	exec("UPDATE articles SET content=content WHERE id=$1", id)
	check("JPY")
	exec("UPDATE articles SET content='Longer revised content' WHERE id=$1", id)
	check("USD")
	rows, err = repo.ClaimBatch(ctx, 1, time.Minute)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	exec("UPDATE articles SET title='Updated title' WHERE id=$1", id)
	if _, err := repo.CommitEnrichment(ctx, rows[0], "stale", json.RawMessage(`{"entities":["JPY"]}`)); !errors.Is(err, joblease.ErrLost) {
		t.Fatal(err)
	}
	check("USD")
}

func TestPublicationAndDictionaryPeriods(t *testing.T) {
	ctx := t.Context()
	pool := testdb.OpenMigratedDatabase(t)
	source, err := sourcerepositories.NewSourceRepository(pool).UpsertSource(ctx, sourcemodels.Source{ID: testID(t), Name: "Calendar source", Type: "news"})
	if err != nil {
		t.Fatal(err)
	}
	id := seedArticle(t, pool, source.ID, "Scheduled report", "https://example.test/report")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	visible := func(want bool) {
		t.Helper()
		var got bool
		if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM published_articles WHERE id=$1)", id).Scan(&got); err != nil || got != want {
			t.Fatalf("visible=%v, want %v, err=%v", got, want, err)
		}
	}
	exec("UPDATE articles SET published_at=now()+interval '1 day' WHERE id=$1", id)
	visible(false)
	exec("UPDATE articles SET published_at=now()-interval '1 day' WHERE id=$1", id)
	visible(true)
	exec("INSERT INTO withheld_articles VALUES($1,'scheduled event')", id)
	visible(false)
	exec("INSERT INTO entities(id,code,name,type) VALUES(gen_random_uuid(),'USTEST','Test Currency','currency')")
	exec("INSERT INTO knowledge_terms(id,name,type,entity_id) SELECT gen_random_uuid(),n,'person',id FROM entities CROSS JOIN unnest(ARRAY['Powell','Jerome Powell','Yellen','Janet Yellen']) n WHERE code='USTEST'")
	terms, err := entityrepos.NewEntityRepository(pool).ListEntityKnowledgeTerms(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, term := range terms {
		seen[term.Name] = true
	}
	if !seen["Powell"] || !seen["Jerome Powell"] || seen["Yellen"] || seen["Janet Yellen"] {
		t.Fatal(seen)
	}
}
