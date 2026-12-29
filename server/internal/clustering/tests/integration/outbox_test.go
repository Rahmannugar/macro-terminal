//go:build integration

package integration_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	clusteringmodels "github.com/Rahmannugar/macro-terminal/server/internal/clustering/models"
	clusteringrepositories "github.com/Rahmannugar/macro-terminal/server/internal/clustering/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/common/ids"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/cache"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database/testdb"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	sourcemodels "github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	sourcerepositories "github.com/Rahmannugar/macro-terminal/server/internal/sources/repositories"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestClusteringRecoveryCommitsMembershipAndJobTogether(t *testing.T) {
	ctx := t.Context()
	pool := testdb.OpenMigratedDatabase(t)
	repo := clusteringrepositories.NewRepository(pool, nil)
	source, err := sourcerepositories.NewSourceRepository(pool).UpsertSource(ctx, sourcemodels.Source{ID: testID(t), Name: "Clustering recovery", Type: "news"})
	if err != nil {
		t.Fatal(err)
	}
	article := seedArticle(t, pool, source.ID, "Clustering recovery", "https://example.test/recover")
	seedIndexRow(t, pool, article, "done")
	if n, err := repo.EnqueueMissingClusterJobs(ctx, 1); err != nil || n != 1 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}
	claim := func() clusteringmodels.ClaimedJob {
		t.Helper()
		jobs, err := repo.ClaimBatch(ctx, 1, time.Minute)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim = %v, %v", jobs, err)
		}
		return jobs[0]
	}
	old := claim()
	if _, err := pool.Exec(ctx, `UPDATE outbox SET lease_until=now()-interval '1 minute' WHERE id=$1`, old.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := repo.ReclaimStaleClusterJobs(ctx); err != nil || n != 1 {
		t.Fatalf("reclaim = %d, %v", n, err)
	}
	current := claim()
	if current.ID != old.ID || current.AttemptID == old.AttemptID {
		t.Fatalf("unexpected replacement claim: %v", current)
	}
	if err := repo.Heartbeat(ctx, old); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("old heartbeat = %v", err)
	}
	if err := repo.CommitMemberships(ctx, old, []uuid.UUID{article}, func(clusteringmodels.Memberships) error {
		t.Error("superseded attempt entered the membership transaction")
		return nil
	}); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("old commit = %v", err)
	}
	clusterID := testID(t)
	link := func(tx clusteringmodels.Memberships) error {
		if err := tx.CreateStoryCluster(ctx, clusterID, "Recovered story"); err != nil {
			return err
		}
		_, err := tx.LinkArticleToCluster(ctx, article, clusterID)
		return err
	}
	abort := errors.New("abort before completion")
	if err := repo.CommitMemberships(ctx, current, []uuid.UUID{article}, func(tx clusteringmodels.Memberships) error {
		if err := link(tx); err != nil {
			return err
		}
		return abort
	}); !errors.Is(err, abort) {
		t.Fatalf("aborted commit = %v", err)
	}
	if _, err := repo.ClusterOfArticle(ctx, article); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("membership after rollback = %v", err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM outbox WHERE id=$1`, current.ID).Scan(&status); err != nil || status != "processing" {
		t.Fatalf("job after rollback = %q, %v", status, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE outbox SET execution_deadline=clock_timestamp()+interval '1 second' WHERE id=$1`, current.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.CommitMemberships(ctx, current, []uuid.UUID{article}, func(tx clusteringmodels.Memberships) error {
		if err := link(tx); err != nil {
			return err
		}
		time.Sleep(time.Second)
		return nil
	}); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("commit past execution deadline = %v", err)
	}
	if _, err := repo.ClusterOfArticle(ctx, article); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("membership after deadline rollback = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE outbox SET execution_deadline=now()-interval '1 minute' WHERE id=$1`, current.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := repo.ReclaimStaleClusterJobs(ctx); err != nil || n != 1 {
		t.Fatalf("reclaim after deadline = %d, %v", n, err)
	}
	current = claim()
	if err := repo.CommitMemberships(ctx, current, []uuid.UUID{article}, link); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.ClusterOfArticle(ctx, article); err != nil || got != clusterID {
		t.Fatalf("committed membership = %s, %v", got, err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM outbox WHERE id=$1`, current.ID).Scan(&status); err != nil || status != "done" {
		t.Fatalf("job after membership commit = %q, %v", status, err)
	}
}

func TestClusteringDiscoveryAndClusterLinks(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	repository := clusteringrepositories.NewRepository(pool, nil)

	sourceRepository := sourcerepositories.NewSourceRepository(pool)
	source, err := sourceRepository.UpsertSource(t.Context(), sourcemodels.Source{
		ID: testID(t), Name: "Clustering Outbox Test Source", Type: "news",
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	indexed := seedArticle(t, pool, source.ID, "Fed holds rates steady", "https://example.test/a")
	neverIndexed := seedArticle(t, pool, source.ID, "ECB signals a cut", "https://example.test/b")
	failedIndex := seedArticle(t, pool, source.ID, "BoJ holds policy", "https://example.test/c")
	seedIndexRow(t, pool, indexed, "done")
	seedIndexRow(t, pool, failedIndex, "failed")

	queued, err := repository.EnqueueMissingClusterJobs(t.Context(), 16)
	if err != nil {
		t.Fatalf("enqueue missing cluster jobs: %v", err)
	}
	if queued != 1 {
		t.Fatalf("first enqueue = %d, want 1 (only the indexed article)", queued)
	}
	queued, err = repository.EnqueueMissingClusterJobs(t.Context(), 16)
	if err != nil {
		t.Fatalf("enqueue repeat: %v", err)
	}
	if queued != 0 {
		t.Fatalf("repeat enqueue = %d, want 0 (the queued row blocks requeueing)", queued)
	}

	seedIndexRow(t, pool, neverIndexed, "pending")
	claimed, err := repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil {
		t.Fatalf("claim batch: %v", err)
	}
	if len(claimed) != 1 || claimed[0].ArticleID != indexed || claimed[0].Attempts != 1 {
		t.Fatalf("claimed = %+v, want only the done-index article on attempt 1", claimed)
	}
	if err := repository.Defer(t.Context(), claimed[0], time.Minute, "vector service paused"); err != nil {
		t.Fatal(err)
	}
	var attempts int32
	var available time.Time
	var deferredStatus string
	if err := pool.QueryRow(t.Context(), `SELECT status,attempts,available_at FROM outbox WHERE id=$1`, claimed[0].ID).Scan(&deferredStatus, &attempts, &available); err != nil {
		t.Fatal(err)
	}
	if deferredStatus != "pending" || attempts != 0 || !available.After(time.Now().Add(50*time.Second)) {
		t.Fatalf("deferral status=%s attempts=%d available=%s", deferredStatus, attempts, available)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE outbox SET available_at=now() WHERE id=$1`, claimed[0].ID); err != nil {
		t.Fatal(err)
	}
	claimed, err = repository.ClaimBatch(t.Context(), 16, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Attempts != 1 {
		t.Fatalf("claim after deferral=%v error=%v", claimed, err)
	}

	if err := repository.Complete(t.Context(), claimed[0]); err != nil {
		t.Fatalf("complete: %v", err)
	}
	queued, err = repository.EnqueueMissingClusterJobs(t.Context(), 16)
	if err != nil {
		t.Fatalf("enqueue after complete: %v", err)
	}
	if queued != 0 {
		t.Fatalf("enqueue after complete = %d, want 0 (the done row blocks requeueing)", queued)
	}

	clusterID := testID(t)
	if err := repository.CreateStoryCluster(t.Context(), clusterID, "Fed holds rates steady"); err != nil {
		t.Fatalf("create story cluster: %v", err)
	}
	linked, err := repository.LinkArticleToCluster(t.Context(), indexed, clusterID)
	if err != nil {
		t.Fatalf("link article: %v", err)
	}
	if linked != 1 {
		t.Fatalf("first link = %d, want 1", linked)
	}
	linked, err = repository.LinkArticleToCluster(t.Context(), indexed, clusterID)
	if err != nil {
		t.Fatalf("duplicate link: %v", err)
	}
	if linked != 0 {
		t.Fatalf("duplicate link = %d, want 0 (links are idempotent)", linked)
	}
	if err := repository.TouchStoryCluster(t.Context(), clusterID); err != nil {
		t.Fatalf("touch story cluster: %v", err)
	}

	memberOf, err := repository.ClusterOfArticle(t.Context(), indexed)
	if err != nil {
		t.Fatalf("cluster of article: %v", err)
	}
	if memberOf != clusterID {
		t.Fatalf("cluster = %s, want %s", memberOf, clusterID)
	}
	members, err := repository.MembersOfClusterForArticle(t.Context(), indexed, 25)
	if err != nil {
		t.Fatalf("members of article's cluster: %v", err)
	}
	if len(members) != 0 {
		t.Fatalf("members = %v, want none after excluding the requested article", members)
	}
	members, err = repository.MembersOfClusterForArticle(t.Context(), neverIndexed, 25)
	if err != nil {
		t.Fatalf("members for unclustered article: %v", err)
	}
	if len(members) != 0 {
		t.Fatalf("members for unclustered article = %v, want none", members)
	}
	memberships, err := repository.ClusterIDsForArticles(t.Context(), []uuid.UUID{indexed, neverIndexed})
	if err != nil {
		t.Fatalf("cluster ids for articles: %v", err)
	}
	if memberships[indexed] != clusterID {
		t.Errorf("memberships = %v, want the linked article mapped to the cluster", memberships)
	}
	if _, ok := memberships[neverIndexed]; ok {
		t.Errorf("memberships = %v, want no entry for the unlinked article", memberships)
	}
	titles, err := repository.ArticleTitles(t.Context(), []uuid.UUID{indexed})
	if err != nil {
		t.Fatalf("article titles: %v", err)
	}
	if titles[indexed] != "Fed holds rates steady" {
		t.Errorf("titles = %v, want the seeded headline", titles)
	}
	for _, articleID := range []uuid.UUID{neverIndexed, failedIndex} {
		if _, err := repository.LinkArticleToCluster(t.Context(), articleID, clusterID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(t.Context(), `UPDATE articles SET published_at=$2 WHERE id=$1`, indexed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE articles SET published_at=$2 WHERE id=$1`, neverIndexed, time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	members, err = repository.MembersOfClusterForArticle(t.Context(), indexed, 1)
	if err != nil || len(members) != 1 || members[0] != failedIndex {
		t.Fatalf("bounded recent members=%v error=%v, want only the newest other article", members, err)
	}
}

func seedArticle(t *testing.T, pool *pgxpool.Pool, sourceID uuid.UUID, title, url string) uuid.UUID {
	t.Helper()
	id := testID(t)
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO articles (id, source_id, title, content, url, published_at)
		 VALUES ($1, $2, $3, $4, $5, now() - interval '1 day')`,
		id, sourceID, title, "Article body for clustering tests.", url); err != nil {
		t.Fatalf("insert article: %v", err)
	}
	return id
}

func seedIndexRow(t *testing.T, pool *pgxpool.Pool, articleID uuid.UUID, status string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO outbox (id, type, payload, status)
		 VALUES ($1, 'article_index', jsonb_build_object('article_id', $2::text), $3)`,
		uuid.New(), articleID.String(), status); err != nil {
		t.Fatalf("insert index outbox row: %v", err)
	}
}

func testID(t *testing.T) uuid.UUID {
	t.Helper()
	id, err := ids.New()
	if err != nil {
		t.Fatalf("generate ID: %v", err)
	}
	return id
}

func TestStoryClusterCacheWriteThrough(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)

	server, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	t.Cleanup(server.Close)
	store := cache.NewJSONStore(redis.NewClient(&redis.Options{Addr: server.Addr()}))
	repository := clusteringrepositories.NewRepository(pool, store)

	clusterID := testID(t)
	if err := repository.CreateStoryCluster(t.Context(), clusterID, "OCC sued by community banks"); err != nil {
		t.Fatalf("create story cluster: %v", err)
	}

	raw, err := server.Get(cache.StoryClusterKey(clusterID))
	if err != nil {
		t.Fatalf("read cached story cluster: %v", err)
	}
	var cached clusteringmodels.StoryCluster
	if err := json.Unmarshal([]byte(raw), &cached); err != nil {
		t.Fatalf("decode cached story cluster %q: %v", raw, err)
	}
	if cached.ID != clusterID || cached.Title != "OCC sued by community banks" {
		t.Fatalf("cached story cluster = %+v, want the created record", cached)
	}
}

func TestOverlappingArticleSetsRecheckMembership(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	repo := clusteringrepositories.NewRepository(pool, nil)
	ctx := t.Context()
	source, err := sourcerepositories.NewSourceRepository(pool).UpsertSource(ctx, sourcemodels.Source{ID: testID(t), Name: "Related articles", Type: "news"})
	if err != nil {
		t.Fatal(err)
	}
	a := seedArticle(t, pool, source.ID, "A", "https://example.test/a")
	b := seedArticle(t, pool, source.ID, "B", "https://example.test/b")
	seedIndexRow(t, pool, a, "done")
	seedIndexRow(t, pool, b, "done")
	if n, err := repo.EnqueueMissingClusterJobs(ctx, 2); err != nil || n != 2 {
		t.Fatalf("enqueue = %d, %v", n, err)
	}
	claimed, err := repo.ClaimBatch(ctx, 2, time.Minute)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	results := make(chan error, 2)
	for i, ids := range [][]uuid.UUID{{a, b}, {b, a}} {
		work := claimed[i]
		go func() {
			results <- repo.CommitMemberships(ctx, work, ids, func(tx clusteringmodels.Memberships) error {
				existing, err := tx.ClusterIDsForArticles(ctx, ids)
				if err != nil || len(existing) > 0 {
					return err
				}
				id := uuid.New()
				if err := tx.CreateStoryCluster(ctx, id, "Story"); err != nil {
					return err
				}
				for _, article := range ids {
					if _, err := tx.LinkArticleToCluster(ctx, article, id); err != nil {
						return err
					}
				}
				return nil
			})
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM story_clusters").Scan(&n); err != nil || n != 1 {
		t.Fatalf("clusters=%d err=%v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE type='article_cluster' AND status='done'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("completed clustering jobs = %d, %v", n, err)
	}
}
