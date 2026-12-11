package service

import (
	"context"
	"sync"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"github.com/eandstravel/digitalservice/internal/repository"
	"github.com/eandstravel/digitalservice/pkg/secretbox"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// ---- fakes ----

type fakeGoogle struct {
	pages        [][]GoogleReview
	failPage     int // 1-based page that fails; 0 = none
	failErr      error
	tokenErr     error
	locations    []GoogleLocation
	exchangeTok  string
	accessCalls  int
	reviewCalls  int
	exchangeCode string
	onReviews    func(ctx context.Context) error
}

func (f *fakeGoogle) AuthURL(state string) string { return "https://g.example/auth?state=" + state }
func (f *fakeGoogle) Exchange(_ context.Context, code string) (string, error) {
	f.exchangeCode = code
	return f.exchangeTok, nil
}
func (f *fakeGoogle) AccessToken(_ context.Context, _ string) (string, error) {
	f.accessCalls++
	if f.tokenErr != nil {
		return "", f.tokenErr
	}
	return "access", nil
}
func (f *fakeGoogle) ListLocations(_ context.Context, _ string) ([]GoogleLocation, error) {
	return f.locations, nil
}
func (f *fakeGoogle) ListReviews(ctx context.Context, _, _, _, pageToken string) ([]GoogleReview, string, error) {
	f.reviewCalls++
	if f.onReviews != nil {
		if err := f.onReviews(ctx); err != nil {
			return nil, "", err
		}
	}
	idx := 0
	if pageToken != "" {
		idx = int(pageToken[1] - '0')
	}
	if f.failPage == idx+1 {
		return nil, "", f.failErr
	}
	next := ""
	if idx+1 < len(f.pages) {
		next = "p" + string(rune('0'+idx+1))
	}
	return f.pages[idx], next, nil
}

type fakeConns struct {
	conn *models.GoogleConnection
}

func (f *fakeConns) Get(_ context.Context, tenantID primitive.ObjectID) (*models.GoogleConnection, error) {
	if f.conn == nil || f.conn.TenantID != tenantID {
		return nil, mongo.ErrNoDocuments
	}
	c := *f.conn
	return &c, nil
}
func (f *fakeConns) Upsert(_ context.Context, c *models.GoogleConnection) error {
	cp := *c
	cp.NeedsReconnect = false
	cp.LastError = ""
	if f.conn != nil {
		cp.LastSyncOK, cp.LastSyncedCount, cp.LastSyncAt = f.conn.LastSyncOK, f.conn.LastSyncedCount, f.conn.LastSyncAt
	}
	f.conn = &cp
	return nil
}
func (f *fakeConns) SetStatus(_ context.Context, _ primitive.ObjectID, ok bool, msg string, count int, nr bool) error {
	now := time.Now()
	f.conn.LastSyncAt, f.conn.LastSyncOK, f.conn.LastError, f.conn.LastSyncedCount, f.conn.NeedsReconnect = &now, ok, msg, count, nr
	return nil
}
func (f *fakeConns) Delete(_ context.Context, _ primitive.ObjectID) error {
	f.conn = nil
	return nil
}

type fakeReviews struct {
	google  map[string]*models.Review // by google id
	website []*models.Review
	removed int
	upserts int
}

func newFakeReviews() *fakeReviews { return &fakeReviews{google: map[string]*models.Review{}} }

func (f *fakeReviews) UpsertGoogle(_ context.Context, _ primitive.ObjectID, rev *models.Review) (bool, error) {
	f.upserts++
	cp := *rev
	_, existed := f.google[rev.GoogleReviewID]
	cp.GoogleRemoved = false
	f.google[rev.GoogleReviewID] = &cp
	return !existed, nil
}
func (f *fakeReviews) MarkGoogleRemoved(_ context.Context, _ primitive.ObjectID, keep []string) (int64, error) {
	set := map[string]bool{}
	for _, k := range keep {
		set[k] = true
	}
	var n int64
	for id, r := range f.google {
		if !set[id] && !r.GoogleRemoved {
			r.GoogleRemoved = true
			n++
		}
	}
	f.removed += int(n)
	return n, nil
}
func (f *fakeReviews) FindWebsiteMatches(_ context.Context, _ primitive.ObjectID, name string, star int) ([]*models.Review, error) {
	var out []*models.Review
	for _, w := range f.website {
		if !w.AlsoOnGoogle && w.Star == star && strings.EqualFold(w.RelatedCustomer, name) {
			out = append(out, w)
		}
	}
	return out, nil
}
func (f *fakeReviews) LinkGoogleReview(_ context.Context, _, id primitive.ObjectID, gid string) error {
	for _, w := range f.website {
		if w.ID == id {
			w.AlsoOnGoogle, w.LinkedGoogleReviewID = true, gid
		}
	}
	return nil
}
func (f *fakeReviews) GoogleReviewStates(_ context.Context, _ primitive.ObjectID) (map[string]repository.GoogleReviewState, error) {
	out := map[string]repository.GoogleReviewState{}
	for id, r := range f.google {
		out[id] = repository.GoogleReviewState{UpdateTime: r.GoogleUpdateTime, Removed: r.GoogleRemoved}
	}
	for _, w := range f.website {
		if w.LinkedGoogleReviewID != "" {
			out[w.LinkedGoogleReviewID] = repository.GoogleReviewState{Linked: true}
		}
	}
	return out, nil
}

// ---- helpers ----

type gsEnv struct {
	svc     *GoogleReviewService
	client  *fakeGoogle
	conns   *fakeConns
	reviews *fakeReviews
	box     *secretbox.Box
	logs    *observer.ObservedLogs
	tenant  primitive.ObjectID
	user    primitive.ObjectID
	token   string
	now     time.Time
}

func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func newGSEnv(t *testing.T) *gsEnv {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	box, err := secretbox.New(key)
	if err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zap.DebugLevel)
	e := &gsEnv{
		client: &fakeGoogle{locations: []GoogleLocation{{AccountID: "accounts/1", LocationID: "locations/9", Title: "HQ", PlaceID: "PLACE1"}}},
		conns:  &fakeConns{}, reviews: newFakeReviews(), box: box, logs: logs,
		tenant: primitive.NewObjectID(), user: primitive.NewObjectID(),
		token: "rt-" + randHex(t, 12), now: time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC),
	}
	e.client.exchangeTok = e.token
	e.svc = NewGoogleReviewService(e.client, e.conns, e.reviews, box, zap.New(core))
	e.svc.now = func() time.Time { return e.now }
	return e
}

