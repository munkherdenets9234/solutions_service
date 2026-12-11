package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

const testPlaceID = "ChIJabcdefghij"

type fakePlacesClient struct {
	mu    sync.Mutex
	calls int
	err   error
	place *GooglePlace
}

func (f *fakePlacesClient) GetPlace(_ context.Context, id, lang string) (*GooglePlace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	p := *f.place
	p.PlaceID = id
	return &p, nil
}

type fakePlacesConns struct{ conn *models.GoogleConnection }

func (f *fakePlacesConns) Get(_ context.Context, _ primitive.ObjectID) (*models.GoogleConnection, error) {
	if f.conn == nil {
		return nil, mongo.ErrNoDocuments
	}
	c := *f.conn
	return &c, nil
}
func samplePlace() *GooglePlace {
	return &GooglePlace{Name: "Nomad", Rating: 4.5, UserRatingCount: 10, MapsURI: "https://maps.google.com/?cid=1",
		Reviews: []GooglePlaceReview{
			{AuthorName: strings.Repeat("a", 150), Text: strings.Repeat("é", 2500), Rating: 5},
			{AuthorName: "Bob", Text: "ok", Rating: 4},
		}}
}

type placesEnv struct {
	svc    *GooglePlacesService
	client *fakePlacesClient
	conns  *fakePlacesConns
	now    time.Time
	tenant primitive.ObjectID
}

func newPlacesEnv() *placesEnv {
	e := &placesEnv{client: &fakePlacesClient{place: samplePlace()}, conns: &fakePlacesConns{conn: &models.GoogleConnection{PlaceID: "ChIJabcdefghij"}},
		now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), tenant: primitive.NewObjectID()}
	e.svc = NewGooglePlacesService(e.client, e.conns, nil)
	e.svc.now = func() time.Time { return e.now }
	return e
}

func TestPlacesService_CacheHitAndExpiry(t *testing.T) {
	e := newPlacesEnv()
	ctx := context.Background()
	r, err := e.svc.Get(ctx, e.tenant, testPlaceID, "en")
	if err != nil || !r.ShowReviews || len(r.Reviews) != 2 || r.Rating != 4.5 || r.PlaceID != "ChIJabcdefghij" {
		t.Fatalf("got %+v err=%v", r, err)
	}
	if len([]rune(r.Reviews[0].Text)) != 2000 || len([]rune(r.Reviews[0].AuthorName)) != 100 {
		t.Fatal("review fields not capped")
	}
	e.now = e.now.Add(59 * time.Minute)
	_, _ = e.svc.Get(ctx, e.tenant, testPlaceID, "en")
	if e.client.calls != 1 {
		t.Fatalf("calls = %d, want 1 (cache hit)", e.client.calls)
	}
	_, _ = e.svc.Get(ctx, e.tenant, testPlaceID, "mn") // other language = other entry
	if e.client.calls != 2 {
		t.Fatalf("calls = %d, want 2", e.client.calls)
	}
	e.now = e.now.Add(2 * time.Minute)
	_, _ = e.svc.Get(ctx, e.tenant, testPlaceID, "en")
	if e.client.calls != 3 {
		t.Fatalf("calls = %d, want 3 after expiry", e.client.calls)
	}
}

func TestPlacesService_UpstreamErrorGenericAndStale(t *testing.T) {
	e := newPlacesEnv()
	ctx := context.Background()
	e.client.err = errors.New("boom SECRET")
	if _, err := e.svc.Get(ctx, e.tenant, testPlaceID, "en"); !errors.Is(err, ErrPlacesUnavailable) || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("err = %v", err)
	}
	e.client.err = nil
	_, _ = e.svc.Get(ctx, e.tenant, testPlaceID, "en")
	e.client.err = errors.New("down")
	e.now = e.now.Add(3 * time.Hour)
	if r, err := e.svc.Get(ctx, e.tenant, testPlaceID, "en"); err != nil || r.Name != "Nomad" {
		t.Fatalf("stale should be served: %v", err)
	}
	e.now = e.now.Add(25 * time.Hour)
	if _, err := e.svc.Get(ctx, e.tenant, testPlaceID, "en"); !errors.Is(err, ErrPlacesUnavailable) {
		t.Fatalf("too stale: %v", err)
	}
}

