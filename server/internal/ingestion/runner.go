package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	articlemodels "github.com/Rahmannugar/macro-terminal/server/internal/articles/models"
	calendarmodels "github.com/Rahmannugar/macro-terminal/server/internal/calendar/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/common/ids"
	entitymodels "github.com/Rahmannugar/macro-terminal/server/internal/entities/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/Rahmannugar/macro-terminal/server/internal/mapping"
	marketmodels "github.com/Rahmannugar/macro-terminal/server/internal/market/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/normalization"
	"github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
)

const (
	// runnerTick is how often the scheduler looks for due sources: every
	// minute it fetches everything that is overdue.
	runnerTick = time.Minute
	// runnerConcurrency is how many fetches run at the same time.
	runnerConcurrency = 4
	// mappingLogTitleLimit caps how many unmapped titles one mapping log
	// line carries, so a batch of noise cannot flood the log.
	mappingLogTitleLimit = 10
)

type ConfigurationSource interface {
	ListSourceConfigurationsWithSource(context.Context) ([]models.SourceConfigurationWithSource, error)
	ClaimSourceRun(context.Context, uuid.UUID, uuid.UUID, time.Time, time.Time, time.Duration) (bool, bool, error)
	RenewSourceRun(context.Context, uuid.UUID, uuid.UUID) error
	FinishSourceRun(context.Context, uuid.UUID, uuid.UUID, func(context.Context, pgx.Tx) error) error
}

// SourceFetcher fetches one configuration; the fetcher implements it.
type SourceFetcher interface {
	Fetch(context.Context, models.SourceConfigurationWithSource) (Result, error)
}

// DictionaryLoader loads the mapping vocabulary; the mapping loader
// implements it.
type DictionaryLoader interface {
	Load(context.Context) (mapping.Dictionary, error)
}

type RunWriters struct {
	afterCommit func(func(context.Context))
	Articles    func(context.Context, []articlemodels.PersistEntry) (articlemodels.PersistStats, error)
	Events      func(context.Context, []calendarmodels.PersistEntry) (calendarmodels.PersistStats, error)
	Candles     func(context.Context, []marketmodels.PersistCandle) (int64, error)
}

type BindRunWriters func(pgx.Tx, func(func(context.Context))) RunWriters

// FeedNotifier signals connected clients that new articles were stored; the
// event stream publisher implements it. Publishing is best-effort and never
// fails a persist pass.
type FeedNotifier interface {
	NotifyFeedChanged(context.Context) error
}

// PairSource lists entity pairs so candle fetches resolve their symbol
// once per pass; the entity repository implements it.
type PairSource interface {
	ListEntityPairs(context.Context) ([]entitymodels.EntityPair, error)
}

// Runner is the schedule loop. Dispatch times live in PostgreSQL, so a
// restart resumes the cadence instead of refetching everything. A source
// that fails never stops the others.
type Runner struct {
	configurations ConfigurationSource
	fetcher        SourceFetcher
	mapper         DictionaryLoader
	bindWriters    BindRunWriters
	timeout        time.Duration
	pairs          PairSource
	logger         *slog.Logger
	cadences       Cadences
	notifier       FeedNotifier
	articleDays    int
	tick           time.Duration
	now            func() time.Time
	wake           chan struct{}
	Parallel       int
	slow           atomic.Bool
}

// NewRunner builds the schedule loop. The notifier may be nil, in which case
// no feed signal is published after article persists.
func NewRunner(
	configurations ConfigurationSource,
	fetcher SourceFetcher,
	mapper DictionaryLoader,
	bindWriters BindRunWriters,
	timeout time.Duration,
	pairs PairSource,
	logger *slog.Logger,
	cadences Cadences,
	notifier FeedNotifier,
	articleDays int,
) *Runner {
	return &Runner{
		configurations: configurations,
		fetcher:        fetcher,
		mapper:         mapper,
		bindWriters:    bindWriters,
		timeout:        timeout,
		pairs:          pairs,
		logger:         logger,
		cadences:       cadences,
		notifier:       notifier,
		articleDays:    articleDays,
		tick:           runnerTick,
		now:            time.Now,
		wake:           make(chan struct{}, 1),
		Parallel:       runnerConcurrency,
	}
}