// connect stores a selected-location connection through the real flow.
func (e *gsEnv) connect(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	u, err := e.svc.AuthURL(e.tenant, e.user)
	if err != nil {
		t.Fatal(err)
	}
	state := u[strings.Index(u, "state=")+len("state="):]
	if _, err := e.svc.Callback(ctx, e.tenant, e.user, "code", state); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SelectLocation(ctx, e.tenant, "accounts/1", "locations/9"); err != nil {
		t.Fatal(err)
	}
}

func gr(id, name, stars, text string, upd time.Time) GoogleReview {
	return GoogleReview{Name: id, ReviewerName: name, StarRating: stars, Comment: text, CreateTime: upd, UpdateTime: upd}
}

func (e *gsEnv) allLogs() string {
	var b strings.Builder
	for _, en := range e.logs.All() {
		b.WriteString(en.Message)
		for k, v := range en.ContextMap() {
			b.WriteString(k)
			b.WriteString(" ")
			b.WriteString(toStr(v))
		}
	}
	return b.String()
}

func toStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// ---- sync tests ----

func TestGoogleReviewServiceFirstSyncImportsThenIdempotent(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	ctx := context.Background()
	t0 := e.now
	e.client.pages = [][]GoogleReview{
		{gr("accounts/1/locations/9/reviews/a", "Ann", "FIVE", "great", t0), gr("accounts/1/locations/9/reviews/b", "Bo", "FOUR", "good", t0)},
		{gr("accounts/1/locations/9/reviews/c", "Cy", "ONE", "", t0)},
	}
	res, err := e.svc.SyncTenant(ctx, e.tenant)
	if err != nil {
		t.Fatal(err)
	}
	if res != (SyncResult{Imported: 3}) {
		t.Fatalf("res = %+v", res)
	}
	if !e.conns.conn.LastSyncOK || e.conns.conn.LastSyncedCount != 3 || e.conns.conn.LastError != "" {
		t.Fatalf("status %+v", e.conns.conn)
	}
	upserts := e.reviews.upserts
	res, err = e.svc.SyncTenant(ctx, e.tenant)
	if err != nil {
		t.Fatal(err)
	}
	if res != (SyncResult{}) {
		t.Fatalf("second res = %+v", res)
	}
	if e.reviews.upserts != upserts {
		t.Fatal("unchanged reviews were re-written")
	}
}

