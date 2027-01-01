package vector

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	aisvc "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/services/ai_service"
	dbsvc "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/services/db_service"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Opt in with private endpoints. Exercise inference and lookup without writing vectors.
func TestSplitInference(t *testing.T) {
	search, index, db := os.Getenv("BGE_SEARCH_TEST"), os.Getenv("BGE_INDEX_TEST"), os.Getenv("BGE_DB_TEST")
	if search == "" || index == "" || db == "" {
		t.Skip("set all three BGE test addresses")
	}
	dial := func(addr string) *grpc.ClientConn {
		c, e := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
		return c
	}
	s := ahnlichStore{client: dbsvc.NewDBServiceClient(dial(db)), embedder: bge{client: aisvc.NewAIServiceClient(dial(search))}}
	model := bge{client: aisvc.NewAIServiceClient(dial(index))}
	batch := make([]string, 10)
	for i := range batch {
		batch[i] = fmt.Sprintf("Sample %d %s", i, strings.Repeat("Bond yields changed following the economic report. ", 12))
	}
	queries := []string{"rates", "inflation", "yields", "employment", "monetary policy", "oil prices"}
	for n := 0; n <= 4; n++ {
		t.Run(fmt.Sprintf("batches%d", n), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
			defer cancel()
			var group errgroup.Group
			start := time.Now()
			for range n {
				group.Go(func() error { _, err := model.EmbedBatch(ctx, batch); return err })
			}
			finished := make(chan error, 1)
			go func() { finished <- group.Wait() }()
			time.Sleep(300 * time.Millisecond)
			var embed, lookup []int64
			for _, q := range queries {
				a := time.Now()
				v, err := s.embedder.Embed(ctx, q)
				b := time.Now()
				if err != nil {
					t.Fatal(err)
				}
				hits, err := s.closest(ctx, v, 4)
				if err != nil || len(hits) == 0 {
					t.Fatalf("hits %d, err %v", len(hits), err)
				}
				embed = append(embed, b.Sub(a).Milliseconds())
				lookup = append(lookup, time.Since(b).Milliseconds())
				time.Sleep(100 * time.Millisecond)
			}
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
			t.Logf("batches=%d wave=%v embed_ms=%v max=%d lookup_ms=%v", n, time.Since(start).Round(time.Millisecond), embed, slices.Max(embed), lookup)
		})
	}
}
