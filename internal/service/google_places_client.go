package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	placesDefaultBase = "https://places.googleapis.com/v1"
	placesFieldMask   = "id,displayName,rating,userRatingCount,googleMapsUri,reviews"
	placesTimeout     = 10 * time.Second
	placesMaxBody     = 1 << 20 // 1 MiB
)

var placeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{10,200}$`)

// ValidPlaceID reports whether s has the shape of a Google place id. It is the
// only gate before an id is stored or put into a URL.
func ValidPlaceID(s string) bool { return placeIDPattern.MatchString(s) }

// GooglePlaceReview is one review returned by the Places API (New).
type GooglePlaceReview struct {
	AuthorName, AuthorURI, AuthorPhotoURL, RelativeTime, Text string
	Rating                                                   int
	PublishTime                                              time.Time
}

// GooglePlace is the slice of a Places API (New) place this service uses.
type GooglePlace struct {
	PlaceID, Name   string
	Rating          float64
	UserRatingCount int
	MapsURI         string
	Reviews         []GooglePlaceReview
}

// PlacesClient reads a place from the Places API (New).
type PlacesClient interface {
	GetPlace(ctx context.Context, placeID, lang string) (*GooglePlace, error)
}

type placesHTTPClient struct {
	apiKey, base string
	hc           *http.Client
}

// NewPlacesHTTPClient builds the stdlib implementation. An empty baseURL uses
// the production endpoint; a nil hc gets a 10 s timeout client.
func NewPlacesHTTPClient(apiKey, baseURL string, hc *http.Client) PlacesClient {
	if baseURL == "" {
		baseURL = placesDefaultBase
	}
	if hc == nil {
		hc = &http.Client{Timeout: placesTimeout}
	}
	return &placesHTTPClient{apiKey: apiKey, base: strings.TrimRight(baseURL, "/"), hc: hc}
}

type placesLocalizedText struct {
	Text string `json:"text"`
}

type placesReviewJSON struct {
	RelativePublishTimeDescription string              `json:"relativePublishTimeDescription"`
	Rating                         float64             `json:"rating"`
	Text                           placesLocalizedText `json:"text"`
	OriginalText                   placesLocalizedText `json:"originalText"`
	PublishTime                    string              `json:"publishTime"`
	AuthorAttribution              struct {
		DisplayName string `json:"displayName"`
		URI         string `json:"uri"`
		PhotoURI    string `json:"photoUri"`
	} `json:"authorAttribution"`
}

type placesJSON struct {
	ID              string              `json:"id"`
	DisplayName     placesLocalizedText `json:"displayName"`
	Rating          float64             `json:"rating"`
	UserRatingCount int                 `json:"userRatingCount"`
	GoogleMapsURI   string              `json:"googleMapsUri"`
	Reviews         []placesReviewJSON  `json:"reviews"`
}

// GetPlace fetches one place. Errors are fixed strings: neither the upstream
// body nor the API key ever appears in them.
func (c *placesHTTPClient) GetPlace(ctx context.Context, placeID, lang string) (*GooglePlace, error) {
	if !ValidPlaceID(placeID) {
		return nil, errors.New("places: invalid place id")
	}
	switch lang {
	case "en", "mn", "ko":
	default:
		lang = "en"
	}
	u := c.base + "/places/" + url.PathEscape(placeID) + "?languageCode=" + url.QueryEscape(lang)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, errors.New("places: request failed")
	}
	req.Header.Set("X-Goog-Api-Key", c.apiKey)
	req.Header.Set("X-Goog-FieldMask", placesFieldMask)
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		// err embeds the URL; keep the text fixed.
		return nil, errors.New("places: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, placesMaxBody))
		return nil, fmt.Errorf("places: upstream status %d", resp.StatusCode)
	}
	var pj placesJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, placesMaxBody)).Decode(&pj); err != nil {
		return nil, errors.New("places: bad response")
	}
	out := &GooglePlace{
		PlaceID: pj.ID, Name: pj.DisplayName.Text, Rating: pj.Rating,
		UserRatingCount: pj.UserRatingCount, MapsURI: pj.GoogleMapsURI,
	}
	for _, r := range pj.Reviews {
		text := r.Text.Text
		if text == "" {
			text = r.OriginalText.Text
		}
		pr := GooglePlaceReview{
			AuthorName: r.AuthorAttribution.DisplayName, AuthorURI: r.AuthorAttribution.URI,
			AuthorPhotoURL: r.AuthorAttribution.PhotoURI, RelativeTime: r.RelativePublishTimeDescription,
			Text: text, Rating: int(r.Rating + 0.5),
		}
		if t, err := time.Parse(time.RFC3339Nano, r.PublishTime); err == nil {
			pr.PublishTime = t
		}
		out.Reviews = append(out.Reviews, pr)
	}
	return out, nil
}