func TestGoogleReviewServiceChangedUpdateTimeUpdatesText(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	ctx := context.Background()
	id := "accounts/1/locations/9/reviews/a"
	e.client.pages = [][]GoogleReview{{gr(id, "Ann", "FIVE", "great", e.now)}}
	if _, err := e.svc.SyncTenant(ctx, e.tenant); err != nil {
		t.Fatal(err)
	}
	e.client.pages = [][]GoogleReview{{gr(id, "Ann", "FIVE", "edited", e.now.Add(time.Hour))}}
	res, err := e.svc.SyncTenant(ctx, e.tenant)
	if err != nil || res != (SyncResult{Updated: 1}) {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := e.reviews.google[id].Review["en"]; got != "edited" {
		t.Fatalf("text = %q", got)
	}
}

func TestGoogleReviewServiceAbsentReviewMarkedRemovedAndRestored(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	ctx := context.Background()
	a, b := "accounts/1/locations/9/reviews/a", "accounts/1/locations/9/reviews/b"
	ra, rb := gr(a, "Ann", "FIVE", "x", e.now), gr(b, "Bo", "FIVE", "y", e.now)
	e.client.pages = [][]GoogleReview{{ra, rb}}
	if _, err := e.svc.SyncTenant(ctx, e.tenant); err != nil {
		t.Fatal(err)
	}
	e.client.pages = [][]GoogleReview{{ra}}
	res, err := e.svc.SyncTenant(ctx, e.tenant)
	if err != nil || res.Removed != 1 || !e.reviews.google[b].GoogleRemoved || e.reviews.google[a].GoogleRemoved {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	// It comes back with the same updateTime: must be restored.
	e.client.pages = [][]GoogleReview{{ra, rb}}
	res, err = e.svc.SyncTenant(ctx, e.tenant)
	if err != nil || res.Updated != 1 || e.reviews.google[b].GoogleRemoved {
		t.Fatalf("restore res=%+v err=%v removed=%v", res, err, e.reviews.google[b].GoogleRemoved)
	}
}

func TestGoogleReviewServicePageFailureAbortsWithZeroRemovals(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	ctx := context.Background()
	a, b := "accounts/1/locations/9/reviews/a", "accounts/1/locations/9/reviews/b"
	e.client.pages = [][]GoogleReview{{gr(a, "Ann", "FIVE", "x", e.now)}, {gr(b, "Bo", "FIVE", "y", e.now)}}
	if _, err := e.svc.SyncTenant(ctx, e.tenant); err != nil {
		t.Fatal(err)
	}
	// Page 2 fails; page 1 no longer lists "a" so a partial list would remove it.
	e.client.pages = [][]GoogleReview{{gr("accounts/1/locations/9/reviews/z", "Zed", "FIVE", "z", e.now)}, nil}
	e.client.failPage = 2
	e.client.failErr = errors.New("upstream said " + e.token)
	upserts := e.reviews.upserts
	_, err := e.svc.SyncTenant(ctx, e.tenant)
	if err == nil {
		t.Fatal("want error")
	}
	if e.reviews.removed != 0 || e.reviews.google[a].GoogleRemoved || e.reviews.google[b].GoogleRemoved {
		t.Fatal("partial fetch removed reviews")
	}
	if e.reviews.upserts != upserts || e.reviews.google["accounts/1/locations/9/reviews/z"] != nil {
		t.Fatal("partial fetch wrote reviews")
	}
	c := e.conns.conn
	if c.LastSyncOK || c.NeedsReconnect || c.LastError != "sync failed" {
		t.Fatalf("status %+v", c)
	}
	if strings.Contains(err.Error(), e.token) || strings.Contains(c.LastError, e.token) || strings.Contains(e.allLogs(), e.token) {
		t.Fatal("token leaked through error, status or logs")
	}
}

func TestGoogleReviewServiceInvalidGrantNeedsReconnectAndStops(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	ctx := context.Background()
	e.client.tokenErr = ErrGoogleInvalidGrant
	_, err := e.svc.SyncTenant(ctx, e.tenant)
	if err == nil {
		t.Fatal("want error")
	}
	c := e.conns.conn
	if !c.NeedsReconnect || c.LastSyncOK || c.LastError != "reconnect required" {
		t.Fatalf("status %+v", c)
	}
	calls := e.client.accessCalls
	if _, err := e.svc.SyncTenant(ctx, e.tenant); err == nil {
		t.Fatal("want error while reconnect needed")
	}
	if e.client.accessCalls != calls || e.client.reviewCalls != 0 {
		t.Fatal("Google was called for a tenant that needs reconnect")
	}
}

func TestGoogleReviewServiceWebsiteMatchLinkedNotInserted(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	ctx := context.Background()
	web := &models.Review{ID: primitive.NewObjectID(), RelatedCustomer: "Ann Lee", Star: 5, Source: models.ReviewSourceWebsite, Review: map[string]string{"en": "Great  trip"}}
	other := &models.Review{ID: primitive.NewObjectID(), RelatedCustomer: "Ann Lee", Star: 5, Source: models.ReviewSourceWebsite, Review: map[string]string{"en": "different text"}}
	e.reviews.website = []*models.Review{other, web}
	gid := "accounts/1/locations/9/reviews/a"
	e.client.pages = [][]GoogleReview{{gr(gid, "ann lee", "FIVE", "great trip", e.now)}}
	res, err := e.svc.SyncTenant(ctx, e.tenant)
	if err != nil || res != (SyncResult{Linked: 1}) {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !web.AlsoOnGoogle || other.AlsoOnGoogle || len(e.reviews.google) != 0 {
		t.Fatalf("link wrong: web=%v other=%v google=%d", web.AlsoOnGoogle, other.AlsoOnGoogle, len(e.reviews.google))
	}
	// A repeat sync must not insert the Google copy now that the match is linked.
	res, err = e.svc.SyncTenant(ctx, e.tenant)
	if err != nil || res != (SyncResult{}) || len(e.reviews.google) != 0 {
		t.Fatalf("repeat res=%+v err=%v google=%d", res, err, len(e.reviews.google))
	}
}

func TestGoogleReviewServiceSyncRequiresLocation(t *testing.T) {
	e := newGSEnv(t)
	if _, err := e.svc.SyncTenant(context.Background(), e.tenant); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("no connection: %v", err)
	}
	u, _ := e.svc.AuthURL(e.tenant, e.user)
	if _, err := e.svc.Callback(context.Background(), e.tenant, e.user, "c", u[strings.Index(u, "state=")+6:]); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SyncTenant(context.Background(), e.tenant); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("no location: %v", err)
	}
	if e.client.reviewCalls != 0 {
		t.Fatal("Google called without a location")
	}
}

// ---- OAuth state ----

func stateOf(t *testing.T, e *gsEnv, tenant, user primitive.ObjectID) string {
	t.Helper()
	u, err := e.svc.AuthURL(tenant, user)
	if err != nil {
		t.Fatal(err)
	}
	return u[strings.Index(u, "state=")+len("state="):]
}

func TestGoogleReviewServiceStateRejections(t *testing.T) {
	e := newGSEnv(t)
	ctx := context.Background()
	good := stateOf(t, e, e.tenant, e.user)

	tamper := func(s string) string {
		b := []byte(s)
		i := len(b) - 3
		if b[i] == 'A' {
			b[i] = 'B'
		} else {
			b[i] = 'A'
		}
		return string(b)
	}
	payload := good[:strings.Index(good, ".")]
	cases := map[string]string{
		"tampered signature": tamper(good),
		"no signature":       payload,
		"garbage":            "not-a-state",
		"empty":              "",
		"payload swapped":    base64.RawURLEncoding.EncodeToString([]byte(primitive.NewObjectID().Hex()+"|"+e.user.Hex()+"|9999999999")) + good[strings.Index(good, "."):],
	}
	for name, st := range cases {
		_, err := e.svc.Callback(ctx, e.tenant, e.user, "code", st)
		if !errors.Is(err, ErrInvalidOAuthState) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// Other tenant and other user are rejected with the same generic error.
	if _, err := e.svc.Callback(ctx, primitive.NewObjectID(), e.user, "code", good); !errors.Is(err, ErrInvalidOAuthState) {
		t.Errorf("other tenant: %v", err)
	}
	if _, err := e.svc.Callback(ctx, e.tenant, primitive.NewObjectID(), "code", good); !errors.Is(err, ErrInvalidOAuthState) {
		t.Errorf("other user: %v", err)
	}
	// Expired (just past 10 minutes).
	e.now = e.now.Add(10*time.Minute + time.Second)
	if _, err := e.svc.Callback(ctx, e.tenant, e.user, "code", good); !errors.Is(err, ErrInvalidOAuthState) {
		t.Errorf("expired: %v", err)
	}
	if e.client.exchangeCode != "" {
		t.Fatal("code exchanged despite rejected state")
	}
	if e.conns.conn != nil {
		t.Fatal("connection stored despite rejected state")
	}
	// A valid state still works just before expiry.
	e.now = e.now.Add(-2 * time.Second)
	if _, err := e.svc.Callback(ctx, e.tenant, e.user, "code", good); err != nil {
		t.Fatalf("valid state: %v", err)
	}
}

func TestGoogleReviewServiceStateSignedWithKey(t *testing.T) {
	e := newGSEnv(t)
	s := stateOf(t, e, e.tenant, e.user)
	other := newGSEnv(t) // different random key
	other.now = e.now
	if _, err := other.svc.Callback(context.Background(), e.tenant, e.user, "c", s); !errors.Is(err, ErrInvalidOAuthState) {
		t.Fatalf("state verified under another key: %v", err)
	}
}

// ---- secrets ----

func TestGoogleReviewServiceRefreshTokenStoredEncryptedOnly(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	enc := e.conns.conn.RefreshTokenEnc
	if enc == "" || enc == e.token || strings.Contains(enc, e.token) {
		t.Fatalf("token stored in the clear: %q", enc)
	}
	if got, err := e.box.Open(enc); err != nil || got != e.token {
		t.Fatalf("round trip: %v", err)
	}
	st, err := e.svc.Status(context.Background(), e.tenant)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(toJSONish(st)), e.token) || strings.Contains(e.allLogs(), e.token) {
		t.Fatal("token surfaced in status or logs")
	}
}

func toJSONish(st *GoogleStatus) string {
	return st.AccountID + st.LocationID + st.LastError
}

// ---- connect / select / status / disconnect / url ----

func TestGoogleReviewServiceCallbackReturnsLocationsAndSelectValidates(t *testing.T) {
	e := newGSEnv(t)
	ctx := context.Background()
	locs, err := e.svc.Callback(ctx, e.tenant, e.user, "code", stateOf(t, e, e.tenant, e.user))
	if err != nil || len(locs) != 1 || locs[0].LocationID != "locations/9" {
		t.Fatalf("locs=%v err=%v", locs, err)
	}
	if e.client.exchangeCode != "code" {
		t.Fatal("code not exchanged")
	}
	if err := e.svc.SelectLocation(ctx, e.tenant, "accounts/1", "locations/404"); !errors.Is(err, ErrLocationNotFound) {
		t.Fatalf("unknown location: %v", err)
	}
	if err := e.svc.SelectLocation(ctx, primitive.NewObjectID(), "accounts/1", "locations/9"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("other tenant: %v", err)
	}
	if err := e.svc.SelectLocation(ctx, e.tenant, "accounts/1", "locations/9"); err != nil {
		t.Fatal(err)
	}
	st, err := e.svc.Status(ctx, e.tenant)
	if err != nil || !st.Connected || !st.LocationSelected || e.conns.conn.PlaceID != "PLACE1" {
		t.Fatalf("status %+v err=%v", st, err)
	}
}

func TestGoogleReviewServiceWriteReviewURLAndDisconnect(t *testing.T) {
	e := newGSEnv(t)
	ctx := context.Background()
	if _, err := e.svc.WriteReviewURL(ctx, e.tenant, ""); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("unconnected: %v", err)
	}
	// The tenantcore place id works with no connection at all.
	if u, err := e.svc.WriteReviewURL(ctx, e.tenant, " ChIJcore00001 "); err != nil || u != "https://search.google.com/local/writereview?placeid=ChIJcore00001" {
		t.Fatalf("identity url=%q err=%v", u, err)
	}
	e.connect(t)
	// Business Profile place id is only the fallback.
	u, err := e.svc.WriteReviewURL(ctx, e.tenant, "")
	if err != nil || u != "https://search.google.com/local/writereview?placeid=PLACE1" {
		t.Fatalf("url=%q err=%v", u, err)
	}
	if u, err := e.svc.WriteReviewURL(ctx, e.tenant, "ChIJcore00001"); err != nil || !strings.HasSuffix(u, "placeid=ChIJcore00001") {
		t.Fatalf("identity must win: url=%q err=%v", u, err)
	}
	e.reviews.google["g"] = &models.Review{GoogleReviewID: "g"}
	if err := e.svc.Disconnect(ctx, e.tenant); err != nil {
		t.Fatal(err)
	}
	if e.reviews.google["g"] == nil || e.reviews.google["g"].GoogleRemoved {
		t.Fatal("disconnect touched imported reviews")
	}
	st, err := e.svc.Status(ctx, e.tenant)
	if err != nil || st.Connected {
		t.Fatalf("status after disconnect %+v err=%v", st, err)
	}
	if _, err := e.svc.WriteReviewURL(ctx, e.tenant, ""); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("after disconnect: %v", err)
	}
	if err := e.svc.Disconnect(ctx, e.tenant); err != nil {
		t.Fatalf("second disconnect: %v", err)
	}
}

