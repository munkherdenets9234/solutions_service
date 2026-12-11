package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"github.com/eandstravel/digitalservice/internal/repository"
	"github.com/eandstravel/digitalservice/internal/testutil"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// These tests run against the fixed database tpl_test_run (see testutil) and
// are skipped when TEST_MONGO_URI is unset.

func gRev(id, name string, star int) *models.Review {
	now := time.Now()
	return &models.Review{
		RelatedCustomer: name, Star: star, GoogleReviewID: id,
		Review: map[string]string{"en": "text " + id}, GoogleUpdateTime: &now,
	}
}

func TestUpsertGoogleTwiceKeepsOneRowAndHidden(t *testing.T) {
	db := testutil.StartMongo(t)
	ctx := context.Background()
	if err := repository.EnsureIndexes(ctx, db); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewReviewRepo(db)
	tenant := primitive.NewObjectID()

	ins, err := repo.UpsertGoogle(ctx, tenant, gRev("g1", "Ann", 5))
	if err != nil || !ins {
		t.Fatalf("first upsert inserted=%v err=%v", ins, err)
	}
	if _, err := db.Collection("reviews").UpdateOne(ctx, bson.M{"tenant_id": tenant}, bson.M{"$set": bson.M{"hidden": true}}); err != nil {
		t.Fatal(err)
	}
	ins, err = repo.UpsertGoogle(ctx, tenant, gRev("g1", "Ann B", 4))
	if err != nil || ins {
		t.Fatalf("second upsert inserted=%v err=%v", ins, err)
	}
	n, _ := db.Collection("reviews").CountDocuments(ctx, bson.M{"tenant_id": tenant})
	if n != 1 {
		t.Fatalf("rows = %d", n)
	}
	var got models.Review
	if err := db.Collection("reviews").FindOne(ctx, bson.M{"tenant_id": tenant}).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Hidden || got.Star != 4 || got.RelatedCustomer != "Ann B" || got.Source != models.ReviewSourceGoogle {
		t.Fatalf("got %+v", got)
	}
	// Same Google id under another tenant is a separate row.
	if ins, err := repo.UpsertGoogle(ctx, primitive.NewObjectID(), gRev("g1", "Ann", 5)); err != nil || !ins {
		t.Fatalf("other tenant inserted=%v err=%v", ins, err)
	}
}

