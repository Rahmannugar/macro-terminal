package ingestion

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	marketmodels "github.com/Rahmannugar/macro-terminal/server/internal/market/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

const (
	// backfillTick is how often the job looks for unfilled candle windows.
	backfillTick = 5 * time.Minute
	// backfillWindowsPerConfiguration caps the windows one configuration
	// fetches per pass, so one wide gap cannot starve the other pairs.
	backfillWindowsPerConfiguration = 2
	// backfillPacingSeconds is the minimum spacing between backfill
	// requests to one host, layered on top of the fetcher's spacing.
	backfillPacingSeconds = 1
	// binanceMaxBars is the most klines one Binance request may return.
	binanceMaxBars    = 1000
	biquoteMinuteBars = 300
	biquoteDailyBars  = 500
)

// BackfillCandleStore is the candle storage and gap bookkeeping the
// backfill job needs; the market repository implements it.
type BackfillCandleStore interface {
	ObserveBiquote(context.Context, time.Time, map[uuid.UUID]time.Time, []uuid.UUID) error
	BiquoteFloor(context.Context, marketmodels.BackfillClaim, int32) (time.Time, error)
	ClaimBackfillWindow(context.Context, marketmodels.BackfillClaim, time.Duration) (bool, error)
	RecoverBackfillWindow(context.Context, marketmodels.BackfillClaim, time.Duration) (marketmodels.TimeWindow, bool, error)
	RenewBackfillWindow(context.Context, marketmodels.BackfillClaim) error
	CompleteBackfillWindow(context.Context, marketmodels.BackfillClaim, []marketmodels.PersistCandle, *marketmodels.TimeWindow) (int64, error)
	CandleGaps(
		context.Context,
		uuid.UUID,
		string,
		time.Time,
		time.Time,
		time.Duration,
	) ([]marketmodels.TimeWindow, error)
	BackfillChecks(
		context.Context,
		uuid.UUID,
		string,
		time.Time,
		time.Time,
	) ([]marketmodels.TimeWindow, error)
}

type BackfillJob struct {
	Parallel       int
	configurations ConfigurationSource
	pairs          PairSource
	candles        BackfillCandleStore
	fetcher        SourceFetcher
	dailyDays      int
	minuteDays     int
	timeout        time.Duration
	logger         *slog.Logger
	now            func() time.Time
}

func NewBackfillJob(
	configurations ConfigurationSource,
	pairs PairSource,
	candles BackfillCandleStore,
	fetcher SourceFetcher,
	dailyDays int,
	minuteDays int,
	timeout time.Duration,
	logger *slog.Logger,
) *BackfillJob {
	return &BackfillJob{
		configurations: configurations,
		pairs:          pairs,
		candles:        candles,
		fetcher:        fetcher,
		dailyDays:      dailyDays,
		minuteDays:     minuteDays,
		timeout:        timeout,
		logger:         logger,
		now:            time.Now,
	}
}

// Run blocks until ctx is canceled. The first pass runs immediately so a
// restart resumes the backfill without waiting a full tick.
func (job *BackfillJob) Run(ctx context.Context) error {
	job.backfill(ctx)
	ticker := time.NewTicker(backfillTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			job.backfill(ctx)
		}
	}
}

type backfillStats struct {
	configurations int
	windows        int
	empty          int
	candles        int64
}