// Run blocks until ctx is canceled. The tick is the recovery path: a
// missed notification costs at most one tick of delay.
func (runner *Runner) Run(ctx context.Context) error {
	runner.runDue(ctx)
	ticker := time.NewTicker(runner.tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			runner.runDue(ctx)
		case <-runner.wake:
			runner.logger.InfoContext(ctx, "Schedule woken by change notification",
				"event", "ingestion.schedule.woken",
				"operation", "ingestion.schedule",
			)
			runner.runDue(ctx)
		}
	}
}

// Wake buffers a single re-check: a burst of calls still costs one extra
// pass.
func (runner *Runner) Wake() {
	select {
	case runner.wake <- struct{}{}:
	default:
	}
}

// Slow article polling before claiming work. Price and calendar feeds have separate consumers.
func (runner *Runner) SetArticlePressure(slow bool) { runner.slow.Store(slow) }
func (runner *Runner) cadence(source models.SourceConfigurationWithSource) time.Duration {
	interval := runner.cadences.For(source.SourceName, source.SourceType)
	if runner.slow.Load() && source.SourceType != "candles" && source.SourceType != "calendar" {
		return interval * 2
	}
	return interval
}

// runDue checks cadence before preparing shared inputs. Each slot then
// claims its own run against the current database state.
func (runner *Runner) runDue(ctx context.Context) {
	configurations, err := runner.configurations.ListSourceConfigurationsWithSource(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		runner.logger.ErrorContext(ctx, "Failed to load source configurations",
			"event", "ingestion.configurations.load.failed",
			"operation", "ingestion.run",
			"error", err,
		)
		return
	}

	now := runner.now()
	var due []models.SourceConfigurationWithSource
	for _, configuration := range configurations {
		if configuration.LastRunAt != nil &&
			now.Sub(*configuration.LastRunAt) < runner.cadence(configuration) {
			continue
		}
		due = append(due, configuration)
	}
	if len(due) == 0 {
		return
	}

	// The vocabulary is loaded once per pass and shared read-only by the
	// concurrent fetches. A load failure only skips mapping for this pass.
	var dictionary *mapping.Dictionary
	loaded, err := runner.mapper.Load(ctx)
	switch {
	case err == nil:
		dictionary = &loaded
	case ctx.Err() == nil:
		runner.logger.ErrorContext(ctx, "Mapping vocabulary unavailable",
			"event", "ingestion.mapping.load.failed",
			"operation", "ingestion.mapping",
			"error", err,
		)
	}

	// The pair index is loaded once per pass when any candle source is
	// due, so concurrent candle fetches resolve symbols without queries.
	var pairIDs map[string]uuid.UUID
	pairsDue := false
	for _, configuration := range due {
		if configuration.SourceType == "candles" {
			pairsDue = true
			break
		}
	}
	if pairsDue {
		pairs, err := runner.pairs.ListEntityPairs(ctx)
		switch {
		case err == nil:
			pairIDs = make(map[string]uuid.UUID, len(pairs))
			for _, pair := range pairs {
				pairIDs[pair.Symbol] = pair.ID
			}
		case ctx.Err() == nil:
			runner.logger.ErrorContext(ctx, "Entity pair index unavailable",
				"event", "ingestion.pairs.load.failed",
				"operation", "ingestion.run",
				"error", err,
			)
		}
	}

	var group errgroup.Group
	group.SetLimit(runner.Parallel)
	for _, configuration := range due {
		configuration := configuration
		group.Go(func() error {
			runner.runSource(ctx, configuration, dictionary, pairIDs, now)
			return nil
		})
	}
	_ = group.Wait()
}

