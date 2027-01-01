package vector

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	aisvc "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/services/ai_service"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Use synthetic inputs on an explicitly selected private endpoint. No vectors are stored.
func BenchmarkEmbeddingBatches(b *testing.B) {
	addr := os.Getenv("BGE_BENCH_ADDR")
	if addr == "" {
		b.Skip("set BGE_BENCH_ADDR")
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := conn.Close(); err != nil {
			b.Error(err)
		}
	})
	model := bge{client: aisvc.NewAIServiceClient(conn)}
	for _, c := range []struct{ parallel, size int }{{1, 10}, {2, 10}, {4, 10}, {6, 10}, {4, 20}} {
		b.Run(fmt.Sprintf("parallel%d/size%d", c.parallel, c.size), func(b *testing.B) {
			inputs := make([]string, c.size)
			for i := range inputs {
				inputs[i] = fmt.Sprintf("Sample %d %s", i, strings.Repeat("Bank policy and bond yields changed following the economic report. ", 42))
			}
			b.ResetTimer()
			for range b.N {
				group, ctx := errgroup.WithContext(b.Context())
				for range c.parallel {
					group.Go(func() error {
						request, cancel := context.WithTimeout(ctx, 2*time.Minute)
						defer cancel()
						_, err := model.EmbedBatch(request, inputs)
						return err
					})
				}
				if err := group.Wait(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.N*c.size*c.parallel)/b.Elapsed().Minutes(), "articles/min")
		})
	}
}
