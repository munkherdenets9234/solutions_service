package service

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/eandstravel/digitalservice/internal/models"
)

const (
	googleReviewerNameMax = 100
	googleCommentMax      = 5000
	googleDefaultName     = "Google user"
)

// GoogleReview carries the Google Business Profile v4 review fields the sync uses.
type GoogleReview struct {
	Name             string
	ReviewerName     string
	ReviewerPhotoURL string
	StarRating       string
	Comment          string
	CreateTime       time.Time
	UpdateTime       time.Time
}

var googleStars = map[string]int{"ONE": 1, "TWO": 2, "THREE": 3, "FOUR": 4, "FIVE": 5}

// MapGoogleReview converts a Google review into a Review. Text is stored
// verbatim (escaping is a render concern), only length-capped by rune.
func MapGoogleReview(g GoogleReview) (*models.Review, error) {
	star, ok := googleStars[g.StarRating]
	if !ok {
		return nil, fmt.Errorf("unknown google star rating")
	}
	name := truncateRunes(strings.TrimSpace(g.ReviewerName), googleReviewerNameMax)
	if name == "" {
		name = googleDefaultName
	}
	text := truncateRunes(g.Comment, googleCommentMax)
	review := map[string]string{}
	if strings.TrimSpace(text) != "" {
		review[detectReviewLocale(text)] = text
	}
	r := &models.Review{
		RelatedCustomer:        name,
		Star:                   star,
		Review:                 review,
		Source:                 models.ReviewSourceGoogle,
		GoogleReviewID:         g.Name,
		GoogleReviewerPhotoURL: g.ReviewerPhotoURL,
		CreatedAt:              g.CreateTime,
		UpdatedAt:              g.UpdateTime,
	}
	if !g.UpdateTime.IsZero() {
		u := g.UpdateTime
		r.GoogleUpdateTime = &u
	}
	return r, nil
}

// detectReviewLocale picks a supported locale key (en, mn, ko) from the script.
func detectReviewLocale(s string) string {
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Cyrillic, r):
			return "mn"
		case unicode.Is(unicode.Hangul, r):
			return "ko"
		}
	}
	return "en"
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func normalizeReviewText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// MatchWebsiteReview returns the candidate with the same normalized name,
// star and text as g (case and whitespace insensitive), or nil.
func MatchWebsiteReview(g *models.Review, candidates []*models.Review) *models.Review {
	if g == nil {
		return nil
	}
	name := normalizeReviewText(g.RelatedCustomer)
	texts := map[string]bool{}
	for _, v := range g.Review {
		texts[normalizeReviewText(v)] = true
	}
	for _, c := range candidates {
		if c == nil || c.Star != g.Star || normalizeReviewText(c.RelatedCustomer) != name {
			continue
		}
		if len(c.Review) == 0 && len(texts) == 0 {
			return c
		}
		for _, v := range c.Review {
			if texts[normalizeReviewText(v)] {
				return c
			}
		}
	}
	return nil
}
