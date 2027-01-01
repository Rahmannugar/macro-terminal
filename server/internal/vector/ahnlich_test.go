package vector

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	dbquery "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/db/query"
	dbserver "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/db/server"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/keyval"
	"github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/metadata"
	dbsvc "github.com/deven96/ahnlich/sdk/ahnlich-client-go/grpc/services/db_service"
	"github.com/google/uuid"
	"google.golang.org/grpc"
)

type testDB struct {
	dbsvc.DBServiceClient
	existing []*keyval.DbStoreEntry
	searched []float32
	stored   int
	inputs   []*keyval.DbStoreEntry
	setError error
	deleted  []*dbquery.DelPred
}

func (db *testDB) GetPred(context.Context, *dbquery.GetPred, ...grpc.CallOption) (*dbserver.Get, error) {
	return &dbserver.Get{Entries: db.existing}, nil
}
func (db *testDB) GetSimN(_ context.Context, request *dbquery.GetSimN, _ ...grpc.CallOption) (*dbserver.GetSimN, error) {
	db.searched = request.SearchInput.Key
	return &dbserver.GetSimN{}, nil
}
func (*testDB) CreateStore(context.Context, *dbquery.CreateStore, ...grpc.CallOption) (*dbserver.Unit, error) {
	return &dbserver.Unit{}, nil
}
func (*testDB) GetStore(context.Context, *dbquery.GetStore, ...grpc.CallOption) (*dbserver.StoreInfo, error) {
	return &dbserver.StoreInfo{Dimension: 2}, nil
}
func (*testDB) CreatePredIndex(context.Context, *dbquery.CreatePredIndex, ...grpc.CallOption) (*dbserver.CreateIndex, error) {
	return &dbserver.CreateIndex{}, nil
}
func (db *testDB) Set(_ context.Context, request *dbquery.Set, _ ...grpc.CallOption) (*dbserver.Set, error) {
	db.stored++
	db.inputs = request.Inputs
	return &dbserver.Set{}, db.setError
}

func (db *testDB) DelPred(_ context.Context, request *dbquery.DelPred, _ ...grpc.CallOption) (*dbserver.Del, error) {
	db.deleted = append(db.deleted, request)
	return &dbserver.Del{}, nil
}

func TestIndexReconciliationAndVersionGuard(t *testing.T) {
	old := Article{ID: uuid.New(), Content: "old article", IndexStartedAt: time.Unix(100, 0)}
	current := old
	current.Content = "new article"
	current.IndexStartedAt = old.IndexStartedAt.Add(time.Second)
	entry := func(article Article) *keyval.DbStoreEntry {
		return &keyval.DbStoreEntry{
			Key: &keyval.StoreKey{Key: make([]float32, articleDimensions)},
			Value: &keyval.StoreValue{Value: map[string]*metadata.MetadataValue{
				articleIDKey:        metadataValue(article.ID.String()),
				indexVersionKey:     metadataValue(article.IndexStartedAt.UTC().Format(indexVersionFormat)),
				inputFingerprintKey: metadataValue(articleFingerprint(article)),
			}},
		}
	}
	db := &testDB{existing: []*keyval.DbStoreEntry{entry(old), entry(current)}}
	store := &ahnlichStore{client: db}
	missing := Article{ID: uuid.New()}
	other := Article{ID: uuid.New(), Content: current.Content}
	db.existing = append(db.existing, entry(other))
	coverage, err := store.CurrentArticleVectors(t.Context(), []Article{old, other, missing})
	if err != nil || coverage[old.ID] || !coverage[other.ID] || coverage[missing.ID] {
		t.Fatalf("coverage = %v, %v", coverage, err)
	}
	db.existing = db.existing[:2]
	if exists, err := store.HasCurrentVector(t.Context(), current); err != nil || !exists {
		t.Fatalf("current vector = %v, %v", exists, err)
	}
	if exists, err := store.HasCurrentVector(t.Context(), old); err != nil || exists {
		t.Fatalf("old vector = %v, %v", exists, err)
	}
	if err := store.storeVectors(t.Context(), []Article{old}, [][]float32{{1, 0}}, time.Now())[0]; !errors.Is(err, ErrSuperseded) || db.stored != 0 {
		t.Fatalf("superseded write = %v, set count = %d", err, db.stored)
	}
	db.existing = []*keyval.DbStoreEntry{entry(old)}
	db.setError = errors.New("store unavailable")
	if err := store.storeVectors(t.Context(), []Article{current}, [][]float32{{1, 0}}, time.Now())[0]; err == nil || len(db.deleted) != 0 {
		t.Fatalf("failed replacement = %v, delete count = %d", err, len(db.deleted))
	}
	db.setError = nil
	before := db.stored
	errs := store.storeVectors(t.Context(), []Article{current, other}, [][]float32{{1, 0}, {0, 1}}, time.Now())
	if errs[0] != nil || errs[1] != nil || db.stored != before+1 || len(db.inputs) != 2 || len(db.deleted) != 1 {
		t.Fatalf("replacement = %v, calls = %d, inputs = %d, deletes = %d", errs, db.stored-before, len(db.inputs), len(db.deleted))
	}
	version := db.deleted[0].Condition.GetAnd().GetRight().GetValue().GetEquals().GetValue().GetRawString()
	if version != old.IndexStartedAt.UTC().Format(indexVersionFormat) {
		t.Fatalf("delete version = %q, want previous version", version)
	}
}

