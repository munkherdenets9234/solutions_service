package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"github.com/eandstravel/digitalservice/internal/testutil"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// googleConfigApp starts the app with Google reviews switched on. All values
// are generated at run time; nothing here is a real credential.
func googleConfigApp(t *testing.T, db *mongo.Database) *testutil.App {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	cfg := testutil.TestConfig()
	cfg.GoogleOAuthClientID = "client-" + primitive.NewObjectID().Hex()
	cfg.GoogleOAuthClientSecret = "secret-" + primitive.NewObjectID().Hex()
	cfg.GoogleOAuthRedirectURL = "https://admin.example.test/google/callback"
	cfg.GoogleTokenEncKey = base64.StdEncoding.EncodeToString(key)
	return testutil.NewAppWithConfig(t, db, cfg)
}

var googleAdminRoutes = []routeCase{
	{http.MethodGet, "/api/v1/admin/integrations/google", nil},
	{http.MethodGet, "/api/v1/admin/integrations/google/auth-url", nil},
	{http.MethodPost, "/api/v1/admin/integrations/google/callback", map[string]string{"code": "c", "state": "s"}},
	{http.MethodPut, "/api/v1/admin/integrations/google/location", map[string]string{"account_id": "a", "location_id": "l"}},
	{http.MethodPost, "/api/v1/admin/integrations/google/sync", nil},
	{http.MethodDelete, "/api/v1/admin/integrations/google", nil},
	{http.MethodPatch, "/api/v1/admin/reviews/" + dummyID + "/hidden", map[string]bool{"hidden": true}},
	{http.MethodGet, "/api/v1/admin/integrations/google/place", nil},
	{http.MethodPut, "/api/v1/admin/integrations/google/place", map[string]string{"place_id": "ChIJauthmatrix1"}},
}

func TestGoogleAdminRoutes_AuthMatrixAndFeatureOff(t *testing.T) {
	db := testutil.StartMongo(t)
	app := testutil.NewApp(t, db) // Google reviews off
	superadmin := testutil.SuperadminToken(t, app)
	tn := testutil.NewTenant(t, app, superadmin, "gauth")
	other := testutil.NewTenant(t, app, superadmin, "gauth2")
	_, staff := tn.CreateStaff(t, app, "staffer")

	for _, rc := range googleAdminRoutes {
		rc := rc
		t.Run(rc.method+" "+rc.path, func(t *testing.T) {
			if r := testutil.Do(t, app, rc.method, rc.path, testutil.ReqOpts{APIKey: tn.APIKey, Body: rc.body}); r.Status != http.StatusUnauthorized {
				t.Errorf("no token: want 401, got %d", r.Status)
			}
			if r := testutil.Do(t, app, rc.method, rc.path, testutil.ReqOpts{Token: staff, APIKey: tn.APIKey, Body: rc.body}); r.Status != http.StatusForbidden {
				t.Errorf("staff: want 403, got %d", r.Status)
			}
			if r := testutil.Do(t, app, rc.method, rc.path, testutil.ReqOpts{Token: other.AdminToken, APIKey: tn.APIKey, Body: rc.body}); r.Status != http.StatusForbidden {
				t.Errorf("cross-tenant: want 403, got %d", r.Status)
			}
		})
	}

	// Feature off: integration routes answer 404 for a real admin.
	for _, rc := range googleAdminRoutes[:6] {
		r := testutil.Do(t, app, rc.method, rc.path, testutil.ReqOpts{Token: tn.AdminToken, APIKey: tn.APIKey, Body: rc.body})
		if r.Status != http.StatusNotFound {
			t.Errorf("%s %s with feature off: want 404, got %d: %s", rc.method, rc.path, r.Status, r.Raw)
		}
	}
	r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-link", testutil.ReqOpts{APIKey: tn.APIKey})
	if r.Status != http.StatusNotFound {
		t.Errorf("public link with feature off: want 404, got %d", r.Status)
	}
}

