package repositories

import (
	"context"
	"errors"

	db "github.com/Rahmannugar/macro-terminal/server/internal/explanation/repositories/generated"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type Source struct {
	ID       uuid.UUID
	Calendar bool
	Hash     [32]byte
}

type Repository struct{ queries *db.Queries }

func New(pool db.DBTX) *Repository { return &Repository{queries: db.New(pool)} }

func (r *Repository) Load(ctx context.Context, source Source) (string, error) {
	var answer string
	var err error
	if source.Calendar {
		answer, err = r.queries.LoadCalendarEventExplanation(ctx, db.LoadCalendarEventExplanationParams{CalendarEventID: source.ID, SourceHash: source.Hash[:]})
	} else {
		answer, err = r.queries.LoadArticleExplanation(ctx, db.LoadArticleExplanationParams{ArticleID: source.ID, SourceHash: source.Hash[:]})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return answer, err
}

func (r *Repository) Save(ctx context.Context, source Source, answer string) error {
	if source.Calendar {
		return r.queries.SaveCalendarEventExplanation(ctx, db.SaveCalendarEventExplanationParams{CalendarEventID: source.ID, SourceHash: source.Hash[:], Answer: answer})
	}
	return r.queries.SaveArticleExplanation(ctx, db.SaveArticleExplanationParams{ArticleID: source.ID, SourceHash: source.Hash[:], Answer: answer})
}
