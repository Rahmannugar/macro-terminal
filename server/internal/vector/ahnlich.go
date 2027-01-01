package vector

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/circuitbreaker"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/algorithm/algorithms"
	dbquery "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/db/query"
	dbserver "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/db/server"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/keyval"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/metadata"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/predicates"
	aisvc "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/services/ai_service"
	dbsvc "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/services/db_service"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

var ErrNotIndexed = errors.New("article has no stored vector")
var ErrSuperseded = errors.New("article has a vector from a newer attempt")

const (
	articleStore        = "articles_bge_base_en_v15"
	articleIDKey        = "article_id"
	publishedAtKey      = "published_at"
	indexVersionKey     = "index_version"
	inputFingerprintKey = "input_fingerprint"
	indexVersionFormat  = "2006-01-02T15:04:05.000000000Z"
	articleDimensions   = 768
	requestWindow       = 60 * time.Second
	// Bound vector payloads to the supported search window and its lookahead.
	maxSearchNeighbors = 201
	// Leave room for special tokens even if every input byte is a token.
	maxEmbedChars = 500
)

var articlePredicates = []string{articleIDKey, publishedAtKey, indexVersionKey}

type ahnlichStore struct {
	conn     *grpc.ClientConn
	client   dbsvc.DBServiceClient
	embedder embedder
}

func NewClient(addr, aiAddr string, circuit circuitbreaker.Controller) (Client, error) {
	dial := func(target string) (*grpc.ClientConn, error) {
		return grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithUnaryInterceptor(circuitInterceptor(circuit, "ahnlich:"+target)))
	}
	conn, err := dial(addr)
	if err != nil {
		return nil, fmt.Errorf("create Ahnlich DB client: %w", err)
	}
	inference, err := dial(aiAddr)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("create Ahnlich AI client: %w", err)
	}
	return &ahnlichStore{conn: conn, client: dbsvc.NewDBServiceClient(conn), embedder: bge{client: aisvc.NewAIServiceClient(inference)}}, nil
}

func (store *ahnlichStore) StoreArticle(ctx context.Context, article Article) error {
	remaining, _, err := store.StoreArticles(ctx, []Article{article})
	if err != nil {
		return err
	}
	if len(remaining) > 0 && remaining[0] != nil {
		return remaining[0]
	}
	return nil
}

func (store *ahnlichStore) StoreArticles(ctx context.Context, articles []Article) ([]error, time.Duration, error) {
	if len(articles) == 0 {
		return nil, 0, nil
	}

	inputs := make([]string, len(articles))
	started := time.Now()
	for index, article := range articles {
		inputs[index] = embedInput(article)
	}
	begin := time.Now()
	vectors, err := store.embedder.EmbedBatch(ctx, inputs)
	embedded := time.Now()
	inference := embedded.Sub(begin)
	telemetry.VectorDuration(ctx, "index_embedding", inference, err)
	if err != nil {
		return nil, inference, err
	}
	chunkCtx, cancel := context.WithTimeout(ctx, requestWindow)
	defer cancel()
	if err = store.ensureStore(chunkCtx, uint32(len(vectors[0]))); err != nil {
		telemetry.VectorDuration(ctx, "index_write", time.Since(embedded), err)
		return nil, inference, err
	}
	errs := store.storeVectors(chunkCtx, articles, vectors, started)
	telemetry.VectorDuration(ctx, "index_write", time.Since(embedded), errors.Join(errs...))
	slog.InfoContext(ctx, "Embedding batch completed", "event", "embedding.batch_completed", "articles", len(articles), "duration_ms", time.Since(started).Milliseconds(),
		"inference_ms", inference.Milliseconds(), "database_ms", time.Since(embedded).Milliseconds())
	return errs, inference, nil
}