func (runner *Runner) runSource(
	ctx context.Context,
	configuration models.SourceConfigurationWithSource,
	dictionary *mapping.Dictionary,
	pairIDs map[string]uuid.UUID,
	dispatch time.Time,
) {
	const stage = "ingestion"
	if ctx.Err() != nil {
		return
	}
	id, attempt := configuration.ID, uuid.New()
	dueBefore := dispatch.Add(-runner.cadence(configuration))
	started := time.Now()
	claimed, reclaimed, err := runner.configurations.ClaimSourceRun(ctx, id, attempt, dispatch, dueBefore, runner.timeout)
	if err != nil {
		runner.logRunError(ctx, configuration, "claim", err)
		return
	}
	if !claimed {
		return
	}
	telemetry.Transition(ctx, stage, "claimed", 1)
	if reclaimed {
		telemetry.Transition(ctx, stage, "reclaimed", 1)
	}

	var afterCommit []func(context.Context)
	var completed, failed bool
	err = joblease.Run(ctx, runner.timeout, func(ctx context.Context) error {
		return runner.configurations.RenewSourceRun(ctx, id, attempt)
	}, func(ctx context.Context) error {
		fetchStarted := runner.now()
		result, fetchErr := runner.fetchOne(ctx, configuration, pairIDs, fetchStarted)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var persist func(context.Context, pgx.Tx) error
		var persistErr error
		if fetchErr == nil {
			persist = func(ctx context.Context, tx pgx.Tx) error {
				register := func(callback func(context.Context)) {
					afterCommit = append(afterCommit, callback)
				}
				writers := runner.bindWriters(tx, register)
				writers.afterCommit = register
				persistErr = runner.storeResult(ctx, configuration, dictionary, pairIDs, result, fetchStarted, writers)
				return persistErr
			}
		}
		err := runner.configurations.FinishSourceRun(ctx, id, attempt, persist)
		failed = fetchErr != nil || persistErr != nil
		if persistErr != nil && ctx.Err() == nil {
			// The rejected transaction has rolled back. Keep ordinary failures on their cadence.
			afterCommit = nil
			err = runner.configurations.FinishSourceRun(ctx, id, attempt, nil)
		}
		completed = err == nil
		return err
	})
	telemetry.Processed(ctx, stage, started, 1)
	if !completed {
		runner.logRunError(ctx, configuration, "complete", err)
		telemetry.Transition(ctx, stage, "interrupted", 1)
		return
	}
	outcome := "done"
	if failed {
		outcome = "failed"
	}
	telemetry.Transition(ctx, stage, outcome, 1)
	for _, callback := range afterCommit {
		callback(ctx)
	}
}

func (runner *Runner) logRunError(ctx context.Context, configuration models.SourceConfigurationWithSource, phase string, err error) {
	if ctx.Err() != nil {
		return
	}
	runner.logger.ErrorContext(ctx, "Source run interrupted",
		"event", "ingestion.run.interrupted",
		"phase", phase,
		"source", configuration.SourceName,
		"configuration_id", configuration.ID,
		"error", err,
	)
}

func (runner *Runner) fetchOne(
	ctx context.Context,
	configuration models.SourceConfigurationWithSource,
	pairIDs map[string]uuid.UUID,
	started time.Time,
) (Result, error) {
	if configuration.SourceType == "candles" && pairIDs == nil {
		runner.logger.ErrorContext(ctx, "Candle fetch skipped: pair index unavailable",
			"event", "ingestion.candles.persist.failed",
			"operation", "ingestion.fetch",
			"source", configuration.SourceName,
			"reason", "pair_index_unavailable",
		)
		return Result{}, errors.New("pair index unavailable")
	}
	result, err := runner.fetcher.Fetch(ctx, configuration)
	if err != nil {
		switch {
		case errors.Is(err, ErrCircuitOpen):
			runner.logger.InfoContext(ctx, "Fetch skipped: circuit breaker open",
				"event", "ingestion.fetch.skipped",
				"operation", "ingestion.fetch",
				"reason", "circuit_open",
				"source", configuration.SourceName,
				"configuration_type", configuration.Type,
			)
		case errors.Is(err, ErrSecretMissing):
			runner.logger.WarnContext(ctx, "Fetch skipped: secret not configured",
				"event", "ingestion.fetch.skipped",
				"operation", "ingestion.fetch",
				"reason", "missing_secret",
				"source", configuration.SourceName,
				"configuration_type", configuration.Type,
				"error", err,
			)
		case ctx.Err() != nil:
			return Result{}, ctx.Err()
		default:
			runner.logger.ErrorContext(ctx, "Fetch failed",
				"event", "ingestion.fetch.failed",
				"operation", "ingestion.fetch",
				"source", configuration.SourceName,
				"configuration_type", configuration.Type,
				"malformed", errors.Is(err, ErrMalformed),
				"duration_ms", runner.now().Sub(started).Milliseconds(),
				"error", err,
			)
		}
		return Result{}, err
	}
	return result, nil
}

