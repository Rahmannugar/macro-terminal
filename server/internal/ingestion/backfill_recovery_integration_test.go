//go:build integration

package ingestion

import (
	"errors"
	"strconv"
	"testing"
	"time"

	entityrepositories "github.com/Rahmannugar/macro-terminal/server/internal/entities/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database/testdb"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	marketmodels "github.com/Rahmannugar/macro-terminal/server/internal/market/models"
	marketrepositories "github.com/Rahmannugar/macro-terminal/server/internal/market/repositories"
	"github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
	sourcerepositories "github.com/Rahmannugar/macro-terminal/server/internal/sources/repositories"
	"github.com/google/uuid"
)

func TestBackfillWindowRecovery(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	baseID, quoteID, pairID := uuid.New(), uuid.New(), uuid.New()
	exec("INSERT INTO entities (id, code, name, type) VALUES ($1, 'BACKBASE', 'Backfill Base', 'currency'), ($2, 'BACKQUOTE', 'Backfill Quote', 'currency')", baseID, quoteID)
	exec("INSERT INTO entity_pairs (id, base_entity_id, quote_entity_id, symbol) VALUES ($1, $2, $3, 'BTC/USDT')", pairID, baseID, quoteID)

	sources := sourcerepositories.NewSourceRepository(pool)
	config := binanceConfiguration(uuid.New())
	config.SourceName = "Backfill Recovery Test"
	if _, err := sources.UpsertSource(ctx, models.Source{ID: config.SourceID, Name: config.SourceName, Type: config.SourceType}); err != nil {
		t.Fatal(err)
	}
	if _, err := sources.CreateSourceConfiguration(ctx, config.SourceConfiguration); err != nil {
		t.Fatal(err)
	}
	repository := marketrepositories.NewCandleRepository(pool)
	const timeout = 2 * time.Minute
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	from := now.Add(-time.Hour)
	window := marketmodels.TimeWindow{From: from, To: from.Add(4 * time.Minute)}
	exec(`
		INSERT INTO market_candles (id, source_id, entity_pair_id, timeframe, timestamp, open, high, low, close)
		SELECT gen_random_uuid(), $1, $2, '1min', bar_time, 1, 1, 1, 1
		FROM generate_series($3::timestamptz, $4::timestamptz, '1 minute') AS bar_time`,
		config.SourceID, pairID, now.AddDate(0, 0, -1), now.Add(-time.Minute))
	hideCandles := func() {
		t.Helper()
		exec("DELETE FROM market_candles WHERE entity_pair_id = $1 AND timestamp > $2 AND timestamp < $3", pairID, window.From, window.To)
	}
	tick := func() {
		t.Helper()
		exec("UPDATE market_backfill_claims SET lease_until = clock_timestamp() - interval '20 seconds' WHERE configuration_id = $1", config.ID)
	}
	newClaim := func() marketmodels.BackfillClaim {
		return marketmodels.BackfillClaim{ConfigurationID: config.ID, EntityPairID: pairID, Timeframe: "1min", Window: window, AttemptID: uuid.New()}
	}
	claim := func(attempt marketmodels.BackfillClaim, want bool) {
		t.Helper()
		if claimed, err := repository.ClaimBackfillWindow(ctx, attempt, timeout); err != nil || claimed != want {
			t.Fatalf("claimed = %v, want %v, error = %v", claimed, want, err)
		}
	}
	recover := func(attempt marketmodels.BackfillClaim, want bool) {
		t.Helper()
		got, claimed, err := repository.RecoverBackfillWindow(ctx, attempt, timeout)
		if err != nil || claimed != want {
			t.Fatalf("recovered = %v, want %v, error = %v", claimed, want, err)
		}
		if claimed && (!got.From.Equal(window.From) || !got.To.Equal(window.To)) {
			t.Fatalf("recovered window = %+v, want %+v", got, window)
		}
	}
	candle := func(at time.Time) marketmodels.PersistCandle {
		return marketmodels.PersistCandle{ID: uuid.New(), SourceID: config.SourceID, EntityPairID: pairID, Timeframe: "1min", Timestamp: at, Open: 2, High: 2, Low: 2, Close: 2}
	}
	fetcher := &fakeWindowFetcher{bodies: [][]byte{[]byte("[]")}}
	run := func() {
		t.Helper()
		job := NewBackfillJob(sources, entityrepositories.NewEntityRepository(pool), repository, fetcher, 2, 1, timeout, discardLogger())
		job.now = func() time.Time { return now }
		job.backfill(ctx)
	}
	assertClaims := func(want int) {
		t.Helper()
		var count int
		err := pool.QueryRow(ctx, "SELECT count(*) FROM market_backfill_claims WHERE configuration_id = $1", config.ID).Scan(&count)
		if err != nil || count != want {
			t.Fatalf("claims = %d, want %d, error = %v", count, want, err)
		}
	}

	hideCandles()
	old := newClaim()
	claim(old, true)
	claim(newClaim(), false)
	if err := repository.RenewBackfillWindow(ctx, old); err != nil {
		t.Fatalf("renew current claim: %v", err)
	}
	exec("UPDATE market_backfill_claims SET lease_until = clock_timestamp() - interval '1 second' WHERE configuration_id = $1", config.ID)
	recover(newClaim(), false)
	tick()
	replacement := newClaim()
	recover(replacement, true)
	if err := repository.RenewBackfillWindow(ctx, old); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("renew superseded claim: %v", err)
	}

	if _, err := repository.CompleteBackfillWindow(ctx, old, []marketmodels.PersistCandle{candle(from.Add(time.Minute))}, nil); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("superseded candle write: %v", err)
	}
	if _, err := repository.CompleteBackfillWindow(ctx, old, nil, &window); !errors.Is(err, joblease.ErrLost) {
		t.Fatalf("superseded empty check: %v", err)
	}
	var staleWrites int
	err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM market_candles WHERE entity_pair_id = $1 AND timestamp = $2)
		     + (SELECT count(*) FROM market_backfill_checks WHERE entity_pair_id = $1)`,
		pairID, from.Add(time.Minute)).Scan(&staleWrites)
	if err != nil || staleWrites != 0 {
		t.Fatalf("superseded writes = %d, error = %v", staleWrites, err)
	}
	if _, err := repository.UpsertCandles(ctx, []marketmodels.PersistCandle{
		candle(from.Add(time.Minute)), candle(from.Add(2 * time.Minute)), candle(from.Add(3 * time.Minute)),
	}); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE market_backfill_claims SET execution_deadline = clock_timestamp() - interval '1 second' WHERE configuration_id = $1", config.ID)
	recover(newClaim(), false)
	exec("UPDATE market_backfill_claims SET execution_deadline = clock_timestamp() - interval '20 seconds' WHERE configuration_id = $1", config.ID)
	run()
	if fetcher.fetchCount() != 0 {
		t.Fatal("recovery refetched candles that already existed")
	}
	assertClaims(0)

	hideCandles()
	claim(newClaim(), true)
	tick()
	run()
	if fetcher.fetchCount() != 1 {
		t.Fatalf("provider calls = %d, want one", fetcher.fetchCount())
	}
	expected := strconv.FormatInt(window.From.UnixMilli(), 10)
	if got := fetcher.requestURL(t, 0).Query().Get("startTime"); got != expected {
		t.Fatalf("replayed window start = %s, want %s", got, expected)
	}
	expected = strconv.FormatInt(window.To.UnixMilli(), 10)
	if got := fetcher.requestURL(t, 0).Query().Get("endTime"); got != expected {
		t.Fatalf("replayed window end = %s, want %s", got, expected)
	}
	assertClaims(0)
	checks, err := repository.BackfillChecks(ctx, pairID, "1min", window.From, window.To)
	if err != nil || len(checks) != 1 || !checks[0].From.Equal(window.From) || !checks[0].To.Equal(window.To) {
		t.Fatalf("recorded checks = %+v, error = %v", checks, err)
	}

	run()
	if fetcher.fetchCount() != 1 {
		t.Fatal("restart refetched a window the provider already marked empty")
	}

	exec("DELETE FROM market_backfill_checks WHERE entity_pair_id = $1", pairID)
	write := newClaim()
	claim(write, true)
	written, err := repository.CompleteBackfillWindow(ctx, write, []marketmodels.PersistCandle{
		candle(from.Add(time.Minute)), candle(from.Add(2 * time.Minute)), candle(from.Add(3 * time.Minute)),
	}, nil)
	if err != nil || written != 3 {
		t.Fatalf("completed candle writes = %d, error = %v", written, err)
	}
	assertClaims(0)
	run()
	if fetcher.fetchCount() != 1 {
		t.Fatal("restart refetched a window with all expected candles")
	}
}