func TestGoogleIntegration_FeatureOn(t *testing.T) {
	db := testutil.StartMongo(t)
	app := googleConfigApp(t, db)
	superadmin := testutil.SuperadminToken(t, app)
	tn := testutil.NewTenant(t, app, superadmin, "gon")
	opts := func(body interface{}) testutil.ReqOpts {
		return testutil.ReqOpts{Token: tn.AdminToken, APIKey: tn.APIKey, Body: body}
	}

	t.Run("status when not connected", func(t *testing.T) {
		r := testutil.Do(t, app, http.MethodGet, "/api/v1/admin/integrations/google", opts(nil))
		if r.Status != http.StatusOK || r.Data()["connected"] != false {
			t.Fatalf("got %d %s", r.Status, r.Raw)
		}
	})

	t.Run("auth url carries state", func(t *testing.T) {
		r := testutil.Do(t, app, http.MethodGet, "/api/v1/admin/integrations/google/auth-url", opts(nil))
		u, _ := r.Data()["url"].(string)
		if r.Status != http.StatusOK || !strings.Contains(u, "state=") {
			t.Fatalf("got %d %s", r.Status, r.Raw)
		}
	})

	t.Run("callback with bad state is a generic error", func(t *testing.T) {
		r := testutil.Do(t, app, http.MethodPost, "/api/v1/admin/integrations/google/callback", opts(map[string]string{"code": "abc", "state": "forged.state"}))
		if r.Status != http.StatusBadRequest {
			t.Fatalf("want 400, got %d %s", r.Status, r.Raw)
		}
		if msg, _ := r.Body["message"].(string); msg != "invalid or expired request" {
			t.Errorf("error text should be generic, got %q", msg)
		}
	})

	t.Run("callback validates body", func(t *testing.T) {
		r := testutil.Do(t, app, http.MethodPost, "/api/v1/admin/integrations/google/callback", opts(map[string]string{"code": ""}))
		if r.Status != http.StatusBadRequest {
			t.Fatalf("want 400, got %d", r.Status)
		}
	})

	t.Run("sync without a connection is 409", func(t *testing.T) {
		if r := testutil.Do(t, app, http.MethodPost, "/api/v1/admin/integrations/google/sync", opts(nil)); r.Status != http.StatusConflict {
			t.Errorf("sync: want 409, got %d %s", r.Status, r.Raw)
		}
	})

	t.Run("public link is 404 when not connected, exact URL when connected", func(t *testing.T) {
		if r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-link", testutil.ReqOpts{APIKey: tn.APIKey}); r.Status != http.StatusNotFound {
			t.Fatalf("want 404, got %d", r.Status)
		}
		tid, _ := primitive.ObjectIDFromHex(tn.ID)
		_, err := db.Collection("google_connections").InsertOne(context.Background(), models.GoogleConnection{
			TenantID: tid, AccountID: "accounts/1", LocationID: "locations/2", PlaceID: "ChIJtest123",
			RefreshTokenEnc: "not-a-real-token", ConnectedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-link", testutil.ReqOpts{APIKey: tn.APIKey})
		want := "https://search.google.com/local/writereview?placeid=ChIJtest123"
		if r.Status != http.StatusOK || r.Data()["write_review_url"] != want {
			t.Fatalf("got %d %s", r.Status, r.Raw)
		}
		// Another tenant is not connected.
		tn2 := testutil.NewTenant(t, app, superadmin, "gon2")
		if r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-link", testutil.ReqOpts{APIKey: tn2.APIKey}); r.Status != http.StatusNotFound {
			t.Errorf("other tenant: want 404, got %d", r.Status)
		}
		// Disconnect removes the link.
		if r := testutil.Do(t, app, http.MethodDelete, "/api/v1/admin/integrations/google", opts(nil)); r.Status != http.StatusOK {
			t.Fatalf("disconnect: %d %s", r.Status, r.Raw)
		}
		if r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews/google-link", testutil.ReqOpts{APIKey: tn.APIKey}); r.Status != http.StatusNotFound {
			t.Errorf("after disconnect: want 404, got %d", r.Status)
		}
	})
}

func createReviewID(t *testing.T, app *testutil.App, tn testutil.Tenant, body map[string]interface{}) string {
	t.Helper()
	r := testutil.Do(t, app, http.MethodPost, "/api/v1/admin/reviews", testutil.ReqOpts{Token: tn.AdminToken, APIKey: tn.APIKey, Body: body})
	if r.Status != http.StatusCreated {
		t.Fatalf("create review: %d %s", r.Status, r.Raw)
	}
	id, _ := r.Data()["id"].(string)
	if id == "" {
		t.Fatalf("no id: %s", r.Raw)
	}
	return id
}

