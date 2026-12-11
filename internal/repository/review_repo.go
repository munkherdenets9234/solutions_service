package repository

import (
	"context"
	"regexp"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type ReviewRepo struct {
	col *mongo.Collection
}

func NewReviewRepo(db *mongo.Database) *ReviewRepo {
	return &ReviewRepo{col: db.Collection("reviews")}
}

func (r *ReviewRepo) Create(ctx context.Context, tenantID primitive.ObjectID, rev *models.Review, userID *primitive.ObjectID) error {
	rev.ID = primitive.NewObjectID()
	rev.TenantID = tenantID
	rev.CreatedAt = time.Now()
	rev.UpdatedAt = time.Now()
	rev.UserID = userID
	_, err := r.col.InsertOne(ctx, rev)
	return err
}

func (r *ReviewRepo) FindAll(ctx context.Context, tenantID primitive.ObjectID, filter bson.M, page, limit int) ([]*models.Review, int64, error) {
	filter["tenant_id"] = tenantID

	total, err := r.col.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, err
	}

	skip := int64((page - 1) * limit)
	opts := options.Find().SetSkip(skip).SetLimit(int64(limit)).SetSort(bson.D{{Key: "created_at", Value: -1}})

	cur, err := r.col.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, err
	}
	defer cur.Close(ctx)

	var results []*models.Review
	if err := cur.All(ctx, &results); err != nil {
		return nil, 0, err
	}
	return results, total, nil
}

func (r *ReviewRepo) FindByID(ctx context.Context, tenantID primitive.ObjectID, id primitive.ObjectID) (*models.Review, error) {
	var rev models.Review
	err := r.col.FindOne(ctx, bson.M{"_id": id, "tenant_id": tenantID}).Decode(&rev)
	if err != nil {
		return nil, err
	}
	return &rev, nil
}

func (r *ReviewRepo) Update(ctx context.Context, tenantID primitive.ObjectID, id primitive.ObjectID, update bson.M, userID *primitive.ObjectID) error {
	stripProtectedFields(update)
	update["updated_at"] = time.Now()
	if userID != nil {
		update["user_id"] = *userID
	}
	_, err := r.col.UpdateOne(ctx, bson.M{"_id": id, "tenant_id": tenantID}, bson.M{"$set": update})
	return err
}

func (r *ReviewRepo) Delete(ctx context.Context, tenantID primitive.ObjectID, id primitive.ObjectID) (int64, error) {
	res, err := r.col.DeleteOne(ctx, bson.M{"_id": id, "tenant_id": tenantID})
	if err != nil {
		return 0, err
	}
	return res.DeletedCount, nil
}

// UpsertGoogle inserts or refreshes a synced Google review, matched on
// tenant_id + google_review_id. It never touches `hidden`, so an owner's
// decision survives every sync. inserted reports whether a new row was made.
func (r *ReviewRepo) UpsertGoogle(ctx context.Context, tenantID primitive.ObjectID, rev *models.Review) (bool, error) {
	now := time.Now()
	set := bson.M{
		"related_customer":          rev.RelatedCustomer,
		"star":                      rev.Star,
		"review":                    rev.Review,
		"google_reviewer_photo_url": rev.GoogleReviewerPhotoURL,
		"google_update_time":        rev.GoogleUpdateTime,
		"google_removed":            false,
		"updated_at":                now,
	}
	res, err := r.col.UpdateOne(ctx,
		bson.M{"tenant_id": tenantID, "google_review_id": rev.GoogleReviewID},
		bson.M{
			"$set": set,
			"$setOnInsert": bson.M{
				"_id":        primitive.NewObjectID(),
				"created_at": now,
				"source":     models.ReviewSourceGoogle,
			},
		},
		options.Update().SetUpsert(true))
	if err != nil {
		return false, err
	}
	return res.UpsertedCount > 0, nil
}

