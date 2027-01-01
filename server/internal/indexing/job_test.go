package indexing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/indexing/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
	"github.com/Rahmannugar/macro-terminal/server/internal/vector"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type failureRecord struct {
	id          uuid.UUID
	maxAttempts int32
	cause       string
}

func TestAhnlichPauseDoesNotExhaustJobAttempts(t *testing.T) {
	articleID := uuid.New()
	work := models.ClaimedJob{ID: uuid.New(), ArticleID: articleID, Attempts: maxAttempts}
	repository := &fakeRepository{claimed: []models.ClaimedJob{work}, articles: map[uuid.UUID]models.Article{articleID: {ID: articleID, Title: "title"}}}
	indexer := &fakeIndexer{itemErrs: []error{&circuitbreaker.PauseError{Reason: "vector_service_unavailable", After: time.Minute}}}
	if err := newTestJob(repository, indexer).cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(repository.deferred) != 1 || len(repository.failures) != 0 || len(repository.completed) != 0 {
		t.Fatalf("deferred=%v failures=%v completed=%v", repository.deferred, repository.failures, repository.completed)
	}
}

const batchSize = 200

type fakeRepository struct {
	mu         sync.Mutex
	claimed    []models.ClaimedJob
	claimCalls int
	articles   map[uuid.UUID]models.Article
	articleErr error
	completed  []uuid.UUID
	failures   []failureRecord
	permanents []failureRecord
	deferred   []failureRecord
}

func (repository *fakeRepository) Defer(_ context.Context, work models.ClaimedJob, _ time.Duration, cause string) error {
	repository.deferred = append(repository.deferred, failureRecord{id: work.ID, cause: cause})
	return nil
}

func (repository *fakeRepository) EnqueueMissingIndexJobs(context.Context, int32) (int64, error) {
	return 0, nil
}

func (repository *fakeRepository) ReclaimStaleIndexJobs(context.Context) (int64, error) {
	return 0, nil
}

func (repository *fakeRepository) ClaimBatch(_ context.Context, limit int32, _ time.Duration) ([]models.ClaimedJob, error) {
	repository.claimCalls++
	count := min(len(repository.claimed), int(limit))
	claimed := repository.claimed[:count]
	repository.claimed = repository.claimed[count:]
	return claimed, nil
}

func (repository *fakeRepository) Complete(_ context.Context, work models.ClaimedJob) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.completed = append(repository.completed, work.ID)
	return nil
}

func (repository *fakeRepository) Fail(_ context.Context, work models.ClaimedJob, maxAttempts int32, cause string) error {
	repository.failures = append(repository.failures, failureRecord{id: work.ID, maxAttempts: maxAttempts, cause: cause})
	return nil
}

func (repository *fakeRepository) FailPermanently(_ context.Context, work models.ClaimedJob, cause string) error {
	repository.permanents = append(repository.permanents, failureRecord{id: work.ID, cause: cause})
	return nil
}

func (repository *fakeRepository) Article(_ context.Context, id uuid.UUID) (models.Article, error) {
	if repository.articleErr != nil {
		return models.Article{}, repository.articleErr
	}
	article, ok := repository.articles[id]
	if !ok {
		return models.Article{}, fmt.Errorf("article %s: %w", id, pgx.ErrNoRows)
	}
	return article, nil
}

func (*fakeRepository) Heartbeat(context.Context, uuid.UUID) error { return nil }

type fakeIndexer struct {
	mu        sync.Mutex
	currentID uuid.UUID
	exists    bool
	largest   int
	err       error
	itemErrs  []error
	calls     int
	last      vector.Article
}

func (indexer *fakeIndexer) CurrentArticleVectors(_ context.Context, articles []vector.Article) (map[uuid.UUID]bool, error) {
	result := map[uuid.UUID]bool{}
	for _, a := range articles {
		result[a.ID] = indexer.exists || a.ID == indexer.currentID
	}
	return result, nil
}
func (indexer *fakeIndexer) HasCurrentVector(context.Context, vector.Article) (bool, error) {
	return indexer.exists, nil
}

