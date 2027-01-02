package explanation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Rahmannugar/macro-terminal/server/internal/ai"
	articlemodels "github.com/Rahmannugar/macro-terminal/server/internal/articles/models"
	calendarmodels "github.com/Rahmannugar/macro-terminal/server/internal/calendar/models"
	clusteringmodels "github.com/Rahmannugar/macro-terminal/server/internal/clustering/models"
	enrichmentmodels "github.com/Rahmannugar/macro-terminal/server/internal/enrichment/models"
	entitymodels "github.com/Rahmannugar/macro-terminal/server/internal/entities/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/explanation/repositories"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

const (
	relatedContextLimit = 5
	recentContextLimit  = 5
)

var (
	ErrNotFound    = errors.New("content not found")
	ErrUnavailable = errors.New("explanation is unavailable")
)

type ArticleReader interface {
	GetArticlesByIDs(ctx context.Context, ids []uuid.UUID) ([]articlemodels.StoredArticle, error)
	RecentArticlesByEntities(ctx context.Context, entityIDs []uuid.UUID, limit int) ([]articlemodels.StoredArticle, error)
}

type EnrichmentReader interface {
	ArticleEnrichment(ctx context.Context, articleID uuid.UUID) (enrichmentmodels.StoredEnrichment, bool, error)
}

type GraphReader interface {
	EntitiesForArticle(ctx context.Context, articleID uuid.UUID) ([]entitymodels.Entity, error)
	EntitiesForCalendarEvent(ctx context.Context, calendarEventID uuid.UUID) ([]entitymodels.Entity, error)
	EntityPairsContainingEntity(ctx context.Context, entityID uuid.UUID) ([]entitymodels.EntityPair, error)
	KnowledgeTermsForEntities(ctx context.Context, entityIDs []uuid.UUID) ([]entitymodels.KnowledgeTerm, error)
}

type EventReader interface {
	CalendarEvent(ctx context.Context, id uuid.UUID) (calendarmodels.EventContext, bool, error)
}

type ClusterReader interface {
	StoryClusterForArticle(ctx context.Context, articleID uuid.UUID) (clusteringmodels.StoryCluster, bool, error)
}

type RelatedReader interface {
	Related(ctx context.Context, articleID uuid.UUID, limit int) ([]articlemodels.StoredArticle, error)
}

type Store interface {
	Load(context.Context, repositories.Source) (string, error)
	Save(context.Context, repositories.Source, string) error
}

type Service struct {
	articles   ArticleReader
	enrichment EnrichmentReader
	graph      GraphReader
	events     EventReader
	clusters   ClusterReader
	related    RelatedReader
	explainer  ai.Explainer
	pending    singleflight.Group
	store      Store
}

func NewService(
	articles ArticleReader,
	enrichment EnrichmentReader,
	graph GraphReader,
	events EventReader,
	clusters ClusterReader,
	related RelatedReader,
	explainer ai.Explainer,
	store Store,
) *Service {
	return &Service{
		articles:   articles,
		enrichment: enrichment,
		graph:      graph,
		events:     events,
		clusters:   clusters,
		related:    related,
		explainer:  explainer,
		store:      store,
	}
}

func (service *Service) ExplainArticle(ctx context.Context, id uuid.UUID) (explanationResponse, error) {
	return service.explainArticle(ctx, id, nil)
}

func (service *Service) explainArticle(ctx context.Context, id uuid.UUID, emit ai.Emit) (explanationResponse, error) {
	found, err := service.articles.GetArticlesByIDs(ctx, []uuid.UUID{id})
	if err != nil {
		return explanationResponse{}, fmt.Errorf("load article: %w", err)
	}
	if len(found) == 0 {
		return explanationResponse{}, ErrNotFound
	}
	article := found[0]

	return service.answer(ctx, id, false, article, func() (string, error) {
		entityIDs, entityNames, err := service.articleEntities(ctx, id)
		if err != nil {
			return "", err
		}
		pairs, err := service.pairSymbols(ctx, entityIDs)
		if err != nil {
			return "", err
		}
		terms, err := service.graph.KnowledgeTermsForEntities(ctx, entityIDs)
		if err != nil {
			return "", fmt.Errorf("load knowledge terms: %w", err)
		}

		structured, err := service.storedEnrichment(ctx, id)
		if err != nil {
			return "", err
		}

		cluster, _, err := service.clusters.StoryClusterForArticle(ctx, id)
		if err != nil {
			return "", fmt.Errorf("load story cluster: %w", err)
		}

		related, err := service.related.Related(ctx, id, relatedContextLimit)
		if err != nil {
			slog.Default().WarnContext(ctx, "related articles unavailable for explanation", "error", err)
			related = nil
		}

		text, err := service.explainer.ExplainArticle(ctx, ai.ExplainArticleInput{
			Title:          article.Title,
			Content:        article.Content,
			URL:            article.URL,
			SourceName:     article.SourceName,
			PublishedAt:    article.PublishedAt,
			Enrichment:     structured,
			Entities:       entityNames,
			Pairs:          pairs,
			ClusterTitle:   cluster.Title,
			RelatedTitles:  articleTitles(related),
			KnowledgeTerms: termLabels(terms),
		}, emit)
		if err != nil {
			return "", fmt.Errorf("%w: explain article: %w", ErrUnavailable, err)
		}
		return text, nil
	})
}

func (service *Service) ExplainEvent(ctx context.Context, id uuid.UUID) (explanationResponse, error) {
	return service.explainEvent(ctx, id, nil)
}