func (runner *Runner) storeResult(
	ctx context.Context,
	configuration models.SourceConfigurationWithSource,
	dictionary *mapping.Dictionary,
	pairIDs map[string]uuid.UUID,
	result Result,
	started time.Time,
	writers RunWriters,
) error {
	if configuration.SourceType == "candles" {
		return runner.storeCandles(ctx, configuration, pairIDs, result, started, writers)
	}
	if configuration.SourceType == "calendar" {
		return runner.storeCalendar(ctx, configuration, dictionary, result, started, writers)
	}
	feedItems := make([]normalization.FeedItem, 0, len(result.Items))
	for _, item := range result.Items {
		feedItems = append(feedItems, normalization.FeedItem{
			Title:     item.Title,
			URL:       item.URL,
			Content:   item.Content,
			Summary:   item.Summary,
			ImageURL:  item.ImageURL,
			Published: item.Published,
		})
	}
	candidates, stats := normalization.Articles(normalization.Input{
		SourceID:   configuration.SourceID,
		SourceType: configuration.SourceType,
		ConfigType: configuration.Type,
		Items:      feedItems,
		Body:       result.Body,
		BaseURL:    result.BaseURL,
		Selectors:  normalization.ParseSelectors(configuration.Config),
	})
	runner.logger.InfoContext(ctx, "Fetch succeeded",
		"event", "ingestion.fetch.succeeded",
		"operation", "ingestion.fetch",
		"source", configuration.SourceName,
		"configuration_type", configuration.Type,
		"items", stats.Candidates+stats.Duplicates+stats.Invalid,
		"bytes", len(result.Body),
		"attempts", result.Attempts,
		"status_code", result.StatusCode,
		"duration_ms", runner.now().Sub(started).Milliseconds(),
		"candidates", stats.Candidates,
		"duplicates", stats.Duplicates,
		"invalid", stats.Invalid,
	)
	return runner.storeCandidates(ctx, configuration, dictionary, candidates, writers)
}