func (indexer *fakeIndexer) StoreArticle(_ context.Context, article vector.Article) error {
	indexer.calls++
	indexer.last = article
	return indexer.err
}

func (indexer *fakeIndexer) StoreArticles(_ context.Context, articles []vector.Article) ([]error, time.Duration, error) {
	indexer.mu.Lock()
	defer indexer.mu.Unlock()
	indexer.largest = max(indexer.largest, len(articles))
	if indexer.err != nil {
		return nil, 0, indexer.err
	}
	errs := make([]error, len(articles))
	for index, article := range articles {
		if index < len(indexer.itemErrs) && indexer.itemErrs[index] != nil {
			errs[index] = indexer.itemErrs[index]
			continue
		}
		indexer.calls++
		indexer.last = article
	}
	return errs, 0, nil
}

func (indexer *fakeIndexer) DeleteArticles(_ context.Context, _ []uuid.UUID) error {
	return nil
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
}

func newTestJob(repository *fakeRepository, indexer *fakeIndexer) *Job {
	return NewJob(repository, indexer, true, testLogger())
}

func TestCycleReconcilesSavedVectorWithoutRepeatingInference(t *testing.T) {
	work := models.ClaimedJob{ID: uuid.New(), ArticleID: uuid.New(), Attempts: maxAttempts + 1}
	repository := &fakeRepository{
		claimed:  []models.ClaimedJob{work},
		articles: map[uuid.UUID]models.Article{work.ArticleID: {ID: work.ArticleID, Title: "Indexed"}},
	}
	indexer := &fakeIndexer{exists: true}
	if err := newTestJob(repository, indexer).cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(repository.completed) != 1 || repository.completed[0] != work.ID || indexer.calls != 0 {
		t.Fatalf("completed = %v, inference calls = %d", repository.completed, indexer.calls)
	}
}

func TestCycleIndexesClaimedArticle(t *testing.T) {
	workID := uuid.New()
	articleID := uuid.New()
	publishedAt := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: articleID, Attempts: 1}},
		articles: map[uuid.UUID]models.Article{
			articleID: {
				ID:          articleID,
				Title:       "Fed holds rates",
				Content:     "The Federal Reserve kept rates unchanged.",
				PublishedAt: &publishedAt,
			},
		},
	}
	indexer := &fakeIndexer{}

	if err := newTestJob(repository, indexer).cycle(t.Context()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if indexer.calls != 1 {
		t.Fatalf("store calls = %d, want 1", indexer.calls)
	}
	if indexer.last.ID != articleID || indexer.last.Title != "Fed holds rates" ||
		indexer.last.Content != "The Federal Reserve kept rates unchanged." ||
		!indexer.last.PublishedAt.Equal(publishedAt) {
		t.Errorf("stored article = %+v, want the loaded article", indexer.last)
	}
	if len(repository.completed) != 1 || repository.completed[0] != workID {
		t.Errorf("completed = %v, want [%v]", repository.completed, workID)
	}
	if len(repository.failures) != 0 || len(repository.permanents) != 0 {
		t.Errorf("failures = %v permanents = %v, want none", repository.failures, repository.permanents)
	}
}

func TestCycleTreatsMissingPublishDateAsUnknown(t *testing.T) {
	articleID := uuid.New()
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: uuid.New(), ArticleID: articleID, Attempts: 1}},
		articles: map[uuid.UUID]models.Article{
			articleID: {ID: articleID, Title: "title", Content: "content"},
		},
	}
	indexer := &fakeIndexer{}

	if err := newTestJob(repository, indexer).cycle(t.Context()); err != nil {
		t.Fatalf("cycle: %v", err)
	}
	if !indexer.last.PublishedAt.IsZero() {
		t.Errorf("published at = %v, want the zero time for a missing date", indexer.last.PublishedAt)
	}
}