func (store *ahnlichStore) HasCurrentVector(ctx context.Context, article Article) (bool, error) {
	existing, err := store.client.GetPred(ctx, &dbquery.GetPred{Store: articleStore, Condition: articleCondition(article.ID)})
	if err != nil {
		// A rebuild or a fresh deployment can start with no store at all.
		if store.articleStoreMissing(ctx) {
			return false, nil
		}
		return false, fmt.Errorf("check existing article vector: %w", err)
	}
	return currentVector(existing.GetEntries(), article), nil
}

func currentVector(entries []*keyval.DbStoreEntry, article Article) bool {
	entry := newestVector(entries)
	return entry != nil && len(entry.GetKey().GetKey()) == articleDimensions && storeValueString(entry.Value, inputFingerprintKey) == articleFingerprint(article)
}

func (store *ahnlichStore) CurrentArticleVectors(ctx context.Context, articles []Article) (map[uuid.UUID]bool, error) {
	current := make(map[uuid.UUID]bool, len(articles))
	for batch := range slices.Chunk(articles, 50) {
		ids := make([]uuid.UUID, len(batch))
		for i, article := range batch {
			ids[i] = article.ID
		}
		result, err := store.client.GetPred(ctx, &dbquery.GetPred{Store: articleStore, Condition: articleIDsCondition(ids)})
		if err != nil {
			if store.articleStoreMissing(ctx) {
				return current, nil
			}
			return nil, fmt.Errorf("check current article vectors: %w", err)
		}
		entries := vectorsByArticle(result.GetEntries())
		for _, article := range batch {
			current[article.ID] = currentVector(entries[article.ID.String()], article)
		}
	}
	return current, nil
}

func (store *ahnlichStore) articleStoreMissing(ctx context.Context) bool {
	stores, err := store.client.ListStores(ctx, &dbquery.ListStores{})
	if err != nil {
		return false
	}
	for _, info := range stores.GetStores() {
		if info.GetName() == articleStore {
			return false
		}
	}
	return true
}

func (store *ahnlichStore) storeVectors(ctx context.Context, articles []Article, vectors [][]float32, started time.Time) []error {
	errs := make([]error, len(articles))
	for offset := 0; offset < len(articles); offset += 50 {
		end := min(offset+50, len(articles))
		if err := store.writeVectorBatch(ctx, articles[offset:end], vectors[offset:end], errs[offset:end], started); err != nil {
			for i := offset; i < end; i++ {
				if errs[i] == nil {
					errs[i] = err
				}
			}
		}
	}
	return errs
}

func (store *ahnlichStore) writeVectorBatch(ctx context.Context, articles []Article, vectors [][]float32, errs []error, started time.Time) error {
	ids := make([]uuid.UUID, len(articles))
	for i, article := range articles {
		ids[i] = article.ID
	}
	existing, err := store.client.GetPred(ctx, &dbquery.GetPred{Store: articleStore, Condition: articleIDsCondition(ids)})
	if err != nil {
		return fmt.Errorf("look up existing article vectors: %w", err)
	}
	entries := vectorsByArticle(existing.GetEntries())
	writes := make([]*keyval.DbStoreEntry, 0, len(articles))
	versions := make([]string, len(articles))
	for i, article := range articles {
		attempt := article.IndexStartedAt
		if attempt.IsZero() {
			attempt = started
		}
		version := attempt.UTC().Format(indexVersionFormat)
		if newest := newestVector(entries[article.ID.String()]); newest != nil && storeValueString(newest.Value, indexVersionKey) > version {
			errs[i] = ErrSuperseded
			continue
		}
		versions[i] = version
		vectors[i] = articleVectorKey(article.ID, vectors[i])
		writes = append(writes, &keyval.DbStoreEntry{
			Key: &keyval.StoreKey{Key: vectors[i]},
			Value: &keyval.StoreValue{Value: map[string]*metadata.MetadataValue{
				articleIDKey:        metadataValue(article.ID.String()),
				publishedAtKey:      metadataValue(formatPublishedAt(article.PublishedAt)),
				indexVersionKey:     metadataValue(version),
				inputFingerprintKey: metadataValue(articleFingerprint(article)),
			}},
		})
	}
	if len(writes) == 0 {
		return nil
	}
	if _, err := store.client.Set(ctx, &dbquery.Set{Store: articleStore, Inputs: writes}); err != nil {
		return fmt.Errorf("store article vectors: %w", err)
	}
	for i, article := range articles {
		if errs[i] == nil {
			errs[i] = store.deleteOlderVectors(ctx, article.ID, versions[i], vectors[i], entries[article.ID.String()])
		}
	}
	return nil
}