func (service *Service) explainEvent(ctx context.Context, id uuid.UUID, emit ai.Emit) (explanationResponse, error) {
	event, ok, err := service.events.CalendarEvent(ctx, id)
	if err != nil {
		return explanationResponse{}, fmt.Errorf("load calendar event: %w", err)
	}
	if !ok {
		return explanationResponse{}, ErrNotFound
	}

	return service.answer(ctx, id, true, event, func() (string, error) {
		entityIDs, entityNames, err := service.eventEntities(ctx, id)
		if err != nil {
			return "", err
		}
		pairs, err := service.pairSymbols(ctx, entityIDs)
		if err != nil {
			return "", err
		}
		recent, err := service.articles.RecentArticlesByEntities(ctx, entityIDs, recentContextLimit)
		if err != nil {
			return "", fmt.Errorf("load recent articles: %w", err)
		}

		text, err := service.explainer.ExplainEvent(ctx, ai.ExplainEventInput{
			Indicator:      event.Name,
			IndicatorType:  event.IndicatorType,
			ScheduledAt:    event.ScheduledAt,
			ReleasedAt:     event.ReleasedAt,
			Previous:       event.Previous,
			Consensus:      event.Consensus,
			Actual:         event.Actual,
			Entities:       entityNames,
			Pairs:          pairs,
			RecentArticles: articleTitles(recent),
		}, emit)
		if err != nil {
			return "", fmt.Errorf("%w: explain event: %w", ErrUnavailable, err)
		}
		return text, nil
	})
}

func (service *Service) articleEntities(ctx context.Context, id uuid.UUID) ([]uuid.UUID, []string, error) {
	entities, err := service.graph.EntitiesForArticle(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("load article entities: %w", err)
	}
	ids, names := entityContext(entities)
	return ids, names, nil
}

func (service *Service) eventEntities(ctx context.Context, id uuid.UUID) ([]uuid.UUID, []string, error) {
	entities, err := service.graph.EntitiesForCalendarEvent(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("load calendar event entities: %w", err)
	}
	ids, names := entityContext(entities)
	return ids, names, nil
}

func entityContext(entities []entitymodels.Entity) ([]uuid.UUID, []string) {
	ids := make([]uuid.UUID, 0, len(entities))
	names := make([]string, 0, len(entities))
	for _, entity := range entities {
		ids = append(ids, entity.ID)
		names = append(names, entity.Code+" "+entity.Name)
	}
	return ids, names
}

func (service *Service) pairSymbols(ctx context.Context, entityIDs []uuid.UUID) ([]string, error) {
	seen := make(map[string]struct{})
	symbols := make([]string, 0, len(entityIDs))
	for _, entityID := range entityIDs {
		pairs, err := service.graph.EntityPairsContainingEntity(ctx, entityID)
		if err != nil {
			return nil, fmt.Errorf("load entity pairs: %w", err)
		}
		for _, pair := range pairs {
			if _, ok := seen[pair.Symbol]; ok {
				continue
			}
			seen[pair.Symbol] = struct{}{}
			symbols = append(symbols, pair.Symbol)
		}
	}
	return symbols, nil
}

func (service *Service) storedEnrichment(ctx context.Context, id uuid.UUID) (ai.Enrichment, error) {
	stored, ok, err := service.enrichment.ArticleEnrichment(ctx, id)
	if err != nil {
		return ai.Enrichment{}, fmt.Errorf("load article enrichment: %w", err)
	}
	if !ok {
		return ai.Enrichment{}, nil
	}
	var structured ai.Enrichment
	if err := json.Unmarshal(stored.Result, &structured); err != nil {
		return ai.Enrichment{}, fmt.Errorf("decode stored enrichment: %w", err)
	}
	return structured, nil
}

// Reuse an answer until the underlying article or release changes. Rolling
// news and related coverage provide context only when generating the answer.
func (service *Service) answer(ctx context.Context, id uuid.UUID, calendar bool, source any, generate func() (string, error)) (explanationResponse, error) {
	raw, err := json.Marshal(source)
	if err != nil {
		return explanationResponse{}, err
	}
	key := repositories.Source{ID: id, Calendar: calendar, Hash: sha256.Sum256(raw)}
	value, err, _ := service.pending.Do(fmt.Sprintf("%t:%s:%x", calendar, id, key.Hash), func() (any, error) {
		text, err := service.store.Load(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("read explanation: %w", err)
		}
		if text == "" {
			text, err = generate()
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(text) == "" {
				return nil, ErrUnavailable
			}
			if err := service.store.Save(ctx, key, text); err != nil {
				return nil, fmt.Errorf("persist explanation: %w", err)
			}
		}
		return explanationResponse{Explanation: explanationJSON{Text: text}}, nil
	})
	if err != nil {
		return explanationResponse{}, err
	}
	return value.(explanationResponse), nil
}

func articleTitles(articles []articlemodels.StoredArticle) []string {
	titles := make([]string, 0, len(articles))
	for _, article := range articles {
		titles = append(titles, article.Title)
	}
	return titles
}

func termLabels(terms []entitymodels.KnowledgeTerm) []string {
	labels := make([]string, 0, len(terms))
	for _, term := range terms {
		label := term.Name + " (" + term.Type + ")"
		if len(label) > 128 {
			continue
		}
		labels = append(labels, label)
		if len(labels) >= 16 {
			break
		}
	}
	return labels
}