func TestMarkGoogleRemovedFlagsOnlyAbsentGoogleRows(t *testing.T) {
	db := testutil.StartMongo(t)
	ctx := context.Background()
	repo := repository.NewReviewRepo(db)
	tenant, other := primitive.NewObjectID(), primitive.NewObjectID()

	for _, id := range []string{"a", "b", "c"} {
		if _, err := repo.UpsertGoogle(ctx, tenant, gRev(id, "N"+id, 5)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.UpsertGoogle(ctx, other, gRev("z", "Zed", 5)); err != nil {
		t.Fatal(err)
	}
	manual := &models.Review{RelatedCustomer: "Manual", Star: 5, Source: models.ReviewSourceWebsite}
	if err := repo.Create(ctx, tenant, manual, nil); err != nil {
		t.Fatal(err)
	}

	n, err := repo.MarkGoogleRemoved(ctx, tenant, []string{"a"})
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	removed := func(f bson.M) bool {
		var r models.Review
		if err := db.Collection("reviews").FindOne(ctx, f).Decode(&r); err != nil {
			t.Fatal(err)
		}
		return r.GoogleRemoved
	}
	if removed(bson.M{"google_review_id": "a", "tenant_id": tenant}) {
		t.Fatal("a flagged")
	}
	if !removed(bson.M{"google_review_id": "b", "tenant_id": tenant}) || !removed(bson.M{"google_review_id": "c", "tenant_id": tenant}) {
		t.Fatal("b/c not flagged")
	}
	if removed(bson.M{"_id": manual.ID}) {
		t.Fatal("manual flagged")
	}
	if removed(bson.M{"google_review_id": "z", "tenant_id": other}) {
		t.Fatal("other tenant flagged")
	}
	// Reappearing clears the flag.
	if _, err := repo.UpsertGoogle(ctx, tenant, gRev("b", "Nb", 5)); err != nil {
		t.Fatal(err)
	}
	if removed(bson.M{"google_review_id": "b", "tenant_id": tenant}) {
		t.Fatal("b still flagged")
	}
	// An empty keep list flags every remaining Google row of the tenant.
	if n, err := repo.MarkGoogleRemoved(ctx, tenant, nil); err != nil || n != 2 {
		t.Fatalf("nil keep n=%d err=%v", n, err)
	}
}

func TestFindWebsiteMatchesAndLink(t *testing.T) {
	db := testutil.StartMongo(t)
	ctx := context.Background()
	repo := repository.NewReviewRepo(db)
	tenant, other := primitive.NewObjectID(), primitive.NewObjectID()

	mk := func(tn primitive.ObjectID, name, src string, star int) *models.Review {
		r := &models.Review{RelatedCustomer: name, Star: star, Source: src}
		if err := repo.Create(ctx, tn, r, nil); err != nil {
			t.Fatal(err)
		}
		return r
	}
	hit := mk(tenant, "Ann Lee", models.ReviewSourceWebsite, 5)
	mk(tenant, "Ann Lee", models.ReviewSourceWebsite, 4)
	mk(tenant, "Ann Lee", models.ReviewSourceTripadvisor, 5)
	mk(other, "Ann Lee", models.ReviewSourceWebsite, 5)

	got, err := repo.FindWebsiteMatches(ctx, tenant, "ann lee", 5)
	if err != nil || len(got) != 1 || got[0].ID != hit.ID {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if err := repo.LinkAlsoOnGoogle(ctx, other, hit.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.FindWebsiteMatches(ctx, tenant, "Ann Lee", 5); len(got) != 1 {
		t.Fatal("other tenant link changed row")
	}
	if err := repo.LinkAlsoOnGoogle(ctx, tenant, hit.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.FindWebsiteMatches(ctx, tenant, "Ann Lee", 5); len(got) != 0 {
		t.Fatal("linked row still matches")
	}
}

func TestGoogleConnectionLifecycleIsTenantScoped(t *testing.T) {
	db := testutil.StartMongo(t)
	ctx := context.Background()
	if err := repository.EnsureIndexes(ctx, db); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewGoogleConnectionRepo(db)
	a, b := primitive.NewObjectID(), primitive.NewObjectID()

	if _, err := repo.Get(ctx, a); err != mongo.ErrNoDocuments {
		t.Fatalf("empty get err=%v", err)
	}
	enc := "enc-" + a.Hex()
	for i := 0; i < 2; i++ {
		if err := repo.Upsert(ctx, &models.GoogleConnection{TenantID: a, AccountID: "acc", LocationID: "loc", PlaceID: "pl", RefreshTokenEnc: enc}); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.Upsert(ctx, &models.GoogleConnection{TenantID: b, RefreshTokenEnc: "enc-b"}); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.Collection("google_connections").CountDocuments(ctx, bson.M{}); n != 2 {
		t.Fatalf("rows = %d", n)
	}
	got, err := repo.Get(ctx, a)
	if err != nil || got.AccountID != "acc" || got.RefreshTokenEnc != enc || got.ConnectedAt.IsZero() {
		t.Fatalf("got %+v err=%v", got, err)
	}

	if err := repo.SetStatus(ctx, a, false, "boom", 7, true); err != nil {
		t.Fatal(err)
	}
	got, _ = repo.Get(ctx, a)
	if got.LastSyncOK || got.LastError != "boom" || got.LastSyncedCount != 7 || !got.NeedsReconnect || got.LastSyncAt == nil {
		t.Fatalf("status %+v", got)
	}
	if gb, _ := repo.Get(ctx, b); gb.NeedsReconnect || gb.LastError != "" {
		t.Fatal("status leaked to other tenant")
	}
	list, err := repo.ListConnected(ctx)
	if err != nil || len(list) != 1 || list[0].TenantID != b {
		t.Fatalf("list=%v err=%v", list, err)
	}

	if err := repo.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Get(ctx, a); err != mongo.ErrNoDocuments {
		t.Fatalf("after delete err=%v", err)
	}
	if _, err := repo.Get(ctx, b); err != nil {
		t.Fatal("delete removed other tenant")
	}
}

func TestGoogleReviewStatesCoverGoogleAndLinkedRows(t *testing.T) {
	db := testutil.StartMongo(t)
	ctx := context.Background()
	if err := repository.EnsureIndexes(ctx, db); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewReviewRepo(db)
	tenant := primitive.NewObjectID()
	other := primitive.NewObjectID()

	if _, err := repo.UpsertGoogle(ctx, tenant, gRev("g1", "Ann", 5)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpsertGoogle(ctx, other, gRev("gx", "Zed", 5)); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.MarkGoogleRemoved(ctx, tenant, []string{}); err != nil {
		t.Fatal(err)
	}
	web := &models.Review{RelatedCustomer: "Bob", Star: 5, Source: models.ReviewSourceWebsite}
	if err := repo.Create(ctx, tenant, web, nil); err != nil {
		t.Fatal(err)
	}
	if err := repo.LinkGoogleReview(ctx, tenant, web.ID, "g2"); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GoogleReviewStates(ctx, tenant)
	if err != nil || len(got) != 2 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if s := got["g1"]; !s.Removed || s.UpdateTime == nil || s.Linked {
		t.Fatalf("g1 state %+v", s)
	}
	if s := got["g2"]; !s.Linked {
		t.Fatalf("g2 state %+v", s)
	}
	if m, _ := repo.FindWebsiteMatches(ctx, tenant, "Bob", 5); len(m) != 0 {
		t.Fatal("linked row still matches")
	}
}

func TestGoogleConnectionSetPlaceID(t *testing.T) {
	db := testutil.StartMongo(t)
	ctx := context.Background()
	if err := repository.EnsureIndexes(ctx, db); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewGoogleConnectionRepo(db)
	a, b := primitive.NewObjectID(), primitive.NewObjectID()

	// No document yet: creates a token-less one.
	if err := repo.SetPlaceID(ctx, a, "ChIJplace0001"); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Get(ctx, a)
	if err != nil || got.PlaceID != "ChIJplace0001" || got.RefreshTokenEnc != "" || got.NeedsReconnect || got.LastSyncAt != nil || got.TenantID != a || got.ID.IsZero() {
		t.Fatalf("got %+v err=%v", got, err)
	}
	// A token-less document is not a sync candidate.
	list, err := repo.ListConnected(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.TenantID == a {
			t.Fatal("token-less document listed as connected")
		}
	}
	// Update and clear keep one row.
	if err := repo.SetPlaceID(ctx, a, "ChIJplace0002"); err != nil {
		t.Fatal(err)
	}
	if got, _ = repo.Get(ctx, a); got.PlaceID != "ChIJplace0002" {
		t.Fatalf("update: %+v", got)
	}
	if err := repo.SetPlaceID(ctx, a, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ = repo.Get(ctx, a); got.PlaceID != "" {
		t.Fatalf("clear: %+v", got)
	}
	if n, _ := db.Collection("google_connections").CountDocuments(ctx, bson.M{"tenant_id": a}); n != 1 {
		t.Fatalf("rows = %d", n)
	}

	// On a connected document only place_id changes.
	enc := "enc-" + b.Hex()
	if err := repo.Upsert(ctx, &models.GoogleConnection{TenantID: b, AccountID: "acc", LocationID: "loc", PlaceID: "ChIJold00001", RefreshTokenEnc: enc}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetStatus(ctx, b, true, "", 3, false); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetPlaceID(ctx, b, "ChIJnew00001"); err != nil {
		t.Fatal(err)
	}
	gb, _ := repo.Get(ctx, b)
	if gb.PlaceID != "ChIJnew00001" || gb.RefreshTokenEnc != enc || gb.AccountID != "acc" || gb.LocationID != "loc" || !gb.LastSyncOK || gb.LastSyncedCount != 3 {
		t.Fatalf("connected doc changed: %+v", gb)
	}
	// Reconnecting with an empty place id keeps the stored one.
	if err := repo.Upsert(ctx, &models.GoogleConnection{TenantID: b, RefreshTokenEnc: enc}); err != nil {
		t.Fatal(err)
	}
	if gb, _ = repo.Get(ctx, b); gb.PlaceID != "ChIJnew00001" {
		t.Fatalf("empty upsert wiped place id: %+v", gb)
	}
	// Other tenants are untouched.
	if ga, _ := repo.Get(ctx, a); ga.PlaceID != "" {
		t.Fatal("leak")
	}
}
