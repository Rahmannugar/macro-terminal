package vector

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/ai/models"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/ai/preprocess"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/ai/query"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/keyval"
	aisvc "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/services/ai_service"
)

type embedder interface {
	Embed(context.Context, string) ([]float32, error)
	EmbedBatch(context.Context, []string) ([][]float32, error)
}

type bge struct{ client aisvc.AIServiceClient }

func (e bge) Embed(ctx context.Context, text string) ([]float32, error) {
	values, err := e.EmbedBatch(ctx, []string{"Represent this sentence for searching relevant passages: " + text})
	if err != nil {
		return nil, err
	}
	return values[0], nil
}

func (e bge) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	inputs := make([]*keyval.StoreInput, len(texts))
	for i, text := range texts {
		if strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("empty embedding input at %d", i)
		}
		inputs[i] = &keyval.StoreInput{Value: &keyval.StoreInput_RawString{RawString: truncateBytes(text, maxEmbedChars)}}
	}
	response, err := e.client.ConvertStoreInputToEmbeddings(ctx, &query.ConvertStoreInputToEmbeddings{
		Model: models.AIModel_BGE_BASE_EN_V15, PreprocessAction: preprocess.PreprocessAction_ModelPreprocessing.Enum(), StoreInputs: inputs,
	})
	if err != nil {
		return nil, fmt.Errorf("generate Ahnlich AI embedding: %w", err)
	}
	if len(response.GetValues()) != len(inputs) {
		return nil, fmt.Errorf("expected %d BGE results, received %d", len(inputs), len(response.GetValues()))
	}
	vectors := make([][]float32, len(inputs))
	for i, result := range response.Values {
		vector := result.GetSingle().GetEmbedding().GetKey()
		if result.GetInput().GetRawString() != inputs[i].GetRawString() || len(vector) != articleDimensions {
			return nil, fmt.Errorf("invalid BGE response at %d", i)
		}
		for _, value := range vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return nil, fmt.Errorf("invalid BGE value at %d", i)
			}
		}
		vectors[i] = vector
	}
	return vectors, nil
}
