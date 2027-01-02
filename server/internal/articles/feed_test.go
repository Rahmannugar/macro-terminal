package articles

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Rahmannugar/authlier"
	"github.com/Rahmannugar/authlier/emailpassword"
	"github.com/Rahmannugar/macro-terminal/server/internal/articles/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/authentication"
	"github.com/Rahmannugar/macro-terminal/server/internal/common/paging"
	entitymodels "github.com/Rahmannugar/macro-terminal/server/internal/entities/models"
	usersmodels "github.com/Rahmannugar/macro-terminal/server/internal/users/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var feedTestUserID = uuid.New()

type feedStubSessions struct{}

func (feedStubSessions) ResolveSession(*http.Request) (authlier.Session, error) {
	return authlier.Session{
		ID:        "session-1",
		SubjectID: "subject-1",
		ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

type feedStubUsers struct{}

func (feedStubUsers) ResolveUser(context.Context, string, string) (usersmodels.User, error) {
	return usersmodels.User{ID: feedTestUserID, Role: usersmodels.RoleUser, Status: usersmodels.StatusActive}, nil
}

func (feedStubUsers) UpdateUsername(_ context.Context, _ uuid.UUID, _ *string) (usersmodels.User, error) {
	return usersmodels.User{}, nil
}

type feedStubCredentials struct{}

func (feedStubCredentials) FindBySubject(context.Context, string) (emailpassword.User, emailpassword.PasswordCredential, error) {
	return emailpassword.User{ID: "subject-1", Email: "reader@example.com"}, emailpassword.PasswordCredential{}, nil
}

func (feedStubCredentials) AddPassword(context.Context, string, string, time.Time) (emailpassword.User, error) {
	return emailpassword.User{}, nil
}

func (feedStubCredentials) ReplacePasswordHash(context.Context, string, string, string, time.Time) error {
	return nil
}

func (feedStubCredentials) RemovePassword(context.Context, string, string, time.Time) error {
	return nil
}

type fakeFeedRepo struct {
	refs []models.RecentArticleRef
	next *paging.Cursor

	gotEntityIDs []uuid.UUID
}

func (fake *fakeFeedRepo) MatchingFeedArticles(context.Context, []uuid.UUID, []uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}

func (fake *fakeFeedRepo) RecentArticleIDsPage(_ context.Context, entityIDs []uuid.UUID, _ *paging.Cursor, _ int32) ([]models.RecentArticleRef, *paging.Cursor, error) {
	fake.gotEntityIDs = entityIDs
	return fake.refs, fake.next, nil
}

type fakeFeedAssets struct {
	ids   []uuid.UUID
	pairs []entitymodels.EntityPair
}

func (fake *fakeFeedAssets) EntityIDsForUser(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	return fake.ids, nil
}

func (fake *fakeFeedAssets) PairsForUser(context.Context, uuid.UUID) ([]entitymodels.EntityPair, error) {
	return fake.pairs, nil
}

type fakeFeedSearcher struct {
	ids      []uuid.UUID
	err      error
	gotQuery string
}

func (fake *fakeFeedSearcher) SearchArticles(_ context.Context, query string, _ int) ([]uuid.UUID, error) {
	fake.gotQuery = query
	return fake.ids, fake.err
}

type reverseHydrator struct {
	articles map[uuid.UUID]models.StoredArticle
}

func (hydrator reverseHydrator) GetArticlesByIDs(_ context.Context, ids []uuid.UUID) ([]models.StoredArticle, error) {
	found := make([]models.StoredArticle, 0, len(ids))
	for i := len(ids) - 1; i >= 0; i-- {
		if article, ok := hydrator.articles[ids[i]]; ok {
			found = append(found, article)
		}
	}
	return found, nil
}

func feedRouter(t *testing.T, feed *FeedService) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	group := router.Group("/api/v1")
	group.Use(authentication.RequireUser(authentication.NewService(
		feedStubSessions{},
		feedStubUsers{},
		feedStubCredentials{},
	)))
	RegisterFeedRoutes(group, feed)
	return router
}

func feedArticleFixture(id uuid.UUID, title string) models.StoredArticle {
	published := time.Date(2026, 10, 1, 8, 30, 0, 0, time.UTC)
	return models.StoredArticle{
		ID:          id,
		SourceID:    uuid.New(),
		SourceName:  "Reuters",
		Title:       title,
		Content:     "Body for " + title,
		URL:         "https://www.reuters.com/markets/us/",
		PublishedAt: &published,
	}
}

func performFeed(router *gin.Engine, target string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	return recorder
}

func TestFeedPreservesRequestedOrder(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	repo := &fakeFeedRepo{
		refs: []models.RecentArticleRef{{ID: first}, {ID: second}},
		next: &paging.Cursor{At: time.Now(), ID: second},
	}
	hydrator := reverseHydrator{articles: map[uuid.UUID]models.StoredArticle{
		first:  feedArticleFixture(first, "First story"),
		second: feedArticleFixture(second, "Second story"),
	}}
	feed := NewFeedService(repo, hydrator, &fakeFeedAssets{ids: []uuid.UUID{uuid.New()}}, nil)
	router := feedRouter(t, feed)

	recorder := performFeed(router, "/api/v1/articles")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", recorder.Code, recorder.Body.String())
	}
	var page feedResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode body %q: %v", recorder.Body.String(), err)
	}
	if len(page.Articles) != 2 || page.Articles[0].ID != first || page.Articles[1].ID != second {
		t.Fatalf("articles = %+v, want the page order", page.Articles)
	}
	if page.NextCursor == nil {
		t.Error("nextCursor = nil, want the page cursor")
	}
	if len(repo.gotEntityIDs) != 1 {
		t.Errorf("entityIDs = %v, want the followed legs", repo.gotEntityIDs)
	}
}

