package ingestion

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	"github.com/google/uuid"
)

func (job *BackfillJob) observeBiquote(ctx context.Context, sources []models.SourceConfigurationWithSource, pairs map[string]uuid.UUID) map[uuid.UUID]time.Time {
	symbols := map[string]uuid.UUID{}
	var request models.SourceConfigurationWithSource
	query := make(url.Values)
	for _, source := range sources {
		var doc struct {
			URL    string
			Candle candleMetadata
		}
		if json.Unmarshal(source.Config, &doc) != nil || doc.Candle.Provider != "biquote" {
			continue
		}
		target, err := url.Parse(doc.URL)
		if err != nil || target.Scheme != "https" || target.Host != "biquote.io" {
			continue
		}
		parts := strings.Split(target.Path, "/")
		id, ok := pairs[doc.Candle.PairSymbol]
		if !ok || len(parts) != 4 || parts[1] != "api" || parts[3] != "ohlc" || parts[2] == "" {
			continue
		}
		symbol := parts[2]
		if _, exists := symbols[symbol]; exists {
			continue
		}
		symbols[symbol] = id
		query.Add("symbols", symbol)
		request = source
	}
	if len(symbols) == 0 {
		return nil
	}
	request.Config, _ = json.Marshal(map[string]any{"url": "https://biquote.io/api/latest?" + query.Encode(), "min_interval_s": backfillPacingSeconds})
	result, err := job.fetcher.Fetch(ctx, request)
	var quotes map[string]struct {
		Symbol, MarketState string
		LastQuoteAt         time.Time
	}
	if err != nil || json.Unmarshal(result.Body, &quotes) != nil || len(quotes) == 0 {
		job.logger.WarnContext(ctx, "Market status unavailable", "event", "ingestion.market_status.failed")
		return nil
	}
	now := job.now().UTC()
	closed := make(map[uuid.UUID]time.Time)
	var open []uuid.UUID
	for symbol, id := range symbols {
		q := quotes[symbol]
		if q.Symbol != symbol {
			continue
		}
		switch q.MarketState {
		case "closed":
			if !q.LastQuoteAt.IsZero() && !q.LastQuoteAt.After(now) {
				closed[id] = q.LastQuoteAt
			}
		case "open":
			open = append(open, id)
		}
	}
	if err := job.candles.ObserveBiquote(ctx, now, closed, open); err != nil {
		job.logger.ErrorContext(ctx, "Market status persistence failed", "event", "ingestion.market_status.failed", "error", err)
	}
	return closed
}