// storeCandles resolves the configured pair, parses the provider's bar
// window, and upserts it. Bars are keyed by provider time, so a
// re-delivered window rewrites the same rows instead of duplicating them.
func (runner *Runner) storeCandles(
	ctx context.Context,
	configuration models.SourceConfigurationWithSource,
	pairIDs map[string]uuid.UUID,
	result Result,
	started time.Time,
	writers RunWriters,
) error {
	var configurationJSON struct {
		Candle *struct {
			PairSymbol string `json:"pair_symbol"`
			Timeframe  string `json:"timeframe"`
			Provider   string `json:"provider"`
		} `json:"candle"`
	}
	if err := json.Unmarshal(configuration.Config, &configurationJSON); err != nil {
		runner.logger.ErrorContext(ctx, "Candle configuration invalid",
			"event", "ingestion.candles.persist.failed",
			"operation", "ingestion.persist.candles",
			"source", configuration.SourceName,
			"reason", "configuration_invalid",
			"error", err,
		)
		return err
	}
	metadata := configurationJSON.Candle
	if metadata == nil || metadata.PairSymbol == "" || metadata.Timeframe == "" || metadata.Provider == "" {
		runner.logger.ErrorContext(ctx, "Candle configuration invalid",
			"event", "ingestion.candles.persist.failed",
			"operation", "ingestion.persist.candles",
			"source", configuration.SourceName,
			"reason", "configuration_invalid",
		)
		return errors.New("invalid candle configuration")
	}
	pairID, ok := pairIDs[metadata.PairSymbol]
	if !ok {
		runner.logger.ErrorContext(ctx, "Candle pair unknown",
			"event", "ingestion.candles.persist.failed",
			"operation", "ingestion.persist.candles",
			"source", configuration.SourceName,
			"reason", "pair_unknown",
			"pair_symbol", metadata.PairSymbol,
		)
		return errors.New("unknown candle pair")
	}
	batch, err := normalization.Candles(metadata.Provider, result.Body)
	if err != nil {
		runner.logger.ErrorContext(ctx, "Candle payload unparsable",
			"event", "ingestion.candles.persist.failed",
			"operation", "ingestion.persist.candles",
			"source", configuration.SourceName,
			"reason", "parse_failed",
			"pair_symbol", metadata.PairSymbol,
			"error", err,
		)
		return err
	}
	entries := make([]marketmodels.PersistCandle, 0, len(batch.Candles))
	for _, candle := range batch.Candles {
		id, err := ids.New()
		if err != nil {
			runner.logger.ErrorContext(ctx, "Candle id generation failed",
				"event", "ingestion.candles.persist.failed",
				"operation", "ingestion.persist.candles",
				"source", configuration.SourceName,
				"reason", "id_failed",
				"error", err,
			)
			return err
		}
		entries = append(entries, marketmodels.PersistCandle{
			ID:           id,
			SourceID:     configuration.SourceID,
			EntityPairID: pairID,
			Timeframe:    metadata.Timeframe,
			Timestamp:    candle.Timestamp,
			Open:         candle.Open,
			High:         candle.High,
			Low:          candle.Low,
			Close:        candle.Close,
		})
	}
	upserted, err := writers.Candles(ctx, entries)
	if err != nil {
		runner.logger.ErrorContext(ctx, "Candle store failed",
			"event", "ingestion.candles.persist.failed",
			"operation", "ingestion.persist.candles",
			"source", configuration.SourceName,
			"reason", "store_failed",
			"pair_symbol", metadata.PairSymbol,
			"error", err,
		)
		return err
	}
	writers.afterCommit(func(ctx context.Context) {
		runner.logger.InfoContext(ctx, "Candles persisted",
			"event", "ingestion.candles.persisted",
			"operation", "ingestion.persist.candles",
			"source", configuration.SourceName,
			"pair_symbol", metadata.PairSymbol,
			"timeframe", metadata.Timeframe,
			"provider", metadata.Provider,
			"candles", upserted,
			"malformed", batch.Malformed,
			"attempts", result.Attempts,
			"status_code", result.StatusCode,
			"duration_ms", runner.now().Sub(started).Milliseconds(),
		)
	})
	return nil
}

var (
	allowedCalendarCountries = map[string]bool{
		"US": true, "EU": true, "GB": true, "JP": true, "CN": true,
		"CA": true, "AU": true, "CH": true, "NZ": true,
	}

	// US is the fallback only after the provider country and the classified
	// indicator's home country both say nothing.
	defaultCalendarCountry  = "US"
	defaultCalendarCurrency = "USD"

	calendarCurrencyForCountry = map[string]string{
		"US": "USD", "EU": "EUR", "GB": "GBP", "JP": "JPY", "CN": "CNY",
		"CA": "CAD", "AU": "AUD", "CH": "CHF", "NZ": "NZD",
	}
)

