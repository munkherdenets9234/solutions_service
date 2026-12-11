package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newTestGoogleClient(t *testing.T, h http.Handler, hc *http.Client) GoogleClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewGoogleHTTPClient("cid", "sec"+"ret-test", "https://app.test/cb", hc, GoogleBaseURLs{
		Auth: srv.URL + "/auth", Token: srv.URL + "/token", Accounts: srv.URL + "/accounts",
		Locations: srv.URL + "/loc", Reviews: srv.URL + "/rev",
	})
}

func TestGoogleClient_AuthURL(t *testing.T) {
	c := newTestGoogleClient(t, http.NotFoundHandler(), nil)
	u, err := url.Parse(c.AuthURL("st8"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("state") != "st8" || q.Get("access_type") != "offline" || q.Get("prompt") != "consent" ||
		q.Get("scope") != "https://www.googleapis.com/auth/business.manage" || q.Get("client_id") != "cid" {
		t.Fatalf("unexpected auth query: %v", q)
	}
}

func TestGoogleClient_ExchangeAndAccessToken(t *testing.T) {
	c := newTestGoogleClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			if r.PostForm.Get("code") != "the-code" {
				w.WriteHeader(400)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"at1","refresh_token":"rt1"}`))
		case "refresh_token":
			if r.PostForm.Get("refresh_token") == "dead" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"at2"}`))
		}
	}), nil)
	ctx := context.Background()
	rt, err := c.Exchange(ctx, "the-code")
	if err != nil || rt != "rt1" {
		t.Fatalf("exchange: %q %v", rt, err)
	}
	at, err := c.AccessToken(ctx, "rt1")
	if err != nil || at != "at2" {
		t.Fatalf("access: %q %v", at, err)
	}
	if _, err := c.AccessToken(ctx, "dead"); !errors.Is(err, ErrGoogleInvalidGrant) {
		t.Fatalf("want invalid grant, got %v", err)
	}
}

func TestGoogleClient_ErrorsDoNotLeakBody(t *testing.T) {
	for _, status := range []int{400, 403, 500} {
		c := newTestGoogleClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"BODY-MARKER"}`))
		}), nil)
		_, err := c.AccessToken(context.Background(), "rt")
		if err == nil || errors.Is(err, ErrGoogleInvalidGrant) || strings.Contains(err.Error(), "BODY-MARKER") {
			t.Fatalf("status %d: bad error %v", status, err)
		}
		_, _, err = c.ListReviews(context.Background(), "at", "1", "2", "")
		if err == nil || strings.Contains(err.Error(), "BODY-MARKER") {
			t.Fatalf("status %d: bad reviews error %v", status, err)
		}
	}
}

func TestGoogleClient_ListReviewsPagesAndBearer(t *testing.T) {
	c := newTestGoogleClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path != "/rev/accounts/1/locations/2/reviews" {
			w.WriteHeader(404)
			return
		}
		if r.URL.Query().Get("pageToken") == "" {
			_, _ = w.Write([]byte(`{"reviews":[{"name":"accounts/1/locations/2/reviews/a","reviewer":{"displayName":"Ann","profilePhotoUrl":"https://p/x"},"starRating":"FIVE","comment":"great","createTime":"2026-01-02T03:04:05Z","updateTime":"2026-01-03T03:04:05Z"}],"nextPageToken":"p2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"reviews":[{"name":"accounts/1/locations/2/reviews/b","reviewer":{"displayName":"Bo"},"starRating":"ONE"}]}`))
	}), nil)
	ctx := context.Background()
	revs, next, err := c.ListReviews(ctx, "tok", "accounts/1", "locations/2", "")
	if err != nil || next != "p2" || len(revs) != 1 {
		t.Fatalf("page1: %v %q %d", err, next, len(revs))
	}
	r := revs[0]
	if r.Name != "accounts/1/locations/2/reviews/a" || r.ReviewerName != "Ann" || r.ReviewerPhotoURL != "https://p/x" ||
		r.StarRating != "FIVE" || r.Comment != "great" || r.UpdateTime.IsZero() || r.CreateTime.IsZero() {
		t.Fatalf("decode: %+v", r)
	}
	revs, next, err = c.ListReviews(ctx, "tok", "1", "2", next)
	if err != nil || next != "" || len(revs) != 1 || revs[0].Comment != "" {
		t.Fatalf("page2: %v %q %+v", err, next, revs)
	}
}

func TestGoogleClient_ListLocations(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/accounts", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"accounts":[{"name":"accounts/1"}]}`))
	})
	mux.HandleFunc("/loc/accounts/1/locations", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Query().Get("readMask") == "" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"locations":[{"name":"locations/9","title":"Shop","metadata":{"placeId":"PID"}}]}`))
	})
	c := newTestGoogleClient(t, mux, nil)
	locs, err := c.ListLocations(context.Background(), "tok")
	if err != nil || len(locs) != 1 {
		t.Fatalf("%v %v", err, locs)
	}
	if locs[0] != (GoogleLocation{AccountID: "accounts/1", LocationID: "locations/9", Title: "Shop", PlaceID: "PID"}) {
		t.Fatalf("got %+v", locs[0])
	}
}

func TestGoogleClient_Timeout(t *testing.T) {
	c := newTestGoogleClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}), &http.Client{Timeout: 50 * time.Millisecond})
	if _, err := c.AccessToken(context.Background(), "rt"); err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestGoogleClient_PageSizes(t *testing.T) {
	sizes := map[string]string{}
	mux := http.NewServeMux()
	mux.HandleFunc("/accounts", func(w http.ResponseWriter, r *http.Request) {
		sizes["accounts"] = r.URL.Query().Get("pageSize")
		_, _ = w.Write([]byte(`{"accounts":[{"name":"accounts/1"}]}`))
	})
	mux.HandleFunc("/loc/accounts/1/locations", func(w http.ResponseWriter, r *http.Request) {
		sizes["locations"] = r.URL.Query().Get("pageSize")
		_, _ = w.Write([]byte(`{"locations":[]}`))
	})
	mux.HandleFunc("/rev/accounts/1/locations/2/reviews", func(w http.ResponseWriter, r *http.Request) {
		sizes["reviews"] = r.URL.Query().Get("pageSize")
		_, _ = w.Write([]byte(`{"reviews":[]}`))
	})
	c := newTestGoogleClient(t, mux, nil)
	if _, err := c.ListLocations(context.Background(), "tok"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ListReviews(context.Background(), "tok", "accounts/1", "locations/2", ""); err != nil {
		t.Fatal(err)
	}
	if sizes["accounts"] != "20" || sizes["locations"] != "50" || sizes["reviews"] != "50" {
		t.Fatalf("page sizes = %v", sizes)
	}
}
