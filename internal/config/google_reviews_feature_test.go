package config

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// googleKey builds a 32-byte base64 key at run time (no secret-looking literal).
func googleKey(n int) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat("g", n)))
}

func googleConfig() Config {
	c := validConfig()
	c.GoogleOAuthClientID = "cid-test"
	c.GoogleOAuthClientSecret = "csecret-test"
	c.GoogleOAuthRedirectURL = "https://api.example.com/cb"
	c.GoogleTokenEncKey = googleKey(32)
	c.GoogleSyncInterval = 6 * time.Hour
	return c
}

func googleFeature(c Config) *Feature {
	for _, x := range c.Features() {
		if x.Name == "google_reviews" {
			x := x
			return &x
		}
	}
	return nil
}

func TestGoogleReviewsAllUnsetIsOff(t *testing.T) {
	c := validConfig()
	if c.GoogleReviewsEnabled() {
		t.Fatal("want disabled when nothing is set")
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("want valid, got %v", err)
	}
	f := googleFeature(c)
	if f == nil || f.Enabled {
		t.Fatalf("google_reviews feature = %+v, want present and disabled", f)
	}
	for _, name := range []string{"GOOGLE_OAUTH_CLIENT_ID", "GOOGLE_OAUTH_CLIENT_SECRET", "GOOGLE_OAUTH_REDIRECT_URL", "GOOGLE_TOKEN_ENC_KEY"} {
		if !strings.Contains(f.Detail, name) {
			t.Fatalf("detail should name %s: %q", name, f.Detail)
		}
	}
}

func TestGoogleReviewsAllSetIsOn(t *testing.T) {
	c := googleConfig()
	if err := c.Validate(); err != nil {
		t.Fatalf("want valid, got %v", err)
	}
	if !c.GoogleReviewsEnabled() {
		t.Fatal("want enabled")
	}
	if f := googleFeature(c); f == nil || !f.Enabled {
		t.Fatalf("feature = %+v, want enabled", f)
	}
}

func TestGoogleReviewsPartialSetFailsByName(t *testing.T) {
	cases := map[string]func(*Config){
		"GOOGLE_OAUTH_CLIENT_ID":     func(c *Config) { c.GoogleOAuthClientID = "" },
		"GOOGLE_OAUTH_CLIENT_SECRET": func(c *Config) { c.GoogleOAuthClientSecret = "" },
		"GOOGLE_OAUTH_REDIRECT_URL":  func(c *Config) { c.GoogleOAuthRedirectURL = "" },
		"GOOGLE_TOKEN_ENC_KEY":       func(c *Config) { c.GoogleTokenEncKey = "" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			c := googleConfig()
			mut(&c)
			if c.GoogleReviewsEnabled() {
				t.Fatal("partial config must not be enabled")
			}
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("want error naming %s, got %v", name, err)
			}
		})
	}
}

func TestGoogleTokenEncKeyMustBe32Bytes(t *testing.T) {
	for _, key := range []string{googleKey(16), googleKey(33), "not base64 !!"} {
		c := googleConfig()
		c.GoogleTokenEncKey = key
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "GOOGLE_TOKEN_ENC_KEY") {
			t.Fatalf("want error naming GOOGLE_TOKEN_ENC_KEY, got %v", err)
		}
		if c.GoogleReviewsEnabled() {
			t.Fatal("bad key must not enable the feature")
		}
	}
}

func TestGoogleSyncIntervalMinimum(t *testing.T) {
	c := googleConfig()
	c.GoogleSyncInterval = 14 * time.Minute
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "GOOGLE_SYNC_INTERVAL") {
		t.Fatalf("want GOOGLE_SYNC_INTERVAL error, got %v", err)
	}
	c.GoogleSyncInterval = 15 * time.Minute
	if err := c.Validate(); err != nil {
		t.Fatalf("15m should be valid, got %v", err)
	}
}

func TestGoogleSyncIntervalDefaultAndParse(t *testing.T) {
	t.Setenv("GOOGLE_SYNC_INTERVAL", "")
	if got := Load().GoogleSyncInterval; got != 6*time.Hour {
		t.Fatalf("default = %v, want 6h", got)
	}
	t.Setenv("GOOGLE_SYNC_INTERVAL", "30m")
	if got := Load().GoogleSyncInterval; got != 30*time.Minute {
		t.Fatalf("parsed = %v, want 30m", got)
	}
	t.Setenv("GOOGLE_SYNC_INTERVAL", "garbage")
	c := validConfig()
	c.GoogleSyncInterval = Load().GoogleSyncInterval
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "GOOGLE_SYNC_INTERVAL") {
		t.Fatalf("unparseable interval must fail Validate by name, got %v", err)
	}
}

func placesFeature(c Config) *Feature {
	for _, x := range c.Features() {
		if x.Name == "google_places" {
			x := x
			return &x
		}
	}
	return nil
}

func TestGooglePlacesUnsetIsOffAndStillValid(t *testing.T) {
	c := validConfig()
	if c.GooglePlacesEnabled() {
		t.Fatal("want disabled when unset")
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("want valid, got %v", err)
	}
	f := placesFeature(c)
	if f == nil || f.Enabled || !strings.Contains(f.Detail, "GOOGLE_PLACES_API_KEY") {
		t.Fatalf("feature = %+v", f)
	}
}

func TestGooglePlacesSetIsOn(t *testing.T) {
	c := validConfig()
	c.GooglePlacesAPIKey = "k-" + googleKey(8)
	if !c.GooglePlacesEnabled() {
		t.Fatal("want enabled")
	}
	if f := placesFeature(c); f == nil || !f.Enabled {
		t.Fatalf("feature = %+v", f)
	}
	c.GooglePlacesAPIKey = "   "
	if c.GooglePlacesEnabled() {
		t.Fatal("blank key must be off")
	}
}

func TestGooglePlacesLoadTrimsKey(t *testing.T) {
	t.Setenv("GOOGLE_PLACES_API_KEY", "  abc-"+googleKey(4)+" \n")
	c := Load()
	if c.GooglePlacesAPIKey != strings.TrimSpace(c.GooglePlacesAPIKey) || c.GooglePlacesAPIKey == "" {
		t.Fatalf("key not trimmed: len=%d", len(c.GooglePlacesAPIKey))
	}
}
