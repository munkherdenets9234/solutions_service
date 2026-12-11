package service

import (
	"strings"
	"testing"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
)

func TestMapGoogleReviewStars(t *testing.T) {
	for s, want := range map[string]int{"ONE": 1, "TWO": 2, "THREE": 3, "FOUR": 4, "FIVE": 5} {
		got, err := MapGoogleReview(GoogleReview{Name: "n/" + s, ReviewerName: "A", StarRating: s, Comment: "ok"})
		if err != nil || got.Star != want {
			t.Fatalf("%s: got %v err %v", s, got, err)
		}
		if got.Source != models.ReviewSourceGoogle || got.GoogleReviewID != "n/"+s {
			t.Fatalf("%s: bad source/id %+v", s, got)
		}
	}
}

func TestMapGoogleReviewUnknownStar(t *testing.T) {
	if _, err := MapGoogleReview(GoogleReview{StarRating: "STAR_RATING_UNSPECIFIED"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestMapGoogleReviewEmptyComment(t *testing.T) {
	got, err := MapGoogleReview(GoogleReview{StarRating: "FIVE", ReviewerName: "  "})
	if err != nil || len(got.Review) != 0 {
		t.Fatalf("got %+v err %v", got, err)
	}
	if got.RelatedCustomer != "Google user" {
		t.Fatalf("name %q", got.RelatedCustomer)
	}
}

func TestMapGoogleReviewScripts(t *testing.T) {
	cases := map[string]string{"Маш сайн": "mn", "정말 좋아요": "ko", "Great": "en"}
	for text, key := range cases {
		got, _ := MapGoogleReview(GoogleReview{StarRating: "FOUR", Comment: text})
		if got.Review[key] != text || len(got.Review) != 1 {
			t.Fatalf("%q: %+v", text, got.Review)
		}
	}
}

func TestMapGoogleReviewTruncation(t *testing.T) {
	got, _ := MapGoogleReview(GoogleReview{StarRating: "FIVE", Comment: strings.Repeat("я", 6000), ReviewerName: strings.Repeat("é", 150)})
	if n := len([]rune(got.Review["mn"])); n != 5000 {
		t.Fatalf("comment runes %d", n)
	}
	if n := len([]rune(got.RelatedCustomer)); n != 100 {
		t.Fatalf("name runes %d", n)
	}
}

func TestMapGoogleReviewNameUnchanged(t *testing.T) {
	got, _ := MapGoogleReview(GoogleReview{StarRating: "FIVE", ReviewerName: " <script>x</script> "})
	if got.RelatedCustomer != "<script>x</script>" {
		t.Fatalf("name %q", got.RelatedCustomer)
	}
}

func TestMapGoogleReviewTimes(t *testing.T) {
	c := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	u := c.Add(time.Hour)
	got, _ := MapGoogleReview(GoogleReview{StarRating: "FIVE", CreateTime: c, UpdateTime: u, ReviewerPhotoURL: "https://x/p.png"})
	if !got.CreatedAt.Equal(c) || got.GoogleUpdateTime == nil || !got.GoogleUpdateTime.Equal(u) || got.GoogleReviewerPhotoURL != "https://x/p.png" {
		t.Fatalf("%+v", got)
	}
}

func TestMatchWebsiteReview(t *testing.T) {
	g := &models.Review{RelatedCustomer: "Jane Doe", Star: 5, Review: map[string]string{"en": "Great   trip"}}
	web := &models.Review{RelatedCustomer: "  jane  DOE", Star: 5, Review: map[string]string{"en": "great trip"}}
	other := &models.Review{RelatedCustomer: "Jane Doe", Star: 4, Review: map[string]string{"en": "Great trip"}}
	if got := MatchWebsiteReview(g, []*models.Review{other, web}); got != web {
		t.Fatalf("got %v", got)
	}
	if got := MatchWebsiteReview(g, []*models.Review{other}); got != nil {
		t.Fatal("star mismatch must not match")
	}
	if MatchWebsiteReview(g, nil) != nil || MatchWebsiteReview(nil, []*models.Review{web}) != nil {
		t.Fatal("nil cases")
	}
}