// Ahnlich uses the vector itself as a unique key. Keep identical articles
// separate by reserving one low mantissa bit per UUID bit in stored vectors.
func articleVectorKey(id uuid.UUID, embedding []float32) []float32 {
	key := slices.Clone(embedding)
	for i := range min(len(key), len(id)*8) {
		bit := uint32(id[i/8] >> (i % 8) & 1)
		key[i] = math.Float32frombits(math.Float32bits(key[i])&^1 | bit)
	}
	return key
}

func vectorsByArticle(entries []*keyval.DbStoreEntry) map[string][]*keyval.DbStoreEntry {
	byArticle := make(map[string][]*keyval.DbStoreEntry, len(entries))
	for _, entry := range entries {
		id := storeValueString(entry.GetValue(), articleIDKey)
		byArticle[id] = append(byArticle[id], entry)
	}
	return byArticle
}

func (store *ahnlichStore) deleteOlderVectors(ctx context.Context, id uuid.UUID, version string, vector []float32, existing []*keyval.DbStoreEntry) error {
	condition := articleCondition(id)
	for _, entry := range existing {
		previous := storeValueString(entry.GetValue(), indexVersionKey)
		if previous == "" || previous >= version || slices.Equal(entry.GetKey().GetKey(), vector) {
			continue
		}
		// Delete by the observed version so a replacement written after the lookup survives.
		obsolete := &predicates.PredicateCondition{Kind: &predicates.PredicateCondition_And{And: &predicates.AndCondition{
			Left: condition, Right: metadataCondition(indexVersionKey, previous),
		}}}
		if _, err := store.client.DelPred(ctx, &dbquery.DelPred{Store: articleStore, Condition: obsolete}); err != nil {
			return fmt.Errorf("remove superseded article vector: %w", err)
		}
	}
	return nil
}

func newestVector(entries []*keyval.DbStoreEntry) *keyval.DbStoreEntry {
	var newest *keyval.DbStoreEntry
	for _, entry := range entries {
		if entry.GetKey() != nil && (newest == nil || storeValueString(entry.Value, indexVersionKey) > storeValueString(newest.Value, indexVersionKey)) {
			newest = entry
		}
	}
	return newest
}

func articleFingerprint(article Article) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q:%s", embedInput(article), formatPublishedAt(article.PublishedAt)))))
}

// ensureStore creates the store with the embedding dimension on first use; repeat calls are no-ops unless the dimension changed.
func (store *ahnlichStore) ensureStore(ctx context.Context, dimension uint32) error {
	if _, err := store.client.CreateStore(ctx, &dbquery.CreateStore{
		Store:            articleStore,
		Dimension:        dimension,
		CreatePredicates: articlePredicates,
	}); err != nil {
		return fmt.Errorf("ensure article store: %w", err)
	}
	info, err := store.client.GetStore(ctx, &dbquery.GetStore{Store: articleStore})
	if err != nil {
		return fmt.Errorf("read article store info: %w", err)
	}
	if info.Dimension != dimension {
		return fmt.Errorf("article store dimension is %d but embeddings are %d; drop the %q store to rebuild it",
			info.Dimension, dimension, articleStore)
	}
	if _, err := store.client.CreatePredIndex(ctx, &dbquery.CreatePredIndex{
		Store:      articleStore,
		Predicates: articlePredicates,
	}); err != nil {
		return fmt.Errorf("ensure article predicates: %w", err)
	}
	return nil
}