func (job *BackfillJob) backfill(ctx context.Context) {
	configurations, err := job.configurations.ListSourceConfigurationsWithSource(ctx)
	if err != nil {
		if ctx.Err() == nil {
			job.logger.ErrorContext(ctx, "Backfill skipped: configurations unavailable",
				"event", "ingestion.backfill.failed",
				"operation", "ingestion.backfill",
				"error", err,
			)
		}
		return
	}
	pairs, err := job.pairs.ListEntityPairs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			job.logger.ErrorContext(ctx, "Backfill skipped: pair index unavailable",
				"event", "ingestion.backfill.failed",
				"operation", "ingestion.backfill",
				"error", err,
			)
		}
		return
	}
	pairIDs := make(map[string]uuid.UUID, len(pairs))
	for _, pair := range pairs {
		pairIDs[pair.Symbol] = pair.ID
	}

	// Keep requests to one provider ordered while independent hosts make progress.
	hosts := map[string][]models.SourceConfigurationWithSource{}
	for _, configuration := range configurations {
		if configuration.SourceType != "candles" {
			continue
		}
		var doc struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(configuration.Config, &doc); err != nil {
			continue
		}
		address, err := url.Parse(doc.URL)
		if err != nil {
			continue
		}
		host := strings.ToLower(address.Hostname())
		hosts[host] = append(hosts[host], configuration)
	}
	var group errgroup.Group
	group.SetLimit(max(1, job.Parallel))
	results := make(chan backfillStats, len(hosts))
	for _, sources := range hosts {
		group.Go(func() error {
			stats := backfillStats{}
			closed := job.observeBiquote(ctx, sources, pairIDs)
			for _, configuration := range sources {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				stats.configurations++
				job.backfillConfiguration(ctx, configuration, pairIDs, closed, &stats)
			}
			results <- stats
			return nil
		})
	}
	if group.Wait() != nil {
		return
	}
	close(results)
	var stats backfillStats
	for r := range results {
		stats.configurations += r.configurations
		stats.windows += r.windows
		stats.empty += r.empty
		stats.candles += r.candles
	}
	if stats.windows > 0 {
		job.logger.InfoContext(ctx, "Backfill cycle finished",
			"event", "ingestion.backfill.cycle",
			"operation", "ingestion.backfill",
			"configurations", stats.configurations,
			"windows", stats.windows,
			"empty_windows", stats.empty,
			"candles", stats.candles,
		)
	}
}

type candleMetadata struct {
	PairSymbol string `json:"pair_symbol"`
	Timeframe  string `json:"timeframe"`
	Provider   string `json:"provider"`
}

func (job *BackfillJob) backfillConfiguration(
	ctx context.Context,
	configuration models.SourceConfigurationWithSource,
	pairIDs map[string]uuid.UUID, closed map[uuid.UUID]time.Time,
	stats *backfillStats,
) {
	var document struct {
		Candle *candleMetadata `json:"candle"`
	}
	if err := json.Unmarshal(configuration.Config, &document); err != nil ||
		document.Candle == nil ||
		document.Candle.PairSymbol == "" ||
		document.Candle.Timeframe == "" ||
		document.Candle.Provider == "" {
		job.logger.ErrorContext(ctx, "Backfill configuration invalid",
			"event", "ingestion.backfill.failed",
			"operation", "ingestion.backfill",
			"source", configuration.SourceName,
			"reason", "configuration_invalid",
		)
		return
	}
	metadata := document.Candle
	pairID, ok := pairIDs[metadata.PairSymbol]
	if !ok {
		job.logger.ErrorContext(ctx, "Backfill pair unknown",
			"event", "ingestion.backfill.failed",
			"operation", "ingestion.backfill",
			"source", configuration.SourceName,
			"reason", "pair_unknown",
			"pair_symbol", metadata.PairSymbol,
		)
		return
	}

	var interval time.Duration
	var days int
	switch metadata.Timeframe {
	case "1min":
		interval = time.Minute
		days = job.minuteDays
	case "1day":
		interval = 24 * time.Hour
		days = job.dailyDays
	default:
		return
	}
	var maxBars int
	switch metadata.Provider {
	case "biquote":
		maxBars = biquoteDailyBars
		if metadata.Timeframe == "1min" {
			maxBars = biquoteMinuteBars
		}
	case "binance":
		maxBars = binanceMaxBars
	default:
		return
	}

	now := job.now().UTC().Truncate(interval)
	horizon := marketmodels.TimeWindow{From: now.AddDate(0, 0, -days), To: now}
	claim := marketmodels.BackfillClaim{
		ConfigurationID: configuration.ID,
		EntityPairID:    pairID,
		Timeframe:       metadata.Timeframe,
		AttemptID:       uuid.New(),
	}
	claim.Provider = metadata.Provider
	claim.Symbol = metadata.PairSymbol
	if metadata.Provider == "biquote" {
		floor, err := job.candles.BiquoteFloor(ctx, claim, int32(maxBars-1))
		if err != nil {
			job.logWindowError(ctx, configuration, claim, "history_start_failed", err)
			return
		}
		claim.Snapshot = floor.IsZero()
		horizon.From = laterTime(horizon.From, floor)
		if last, ok := closed[pairID]; ok {
			horizon.To = earlierTime(horizon.To, last.UTC().Truncate(interval).Add(interval))
		}
	}
	recovered, reclaimed, err := job.candles.RecoverBackfillWindow(ctx, claim, job.timeout)
	if err != nil {
		job.logWindowError(ctx, configuration, claim, "recover_failed", err)
		return
	}
	used := 0
	if reclaimed {
		claim.Window = recovered
		if !job.runWindow(ctx, configuration, metadata, claim, horizon, interval, true, stats) {
			return
		}
		used++
		if claim.Snapshot {
			return
		}
	}
	if !horizon.From.Before(horizon.To) {
		return
	}
	window, due, err := job.uncoveredWindow(ctx, claim, horizon, interval)
	if err != nil {
		job.logWindowError(ctx, configuration, claim, "gap_scan_failed", err)
		return
	}
	if !due {
		return
	}
	// After a long outage, start with the bars still available at the provider.
	if claim.Provider == "biquote" && window.To.Sub(window.From) > time.Duration(maxBars)*interval {
		claim.Snapshot = true
	}
	for ; used < backfillWindowsPerConfiguration && window.From.Before(window.To); used++ {
		if ctx.Err() != nil {
			return
		}
		if used > 0 && sleepContext(ctx, backfillPacingSeconds*time.Second) != nil {
			return
		}
		claim.AttemptID = uuid.New()
		claim.Window = marketmodels.TimeWindow{
			From: window.From,
			To:   earlierTime(window.From.Add(time.Duration(maxBars)*interval), window.To),
		}
		if claim.Snapshot {
			claim.Window = window
		}
		claimed, err := job.candles.ClaimBackfillWindow(ctx, claim, job.timeout)
		if err != nil {
			job.logWindowError(ctx, configuration, claim, "claim_failed", err)
			return
		}
		if !claimed || !job.runWindow(ctx, configuration, metadata, claim, horizon, interval, false, stats) {
			return
		}
		window.From = claim.Window.To
	}
}