func TestGoogleReviewServiceEmptyFetchDoesNotRemoveStoredReviews(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	ctx := context.Background()
	id := "accounts/1/locations/9/reviews/a"
	e.client.pages = [][]GoogleReview{{gr(id, "Ann", "FIVE", "x", e.now)}}
	if _, err := e.svc.SyncTenant(ctx, e.tenant); err != nil {
		t.Fatal(err)
	}
	e.client.pages = [][]GoogleReview{{}}
	res, err := e.svc.SyncTenant(ctx, e.tenant)
	if err != nil || res.Removed != 0 || e.reviews.google[id].GoogleRemoved {
		t.Fatalf("res=%+v err=%v removed=%v", res, err, e.reviews.google[id].GoogleRemoved)
	}
	if !e.conns.conn.LastSyncOK {
		t.Fatal("empty fetch should still record a successful sync")
	}
}

func TestGoogleReviewServiceConcurrentSyncRejected(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	ctx := context.Background()
	e.client.pages = [][]GoogleReview{{}}
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.client.onReviews = func(context.Context) error {
		once.Do(func() { close(started) })
		<-release
		return nil
	}
	done := make(chan error, 1)
	go func() { _, err := e.svc.SyncTenant(ctx, e.tenant); done <- err }()
	<-started
	if _, err := e.svc.SyncTenant(ctx, e.tenant); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("second sync: %v", err)
	}
	// A different tenant is not blocked by the guard.
	if _, err := e.svc.SyncTenant(ctx, primitive.NewObjectID()); errors.Is(err, ErrSyncInProgress) {
		t.Fatal("guard leaked across tenants")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first sync: %v", err)
	}
	// Guard is released afterwards.
	if _, err := e.svc.SyncTenant(ctx, e.tenant); err != nil {
		t.Fatalf("after release: %v", err)
	}
}