func TestFeedWithoutFollowsQueriesEverything(t *testing.T) {
	id := uuid.New()
	repo := &fakeFeedRepo{refs: []models.RecentArticleRef{{ID: id}}}
	hydrator := reverseHydrator{articles: map[uuid.UUID]models.StoredArticle{
		id: feedArticleFixture(id, "Global story"),
	}}
	feed := NewFeedService(repo, hydrator, &fakeFeedAssets{}, nil)
	router := feedRouter(t, feed)

	recorder := performFeed(router, "/api/v1/articles")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", recorder.Code, recorder.Body.String())
	}
	if len(repo.gotEntityIDs) != 0 {
		t.Errorf("entityIDs = %v, want an empty list so the query falls back to global", repo.gotEntityIDs)
	}
	var page feedResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode body %q: %v", recorder.Body.String(), err)
	}
	if len(page.Articles) != 1 || page.Articles[0].ID != id {
		t.Errorf("articles = %+v, want the global story", page.Articles)
	}
}

func TestFeedRejectsBadPageParameters(t *testing.T) {
	feed := NewFeedService(&fakeFeedRepo{}, reverseHydrator{}, &fakeFeedAssets{}, nil)
	router := feedRouter(t, feed)

	recorder := performFeed(router, "/api/v1/articles?limit=0")
	if recorder.Code != http.StatusBadRequest || decodeFailure(t, recorder).Error.Code != "invalid_limit" {
		t.Errorf("limit=0 → status/code = %d/%q, want 400 invalid_limit", recorder.Code, decodeFailure(t, recorder).Error.Code)
	}

	recorder = performFeed(router, "/api/v1/articles?cursor=not-base64!!")
	if recorder.Code != http.StatusBadRequest || decodeFailure(t, recorder).Error.Code != "invalid_cursor" {
		t.Errorf("garbage cursor → status/code = %d/%q, want 400 invalid_cursor", recorder.Code, decodeFailure(t, recorder).Error.Code)
	}
}

func TestFeedRequiresSession(t *testing.T) {
	gin.SetMode(gin.TestMode)
	feed := NewFeedService(&fakeFeedRepo{}, reverseHydrator{}, &fakeFeedAssets{}, nil)
	router := gin.New()
	RegisterFeedRoutes(router.Group("/api/v1"), feed)

	recorder := performFeed(router, "/api/v1/articles")
	if recorder.Code != http.StatusUnauthorized || decodeFailure(t, recorder).Error.Code != "unauthenticated" {
		t.Errorf("status/code = %d/%q, want 401 unauthenticated", recorder.Code, decodeFailure(t, recorder).Error.Code)
	}
}

