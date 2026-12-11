package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const placesSample = `{"id":"ChIJabcdefghij","displayName":{"text":"Nomad Tours","languageCode":"en"},
"rating":4.7,"userRatingCount":120,"googleMapsUri":"https://maps.google.com/?cid=1",
"reviews":[{"name":"places/x/reviews/1","relativePublishTimeDescription":"a month ago","rating":5,
"text":{"text":"Great trip","languageCode":"en"},"authorAttribution":{"displayName":"Ann","uri":"https://maps.google.com/u/1","photoUri":"https://lh3.example/p.jpg"},
"publishTime":"2026-11-01T10:00:00.123456Z"}]}`

func TestPlacesClient_RequestAndParse(t *testing.T) {
	key := "key-" + strings.Repeat("z", 12)
	var gotPath, gotLang, gotKey, gotMask string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotLang = r.URL.Path, r.URL.Query().Get("languageCode")
		gotKey, gotMask = r.Header.Get("X-Goog-Api-Key"), r.Header.Get("X-Goog-FieldMask")
		_, _ = w.Write([]byte(placesSample))
	}))
	defer srv.Close()
	c := NewPlacesHTTPClient(key, srv.URL, nil)
	p, err := c.GetPlace(context.Background(), "ChIJabcdefghij", "mn")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/places/ChIJabcdefghij" || gotLang != "mn" || gotKey != key || gotMask != "id,displayName,rating,userRatingCount,googleMapsUri,reviews" {
		t.Fatalf("path=%q lang=%q mask=%q keyOK=%v", gotPath, gotLang, gotMask, gotKey == key)
	}
	if p.Name != "Nomad Tours" || p.Rating != 4.7 || p.UserRatingCount != 120 || p.MapsURI == "" || len(p.Reviews) != 1 {
		t.Fatalf("got %+v", p)
	}
	r := p.Reviews[0]
	if r.AuthorName != "Ann" || r.AuthorURI == "" || r.AuthorPhotoURL == "" || r.RelativeTime != "a month ago" || r.Text != "Great trip" || r.Rating != 5 || r.PublishTime.IsZero() {
		t.Fatalf("review %+v", r)
	}
	// Unknown language falls back to en.
	if _, err := c.GetPlace(context.Background(), "ChIJabcdefghij", "xx&evil=1"); err != nil || gotLang != "en" {
		t.Fatalf("lang=%q err=%v", gotLang, err)
	}
}

func TestPlacesClient_BadPlaceIDMakesNoRequest(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&hits, 1) }))
	defer srv.Close()
	c := NewPlacesHTTPClient("k", srv.URL, nil)
	for _, id := range []string{"", "short", "../../etc/passwd/xx", "ChIJ abcdefghij", "ChIJabcdefghij?x=1", strings.Repeat("a", 201)} {
		if _, err := c.GetPlace(context.Background(), id, "en"); err == nil {
			t.Errorf("id %q accepted", id)
		}
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Fatalf("%d requests were made", hits)
	}
}

func TestPlacesClient_ErrorsLeakNothing(t *testing.T) {
	key := "key-" + strings.Repeat("q", 12)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("SECRET-UPSTREAM-BODY " + r.Header.Get("X-Goog-Api-Key")))
	}))
	c := NewPlacesHTTPClient(key, srv.URL, nil)
	_, err := c.GetPlace(context.Background(), "ChIJabcdefghij", "en")
	if err == nil || strings.Contains(err.Error(), "SECRET-UPSTREAM-BODY") || strings.Contains(err.Error(), key) {
		t.Fatalf("err = %v", err)
	}
	srv.Close() // connection refused path
	_, err = c.GetPlace(context.Background(), "ChIJabcdefghij", "en")
	if err == nil || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("err = %v", err)
	}
}

func TestPlacesClient_BadJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>nope")) }))
	defer srv.Close()
	if _, err := NewPlacesHTTPClient("k", srv.URL, nil).GetPlace(context.Background(), "ChIJabcdefghij", "en"); err == nil {
		t.Fatal("want error")
	}
}