// storeCalendar parses a calendar payload, classifies each indicator row,
// and stores it. Rows the vocabulary cannot name are skipped and counted;
// non-calendar rows only reach the news pipeline when they carry their own
// URL. A missing vocabulary therefore stores nothing rather than guessing.
func (runner *Runner) storeCalendar(
	ctx context.Context,
	configuration models.SourceConfigurationWithSource,
	dictionary *mapping.Dictionary,
	result Result,
	started time.Time,
	writers RunWriters,
) error {
	events, news, calendarStats := normalization.CalendarEvents(result.Body)

	entries := make([]calendarmodels.PersistEntry, 0, len(events))
	unclassified := 0
	foreign := 0
	unmappedNames := make([]string, 0, mappingLogTitleLimit)
	for _, event := range events {
		if event.CountryCode != "" && !allowedCalendarCountries[event.CountryCode] {
			foreign++
			continue
		}
		if dictionary == nil {
			unclassified++
			continue
		}
		match, ok := dictionary.ClassifyIndicator(event.Name)
		if !ok {
			unclassified++
			if len(unmappedNames) < mappingLogTitleLimit {
				unmappedNames = append(unmappedNames, event.Name)
			}
			continue
		}
		countryCode := event.CountryCode
		currency := event.Currency
		// A provider row without a country inherits the indicator's home
		// country, so "China CPI" never stores as US.
		if countryCode == "" {
			if code, known := dictionary.CountryForEntity(match.EntityID); known {
				countryCode = code
			}
		}
		if currency == "" && countryCode != "" {
			currency = calendarCurrencyForCountry[countryCode]
		}
		if countryCode == "" {
			countryCode = defaultCalendarCountry
		}
		if currency == "" {
			currency = defaultCalendarCurrency
		}
		if !allowedCalendarCountries[countryCode] {
			foreign++
			continue
		}
		entityID := match.EntityID
		if countryID, known := dictionary.EntityForCountry(countryCode); known {
			entityID = countryID
		} else if currencyID, known := dictionary.EntityForCurrency(currency); known {
			entityID = currencyID
		}
		entry := calendarmodels.PersistEntry{
			SourceID:    configuration.SourceID,
			IndicatorID: match.IndicatorID,
			EntityID:    entityID,
			Name:        event.Name,
			ScheduledAt: event.ScheduledAt,
			Previous:    event.Previous,
			Consensus:   event.Consensus,
			Actual:      event.Actual,
			CountryCode: countryCode,
			Currency:    currency,
			Importance:  event.Importance,
		}
		if event.Actual != nil {
			// The scheduled time is when the release happened; first-seen time is not.
			released := event.ScheduledAt
			entry.ReleasedAt = &released
		}
		entries = append(entries, entry)
	}

	newsCandidates, articleStats := normalization.Articles(normalization.Input{
		SourceID:   configuration.SourceID,
		SourceType: configuration.SourceType,
		ConfigType: configuration.Type,
		Items:      news,
		BaseURL:    result.BaseURL,
	})
	runner.logger.InfoContext(ctx, "Fetch succeeded",
		"event", "ingestion.fetch.succeeded",
		"operation", "ingestion.fetch",
		"source", configuration.SourceName,
		"configuration_type", configuration.Type,
		"items", calendarStats.Rows,
		"bytes", len(result.Body),
		"attempts", result.Attempts,
		"status_code", result.StatusCode,
		"duration_ms", runner.now().Sub(started).Milliseconds(),
		"candidates", len(entries)+articleStats.Candidates,
		"duplicates", articleStats.Duplicates,
		"invalid", calendarStats.Malformed+articleStats.Invalid,
		"skipped", unclassified+calendarStats.NewsSkipped,
		"foreign", foreign,
	)

	if err := runner.storeEvents(ctx, configuration, entries, unclassified, unmappedNames, writers); err != nil {
		return err
	}
	return runner.storeCandidates(ctx, configuration, dictionary, newsCandidates, writers)
}

// storeEvents persists one calendar pass. Skipped rows are logged with
// the pass so an unknown indicator name stays visible instead of silently
// disappearing.
func (runner *Runner) storeEvents(
	ctx context.Context,
	configuration models.SourceConfigurationWithSource,
	entries []calendarmodels.PersistEntry,
	unclassified int,
	unmappedNames []string,
	writers RunWriters,
) error {
	stats, err := writers.Events(ctx, entries)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		runner.logger.ErrorContext(ctx, "Failed to store calendar events",
			"event", "ingestion.calendar.persist.failed",
			"operation", "ingestion.calendar.persist",
			"source", configuration.SourceName,
			"configuration_type", configuration.Type,
			"error", err,
		)
		return err
	}
	writers.afterCommit(func(ctx context.Context) {
		runner.logger.InfoContext(ctx, "Calendar events stored",
			"event", "ingestion.calendar.persisted",
			"operation", "ingestion.calendar.persist",
			"source", configuration.SourceName,
			"configuration_type", configuration.Type,
			"stored", stats.Stored,
			"links_added", stats.LinksAdded,
			"unclassified", unclassified,
			"unmapped_names", unmappedNames,
		)
	})
	return nil
}

