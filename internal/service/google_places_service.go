package service

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.uber.org/zap"
)

const (
	placesCacheTTL      = time.Hour
	placesStaleMax      = 24 * time.Hour
	placesCacheMax      = 200
	placesReviewTextMax = 2000
	placesAuthorMax     = 100
)

var (
	// ErrPlacesNotConfigured means the API key or the tenant has no valid place id.
	ErrPlacesNotConfigured = errors.New("google places: not configured")
	// ErrPlacesUnavailable is the generic outcome of an upstream failure.
	ErrPlacesUnavailable = errors.New("google places: unavailable")
)

// placesConnStore is the slice of GoogleConnectionRepo this service uses.
type placesConnStore interface {
	Get(ctx context.Context, tenantID primitive.ObjectID) (*models.GoogleConnection, error)
}

// PlaceReview is one review as shown on the storefront.
type PlaceReview struct {
	AuthorName     string    `json:"author_name"`
	AuthorURI      string    `json:"author_uri,omitempty"`
	AuthorPhotoURL string    `json:"author_photo_url,omitempty"`
	RelativeTime   string    `json:"relative_time,omitempty"`
	Text           string    `json:"text"`
	Rating         int       `json:"rating"`
	PublishTime    time.Time `json:"publish_time"`
}

// PlacesResult is the public rating payload. Reviews is empty and ShowReviews
// false when the tenant syncs its own reviews through a Business Profile.
type PlacesResult struct {
	PlaceID         string        `json:"place_id"`
	Name            string        `json:"name"`
	MapsURI         string        `json:"maps_uri"`
	Rating          float64       `json:"rating"`
	UserRatingCount int           `json:"user_rating_count"`
	Reviews         []PlaceReview `json:"reviews"`
	ShowReviews     bool          `json:"show_reviews"`
}

type placesCacheEntry struct {
	place *GooglePlace
	at    time.Time
}

// GooglePlacesService serves a tenant's Google rating and reviews from the
// Places API, using the place id tenantcore holds for the tenant. The cache is in memory only;
// nothing from Google is persisted.
type GooglePlacesService struct {
	client PlacesClient // nil: no API key, the rating feature is off
	conns  placesConnStore
	log    *zap.Logger
	now    func() time.Time
	ttl    time.Duration
	max    int

	mu    sync.Mutex
	cache map[string]placesCacheEntry
}

// NewGooglePlacesService builds the service. client may be nil (no API key):
// the write-review link still works.
func NewGooglePlacesService(client PlacesClient, conns placesConnStore, log *zap.Logger) *GooglePlacesService {
	if log == nil {
		log = zap.NewNop()
	}
	return &GooglePlacesService{client: client, conns: conns, log: log, now: time.Now,
		ttl: placesCacheTTL, max: placesCacheMax, cache: map[string]placesCacheEntry{}}
}

// Enabled reports whether the Places API is configured.
func (s *GooglePlacesService) Enabled() bool { return s.client != nil }

// WriteReviewURL is the public link customers use to review the business. It
// needs only a place id, not an OAuth connection. placeID is the tenant's id
// from tenantcore; when empty, a place id discovered through the Business
// Profile location is used instead.
func (s *GooglePlacesService) WriteReviewURL(ctx context.Context, tenantID primitive.ObjectID, placeID string) (string, error) {
	id := strings.TrimSpace(placeID)
	if id == "" {
		c, err := s.conns.Get(ctx, tenantID)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return "", ErrNotConnected
		}
		if err != nil {
			return "", errors.New("google places: load failed")
		}
		id = c.PlaceID
	}
	if id == "" {
		return "", ErrNotConnected
	}
	return "https://search.google.com/local/writereview?placeid=" + url.QueryEscape(id), nil
}

func truncRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Get returns the tenant's rating and reviews for lang (en|mn|ko, else en).
// placeID is the tenant's id from tenantcore; empty or malformed means the
// feature is not configured for this tenant.
func (s *GooglePlacesService) Get(ctx context.Context, tenantID primitive.ObjectID, placeID, lang string) (*PlacesResult, error) {
	if s.client == nil {
		return nil, ErrPlacesNotConfigured
	}
	placeID = strings.TrimSpace(placeID)
	if placeID == "" || !ValidPlaceID(placeID) {
		return nil, ErrPlacesNotConfigured
	}
	// The connection only says whether the tenant syncs its own reviews; no
	// connection is the normal case, not an error.
	conn, err := s.conns.Get(ctx, tenantID)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, ErrPlacesUnavailable
	}
	switch lang {
	case "en", "mn", "ko":
	default:
		lang = "en"
	}
	p, err := s.fetch(ctx, tenantID, placeID, lang)
	if err != nil {
		return nil, err
	}
	res := &PlacesResult{
		PlaceID: placeID, Name: p.Name, MapsURI: p.MapsURI,
		Rating: p.Rating, UserRatingCount: p.UserRatingCount, Reviews: []PlaceReview{},
	}
	// A token-connected, working Business Profile has its own synced reviews.
	own := conn != nil && conn.RefreshTokenEnc != "" && !conn.NeedsReconnect
	res.ShowReviews = !own
	if res.ShowReviews {
		for _, r := range p.Reviews {
			res.Reviews = append(res.Reviews, PlaceReview{
				AuthorName: truncRunes(r.AuthorName, placesAuthorMax), AuthorURI: r.AuthorURI,
				AuthorPhotoURL: r.AuthorPhotoURL, RelativeTime: r.RelativeTime,
				Text: truncRunes(r.Text, placesReviewTextMax), Rating: r.Rating, PublishTime: r.PublishTime,
			})
		}
	}
	return res, nil
}

// fetch returns the cached place or loads it. A stale entry (under 24 h) is
// served when the upstream fails.
func (s *GooglePlacesService) fetch(ctx context.Context, tenantID primitive.ObjectID, placeID, lang string) (*GooglePlace, error) {
	key := tenantID.Hex() + "|" + placeID + "|" + lang
	now := s.now()
	s.mu.Lock()
	e, ok := s.cache[key]
	s.mu.Unlock()
	if ok && now.Sub(e.at) < s.ttl {
		return e.place, nil
	}
	p, err := s.client.GetPlace(ctx, placeID, lang)
	if err != nil {
		// err text is not logged: only the outcome.
		s.log.Warn("google places fetch failed", zap.String("outcome", "upstream_error"))
		if ok && now.Sub(e.at) < placesStaleMax {
			return e.place, nil
		}
		return nil, ErrPlacesUnavailable
	}
	s.mu.Lock()
	if len(s.cache) >= s.max {
		s.evictLocked(now)
	}
	s.cache[key] = placesCacheEntry{place: p, at: now}
	s.mu.Unlock()
	return p, nil
}

// evictLocked drops entries past the stale limit, then the oldest one if the
// cache is still full.
func (s *GooglePlacesService) evictLocked(now time.Time) {
	var oldestKey string
	var oldest time.Time
	for k, e := range s.cache {
		if now.Sub(e.at) >= placesStaleMax {
			delete(s.cache, k)
			continue
		}
		if oldestKey == "" || e.at.Before(oldest) {
			oldestKey, oldest = k, e.at
		}
	}
	if len(s.cache) >= s.max && oldestKey != "" {
		delete(s.cache, oldestKey)
	}
}
