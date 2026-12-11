package models

import (
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// GoogleConnection links one tenant to its Google Business Profile location.
// The refresh token is stored encrypted and is never serialised to JSON.
type GoogleConnection struct {
	ID              primitive.ObjectID  `bson:"_id,omitempty" json:"id"`
	TenantID        primitive.ObjectID  `bson:"tenant_id" json:"tenant_id"`
	AccountID       string              `bson:"account_id" json:"account_id"`
	LocationID      string              `bson:"location_id" json:"location_id"`
	PlaceID         string              `bson:"place_id" json:"place_id"`
	RefreshTokenEnc string              `bson:"refresh_token_enc" json:"-"`
	ConnectedBy     *primitive.ObjectID `bson:"connected_by,omitempty" json:"connected_by,omitempty"`
	ConnectedAt     time.Time           `bson:"connected_at" json:"connected_at"`
	LastSyncAt      *time.Time          `bson:"last_sync_at,omitempty" json:"last_sync_at,omitempty"`
	LastSyncOK      bool                `bson:"last_sync_ok" json:"last_sync_ok"`
	LastError       string              `bson:"last_error,omitempty" json:"last_error,omitempty"`
	LastSyncedCount int                 `bson:"last_synced_count" json:"last_synced_count"`
	NeedsReconnect  bool                `bson:"needs_reconnect" json:"needs_reconnect"`
}
