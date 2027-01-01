//go:build integration

package main

import (
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/database/testdb"
	"log/slog"
	"testing"
)

func TestQueueSnapshotSeparatesDelayedFromWaiting(t *testing.T) {
	pool := testdb.OpenMigratedDatabase(t)
	ctx := t.Context()
	_, err := pool.Exec(ctx, `INSERT INTO outbox(id,type,payload,status,available_at,deferred)
 SELECT gen_random_uuid(),'article_content','{}',state,now()+delay,pause FROM
 (VALUES ('pending',interval '-1 minute',false),('pending',interval '1 minute',true),
 ('pending',interval '1 minute',false),('failed',interval '0',false),('processing',interval '0',false)) v(state,delay,pause)`)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, queueSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var stage string
		var queued, processing, deferred, retrying, failed int
		var wait, age float64
		if err := rows.Scan(&stage, &queued, &processing, &deferred, &retrying, &failed, &wait, &age); err != nil {
			t.Fatal(err)
		}
		seen[stage] = true
		if stage == "hydration" && (queued != 1 || processing != 1 || deferred != 1 || retrying != 1 || failed != 1 || wait < 60) {
			t.Fatal("incorrect hydration snapshot")
		}
	}
	if rows.Err() != nil || len(seen) != 4 || !seen["hydration"] {
		t.Fatalf("stages=%v error=%v", seen, rows.Err())
	}
	if err := sampleQueues(ctx, pool, slog.Default(), nil); err != nil {
		t.Fatal(err)
	}
}
