package repository

import (
	"context"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type GoogleConnectionRepo struct {
	col *mongo.Collection
}

func NewGoogleConnectionRepo(db *mongo.Database) *GoogleConnectionRepo {
	return &GoogleConnectionRepo{col: db.Collection("google_connections")}
}

// Get returns the tenant's connection, or mongo.ErrNoDocuments.
func (r *GoogleConnectionRepo) Get(ctx context.Context, tenantID primitive.ObjectID) (*models.GoogleConnection, error) {
	var c models.GoogleConnection
	if err := r.col.FindOne(ctx, bson.M{"tenant_id": tenantID}).Decode(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

// Upsert creates or replaces the tenant's connection (one per tenant). A fresh
// connect clears the reconnect flag and the last error; sync counters persist.
func (r *GoogleConnectionRepo) Upsert(ctx context.Context, c *models.GoogleConnection) error {
	connectedAt := c.ConnectedAt
	if connectedAt.IsZero() {
		connectedAt = time.Now()
	}
	set := bson.M{
		"account_id":        c.AccountID,
		"location_id":       c.LocationID,
		"refresh_token_enc": c.RefreshTokenEnc,
		"connected_at":      connectedAt,
		"needs_reconnect":   false,
		"last_error":        "",
	}
	// An empty place id must not wipe one the owner entered by hand.
	if c.PlaceID != "" {
		set["place_id"] = c.PlaceID
	}
	if c.ConnectedBy != nil {
		set["connected_by"] = *c.ConnectedBy
	}
	_, err := r.col.UpdateOne(ctx,
		bson.M{"tenant_id": c.TenantID},
		bson.M{"$set": set, "$setOnInsert": bson.M{"_id": primitive.NewObjectID(), "tenant_id": c.TenantID}},
		options.Update().SetUpsert(true))
	return err
}

// SetPlaceID stores the tenant's Google place id (empty clears it). It creates
// a token-less document when none exists and touches nothing else, so the
// result never looks connected: ListConnected skips it and Status reports
// connected=false.
func (r *GoogleConnectionRepo) SetPlaceID(ctx context.Context, tenantID primitive.ObjectID, placeID string) error {
	_, err := r.col.UpdateOne(ctx,
		bson.M{"tenant_id": tenantID},
		bson.M{
			"$set": bson.M{"place_id": placeID},
			"$setOnInsert": bson.M{
				"_id": primitive.NewObjectID(), "tenant_id": tenantID,
				"account_id": "", "location_id": "", "refresh_token_enc": "",
			},
		},
		options.Update().SetUpsert(true))
	return err
}

// SetStatus records the outcome of a sync run.
func (r *GoogleConnectionRepo) SetStatus(ctx context.Context, tenantID primitive.ObjectID, ok bool, errMsg string, count int, needsReconnect bool) error {
	_, err := r.col.UpdateOne(ctx, bson.M{"tenant_id": tenantID}, bson.M{"$set": bson.M{
		"last_sync_at":      time.Now(),
		"last_sync_ok":      ok,
		"last_error":        errMsg,
		"last_synced_count": count,
		"needs_reconnect":   needsReconnect,
	}})
	return err
}

func (r *GoogleConnectionRepo) Delete(ctx context.Context, tenantID primitive.ObjectID) error {
	_, err := r.col.DeleteOne(ctx, bson.M{"tenant_id": tenantID})
	return err
}

// ListConnected returns every connection that can still sync: it holds a token
// and is not flagged for reconnect. Cross-tenant by design (the scheduled sync).
func (r *GoogleConnectionRepo) ListConnected(ctx context.Context) ([]*models.GoogleConnection, error) {
	cur, err := r.col.Find(ctx, bson.M{
		// $exists matters: $ne "" alone also matches a token-less document
		// (place id only) that has no such field.
		"refresh_token_enc": bson.M{"$exists": true, "$ne": ""},
		"needs_reconnect":   bson.M{"$ne": true},
	})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []*models.GoogleConnection
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}