func TestPlacesService_ShowReviewsFalseWithTokenConnection(t *testing.T) {
	e := newPlacesEnv()
	e.conns.conn.RefreshTokenEnc = "enc"
	r, err := e.svc.Get(context.Background(), e.tenant, testPlaceID, "en")
	if err != nil || r.ShowReviews || len(r.Reviews) != 0 || r.PlaceID == "" || r.Rating != 4.5 || r.MapsURI == "" {
		t.Fatalf("got %+v err=%v", r, err)
	}
	e.conns.conn.NeedsReconnect = true
	if r, _ := e.svc.Get(context.Background(), e.tenant, testPlaceID, "en"); !r.ShowReviews || len(r.Reviews) != 2 {
		t.Fatalf("needs-reconnect connection should show places reviews: %+v", r)
	}
}

func TestPlacesService_NotConfigured(t *testing.T) {
	ctx := context.Background()
	e := newPlacesEnv()
	if _, err := e.svc.Get(ctx, e.tenant, "", "en"); !errors.Is(err, ErrPlacesNotConfigured) {
		t.Fatalf("no place id: %v", err)
	}
	if _, err := e.svc.Get(ctx, e.tenant, "bad id!", "en"); !errors.Is(err, ErrPlacesNotConfigured) {
		t.Fatalf("malformed place id: %v", err)
	}
	// A tenant with no connection document still gets its rating.
	e.conns.conn = nil
	if r, err := e.svc.Get(ctx, e.tenant, testPlaceID, "en"); err != nil || !r.ShowReviews {
		t.Fatalf("no connection doc: %+v %v", r, err)
	}
	off := NewGooglePlacesService(nil, e.conns, nil)
	if _, err := off.Get(ctx, e.tenant, testPlaceID, "en"); !errors.Is(err, ErrPlacesNotConfigured) {
		t.Fatalf("no key: %v", err)
	}
	if off.Enabled() {
		t.Fatal("nil client must not be enabled")
	}
}

func TestPlacesService_CacheKeyedPerTenant(t *testing.T) {
	e := newPlacesEnv()
	ctx := context.Background()
	_, _ = e.svc.Get(ctx, e.tenant, testPlaceID, "en")
	_, _ = e.svc.Get(ctx, primitive.NewObjectID(), testPlaceID, "en")
	if e.client.calls != 2 {
		t.Fatalf("calls = %d, want 2 (cache is per tenant)", e.client.calls)
	}
}

func TestPlacesService_WriteReviewURL(t *testing.T) {
	e := newPlacesEnv()
	e.conns.conn = nil
	ctx := context.Background()
	if _, err := e.svc.WriteReviewURL(ctx, e.tenant, ""); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("err = %v", err)
	}
	if u, err := e.svc.WriteReviewURL(ctx, e.tenant, " ChIJabcdefghij "); err != nil || u != "https://search.google.com/local/writereview?placeid=ChIJabcdefghij" {
		t.Fatalf("u=%q err=%v", u, err)
	}
	// Fallback to a place id found through the Business Profile location.
	e.conns.conn = &models.GoogleConnection{PlaceID: "ChIJfallback01"}
	if u, err := e.svc.WriteReviewURL(ctx, e.tenant, ""); err != nil || !strings.HasSuffix(u, "placeid=ChIJfallback01") {
		t.Fatalf("fallback u=%q err=%v", u, err)
	}
	if u, _ := e.svc.WriteReviewURL(ctx, e.tenant, "ChIJabcdefghij"); !strings.HasSuffix(u, "placeid=ChIJabcdefghij") {
		t.Fatalf("identity must win: %q", u)
	}
}

func TestPlacesService_CacheBounded(t *testing.T) {
	e := newPlacesEnv()
	e.svc.max = 3
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		e.now = e.now.Add(time.Second)
		if _, err := e.svc.Get(ctx, e.tenant, "ChIJabcdefgh"+string(rune('a'+i)), "en"); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.svc.cache); n > 3 {
		t.Fatalf("cache size %d > 3", n)
	}
}
