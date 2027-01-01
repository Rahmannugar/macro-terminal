package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/vector"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type pageClient struct {
	vector.Client
	current map[uuid.UUID]bool
	writes  []int
}

func (client *pageClient) CurrentArticleVectors(context.Context, []vector.Article) (map[uuid.UUID]bool, error) {
	return client.current, nil
}

func (client *pageClient) StoreArticles(_ context.Context, articles []vector.Article) ([]error, time.Duration, error) {
	client.writes = append(client.writes, len(articles))
	client.current[articles[0].ID] = true
	if len(articles) > 1 {
		return []error{nil, status.Error(codes.DeadlineExceeded, "write timed out")}, 0, nil
	}
	return []error{nil}, 0, nil
}

func TestPageRetriesOnlyMissingVectors(t *testing.T) {
	page := []vector.Article{{ID: uuid.New()}, {ID: uuid.New()}, {ID: uuid.New()}}
	client := &pageClient{current: map[uuid.UUID]bool{page[0].ID: true}}
	missing, err := checkPage(t.Context(), client, page, true)
	if err != nil || missing != 2 || len(client.writes) != 0 {
		t.Fatalf("verification = %d, %v, writes %v", missing, err, client.writes)
	}
	indexed, err := checkPage(t.Context(), client, page, false)
	if err != nil || indexed != 2 || len(client.writes) != 2 || client.writes[0] != 2 || client.writes[1] != 1 {
		t.Fatalf("preparation = %d, %v, writes %v", indexed, err, client.writes)
	}
}

func TestPageRetriesWrappedInferenceFailure(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.Unknown} {
		err := fmt.Errorf("generate Ahnlich AI embedding: %w", status.Error(code, "inference failed"))
		if _, retry := retryDelay(err); retry != (code == codes.Unavailable) {
			t.Fatalf("retry for %s = %v", code, retry)
		}
	}
}