func (job *BackfillJob) uncoveredWindow(
	ctx context.Context, claim marketmodels.BackfillClaim, bounds marketmodels.TimeWindow, interval time.Duration,
) (marketmodels.TimeWindow, bool, error) {
	gaps, err := job.candles.CandleGaps(ctx, claim.EntityPairID, claim.Timeframe, bounds.From, bounds.To, interval)
	if err != nil {
		return marketmodels.TimeWindow{}, false, fmt.Errorf("read candle gaps: %w", err)
	}
	if len(gaps) == 0 {
		return marketmodels.TimeWindow{}, false, nil
	}
	checks, err := job.candles.BackfillChecks(ctx, claim.EntityPairID, claim.Timeframe, bounds.From, bounds.To)
	if err != nil {
		return marketmodels.TimeWindow{}, false, fmt.Errorf("read empty window checks: %w", err)
	}
	checks = append(checks, fxClosures(claim, bounds)...)
	window, due := largestUncovered(gaps, checks)
	return window, due, nil
}

// windowedConfiguration rewrites one candle configuration into a provider
// request for a fixed time window: biquote takes from/to in RFC 3339 plus
// a limit, Binance takes startTime/endTime in milliseconds. The original
// configuration ID is kept so the breaker and host spacing state stay
// shared with the live runner.
func windowedConfiguration(
	configuration models.SourceConfigurationWithSource,
	provider string,
	from, to time.Time,
) (models.SourceConfigurationWithSource, error) {
	var document map[string]any
	if err := json.Unmarshal(configuration.Config, &document); err != nil {
		return models.SourceConfigurationWithSource{}, fmt.Errorf("decode configuration: %w", err)
	}
	rawURL, _ := document["url"].(string)
	target, err := url.Parse(rawURL)
	if err != nil || target.Host == "" {
		return models.SourceConfigurationWithSource{}, fmt.Errorf("%w: %s", ErrInvalidURL, rawURL)
	}
	query := target.Query()
	switch provider {
	case "biquote":
		limit := biquoteDailyBars
		if query.Get("interval") == "1m" {
			limit = biquoteMinuteBars
		}
		query.Set("limit", strconv.Itoa(limit))
		if from.IsZero() {
			query.Del("from")
			query.Del("to")
		} else {
			query.Set("from", from.UTC().Format(time.RFC3339))
			query.Set("to", to.UTC().Format(time.RFC3339))
		}
	case "binance":
		query.Del("limit")
		query.Set("startTime", strconv.FormatInt(from.UnixMilli(), 10))
		query.Set("endTime", strconv.FormatInt(to.UnixMilli(), 10))
		query.Set("limit", strconv.Itoa(binanceMaxBars))
	default:
		return models.SourceConfigurationWithSource{}, fmt.Errorf("unsupported backfill provider %q", provider)
	}
	target.RawQuery = query.Encode()

	windowed := map[string]any{
		"url":            target.String(),
		"min_interval_s": backfillPacingSeconds,
		"candle":         document["candle"],
	}
	if bearer, ok := document["bearer_env"]; ok {
		windowed["bearer_env"] = bearer
	}
	if accept, ok := document["accept"]; ok {
		windowed["accept"] = accept
	}
	payload, err := json.Marshal(windowed)
	if err != nil {
		return models.SourceConfigurationWithSource{}, fmt.Errorf("encode windowed configuration: %w", err)
	}
	return models.SourceConfigurationWithSource{
		SourceConfiguration: models.SourceConfiguration{
			ID:       configuration.ID,
			SourceID: configuration.SourceID,
			Type:     configuration.Type,
			Config:   payload,
		},
		SourceName: configuration.SourceName,
		SourceType: configuration.SourceType,
	}, nil
}

