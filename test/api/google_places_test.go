package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"github.com/eandstravel/digitalservice/internal/testutil"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

const placesStubBody = `{"id":"ChIJapitest0001","displayName":{"text":"Stub Tours"},"rating":4.8,"userRatingCount":42,
"googleMapsUri":"https://maps.google.com/?cid=7","reviews":[{"relativePublishTimeDescription":"2 weeks ago","rating":5,
"text":{"text":"Wonderful"},"authorAttribution":{"displayName":"Ann","uri":"https://maps.google.com/u/1","photoUri":"https://lh3.example/a.jpg"},
"publishTime":"2026-11-20T08:00:00Z"}]}`

// placesApp starts the app with the Places API key set and the endpoint
// pointed at a local stub. The key is generated at run time.
func placesApp(t *testing.T, db *mongo.Database, hits *int32) *testutil.App {
	t.Helper()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		if r.Header.Get("X-Goog-Api-Key") == "" || r.Header.Get("X-Goog-FieldMask") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(placesStubBody))
	}))
	t.Cleanup(stub.Close)
	cfg := testutil.TestConfig()
	cfg.GooglePlacesAPIKey = "pk-" + primitive.NewObjectID().Hex()
	cfg.GooglePlacesBaseURL = stub.URL
	return testutil.NewAppWithConfig(t, db, cfg)
}

func TestGooglePlaces_OffAndUnset(t *testing.T) {
	db := testutil.StartMongo(t)
	app := testutil.NewApp(t, db) // no API key, no OAuth
	superadmin := testutil.SuperadminToken(t, app)
	tn := testutil.NewTenant(t, app, superadmin, "gpoff")
	admin := func(body interface{}) testutil.ReqOpts {
		return testutil.ReqOpts{Token: tn.AdminToken, APIKey: tn.APIKey, Body: body}
	}
	if r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-places", testutil.ReqOpts{APIKey: tn.APIKey}); r.Status != http.StatusNotFound {
		t.Fatalf("feature off: want 404, got %d", r.Status)
	}
	// Place id storage and the link work with both features off.
	if r := testutil.Do(t, app, http.MethodGet, "/api/v1/admin/integrations/google/place", admin(nil)); r.Status != http.StatusOK || r.Data()["place_id"] != "" {
		t.Fatalf("get: %d %s", r.Status, r.Raw)
	}
	if r := testutil.Do(t, app, http.MethodPut, "/api/v1/admin/integrations/google/place", admin(map[string]string{"place_id": "ChIJoffonly0001"})); r.Status != http.StatusOK || r.Data()["place_id"] != "ChIJoffonly0001" {
		t.Fatalf("put: %d %s", r.Status, r.Raw)
	}
	r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-link", testutil.ReqOpts{APIKey: tn.APIKey})
	if r.Status != http.StatusOK || r.Data()["write_review_url"] != "https://search.google.com/local/writereview?placeid=ChIJoffonly0001" {
		t.Fatalf("link from place id alone: %d %s", r.Status, r.Raw)
	}
	if r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-places", testutil.ReqOpts{APIKey: tn.APIKey}); r.Status != http.StatusNotFound {
		t.Fatalf("no key but place id: want 404, got %d", r.Status)
	}
	// The OAuth status still reports not connected (feature off).
	if r := testutil.Do(t, app, http.MethodGet, "/api/v1/admin/integrations/google", admin(nil)); r.Status != http.StatusNotFound {
		t.Fatalf("oauth status off: %d", r.Status)
	}
}

func TestGooglePlaces_AdminPlaceValidationAndTenantScope(t *testing.T) {
	db := testutil.StartMongo(t)
	var hits int32
	app := placesApp(t, db, &hits)
	superadmin := testutil.SuperadminToken(t, app)
	tn := testutil.NewTenant(t, app, superadmin, "gpadm")
	tn2 := testutil.NewTenant(t, app, superadmin, "gpadm2")
	put := func(tt testutil.Tenant, id interface{}) testutil.Resp {
		return testutil.Do(t, app, http.MethodPut, "/api/v1/admin/integrations/google/place",
			testutil.ReqOpts{Token: tt.AdminToken, APIKey: tt.APIKey, Body: map[string]interface{}{"place_id": id}})
	}
	for _, bad := range []string{"short", "ChIJ bad id here", "ChIJ/../../x0123", strings.Repeat("a", 201), "ChIJ<script>0001"} {
		if r := put(tn, bad); r.Status != http.StatusUnprocessableEntity {
			t.Errorf("place_id %q: want 422, got %d %s", bad, r.Status, r.Raw)
		}
	}
	if r := testutil.Do(t, app, http.MethodPut, "/api/v1/admin/integrations/google/place", testutil.ReqOpts{Token: tn.AdminToken, APIKey: tn.APIKey, Body: map[string]string{}}); r.Status != http.StatusBadRequest {
		t.Errorf("missing place_id: want 400, got %d", r.Status)
	}
	if r := put(tn, "ChIJscoped00001"); r.Status != http.StatusOK {
		t.Fatalf("put: %d %s", r.Status, r.Raw)
	}
	if r := testutil.Do(t, app, http.MethodGet, "/api/v1/admin/integrations/google/place", testutil.ReqOpts{Token: tn2.AdminToken, APIKey: tn2.APIKey}); r.Data()["place_id"] != "" {
		t.Fatalf("leaked to other tenant: %s", r.Raw)
	}
	// The stored document is token-less: never looks connected.
	tid, _ := primitive.ObjectIDFromHex(tn.ID)
	var doc models.GoogleConnection
	if err := db.Collection("google_connections").FindOne(context.Background(), map[string]interface{}{"tenant_id": tid}).Decode(&doc); err != nil || doc.RefreshTokenEnc != "" || doc.PlaceID != "ChIJscoped00001" {
		t.Fatalf("doc %+v err=%v", doc, err)
	}
	// Clear.
	if r := put(tn, ""); r.Status != http.StatusOK || r.Data()["place_id"] != "" {
		t.Fatalf("clear: %d %s", r.Status, r.Raw)
	}
	if r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-link", testutil.ReqOpts{APIKey: tn.APIKey}); r.Status != http.StatusNotFound {
		t.Fatalf("link after clear: %d", r.Status)
	}
}