// ExistingArticleVectors checks the stored versions without calling the embedder.
func (store *ahnlichStore) ExistingArticleVectors(ctx context.Context, ids []uuid.UUID) ([]uuid.UUID, error) {
	ctx, cancel := context.WithTimeout(ctx, requestWindow)
	defer cancel()

	var present []uuid.UUID
	for chunk := range slices.Chunk(ids, 50) {
		result, err := store.client.GetPred(ctx, &dbquery.GetPred{
			Store: articleStore, Condition: articleIDsCondition(chunk),
		})
		if err != nil {
			if store.articleStoreMissing(ctx) {
				return nil, nil
			}
			return nil, fmt.Errorf("check article vectors for retention: %w", err)
		}
		found := make(map[string]bool, len(chunk))
		for _, entry := range result.GetEntries() {
			found[entry.GetValue().GetValue()[articleIDKey].GetRawString()] = true
		}
		for _, id := range chunk {
			if found[id.String()] {
				present = append(present, id)
			}
		}
	}
	return present, nil
}

// DeleteArticles removes all stored versions of the selected articles.
func (store *ahnlichStore) DeleteArticles(ctx context.Context, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, requestWindow)
	defer cancel()

	_, err := store.client.DelPred(ctx, &dbquery.DelPred{
		Store: articleStore, Condition: articleIDsCondition(ids),
	})
	if err != nil && !store.articleStoreMissing(ctx) {
		return fmt.Errorf("delete article vectors: %w", err)
	}
	return nil
}

func articleIDsCondition(ids []uuid.UUID) *predicates.PredicateCondition {
	values := make([]*metadata.MetadataValue, 0, len(ids))
	for _, id := range ids {
		values = append(values, metadataValue(id.String()))
	}
	return &predicates.PredicateCondition{
		Kind: &predicates.PredicateCondition_Value{
			Value: &predicates.Predicate{
				Kind: &predicates.Predicate_In{In: &predicates.In{Key: articleIDKey, Values: values}},
			},
		},
	}
}

