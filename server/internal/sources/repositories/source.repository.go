package repositories

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/common/paging"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	sourcedb "github.com/Rahmannugar/macro-terminal/server/internal/sources/repositories/generated"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type SourceRepository struct {
	pool    *pgxpool.Pool
	queries *sourcedb.Queries
}

func NewSourceRepository(pool *pgxpool.Pool) *SourceRepository {
	return &SourceRepository{pool: pool, queries: sourcedb.New(pool)}
}

func (repository *SourceRepository) ListSources(ctx context.Context) ([]models.Source, error) {
	rows, err := repository.queries.ListSources(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	sources := make([]models.Source, 0, len(rows))
	for _, row := range rows {
		sources = append(sources, mapSource(row))
	}
	return sources, nil
}

func (repository *SourceRepository) SourceByID(ctx context.Context, id uuid.UUID) (models.Source, error) {
	row, err := repository.queries.GetSourceByID(ctx, id)
	if err != nil {
		return models.Source{}, fmt.Errorf("get source by ID: %w", err)
	}
	return mapSource(row), nil
}

func (repository *SourceRepository) SourceByName(ctx context.Context, name string) (models.Source, error) {
	row, err := repository.queries.GetSourceByName(ctx, name)
	if err != nil {
		return models.Source{}, fmt.Errorf("get source by name: %w", err)
	}
	return mapSource(row), nil
}

func (repository *SourceRepository) UpsertSource(ctx context.Context, source models.Source) (models.Source, error) {
	row, err := repository.queries.UpsertSource(ctx, sourcedb.UpsertSourceParams{
		ID:   source.ID,
		Name: source.Name,
		Type: source.Type,
	})
	if err != nil {
		return models.Source{}, fmt.Errorf("upsert source: %w", err)
	}
	return mapSource(row), nil
}

func (repository *SourceRepository) ConfigurationsBySource(ctx context.Context, sourceID uuid.UUID) ([]models.SourceConfiguration, error) {
	rows, err := repository.queries.ListSourceConfigurations(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list source configurations: %w", err)
	}
	configurations := make([]models.SourceConfiguration, 0, len(rows))
	for _, row := range rows {
		configurations = append(configurations, mapConfiguration(row))
	}
	return configurations, nil
}

func (repository *SourceRepository) ConfigurationsByType(
	ctx context.Context,
	sourceID uuid.UUID,
	configType string,
) ([]models.SourceConfiguration, error) {
	rows, err := repository.queries.SourceConfigurationsByType(ctx, sourcedb.SourceConfigurationsByTypeParams{
		SourceID:   sourceID,
		ConfigType: configType,
	})
	if err != nil {
		return nil, fmt.Errorf("list source configurations by type: %w", err)
	}
	configurations := make([]models.SourceConfiguration, 0, len(rows))
	for _, row := range rows {
		configurations = append(configurations, mapConfiguration(row))
	}
	return configurations, nil
}

func (repository *SourceRepository) ListSourceConfigurationsWithSource(
	ctx context.Context,
) ([]models.SourceConfigurationWithSource, error) {
	rows, err := repository.queries.ListSourceConfigurationsWithSource(ctx)
	if err != nil {
		return nil, fmt.Errorf("list source configurations with source: %w", err)
	}
	configurations := make([]models.SourceConfigurationWithSource, 0, len(rows))
	for _, row := range rows {
		configurations = append(configurations, models.SourceConfigurationWithSource{
			SourceConfiguration: models.SourceConfiguration{
				ID:        row.ID,
				SourceID:  row.SourceID,
				Type:      row.Type,
				Config:    row.Config,
				CreatedAt: row.CreatedAt.Time,
				UpdatedAt: row.UpdatedAt.Time,
				LastRunAt: nullableTime(row.LastRunAt),
			},
			SourceName: row.SourceName,
			SourceType: row.SourceType,
		})
	}
	return configurations, nil
}

func (repository *SourceRepository) ClaimSourceRun(
	ctx context.Context, id, attempt uuid.UUID, started, dueBefore time.Time, timeout time.Duration,
) (claimed bool, reclaimed bool, err error) {
	reclaimed, err = repository.queries.ClaimSourceRun(ctx, sourcedb.ClaimSourceRunParams{
		ConfigurationID:  id,
		AttemptID:        attempt,
		StartedAt:        pgtype.Timestamptz{Time: started, Valid: true},
		DueBefore:        pgtype.Timestamptz{Time: dueBefore, Valid: true},
		ExecutionTimeout: sourceRunInterval(timeout),
		LeaseDuration:    sourceRunInterval(joblease.LeaseDuration),
		GracePeriod:      sourceRunInterval(joblease.RecoveryGrace),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("claim source run: %w", err)
	}
	return true, reclaimed, nil
}

func (repository *SourceRepository) RenewSourceRun(ctx context.Context, id, attempt uuid.UUID) error {
	rows, err := repository.queries.RenewSourceRun(ctx, sourcedb.RenewSourceRunParams{
		ConfigurationID: id,
		AttemptID:       attempt,
		LeaseDuration:   sourceRunInterval(joblease.LeaseDuration),
	})
	if err != nil {
		return fmt.Errorf("renew source run: %w", err)
	}
	if rows == 0 {
		return joblease.ErrLost
	}
	return nil
}

func (repository *SourceRepository) FinishSourceRun(
	ctx context.Context, id, attempt uuid.UUID, persist func(context.Context, pgx.Tx) error,
) error {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin source run completion: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if persist != nil {
		if err := persist(ctx, tx); err != nil {
			return err
		}
	}
	rows, err := repository.queries.WithTx(tx).FinishSourceRun(ctx, sourcedb.FinishSourceRunParams{
		ConfigurationID: id,
		AttemptID:       attempt,
	})
	if err != nil {
		return fmt.Errorf("finish source run: %w", err)
	}
	if rows == 0 {
		return joblease.ErrLost
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit source run: %w", err)
	}
	return nil
}

func sourceRunInterval(duration time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: duration.Microseconds(), Valid: true}
}

func (repository *SourceRepository) SourceConfigurationByURL(
	ctx context.Context,
	sourceID uuid.UUID,
	configType string,
	configURL string,
) (models.SourceConfiguration, error) {
	row, err := repository.queries.GetSourceConfigurationByURL(ctx, sourcedb.GetSourceConfigurationByURLParams{
		SourceID:   sourceID,
		ConfigType: configType,
		ConfigUrl:  configURL,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return models.SourceConfiguration{}, fmt.Errorf(
			"get source configuration by URL: %w",
			models.ErrSourceConfigurationNotFound,
		)
	}
	if err != nil {
		return models.SourceConfiguration{}, fmt.Errorf("get source configuration by URL: %w", err)
	}
	return mapConfiguration(row), nil
}

func (repository *SourceRepository) CreateSourceConfiguration(
	ctx context.Context,
	configuration models.SourceConfiguration,
) (models.SourceConfiguration, error) {
	row, err := repository.queries.CreateSourceConfiguration(ctx, sourcedb.CreateSourceConfigurationParams{
		ID:       configuration.ID,
		SourceID: configuration.SourceID,
		Type:     configuration.Type,
		Config:   configuration.Config,
	})
	if err != nil {
		return models.SourceConfiguration{}, fmt.Errorf("create source configuration: %w", err)
	}
	return mapConfiguration(row), nil
}

func (repository *SourceRepository) UpdateSourceConfiguration(
	ctx context.Context,
	configuration models.SourceConfiguration,
) (models.SourceConfiguration, error) {
	row, err := repository.queries.UpdateSourceConfiguration(ctx, sourcedb.UpdateSourceConfigurationParams{
		ID:     configuration.ID,
		Config: configuration.Config,
	})
	if err != nil {
		return models.SourceConfiguration{}, fmt.Errorf("update source configuration: %w", err)
	}
	return mapConfiguration(row), nil
}

func (repository *SourceRepository) ListSourcesPage(
	ctx context.Context,
	cursor *paging.Cursor,
	limit int32,
) ([]models.Source, *paging.Cursor, error) {
	params := sourcedb.ListSourcesPageParams{PageSize: limit + 1}
	if cursor != nil {
		params.CursorCreatedAt = pgtype.Timestamptz{Time: cursor.At, Valid: true}
		params.CursorID = pgtype.UUID{Bytes: cursor.ID, Valid: true}
	}
	rows, err := repository.queries.ListSourcesPage(ctx, params)
	if err != nil {
		return nil, nil, fmt.Errorf("list sources page: %w", err)
	}
	sources := make([]models.Source, 0, min(len(rows), int(limit)))
	for index, row := range rows {
		if int32(index) == limit {
			last := sources[len(sources)-1]
			return sources, &paging.Cursor{At: last.CreatedAt, ID: last.ID}, nil
		}
		sources = append(sources, mapSource(row))
	}
	return sources, nil, nil
}

func (repository *SourceRepository) CreateSource(ctx context.Context, source models.Source) (models.Source, error) {
	row, err := repository.queries.CreateSource(ctx, sourcedb.CreateSourceParams{
		ID:   source.ID,
		Name: source.Name,
		Type: source.Type,
	})
	if err != nil {
		return models.Source{}, fmt.Errorf("create source: %w", err)
	}
	return mapSource(row), nil
}

func (repository *SourceRepository) ListSourceConfigurationsPage(
	ctx context.Context,
	cursor *paging.Cursor,
	limit int32,
) ([]models.SourceConfiguration, *paging.Cursor, error) {
	params := sourcedb.ListSourceConfigurationsPageParams{PageSize: limit + 1}
	if cursor != nil {
		params.CursorCreatedAt = pgtype.Timestamptz{Time: cursor.At, Valid: true}
		params.CursorID = pgtype.UUID{Bytes: cursor.ID, Valid: true}
	}
	rows, err := repository.queries.ListSourceConfigurationsPage(ctx, params)
	if err != nil {
		return nil, nil, fmt.Errorf("list source configurations page: %w", err)
	}
	configurations := make([]models.SourceConfiguration, 0, min(len(rows), int(limit)))
	for index, row := range rows {
		if int32(index) == limit {
			last := configurations[len(configurations)-1]
			return configurations, &paging.Cursor{At: last.CreatedAt, ID: last.ID}, nil
		}
		configurations = append(configurations, mapConfiguration(row))
	}
	return configurations, nil, nil
}

func (repository *SourceRepository) SourceConfigurationByID(
	ctx context.Context,
	id uuid.UUID,
) (models.SourceConfiguration, error) {
	row, err := repository.queries.GetSourceConfigurationByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.SourceConfiguration{}, fmt.Errorf(
			"get source configuration by ID: %w",
			models.ErrSourceConfigurationNotFound,
		)
	}
	if err != nil {
		return models.SourceConfiguration{}, fmt.Errorf("get source configuration by ID: %w", err)
	}
	return mapConfiguration(row), nil
}

func mapSource(row sourcedb.Source) models.Source {
	return models.Source{
		ID:        row.ID,
		Name:      row.Name,
		Type:      row.Type,
		CreatedAt: row.CreatedAt.Time,
		UpdatedAt: row.UpdatedAt.Time,
	}
}

func mapConfiguration(row sourcedb.SourceConfiguration) models.SourceConfiguration {
	return models.SourceConfiguration{
		ID:        row.ID,
		SourceID:  row.SourceID,
		Type:      row.Type,
		Config:    row.Config,
		CreatedAt: row.CreatedAt.Time,
		UpdatedAt: row.UpdatedAt.Time,
		LastRunAt: nullableTime(row.LastRunAt),
	}
}

func nullableTime(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	timestamp := value.Time
	return &timestamp
}