func TestGooglePlaces_PublicShapeAndCache(t *testing.T) {
	db := testutil.StartMongo(t)
	var hits int32
	app := placesApp(t, db, &hits)
	superadmin := testutil.SuperadminToken(t, app)
	tn := testutil.NewTenant(t, app, superadmin, "gppub")
	pub := testutil.ReqOpts{APIKey: tn.APIKey}

	if r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-places", pub); r.Status != http.StatusNotFound {
		t.Fatalf("no place id: want 404, got %d", r.Status)
	}
	if r := testutil.Do(t, app, http.MethodPut, "/api/v1/admin/integrations/google/place", testutil.ReqOpts{Token: tn.AdminToken, APIKey: tn.APIKey, Body: map[string]string{"place_id": "ChIJapitest0001"}}); r.Status != http.StatusOK {
		t.Fatalf("put: %d %s", r.Status, r.Raw)
	}
	r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-places?lang=ko", pub)
	if r.Status != http.StatusOK {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
	d := r.Data()
	if d["place_id"] != "ChIJapitest0001" || d["name"] != "Stub Tours" || d["rating"] != 4.8 || d["user_rating_count"] != float64(42) ||
		d["maps_uri"] != "https://maps.google.com/?cid=7" || d["show_reviews"] != true {
		t.Fatalf("data %s", r.Raw)
	}
	revs, _ := d["reviews"].([]interface{})
	if len(revs) != 1 {
		t.Fatalf("reviews %s", r.Raw)
	}
	rv := revs[0].(map[string]interface{})
	if rv["author_name"] != "Ann" || rv["text"] != "Wonderful" || rv["rating"] != float64(5) || rv["relative_time"] != "2 weeks ago" || rv["author_photo_url"] == nil || rv["publish_time"] == nil {
		t.Fatalf("review %v", rv)
	}
	// Second call is served from memory.
	testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-places?lang=ko", pub)
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("upstream hits = %d, want 1", n)
	}
	// A tenant with a Business Profile connection gets the rating without reviews.
	tid, _ := primitive.ObjectIDFromHex(tn.ID)
	if _, err := db.Collection("google_connections").UpdateOne(context.Background(), map[string]interface{}{"tenant_id": tid},
		map[string]interface{}{"$set": map[string]interface{}{"refresh_token_enc": "not-a-real-token", "connected_at": time.Now()}}); err != nil {
		t.Fatal(err)
	}
	r = testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-places", pub)
	revs, _ = r.Data()["reviews"].([]interface{})
	if r.Status != http.StatusOK || r.Data()["show_reviews"] != false || len(revs) != 0 || r.Data()["rating"] != 4.8 || r.Data()["place_id"] == "" {
		t.Fatalf("token-connected: %d %s", r.Status, r.Raw)
	}
	// No API key header -> unauthorized as every public tenant route.
	if r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-places", testutil.ReqOpts{}); r.Status != http.StatusUnauthorized {
		t.Fatalf("no key: %d", r.Status)
	}
}

func TestGooglePlaces_UpstreamErrorIsGeneric(t *testing.T) {
	db := testutil.StartMongo(t)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("UPSTREAM-SECRET-TEXT"))
	}))
	defer stub.Close()
	cfg := testutil.TestConfig()
	cfg.GooglePlacesAPIKey = "pk-" + primitive.NewObjectID().Hex()
	cfg.GooglePlacesBaseURL = stub.URL
	app := testutil.NewAppWithConfig(t, db, cfg)
	superadmin := testutil.SuperadminToken(t, app)
	tn := testutil.NewTenant(t, app, superadmin, "gperr")
	testutil.Do(t, app, http.MethodPut, "/api/v1/admin/integrations/google/place", testutil.ReqOpts{Token: tn.AdminToken, APIKey: tn.APIKey, Body: map[string]string{"place_id": "ChIJapitest0001"}})
	r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-places", testutil.ReqOpts{APIKey: tn.APIKey})
	if r.Status != http.StatusBadGateway || strings.Contains(string(r.Raw), "UPSTREAM-SECRET-TEXT") || strings.Contains(string(r.Raw), cfg.GooglePlacesAPIKey) {
		t.Fatalf("got %d %s", r.Status, r.Raw)
	}
}
