package vector

import (
	"context"
	"time"

	"github.com/google/uuid"
)

type Article struct {
	ID             uuid.UUID
	PublishedAt    time.Time
	Title          string
	Content        string
	IndexStartedAt time.Time
}

type Indexer interface {
	CurrentArticleVectors(context.Context, []Article) (map[uuid.UUID]bool, error)
	HasCurrentVector(ctx context.Context, article Article) (bool, error)
	StoreArticle(ctx context.Context, article Article) error
	// StoreArticles embeds the batch in as few provider calls as possible and
	// stores each vector; the returned errors align with the input order
	// (nil entry = stored). The duration covers inference only. A batch-level failure
	// leaves every input unstored.
	StoreArticles(ctx context.Context, articles []Article) ([]error, time.Duration, error)
	// DeleteArticles removes each article's vector by its predicate; missing articles are a no-op.
	DeleteArticles(ctx context.Context, ids []uuid.UUID) error
}

// Searcher returns article ids ordered closest-first for the query text; callers hydrate authoritative rows themselves.
type Searcher interface {
	SearchArticles(ctx context.Context, query string, limit int) ([]uuid.UUID, error)
	FindSimilarArticles(ctx context.Context, article Article, limit int) ([]Neighbor, error)
}

// Neighbor is a vector-index hit with the score and stored publish date, so callers can filter without re-querying metadata.
type Neighbor struct {
	ID          uuid.UUID
	PublishedAt *time.Time
	Score       float32
}

type Client interface {
	ExistingArticleVectors(context.Context, []uuid.UUID) ([]uuid.UUID, error)

	Indexer
	Searcher
}