// storeCandidates maps one fetch's candidates when a dictionary is
// available, then always persists them: an article is a canonical source
// record, so a vocabulary outage must not drop what was fetched.
func (runner *Runner) storeCandidates(
	ctx context.Context,
	configuration models.SourceConfigurationWithSource,
	dictionary *mapping.Dictionary,
	candidates []normalization.Candidate,
	writers RunWriters,
) error {
	if len(candidates) == 0 {
		return nil
	}

	entries := make([]articlemodels.PersistEntry, 0, len(candidates))
	now := runner.now()
	cutoff := now.AddDate(0, 0, -runner.articleDays)
	var expired, future int
	var outcomes []mapping.Outcome
	var unmappedTitles []string
	if dictionary != nil {
		outcomes = make([]mapping.Outcome, 0, len(candidates))
		unmappedTitles = make([]string, 0, mappingLogTitleLimit)
	}
	for _, candidate := range candidates {
		if candidate.PublishedAt.After(now) {
			future++
			continue
		}
		if !candidate.PublishedAt.IsZero() && candidate.PublishedAt.Before(cutoff) {
			expired++
			continue
		}
		entry := articlemodels.PersistEntry{
			SourceID: candidate.SourceID,
			Title:    candidate.Title,
			Content:  candidate.Content,
			URL:      candidate.URL,
			ImageURL: candidate.ImageURL,
		}
		if !candidate.PublishedAt.IsZero() {
			published := candidate.PublishedAt
			entry.PublishedAt = &published
		}
		if dictionary != nil {
			outcome := dictionary.Map(candidate.Title, candidate.Content)
			outcomes = append(outcomes, outcome)
			entry.FallbackIDs = outcome.FallbackIDs
			if outcome.Mapped() {
				entry.EntityIDs = outcome.EntityIDs
			} else {
				entry.QueueUnmapped = true
				if len(unmappedTitles) < mappingLogTitleLimit {
					unmappedTitles = append(unmappedTitles, candidate.Title)
				}
			}
		}
		entries = append(entries, entry)
	}
	if future > 0 {
		runner.logger.InfoContext(ctx, "Future articles skipped", "event", "ingestion.articles.future_skipped", "source", configuration.SourceName, "count", future)
	}
	if expired > 0 {
		runner.logger.InfoContext(ctx, "Expired articles skipped",
			"event", "ingestion.articles.expired_skipped",
			"source", configuration.SourceName,
			"count", expired,
		)
	}
	if len(entries) == 0 {
		return nil
	}

	if dictionary != nil {
		summary := mapping.Summarize(outcomes)
		runner.logger.InfoContext(ctx, "Mapping completed",
			"event", "ingestion.mapping.completed",
			"operation", "ingestion.mapping",
			"source", configuration.SourceName,
			"configuration_type", configuration.Type,
			"candidates", len(candidates),
			"mapped", summary.Mapped,
			"unmapped", summary.Unmapped,
			"entity_codes", summary.EntityCodes,
			"affected_pairs", summary.PairSymbols,
			"unmapped_titles", unmappedTitles,
		)
	}

	stats, err := writers.Articles(ctx, entries)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		runner.logger.ErrorContext(ctx, "Failed to store articles",
			"event", "ingestion.articles.persist.failed",
			"operation", "ingestion.articles.persist",
			"source", configuration.SourceName,
			"configuration_type", configuration.Type,
			"error", err,
		)
		return err
	}
	writers.afterCommit(func(ctx context.Context) {
		runner.logger.InfoContext(ctx, "Articles stored",
			"event", "ingestion.articles.persisted",
			"operation", "ingestion.articles.persist",
			"source", configuration.SourceName,
			"configuration_type", configuration.Type,
			"stored", len(entries),
			"unmapped_queued", stats.UnmappedQueued,
			"resolved", stats.Resolved,
		)
		if runner.notifier != nil {
			runner.notifyFeed(ctx, configuration)
		}
	})
	return nil
}

func (runner *Runner) notifyFeed(ctx context.Context, configuration models.SourceConfigurationWithSource) {
	if err := runner.notifier.NotifyFeedChanged(ctx); err != nil {
		runner.logger.WarnContext(ctx, "Failed to publish feed signal",
			"event", "ingestion.feed.signal.failed",
			"operation", "ingestion.feed.signal",
			"source", configuration.SourceName,
			"error", err,
		)
	}
}
