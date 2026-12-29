package vector

import (
	"context"
	"strings"
	"testing"

	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/ai/models"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/ai/query"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/ai/server"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/keyval"
	aisvc "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/services/ai_service"
	"google.golang.org/grpc"
)

type inferenceStub struct {
	aisvc.AIServiceClient
	request    *query.ConvertStoreInputToEmbeddings
	dimensions int
}

func (s *inferenceStub) ConvertStoreInputToEmbeddings(_ context.Context, request *query.ConvertStoreInputToEmbeddings, _ ...grpc.CallOption) (*server.StoreInputToEmbeddingsList, error) {
	s.request = request
	result := &server.StoreInputToEmbeddingsList{}
	for i, input := range request.StoreInputs {
		vector := make([]float32, s.dimensions)
		vector[0] = float32(i + 1)
		result.Values = append(result.Values, &server.SingleInputToEmbedding{Input: input, Variant: &server.SingleInputToEmbedding_Single{Single: &server.EmbeddingWithMetadata{Embedding: &keyval.StoreKey{Key: vector}}}})
	}
	return result, nil
}

func TestBGEQueryAndArticleContract(t *testing.T) {
	rpc := &inferenceStub{dimensions: 768}
	e := bge{client: rpc}
	vectors, err := e.EmbedBatch(t.Context(), []string{"dollar", "inflation"})
	if err != nil || len(vectors) != 2 || vectors[1][0] != 2 || rpc.request.Model != models.AIModel_BGE_BASE_EN_V15 || rpc.request.StoreInputs[0].GetRawString() != "dollar" {
		t.Fatalf("batch error=%v", err)
	}
	if _, err := e.Embed(t.Context(), "rate decision"); err != nil || !strings.HasSuffix(rpc.request.StoreInputs[0].GetRawString(), "rate decision") || rpc.request.Model != models.AIModel_BGE_BASE_EN_V15 {
		t.Fatalf("search error=%v", err)
	}
	rpc.dimensions = 384
	if _, err := e.Embed(t.Context(), "query"); err == nil {
		t.Fatal("accepted incompatible dimensions")
	}
}