// largestUncovered returns the widest stretch of the largest gap that no
// recorded check covers yet.
func largestUncovered(gaps, checks []marketmodels.TimeWindow) (marketmodels.TimeWindow, bool) {
	var best marketmodels.TimeWindow
	found := false
	for _, gap := range gaps {
		segments := []marketmodels.TimeWindow{gap}
		for _, check := range checks {
			segments = subtractCheck(segments, check)
			if len(segments) == 0 {
				break
			}
		}
		for _, segment := range segments {
			if !found || segment.To.Sub(segment.From) > best.To.Sub(best.From) {
				best = segment
				found = true
			}
		}
	}
	return best, found
}

func subtractCheck(
	segments []marketmodels.TimeWindow,
	check marketmodels.TimeWindow,
) []marketmodels.TimeWindow {
	result := make([]marketmodels.TimeWindow, 0, len(segments)+1)
	for _, segment := range segments {
		if !check.To.After(segment.From) || !check.From.Before(segment.To) {
			result = append(result, segment)
			continue
		}
		if check.From.After(segment.From) {
			result = append(result, marketmodels.TimeWindow{From: segment.From, To: check.From})
		}
		if check.To.Before(segment.To) {
			result = append(result, marketmodels.TimeWindow{From: check.To, To: segment.To})
		}
	}
	return result
}

// Use only the interior of the FX weekend. Friday and Sunday edges
// depend on the session and daylight saving. Daily labels can differ.
func fxClosures(claim marketmodels.BackfillClaim, bounds marketmodels.TimeWindow) []marketmodels.TimeWindow {
	if claim.Provider != "biquote" || claim.Timeframe != "1min" {
		return nil
	}
	switch claim.Symbol {
	case "EUR/USD", "GBP/USD", "USD/JPY", "USD/CHF", "USD/CAD", "AUD/USD", "NZD/USD", "EUR/GBP", "EUR/JPY", "EUR/CHF", "GBP/JPY", "AUD/JPY", "AUD/NZD", "CAD/JPY", "NZD/JPY":
	default:
		return nil
	}
	day := bounds.From.UTC().Truncate(24 * time.Hour)
	day = day.AddDate(0, 0, int(time.Saturday-day.Weekday()))
	var closed []marketmodels.TimeWindow
	for ; day.Before(bounds.To); day = day.AddDate(0, 0, 7) {
		closed = append(closed, marketmodels.TimeWindow{From: day, To: day.Add(24 * time.Hour)})
	}
	return closed
}