func TestFeedRelevanceSortUsesSearcher(t *testing.T) {
	id := uuid.New()
	repo := &fakeFeedRepo{}
	hydrator := reverseHydrator{articles: map[uuid.UUID]models.StoredArticle{
		id: feedArticleFixture(id, "Relevant story"),
	}}
	assets := &fakeFeedAssets{
		pairs: []entitymodels.EntityPair{{Symbol: "EURUSD"}, {Symbol: "GBPUSD"}},
	}
	searcher := &fakeFeedSearcher{ids: []uuid.UUID{id}}
	feed := NewFeedService(repo, hydrator, assets, searcher)
	router := feedRouter(t, feed)

	recorder := performFeed(router, "/api/v1/articles?sort=relevance")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", recorder.Code, recorder.Body.String())
	}
	if searcher.gotQuery != "EURUSD GBPUSD" {
		t.Errorf("search query = %q, want the followed pair symbols", searcher.gotQuery)
	}
	var page feedResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode body %q: %v", recorder.Body.String(), err)
	}
	if len(page.Articles) != 1 || page.Articles[0].ID != id {
		t.Errorf("articles = %+v, want the relevance result", page.Articles)
	}
}

func TestFeedRelevanceSortFallsBackToLatestWithoutPairs(t *testing.T) {
	id := uuid.New()
	repo := &fakeFeedRepo{refs: []models.RecentArticleRef{{ID: id}}}
	hydrator := reverseHydrator{articles: map[uuid.UUID]models.StoredArticle{
		id: feedArticleFixture(id, "Global story"),
	}}
	assets := &fakeFeedAssets{}
	searcher := &fakeFeedSearcher{}
	feed := NewFeedService(repo, hydrator, assets, searcher)
	router := feedRouter(t, feed)

	recorder := performFeed(router, "/api/v1/articles?sort=relevance")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s, want 200", recorder.Code, recorder.Body.String())
	}
	if searcher.gotQuery != "" {
		t.Errorf("search query = %q, want empty so latest is used", searcher.gotQuery)
	}
	if len(repo.gotEntityIDs) != 0 {
		t.Errorf("entityIDs = %v, want the latest-feed fallback path", repo.gotEntityIDs)
	}
}

func TestFeedRelevanceSearchFailureReportsUnavailable(t *testing.T) {
	repo := &fakeFeedRepo{refs: []models.RecentArticleRef{{ID: uuid.New()}}}
	assets := &fakeFeedAssets{
		pairs: []entitymodels.EntityPair{{Symbol: "EURUSD"}},
	}
	searcher := &fakeFeedSearcher{err: errors.New("embedding provider returned 429")}
	feed := NewFeedService(repo, reverseHydrator{articles: map[uuid.UUID]models.StoredArticle{}}, assets, searcher)
	router := feedRouter(t, feed)

	recorder := performFeed(router, "/api/v1/articles?sort=relevance")
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body = %s, want 503", recorder.Code, recorder.Body.String())
	}
	var failure struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &failure); err != nil {
		t.Fatalf("decode body %q: %v", recorder.Body.String(), err)
	}
	if failure.Error.Code != "relevance_unavailable" {
		t.Errorf("code = %q, want relevance_unavailable", failure.Error.Code)
	}
	if len(repo.gotEntityIDs) != 0 {
		t.Errorf("entityIDs = %v, want no silent latest-feed fallback on search failure", repo.gotEntityIDs)
	}
}

func TestFeedRejectsBadSort(t *testing.T) {
	feed := NewFeedService(&fakeFeedRepo{}, reverseHydrator{}, &fakeFeedAssets{}, nil)
	router := feedRouter(t, feed)

	recorder := performFeed(router, "/api/v1/articles?sort=bogus")
	if recorder.Code != http.StatusBadRequest || decodeFailure(t, recorder).Error.Code != "invalid_sort" {
		t.Errorf("sort=bogus → status/code = %d/%q, want 400 invalid_sort", recorder.Code, decodeFailure(t, recorder).Error.Code)
	}
}

func TestRelevantFeedBoostIsBounded(t *testing.T) {
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	first, last, previous := ids[0], ids[5], ids[1]
	boostMatches(ids, []uuid.UUID{last})
	if ids[0] != first || ids[1] != previous || ids[2] != last {
		t.Fatal(ids)
	}
}