func (store *ahnlichStore) SearchArticles(ctx context.Context, text string, limit int) ([]uuid.UUID, error) {
	started := time.Now()
	vector, err := store.embedder.Embed(ctx, text)
	telemetry.VectorDuration(ctx, "search_embedding", time.Since(started), err)
	if err != nil {
		return nil, fmt.Errorf("embed search query: %w", err)
	}
	started = time.Now()
	entries, err := store.closest(ctx, vector, limit)
	telemetry.VectorDuration(ctx, "search_lookup", time.Since(started), err)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(entries))
	seen := make(map[uuid.UUID]bool, len(entries))
	versions := newestHitVersions(entries)
	for _, entry := range entries {
		id, ok := currentHitID(entry, versions)
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

func (store *ahnlichStore) FindSimilarArticles(ctx context.Context, article Article, limit int) ([]Neighbor, error) {
	ctx, span := otel.Tracer("github.com/Rahmannugar/macro-terminal/server/internal/vector").Start(ctx, "vector.article.related")
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, requestWindow)
	defer cancel()
	existing, err := store.client.GetPred(ctx, &dbquery.GetPred{Store: articleStore, Condition: articleCondition(article.ID)})
	if err != nil {
		span.SetStatus(codes.Error, "vector_lookup_failed")
		span.RecordError(err)
		return nil, fmt.Errorf("load stored article vector: %w", err)
	}
	vector := newestVector(existing.GetEntries())
	if vector == nil {
		span.SetAttributes(attribute.String("vector.outcome", "not_indexed"))
		return nil, ErrNotIndexed
	}
	span.SetAttributes(attribute.String("vector.source", "stored"))
	entries, err := store.closest(ctx, vector.Key.Key, limit+1)
	if err != nil {
		span.SetStatus(codes.Error, "vector_search_failed")
		span.RecordError(err)
		return nil, err
	}
	span.SetAttributes(attribute.String("vector.outcome", "success"))
	neighbors := make([]Neighbor, 0, len(entries))
	seen := map[uuid.UUID]bool{article.ID: true}
	versions := newestHitVersions(entries)
	for _, entry := range entries {
		id, ok := currentHitID(entry, versions)
		if !ok || entry.Similarity == nil {
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		neighbors = append(neighbors, Neighbor{
			ID:          id,
			PublishedAt: parsePublishedAt(storeValueString(entry.Value, publishedAtKey)),
			Score:       entry.Similarity.Value,
		})
		if len(neighbors) >= limit {
			break
		}
	}
	return neighbors, nil
}

func newestHitVersions(entries []*dbserver.GetSimNEntry) map[string]string {
	versions := make(map[string]string, len(entries))
	for _, entry := range entries {
		id := storeValueString(entry.GetValue(), articleIDKey)
		version := storeValueString(entry.GetValue(), indexVersionKey)
		if version > versions[id] {
			versions[id] = version
		}
	}
	return versions
}

func currentHitID(entry *dbserver.GetSimNEntry, versions map[string]string) (uuid.UUID, bool) {
	key := storeValueString(entry.GetValue(), articleIDKey)
	id, err := uuid.Parse(key)
	return id, err == nil && versions[key] == storeValueString(entry.GetValue(), indexVersionKey)
}

// closest asks the index for the nearest entries; cosine keeps scores on the higher-is-closer scale callers threshold against.
func (store *ahnlichStore) closest(ctx context.Context, vector []float32, limit int) ([]*dbserver.GetSimNEntry, error) {
	if limit < 1 {
		return nil, nil
	}
	if limit > maxSearchNeighbors {
		return nil, fmt.Errorf("vector search limit %d exceeds maximum %d", limit, maxSearchNeighbors)
	}
	ctx, cancel := context.WithTimeout(ctx, requestWindow)
	defer cancel()

	response, err := store.client.GetSimN(ctx, &dbquery.GetSimN{
		Store:       articleStore,
		SearchInput: &keyval.StoreKey{Key: vector},
		Algorithm:   algorithms.Algorithm_CosineSimilarity,
		ClosestN:    uint64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("search article vectors: %w", err)
	}
	return response.Entries, nil
}

func storeValueString(value *keyval.StoreValue, key string) string {
	if value == nil {
		return ""
	}
	item, ok := value.Value[key]
	if !ok || item == nil {
		return ""
	}
	raw, ok := item.Value.(*metadata.MetadataValue_RawString)
	if !ok {
		return ""
	}
	return raw.RawString
}

func articleCondition(articleID uuid.UUID) *predicates.PredicateCondition {
	return metadataCondition(articleIDKey, articleID.String())
}

func metadataCondition(key string, value string) *predicates.PredicateCondition {
	return &predicates.PredicateCondition{
		Kind: &predicates.PredicateCondition_Value{
			Value: &predicates.Predicate{
				Kind: &predicates.Predicate_Equals{
					Equals: &predicates.Equals{
						Key:   key,
						Value: metadataValue(value),
					},
				},
			},
		},
	}
}

func embedInput(article Article) string {
	if article.Content == "" {
		return truncateBytes(article.Title, maxEmbedChars)
	}
	body := article.Title + "\n\n" + article.Content
	return truncateBytes(body, maxEmbedChars)
}

func truncateBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func formatPublishedAt(publishedAt time.Time) string {
	if publishedAt.IsZero() {
		return ""
	}
	return publishedAt.UTC().Format(time.RFC3339)
}

func parsePublishedAt(value string) *time.Time {
	if value == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil
	}
	return &parsed
}

func metadataValue(value string) *metadata.MetadataValue {
	return &metadata.MetadataValue{Value: &metadata.MetadataValue_RawString{RawString: value}}
}