// MarkGoogleRemoved flags Google-sourced reviews whose id is not in keepIDs.
// Non-Google rows are never touched. Returns the number newly flagged.
func (r *ReviewRepo) MarkGoogleRemoved(ctx context.Context, tenantID primitive.ObjectID, keepIDs []string) (int64, error) {
	if keepIDs == nil {
		keepIDs = []string{}
	}
	res, err := r.col.UpdateMany(ctx,
		bson.M{
			"tenant_id":        tenantID,
			"source":           models.ReviewSourceGoogle,
			"google_review_id": bson.M{"$nin": keepIDs},
			"google_removed":   bson.M{"$ne": true},
		},
		bson.M{"$set": bson.M{"google_removed": true, "updated_at": time.Now()}})
	if err != nil {
		return 0, err
	}
	return res.ModifiedCount, nil
}

// FindWebsiteMatches returns website reviews by the same name (case-insensitive,
// exact) and star that are not yet marked as also on Google.
func (r *ReviewRepo) FindWebsiteMatches(ctx context.Context, tenantID primitive.ObjectID, name string, star int) ([]*models.Review, error) {
	cur, err := r.col.Find(ctx, bson.M{
		"tenant_id":        tenantID,
		"source":           models.ReviewSourceWebsite,
		"star":             star,
		"also_on_google":   bson.M{"$ne": true},
		"related_customer": primitive.Regex{Pattern: "^" + regexp.QuoteMeta(name) + "$", Options: "i"},
	})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []*models.Review
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// LinkAlsoOnGoogle marks a (non-Google) review as also present on Google.
func (r *ReviewRepo) LinkAlsoOnGoogle(ctx context.Context, tenantID primitive.ObjectID, id primitive.ObjectID) error {
	_, err := r.col.UpdateOne(ctx, bson.M{"_id": id, "tenant_id": tenantID},
		bson.M{"$set": bson.M{"also_on_google": true, "updated_at": time.Now()}})
	return err
}

// LinkGoogleReview marks a website review as also on Google and remembers which
// Google review it matched, so later syncs skip that Google review.
func (r *ReviewRepo) LinkGoogleReview(ctx context.Context, tenantID, id primitive.ObjectID, googleReviewID string) error {
	_, err := r.col.UpdateOne(ctx, bson.M{"_id": id, "tenant_id": tenantID},
		bson.M{"$set": bson.M{"also_on_google": true, "linked_google_review_id": googleReviewID, "updated_at": time.Now()}})
	return err
}

// GoogleReviewState is what a sync needs to know about a Google review it has
// already seen: its last update time, whether it is flagged removed, and
// whether it is represented by a linked website review instead of its own row.
type GoogleReviewState struct {
	UpdateTime *time.Time
	Removed    bool
	Linked     bool
}

// GoogleReviewStates maps Google review ids to their stored state for a tenant.
func (r *ReviewRepo) GoogleReviewStates(ctx context.Context, tenantID primitive.ObjectID) (map[string]GoogleReviewState, error) {
	cur, err := r.col.Find(ctx, bson.M{
		"tenant_id": tenantID,
		"$or": []bson.M{
			{"source": models.ReviewSourceGoogle},
			{"linked_google_review_id": bson.M{"$exists": true, "$ne": ""}},
		},
	}, options.Find().SetProjection(bson.M{"google_review_id": 1, "linked_google_review_id": 1, "google_update_time": 1, "google_removed": 1, "source": 1}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var rows []*models.Review
	if err := cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	out := make(map[string]GoogleReviewState, len(rows))
	for _, rv := range rows {
		if rv.Source == models.ReviewSourceGoogle {
			out[rv.GoogleReviewID] = GoogleReviewState{UpdateTime: rv.GoogleUpdateTime, Removed: rv.GoogleRemoved}
		} else if rv.LinkedGoogleReviewID != "" {
			out[rv.LinkedGoogleReviewID] = GoogleReviewState{Linked: true}
		}
	}
	return out, nil
}