func TestRelatedUsesStoredVectorWithoutAnEmbedder(t *testing.T) {
	db := &testDB{existing: []*keyval.DbStoreEntry{{Key: &keyval.StoreKey{Key: []float32{0.3, 0.7}}}}}
	store := &ahnlichStore{client: db}
	if _, err := store.FindSimilarArticles(t.Context(), Article{ID: uuid.New()}, 10); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(db.searched, []float32{0.3, 0.7}) {
		t.Fatalf("searched vector = %v, want stored vector", db.searched)
	}
	db.existing = nil
	if _, err := store.FindSimilarArticles(t.Context(), Article{ID: uuid.New()}, 10); !errors.Is(err, ErrNotIndexed) {
		t.Fatalf("missing vector error = %v", err)
	}
}

func TestEmbeddingInputBoundsUTF8Bytes(t *testing.T) {
	input := embedInput(Article{Content: strings.Repeat("€", 6000)})
	if len(input) > maxEmbedChars || !utf8.ValidString(input) {
		t.Fatalf("invalid or oversized UTF-8: %d bytes", len(input))
	}
}

func TestOversizedSimilarityLookupIsRejectedBeforeRPC(t *testing.T) {
	store := &ahnlichStore{}
	if _, err := store.closest(t.Context(), []float32{0.3}, 10000); err == nil {
		t.Fatal("oversized similarity lookup was accepted")
	}
}

func TestIdenticalEmbeddingsKeepSeparateArticleKeys(t *testing.T) {
	embedding := make([]float32, articleDimensions)
	for i := range embedding {
		embedding[i] = float32(math.Cos(float64(i))) * 0.05
	}
	original := slices.Clone(embedding)
	a, b := Article{ID: uuid.New()}, Article{}
	b.ID = a.ID
	b.ID[15] ^= 128
	db := &testDB{}
	store := &ahnlichStore{client: db}
	errs := store.storeVectors(t.Context(), []Article{a, b}, [][]float32{embedding, embedding}, time.Now())
	if errs[0] != nil || errs[1] != nil || len(db.inputs) != 2 {
		t.Fatalf("write errors: %v", errs)
	}
	first, second := db.inputs[0].Key.Key, db.inputs[1].Key.Key
	if slices.Equal(first, second) || !slices.Equal(original, embedding) || !slices.Equal(first, articleVectorKey(a.ID, original)) {
		t.Fatal("article keys must be distinct, stable and leave model output untouched")
	}
	var dot, x, y float64
	for i := range original {
		v, w := float64(original[i]), float64(first[i])
		dot += v * w
		x += v * v
		y += w * w
	}
	if cosine := dot / math.Sqrt(x*y); math.Abs(1-cosine) > 1e-12 {
		t.Fatalf("cosine = %.16f", cosine)
	}
}
