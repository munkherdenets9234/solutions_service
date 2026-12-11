package models

import (
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Review is a customer testimonial shown on the storefront. The related_*
// fields are free-form references (a name or an external id) rather than
// ObjectID links - tours and partners have no collections of their own, and
// the public read path needs a displayable value without extra lookups.
type Review struct {
	ID              primitive.ObjectID `bson:"_id,omitempty" json:"id"`
	TenantID        primitive.ObjectID `bson:"tenant_id" json:"tenant_id"`
	RelatedCustomer string             `bson:"related_customer" json:"related_customer"`
	// CustomerID optionally links the review to a customer of the same tenant,
	// so the public read can show that customer's avatar.
	CustomerID *primitive.ObjectID `bson:"customer_id,omitempty" json:"customer_id,omitempty"`
	Star            int                `bson:"star" json:"star"` // 1-5
	// Review is a locale map (e.g. {"en": "...", "mn": "..."}) — see internal/i18n.
	Review         map[string]string `bson:"review" json:"review"`
	RelatedTour    string            `bson:"related_tour" json:"related_tour"`
	RelatedPartner string            `bson:"related_partner" json:"related_partner"`
	CreatedAt      time.Time         `bson:"created_at" json:"created_at"`
	UpdatedAt      time.Time         `bson:"updated_at" json:"updated_at"`
	// UserID is the tenant_users._id of whoever last created/updated this
	// record via the admin panel. Nil if never touched by an authenticated
	// tenant user.
	UserID *primitive.ObjectID `bson:"user_id,omitempty" json:"user_id,omitempty"`
	// LastEditedBy is UserID resolved to a display name, populated by the
	// service layer on read — not persisted.
	LastEditedBy *string `bson:"-" json:"lastEditedBy,omitempty"`

	// Source is the origin badge: website, tripadvisor, google or other.
	// Reviews stored before the field existed read as tripadvisor (see
	// NormalizeSource). Google reviews are only ever written by the sync.
	Source string `bson:"source,omitempty" json:"source"`
	// GoogleReviewID is the Google review resource name, unique per tenant.
	GoogleReviewID         string     `bson:"google_review_id,omitempty" json:"google_review_id,omitempty"`
	GoogleReviewerPhotoURL string     `bson:"google_reviewer_photo_url,omitempty" json:"google_reviewer_photo_url,omitempty"`
	GoogleUpdateTime       *time.Time `bson:"google_update_time,omitempty" json:"google_update_time,omitempty"`
	// Hidden keeps a review out of the public list without deleting it.
	Hidden bool `bson:"hidden,omitempty" json:"hidden"`
	// GoogleRemoved marks a synced review that Google no longer returns.
	GoogleRemoved bool `bson:"google_removed,omitempty" json:"google_removed"`
	// AlsoOnGoogle marks a non-Google review the owner says also exists on Google.
	AlsoOnGoogle bool `bson:"also_on_google,omitempty" json:"also_on_google"`
	// LinkedGoogleReviewID records which Google review a website review was
	// linked to, so a repeat sync recognises the pair instead of re-importing.
	LinkedGoogleReviewID string `bson:"linked_google_review_id,omitempty" json:"-"`
}

const (
	ReviewSourceWebsite     = "website"
	ReviewSourceTripadvisor = "tripadvisor"
	ReviewSourceGoogle      = "google"
	ReviewSourceOther       = "other"
)

// NormalizeSource maps a stored source to a known badge value. Empty or
// unknown values (every review that predates the field) read as tripadvisor.
func NormalizeSource(s string) string {
	switch s {
	case ReviewSourceWebsite, ReviewSourceTripadvisor, ReviewSourceGoogle, ReviewSourceOther:
		return s
	}
	return ReviewSourceTripadvisor
}