func TestCycleSendsFailedClaimBackWithBackoff(t *testing.T) {
	workID := uuid.New()
	articleID := uuid.New()
	repository := &fakeRepository{
		claimed: []models.ClaimedJob{{ID: workID, ArticleID: articleID, Attempts: 3}},
		articles: map[uuid.UUID]models.Article{
			articleID: {ID: articleID, Title: "title", Content: "content"},
		},
	}
	indexer := &fakeIndexer{err: errors.New("indexer unavailable")}

	if err := newTestJob(repository, indexer).cycle(t.Context()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if len(repository.failures) != 1 {
		t.Fatalf("failures = %v, want one backoff failure", repository.failures)
	}
	failure := repository.failures[0]
	if failure.id != workID || failure.maxAttempts != maxAttempts {
		t.Errorf("failure = %+v, want the claimed row and the attempt budget", failure)
	}
	if failure.cause != "indexer unavailable" {
		t.Errorf("cause = %q, want the indexer error", failure.cause)
	}
	if len(repository.completed) != 0 || len(repository.permanents) != 0 {
		t.Errorf("completed = %v permanents = %v, want none", repository.completed, repository.permanents)
	}
}

func TestCyclePermanentlyFailsMissingArticleWithoutCallingIndexer(t *testing.T) {
	workID := uuid.New()
	articleID := uuid.New()
	repository := &fakeRepository{
		claimed:    []models.ClaimedJob{{ID: workID, ArticleID: articleID, Attempts: 1}},
		articleErr: fmt.Errorf("article %s: %w", articleID, pgx.ErrNoRows),
	}
	indexer := &fakeIndexer{}

	if err := newTestJob(repository, indexer).cycle(t.Context()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if indexer.calls != 0 {
		t.Errorf("store calls = %d, want 0", indexer.calls)
	}
	if len(repository.permanents) != 1 || repository.permanents[0].id != workID {
		t.Errorf("permanents = %v, want the claimed row", repository.permanents)
	}
	if len(repository.failures) != 0 {
		t.Errorf("failures = %v, want none", repository.failures)
	}
}

func TestCycleRetriesTransientArticleErrors(t *testing.T) {
	workID := uuid.New()
	articleID := uuid.New()
	repository := &fakeRepository{
		claimed:    []models.ClaimedJob{{ID: workID, ArticleID: articleID, Attempts: 1}},
		articleErr: errors.New("connection reset"),
	}

	if err := newTestJob(repository, &fakeIndexer{}).cycle(t.Context()); err == nil {
		t.Fatal("cycle succeeded, want the article load error reported")
	}

	if len(repository.failures) != 1 || repository.failures[0].id != workID ||
		repository.failures[0].maxAttempts != maxAttempts {
		t.Errorf("failures = %v, want the claimed row sent back with the attempt budget",
			repository.failures)
	}
	if len(repository.permanents) != 0 {
		t.Errorf("permanents = %v, want none for a transient error", repository.permanents)
	}
}

func TestFullClaimWakesAnotherCycleWithoutWaitingForTick(t *testing.T) {
	articles := map[uuid.UUID]models.Article{}
	fill := func(n int) []models.ClaimedJob {
		batch := make([]models.ClaimedJob, 0, n)
		for i := 0; i < n; i++ {
			articleID := uuid.New()
			batch = append(batch, models.ClaimedJob{ID: uuid.New(), ArticleID: articleID, Attempts: 1})
			articles[articleID] = models.Article{ID: articleID, Title: "title", Content: "content"}
		}
		return batch
	}
	repository := &fakeRepository{
		claimed:  append(fill(batchSize), fill(2)...),
		articles: articles,
	}
	indexer := &fakeIndexer{}

	job := newTestJob(repository, indexer)
	if err := job.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.wake:
	default:
		t.Fatal("no immediate wake after full claim")
	}
	if err := job.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(job.wake) != 0 || repository.claimCalls != 21 || indexer.calls != batchSize+2 || len(repository.completed) != batchSize+2 || indexer.largest != 10 {
		t.Fatalf("claims=%d completed=%d batch=%d", repository.claimCalls, len(repository.completed), indexer.largest)
	}
}

func TestCycleBatchFailureSendsEveryClaimedRowBack(t *testing.T) {
	articles := map[uuid.UUID]models.Article{}
	batch := make([]models.ClaimedJob, 0, 3)
	for i := 0; i < 3; i++ {
		articleID := uuid.New()
		batch = append(batch, models.ClaimedJob{ID: uuid.New(), ArticleID: articleID, Attempts: 2})
		articles[articleID] = models.Article{ID: articleID, Title: "title", Content: "content"}
	}
	repository := &fakeRepository{claimed: batch, articles: articles}
	indexer := &fakeIndexer{err: errors.New("inference failed")}

	if err := newTestJob(repository, indexer).cycle(t.Context()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if len(repository.failures) != 3 {
		t.Fatalf("failures = %d, want every claimed row sent back", len(repository.failures))
	}
	for _, failure := range repository.failures {
		if failure.cause != "inference failed" || failure.maxAttempts != maxAttempts {
			t.Errorf("failure = %+v, want the batch cause and the attempt budget", failure)
		}
	}
	if len(repository.completed) != 0 || len(repository.permanents) != 0 {
		t.Errorf("completed = %v permanents = %v, want none", repository.completed, repository.permanents)
	}
}

func TestCycleItemFailureOnlyAffectsThatRow(t *testing.T) {
	articles := map[uuid.UUID]models.Article{}
	batch := make([]models.ClaimedJob, 0, 3)
	for i := 0; i < 3; i++ {
		articleID := uuid.New()
		batch = append(batch, models.ClaimedJob{ID: uuid.New(), ArticleID: articleID, Attempts: 1})
		articles[articleID] = models.Article{ID: articleID, Title: "title", Content: "content"}
	}
	repository := &fakeRepository{claimed: batch, articles: articles}
	indexer := &fakeIndexer{itemErrs: []error{nil, errors.New("store unavailable"), nil}}

	if err := newTestJob(repository, indexer).cycle(t.Context()); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if len(repository.completed) != 2 {
		t.Fatalf("completed = %d, want the two healthy rows", len(repository.completed))
	}
	if len(repository.failures) != 1 || repository.failures[0].id != batch[1].ID ||
		repository.failures[0].cause != "store unavailable" {
		t.Errorf("failures = %v, want only the failing row with its cause", repository.failures)
	}
}

func TestRunDisabledNeverClaimsWork(t *testing.T) {
	repository := &fakeRepository{claimed: []models.ClaimedJob{{ID: uuid.New(), ArticleID: uuid.New()}}}
	var logs bytes.Buffer
	job := NewJob(
		repository,
		&fakeIndexer{},
		false,
		slog.New(slog.NewTextHandler(&logs, nil)),
	)

	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() { result <- job.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after cancellation")
	}
	if repository.claimCalls != 0 {
		t.Errorf("claim calls = %d, want 0", repository.claimCalls)
	}
	if !bytes.Contains(logs.Bytes(), []byte("missing_config")) {
		t.Errorf("logs = %s, want the missing_config skip", logs.String())
	}
}

func TestWakeNeverBlocksWhenACycleIsAlreadyPending(t *testing.T) {
	job := NewJob(&fakeRepository{}, &fakeIndexer{}, true, testLogger())
	job.Wake()
	job.Wake()
	if len(job.wake) != 1 {
		t.Fatalf("wake buffer = %d, want a single absorbed signal", len(job.wake))
	}
}

func TestFirstAttemptOnlyEmbedsChangedArticles(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	repo := &fakeRepository{claimed: []models.ClaimedJob{{ID: uuid.New(), ArticleID: a, Attempts: 1}, {ID: uuid.New(), ArticleID: b, Attempts: 1}}, articles: map[uuid.UUID]models.Article{a: {ID: a}, b: {ID: b}}}
	indexer := &fakeIndexer{currentID: a}
	if err := newTestJob(repo, indexer).cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if indexer.calls != 1 || indexer.last.ID != b || len(repo.completed) != 2 {
		t.Fatalf("calls %d, completed %v", indexer.calls, repo.completed)
	}
}