func publicReviewIDs(t *testing.T, app *testutil.App, tn testutil.Tenant) []string {
	t.Helper()
	r := testutil.Do(t, app, http.MethodGet, "/api/v1/reviews", testutil.ReqOpts{APIKey: tn.APIKey})
	items, _ := r.Body["data"].([]interface{})
	var ids []string
	for _, it := range items {
		m, _ := it.(map[string]interface{})
		id, _ := m["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func TestReviewHiddenAndGoogleFieldStripping(t *testing.T) {
	db := testutil.StartMongo(t)
	app := testutil.NewApp(t, db)
	superadmin := testutil.SuperadminToken(t, app)
	tn := testutil.NewTenant(t, app, superadmin, "hid")
	other := testutil.NewTenant(t, app, superadmin, "hid2")

	id := createReviewID(t, app, tn, map[string]interface{}{"star": 5, "review": map[string]string{"en": "Lovely"}, "related_customer": "Ann"})
	if !containsID(publicReviewIDs(t, app, tn), id) {
		t.Fatal("new review should be public")
	}

	hidden := func(tok, key, rid string, body interface{}) testutil.Resp {
		return testutil.Do(t, app, http.MethodPatch, "/api/v1/admin/reviews/"+rid+"/hidden", testutil.ReqOpts{Token: tok, APIKey: key, Body: body})
	}
	if r := hidden(tn.AdminToken, tn.APIKey, id, map[string]bool{"hidden": true}); r.Status != http.StatusOK {
		t.Fatalf("hide: %d %s", r.Status, r.Raw)
	}
	if containsID(publicReviewIDs(t, app, tn), id) {
		t.Error("hidden review still in public list")
	}
	if r := hidden(tn.AdminToken, tn.APIKey, id, map[string]bool{"hidden": false}); r.Status != http.StatusOK {
		t.Fatalf("unhide: %d %s", r.Status, r.Raw)
	}
	if !containsID(publicReviewIDs(t, app, tn), id) {
		t.Error("unhidden review missing from public list")
	}
	if r := hidden(tn.AdminToken, tn.APIKey, id, map[string]string{}); r.Status != http.StatusBadRequest {
		t.Errorf("missing hidden: want 400, got %d", r.Status)
	}
	// Cross-tenant id: the other tenant's admin gets 404 and nothing changes.
	if r := hidden(other.AdminToken, other.APIKey, id, map[string]bool{"hidden": true}); r.Status != http.StatusNotFound {
		t.Errorf("cross-tenant: want 404, got %d", r.Status)
	}
	if !containsID(publicReviewIDs(t, app, tn), id) {
		t.Error("cross-tenant call must not hide the review")
	}

	// Create ignores Google-managed fields.
	forged := createReviewID(t, app, tn, map[string]interface{}{
		"star": 4, "review": map[string]string{"en": "Forged"},
		"google_review_id": "accounts/1/reviews/9", "google_removed": true, "hidden": true,
		"also_on_google": true, "linked_google_review_id": "z", "google_update_time": "2026-01-01T00:00:00Z",
		"google_reviewer_photo_url": "https://x.test/p.png",
	})
	if !containsID(publicReviewIDs(t, app, tn), forged) {
		t.Error("create must not let the client hide or remove a review")
	}
	assertNoGoogleFields(t, db, forged)

	// Update ignores them too.
	r := testutil.Do(t, app, http.MethodPut, "/api/v1/admin/reviews/"+id, testutil.ReqOpts{Token: tn.AdminToken, APIKey: tn.APIKey, Body: map[string]interface{}{
		"star": 3, "hidden": true, "google_removed": true, "google_review_id": "accounts/1/reviews/8",
		"also_on_google": true, "linked_google_review_id": "z", "google_update_time": "2026-01-01T00:00:00Z",
		"google_reviewer_photo_url": "https://x.test/p.png",
	}})
	if r.Status != http.StatusOK {
		t.Fatalf("update: %d %s", r.Status, r.Raw)
	}
	if !containsID(publicReviewIDs(t, app, tn), id) {
		t.Error("update must not let the client hide or remove a review")
	}
	assertNoGoogleFields(t, db, id)
}

func assertNoGoogleFields(t *testing.T, db *mongo.Database, id string) {
	t.Helper()
	oid, _ := primitive.ObjectIDFromHex(id)
	var doc bson.M
	if err := db.Collection("reviews").FindOne(context.Background(), bson.M{"_id": oid}).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"google_review_id", "google_removed", "hidden", "also_on_google", "linked_google_review_id", "google_update_time", "google_reviewer_photo_url"} {
		if v, ok := doc[k]; ok && v != "" && v != false {
			t.Errorf("review %s has client-set %s=%v", id, k, v)
		}
	}
}