func TestGoogleReviewServiceSyncDeadline(t *testing.T) {
	e := newGSEnv(t)
	e.connect(t)
	if e.svc.budget != 2*time.Minute {
		t.Fatalf("default budget = %v", e.svc.budget)
	}
	e.svc.budget = 50 * time.Millisecond
	e.client.pages = [][]GoogleReview{{}}
	e.client.onReviews = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	start := time.Now()
	_, err := e.svc.SyncTenant(context.Background(), e.tenant)
	if !errors.Is(err, ErrSyncFailed) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("deadline not enforced")
	}
	c := e.conns.conn
	if c.LastSyncOK || c.LastError != "sync failed" || c.NeedsReconnect {
		t.Fatalf("status %+v (must be recorded despite the expired sync context)", c)
	}
}

func TestGoogleReviewServicePlaceIDOnlyDocument(t *testing.T) {
	e := newGSEnv(t)
	ctx := context.Background()
	e.conns.conn = &models.GoogleConnection{TenantID: e.tenant, PlaceID: "ChIJmanual0001"}
	st, err := e.svc.Status(ctx, e.tenant)
	if err != nil || st.Connected {
		t.Fatalf("status %+v err=%v", st, err)
	}
	if u, err := e.svc.WriteReviewURL(ctx, e.tenant, ""); err != nil || !strings.HasSuffix(u, "placeid=ChIJmanual0001") {
		t.Fatalf("url=%q err=%v", u, err)
	}
	if _, err := e.svc.SyncTenant(ctx, e.tenant); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("sync: %v", err)
	}
}

func TestGoogleReviewServiceSelectLocationKeepsStoredPlaceID(t *testing.T) {
	e := newGSEnv(t)
	ctx := context.Background()
	e.client.locations[0].PlaceID = ""
	e.connect(t)
	e.conns.conn.PlaceID = "ChIJmanual0001"
	if err := e.svc.SelectLocation(ctx, e.tenant, "accounts/1", "locations/9"); err != nil {
		t.Fatal(err)
	}
	if e.conns.conn.PlaceID != "ChIJmanual0001" {
		t.Fatalf("place id wiped: %q", e.conns.conn.PlaceID)
	}
}
