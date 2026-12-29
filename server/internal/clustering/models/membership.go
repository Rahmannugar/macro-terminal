package models

import (
	"context"
	"github.com/google/uuid"
)

type Memberships interface {
	ClusterOfArticle(ctx context.Context, articleID uuid.UUID) (uuid.UUID, error)
	ClusterIDsForArticles(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]uuid.UUID, error)
	CreateStoryCluster(ctx context.Context, id uuid.UUID, title string) error
	LinkArticleToCluster(ctx context.Context, articleID, clusterID uuid.UUID) (int64, error)
	TouchStoryCluster(ctx context.Context, clusterID uuid.UUID) error
	ArticleTitles(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error)
}
