// Package config loads and validates every setting this service reads from
// the environment.
//
// Two rules shape it:
//
//   - A missing *required* setting stops the process, and Validate reports
//     every missing key at once. Discovering them one restart at a time is
//     the slowest possible way to bring up a new environment.
//   - A missing *optional* setting disables one feature and nothing else.
//     Which features those are is not implicit: Features() names them, the
//     startup log states each one's status, and /readyz reports it for as
//     long as the process runs.
package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Env identifies the runtime environment.
type Env string

const (
	EnvDevelopment Env = "development"
	EnvProduction  Env = "production"
	EnvTest        Env = "test"
)

type Config struct {
	AppEnv  Env
	AppPort string

	// Required.
	MongoURI    string
	MongoDB     string
	TokenSecret string

	TokenExpiry int // hours

	// Optional — each blank value disables exactly one feature.
	CloudinaryURL string // blank: image uploads unavailable
	// CloudinaryPrivateURL optionally overrides CloudinaryURL for private
	// (authenticated) files such as guide application documents.
	CloudinaryPrivateURL string
	SuperadminName       string
	SuperadminEmail      string // blank (with password): no startup superadmin bootstrap
	SuperadminPassword   string

	// The tenantcore link. Subscriptions and plans live there, not here —
	// this service holds no subscriptions collection any more. Both blank:
	// entitlement is unenforced (see entitlement.Unenforced), which is a
	// misconfiguration in production and is reported as one on /readyz.
	TenantcoreURL        string
	TenantcoreServiceKey string
	// TenantResolveTTL overrides how long a resolved tenant key is cached. Zero
	// means the client default. Not read from the environment: tests set it so a
	// key change is seen at once instead of after the default 60s.
	TenantResolveTTL time.Duration

	// Request email is opt-in: it is on when ANY of the next three is set, and
	// then all three must be valid (see Validate). None set means it is off.
	// MailUnsubscribeKey signs the unsubscribe links (MAIL_UNSUBSCRIBE_KEY,
	// at least 32 bytes, no default). PublicBaseURL is this service's own
	// public https origin (the unsubscribe link goes there); AdminBaseURL is
	// the admin console's https origin (the record link goes there).
	MailUnsubscribeKey string
	PublicBaseURL      string
	AdminBaseURL       string

	// Google reviews is opt-in: it is on only when all four of the OAuth client
	// id, secret, redirect URL and token encryption key are set and the key is
	// valid. Some set but not all fails Validate by name. GoogleTokenEncKey is
	// base64 of exactly 32 bytes (AES-256). GoogleSyncInterval defaults to 6h
	// and may not be below 15m.
	GoogleOAuthClientID     string
	GoogleOAuthClientSecret string
	GoogleOAuthRedirectURL  string
	GoogleTokenEncKey       string
	GoogleSyncInterval      time.Duration

	// GooglePlacesAPIKey is the server-side Places API (New) key used to show a
	// tenant's Google rating and up to five reviews. Optional: unset turns the
	// feature off. It is a credential and is never logged or returned.
	GooglePlacesAPIKey string
	// GooglePlacesBaseURL overrides https://places.googleapis.com/v1 (tests
	// only; not read from the environment).
	GooglePlacesBaseURL string

	// How long an entitlement is trusted, and how long a stale one may still
	// be served once tenantcore stops answering. The grace window is the
	// difference between a platform blip and an outage for every tenant.
	EntitlementTTLSeconds   int
	EntitlementGraceSeconds int
	EntitlementTimeoutMS    int
	// X-API-Key is always resolved through tenantcore, which owns tenants; this
	// service never checks a key against its own tenants collection. That needs
	// TenantcoreURL and TenantcoreServiceKey. LegacyTenantResolver holds the
	// retired TENANT_RESOLVER setting only so Validate can refuse "local".
	LegacyTenantResolver string
	// Requests per minute per client IP allowed through the tenant gate before
	// the key is even looked up. Generous: storefront servers share few IPs.
	TenantResolveRatePerMinute int
	// Burst for that limiter: requests let through instantly before the
	// per-minute rate applies. Its own setting, not RATE_LIMIT_BURST, because a
	// storefront server fetching several times per page from one IP needs far
	// more headroom than a login form does. Default 120.
	TenantResolveBurst int
	// Base64 Ed25519 public key of tenantcore. Optional: blank leaves the
	// tenantcore-superadmin routes unmounted (404). Never a secret.
	TenantcorePublicKey string
	// TRUSTED_PROXIES: IPs/CIDRs whose X-Forwarded-For gin may believe. EMPTY
	// (the default) leaves gin's own default untouched, which trusts every peer,
	// so every per-IP limiter can be bypassed with one forged header. Set it to
	// the hosting provider's documented proxy ranges.
	TrustedProxies []string

	// Uploads.
	UploadMaxBytes int64

	// Rate limiting. Per client IP, per named route group. See
	// middleware.RateLimiter for why these are per-instance.
	RateLimitEnabled  bool
	AuthRatePerMinute int // /login and password-change endpoints
	LeadRatePerMinute int // anonymous lead forms: contact, quote, newsletter, reviews
	RateLimitBurst    int
}

// IsDev reports whether stack traces and debug routing are appropriate.
// Anything that is not explicitly production is treated as development, so a
// blank or misspelled APP_ENV never accidentally hides diagnostics.
func (c Config) IsDev() bool { return c.AppEnv != EnvProduction }

// UploadsEnabled reports whether image uploads are configured.
func (c Config) UploadsEnabled() bool { return c.CloudinaryURL != "" }

// PrivateFilesURL is the Cloudinary URL used for private files: the dedicated
// CLOUDINARY_PRIVATE_URL when set, otherwise CLOUDINARY_URL.
func (c Config) PrivateFilesURL() string {
	if c.CloudinaryPrivateURL != "" {
		return c.CloudinaryPrivateURL
	}
	return c.CloudinaryURL
}

// PrivateFilesEnabled reports whether private file storage is configured.
func (c Config) PrivateFilesEnabled() bool { return c.PrivateFilesURL() != "" }

// SuperadminBootstrapEnabled reports whether a first platform user should be
// created at startup when none exists.
func (c Config) SuperadminBootstrapEnabled() bool {
	return c.SuperadminEmail != "" && c.SuperadminPassword != ""
}

// EntitlementEnabled reports whether this deployment can ask tenantcore what
// a tenant has bought. Both halves are required: a URL with no service key
// gets 401 on every call, which is a worse failure than being switched off,
// because it looks like an outage rather than a missing setting.
func (c Config) EntitlementEnabled() bool {
	return c.TenantcoreURL != "" && c.TenantcoreServiceKey != ""
}

// ParseTrustedProxies splits a comma-separated list, trimming entries and
// ignoring empty ones. It does not validate; Validate does.
func ParseTrustedProxies(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// TrustedProxiesSet reports whether TRUSTED_PROXIES was given.
func (c Config) TrustedProxiesSet() bool { return len(c.TrustedProxies) > 0 }

// PasswordResetEnabled reports whether a reset code can be delivered. The mail
// goes through tenantcore, so it needs the same two settings as the entitlement
// link; without them no code can ever arrive.
func (c Config) PasswordResetEnabled() bool {
	return c.TenantcoreURL != "" && c.TenantcoreServiceKey != ""
}

// MailRequested reports whether any request-email variable is set. Mail is
// opt-in: setting one of them demands the other two (see Validate).
func (c Config) MailRequested() bool {
	return strings.TrimSpace(c.MailUnsubscribeKey) != "" ||
		strings.TrimSpace(c.PublicBaseURL) != "" ||
		strings.TrimSpace(c.AdminBaseURL) != ""
}

// RequestEmailEnabled reports whether staff are emailed when a request arrives:
// the operator opted in (MailRequested) and the tenantcore link, which sends
// the mail, is configured. Validate guarantees the rest is well formed.
func (c Config) RequestEmailEnabled() bool {
	return c.MailRequested() && c.PasswordResetEnabled()
}

// googleKeyValid reports whether key is base64 of exactly 32 bytes.
func googleKeyValid(key string) bool {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
	return err == nil && len(raw) == 32
}

// googleReviewsRequested reports whether any Google reviews variable is set.
func (c Config) googleReviewsRequested() bool {
	return c.GoogleOAuthClientID != "" || c.GoogleOAuthClientSecret != "" ||
		c.GoogleOAuthRedirectURL != "" || c.GoogleTokenEncKey != ""
}

// GoogleReviewsEnabled reports whether Google reviews sync is on: all four
// settings are present and the encryption key is a valid 32-byte key.
func (c Config) GoogleReviewsEnabled() bool {
	return c.GoogleOAuthClientID != "" && c.GoogleOAuthClientSecret != "" &&
		c.GoogleOAuthRedirectURL != "" && googleKeyValid(c.GoogleTokenEncKey)
}

// GooglePlacesEnabled reports whether the Google Places rating and reviews
// feature is on: GOOGLE_PLACES_API_KEY is set (after trimming).
func (c Config) GooglePlacesEnabled() bool {
	return strings.TrimSpace(c.GooglePlacesAPIKey) != ""
}

// MinGoogleSyncInterval is the shortest allowed GOOGLE_SYNC_INTERVAL.
const MinGoogleSyncInterval = 15 * time.Minute

// NormalizeBaseURL checks that raw is an https origin (scheme https, a host,
// no userinfo, no path other than "/", no query, no fragment) and returns it
// without a trailing slash. The error never contains the value.
func NormalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("is not a valid URL")
	}
	switch {
	case u.Scheme != "https":
		return "", errors.New("must use https")
	case u.Hostname() == "":
		return "", errors.New("must include a host")
	case u.User != nil:
		return "", errors.New("must not contain credentials")
	case u.Path != "" && u.Path != "/":
		return "", errors.New("must be an origin only, with no path")
	case u.RawQuery != "" || u.ForceQuery:
		return "", errors.New("must not contain a query")
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return "", errors.New("must not contain a fragment")
	}
	return strings.TrimRight(raw, "/"), nil
}

// TenantcoreAdminUsersEnabled reports whether the routes tenantcore's operators
// call (tenant admin users, password reset) are on. They need the public key
// to verify those operators' tokens.
func (c Config) TenantcoreAdminUsersEnabled() bool {
	return c.TenantcorePublicKey != ""
}

// Feature is one optional capability and whether this deployment has it.
type Feature struct {
	Name    string
	Enabled bool
	// Detail says what is missing when Enabled is false, in the terms an
	// operator can act on: the env var to set, not the symptom.
	Detail string
}

// Features is the full list of optional capabilities, in a fixed order. It is
// logged at startup and served by /readyz. This list is the contract: if a
// feature can be switched off by configuration, it appears here, so "the
// feature was quietly unmounted and nobody noticed" has one place to look.
func (c Config) Features() []Feature {
	f := []Feature{
		{
			Name:    "uploads",
			Enabled: c.UploadsEnabled(),
			Detail:  "CLOUDINARY_URL is not set — POST /admin/uploads returns 503 FEATURE_UNAVAILABLE",
		},
		{
			Name:    "private_files",
			Enabled: c.PrivateFilesEnabled(),
			Detail:  "CLOUDINARY_PRIVATE_URL and CLOUDINARY_URL are not set — guide application submit returns 503 FEATURE_UNAVAILABLE",
		},
		{
			Name:    "superadmin_bootstrap",
			Enabled: c.SuperadminBootstrapEnabled(),
			Detail:  "SUPERADMIN_EMAIL/SUPERADMIN_PASSWORD are not both set — no first platform user is created",
		},
		{
			Name:    "rate_limiting",
			Enabled: c.RateLimitEnabled,
			Detail:  "RATE_LIMIT_ENABLED=false — login and public lead forms accept unlimited requests",
		},
		{
			Name:    "entitlement",
			Enabled: c.EntitlementEnabled(),
			Detail: "TENANTCORE_URL/TENANTCORE_SERVICE_KEY are not both set — subscription and " +
				"module gates are UNENFORCED; every tenant is treated as unprovisioned",
		},
		{
			Name:    "password_reset",
			Enabled: c.PasswordResetEnabled(),
			Detail: "TENANTCORE_URL/TENANTCORE_SERVICE_KEY are not both set — a tenant user who forgets their " +
				"password cannot be sent a reset code, and POST /password-reset/request answers 503",
		},
		{
			Name:    "request_email",
			Enabled: c.RequestEmailEnabled(),
			Detail: "MAIL_UNSUBSCRIBE_KEY, PUBLIC_BASE_URL and ADMIN_BASE_URL are not set (request email is opt-in; " +
				"set all three) - staff are not emailed when a booking, rental, transfer or guide application arrives",
		},
		{
			Name:    "google_reviews",
			Enabled: c.GoogleReviewsEnabled(),
			Detail: "GOOGLE_OAUTH_CLIENT_ID, GOOGLE_OAUTH_CLIENT_SECRET, GOOGLE_OAUTH_REDIRECT_URL and GOOGLE_TOKEN_ENC_KEY " +
				"are not all set (Google reviews is opt-in; set all four) - Google reviews are not connected or synced",
		},
		{
			Name:    "google_places",
			Enabled: c.GooglePlacesEnabled(),
			Detail: "GOOGLE_PLACES_API_KEY is not set (optional) - the Google rating and reviews from the Places API " +
				"are not shown and GET /reviews/google-places answers 404",
		},
		{
			Name:    "tenantcore_admin_users",
			Enabled: c.TenantcoreAdminUsersEnabled(),
			Detail: "TENANTCORE_PUBLIC_KEY is not set — the /platform/tenants/{id}/admin-users routes " +
				"(the core admin's tenant admin accounts and password reset) answer 404",
		},
	}
	// Always on: there is no other way to resolve a key. Live degradation,
	// tenantcore unreachable, is reported by /readyz from the client itself.
	f = append(f, Feature{
		Name:    "tenant_resolver_tenantcore",
		Enabled: true,
		Detail:  "X-API-Key is resolved through tenantcore",
	})
	return f
}

// Validate checks every required setting and reports all failures together.
func (c Config) Validate() error {
	var problems []string

	require := func(val, name string) {
		if strings.TrimSpace(val) == "" {
			problems = append(problems, name+" is required")
		}
	}

	require(c.MongoURI, "MONGO_URI")
	require(c.MongoDB, "MONGO_DB")
	require(c.AppPort, "PORT (or APP_PORT)")

	// Checked here rather than at token.NewMaker so a short secret is
	// reported alongside every other configuration problem, in one pass.
	if strings.TrimSpace(c.TokenSecret) == "" {
		problems = append(problems, "TOKEN_SECRET is required")
	} else if len(c.TokenSecret) < 32 {
		problems = append(problems, "TOKEN_SECRET must be at least 32 characters")
	}

	if c.TokenExpiry < 1 {
		problems = append(problems, "TOKEN_EXPIRY_HOURS must be at least 1")
	}

	// A bootstrap password that is set but unusable would fail silently at
	// startup, leaving a deployment with no way to log in and no message
	// saying why.
	if c.SuperadminEmail != "" && c.SuperadminPassword != "" && len(c.SuperadminPassword) < 8 {
		problems = append(problems, "SUPERADMIN_PASSWORD must be at least 8 characters")
	}

	if c.TenantcorePublicKey != "" {
		raw, err := base64.StdEncoding.DecodeString(c.TenantcorePublicKey)
		if err != nil {
			problems = append(problems, "TENANTCORE_PUBLIC_KEY is not valid base64")
		} else if len(raw) != ed25519.PublicKeySize {
			problems = append(problems, fmt.Sprintf("TENANTCORE_PUBLIC_KEY must decode to %d bytes (an Ed25519 public key), got %d",
				ed25519.PublicKeySize, len(raw)))
		}
	}

	for _, entry := range c.TrustedProxies {
		if net.ParseIP(entry) != nil {
			continue
		}
		if _, _, err := net.ParseCIDR(entry); err != nil {
			problems = append(problems, fmt.Sprintf("TRUSTED_PROXIES has an invalid entry %q (want an IP address or a CIDR)", entry))
		}
	}

	// Tenants are owned by tenantcore; a key is never checked against this
	// service's own tenants collection. "tenantcore" is tolerated so an existing
	// .env keeps working; anything else would silently be ignored, so refuse it.
	if v := strings.TrimSpace(c.LegacyTenantResolver); v != "" && v != "tenantcore" {
		problems = append(problems, fmt.Sprintf("TENANT_RESOLVER=%q is no longer supported: API keys are always resolved through tenantcore (remove the setting)", v))
	}
	if strings.TrimSpace(c.TenantcoreURL) == "" {
		problems = append(problems, "TENANTCORE_URL is required: API keys are resolved through tenantcore")
	}
	if strings.TrimSpace(c.TenantcoreServiceKey) == "" {
		problems = append(problems, "TENANTCORE_SERVICE_KEY is required: API keys are resolved through tenantcore")
	}
	// Request email is opt-in: if any of the three is set, all three must be
	// valid. Messages name the variable, never the value.
	if c.MailRequested() {
		if len(c.MailUnsubscribeKey) < 32 {
			if strings.TrimSpace(c.MailUnsubscribeKey) == "" {
				problems = append(problems, "MAIL_UNSUBSCRIBE_KEY is required when request email is configured (the three request email variables go together)")
			} else {
				problems = append(problems, "MAIL_UNSUBSCRIBE_KEY must be at least 32 bytes")
			}
		}
		for _, v := range []struct{ name, val string }{{"PUBLIC_BASE_URL", c.PublicBaseURL}, {"ADMIN_BASE_URL", c.AdminBaseURL}} {
			if strings.TrimSpace(v.val) == "" {
				problems = append(problems, v.name+" is required when request email is configured (the three request email variables go together)")
			} else if _, err := NormalizeBaseURL(v.val); err != nil {
				problems = append(problems, v.name+" "+err.Error()+" (an https origin such as https://example.com)")
			}
		}
	}
	// Google reviews is opt-in: if any of the four is set, all four must be
	// valid. Messages name the variable, never the value.
	if c.googleReviewsRequested() {
		for _, v := range []struct{ name, val string }{
			{"GOOGLE_OAUTH_CLIENT_ID", c.GoogleOAuthClientID},
			{"GOOGLE_OAUTH_CLIENT_SECRET", c.GoogleOAuthClientSecret},
			{"GOOGLE_OAUTH_REDIRECT_URL", c.GoogleOAuthRedirectURL},
			{"GOOGLE_TOKEN_ENC_KEY", c.GoogleTokenEncKey},
		} {
			if strings.TrimSpace(v.val) == "" {
				problems = append(problems, v.name+" is required when Google reviews is configured (the four Google variables go together)")
			}
		}
		if c.GoogleTokenEncKey != "" && !googleKeyValid(c.GoogleTokenEncKey) {
			problems = append(problems, "GOOGLE_TOKEN_ENC_KEY must be base64 that decodes to exactly 32 bytes")
		}
	}
	// A zero interval means "not set" (Load applies the 6h default); a negative
	// one is how Load reports an unparseable GOOGLE_SYNC_INTERVAL.
	if c.GoogleSyncInterval != 0 && c.GoogleSyncInterval < MinGoogleSyncInterval {
		problems = append(problems, "GOOGLE_SYNC_INTERVAL must be a duration of at least 15m (for example 6h)")
	}
	if c.TenantResolveRatePerMinute < 1 {
		problems = append(problems, "TENANT_RESOLVE_RATE_PER_MINUTE must be at least 1")
	}
	if c.TenantResolveBurst < 1 {
		problems = append(problems, "TENANT_RESOLVE_BURST must be at least 1")
	}

	if len(problems) > 0 {
		return errors.New("invalid configuration: " + strings.Join(problems, "; "))
	}
	return nil
}

func Load() *Config {
	return &Config{
		AppEnv: Env(getEnv("APP_ENV", string(EnvDevelopment))),
		// PORT takes precedence over APP_PORT because hosting platforms like
		// Render inject PORT and require the app to bind to it.
		AppPort:     getEnv("PORT", getEnv("APP_PORT", "8080")),
		MongoURI:    getEnv("MONGO_URI", "mongodb://localhost:27017"),
		MongoDB:     getEnv("MONGO_DB", "innosolutions"),
		TokenSecret: getEnv("TOKEN_SECRET", ""),
		TokenExpiry: getEnvInt("TOKEN_EXPIRY_HOURS", 24),

		CloudinaryURL:        getEnv("CLOUDINARY_URL", ""),
		CloudinaryPrivateURL: getEnv("CLOUDINARY_PRIVATE_URL", ""),

		SuperadminName:     getEnv("SUPERADMIN_NAME", ""),
		SuperadminEmail:    getEnv("SUPERADMIN_EMAIL", ""),
		SuperadminPassword: getEnv("SUPERADMIN_PASSWORD", ""),

		TenantcoreURL:           getEnv("TENANTCORE_URL", ""),
		TenantcoreServiceKey:    getEnv("TENANTCORE_SERVICE_KEY", ""),
		EntitlementTTLSeconds:   getEnvInt("ENTITLEMENT_TTL_SECONDS", 60),
		EntitlementGraceSeconds: getEnvInt("ENTITLEMENT_GRACE_SECONDS", 900),
		EntitlementTimeoutMS:    getEnvInt("ENTITLEMENT_TIMEOUT_MS", 3000),
		TenantcorePublicKey:     getEnv("TENANTCORE_PUBLIC_KEY", ""),
		MailUnsubscribeKey:      getEnv("MAIL_UNSUBSCRIBE_KEY", ""),
		PublicBaseURL:           getEnv("PUBLIC_BASE_URL", ""),
		AdminBaseURL:            getEnv("ADMIN_BASE_URL", ""),
		TrustedProxies:          ParseTrustedProxies(getEnv("TRUSTED_PROXIES", "")),

		GoogleOAuthClientID:     getEnv("GOOGLE_OAUTH_CLIENT_ID", ""),
		GoogleOAuthClientSecret: getEnv("GOOGLE_OAUTH_CLIENT_SECRET", ""),
		GoogleOAuthRedirectURL:  getEnv("GOOGLE_OAUTH_REDIRECT_URL", ""),
		GoogleTokenEncKey:       getEnv("GOOGLE_TOKEN_ENC_KEY", ""),
		GoogleSyncInterval:      getEnvDuration("GOOGLE_SYNC_INTERVAL", 6*time.Hour),
		GooglePlacesAPIKey:      strings.TrimSpace(getEnv("GOOGLE_PLACES_API_KEY", "")),

		LegacyTenantResolver:       strings.ToLower(getEnv("TENANT_RESOLVER", "")),
		TenantResolveRatePerMinute: getEnvInt("TENANT_RESOLVE_RATE_PER_MINUTE", 600),
		TenantResolveBurst:         getEnvInt("TENANT_RESOLVE_BURST", 120),

		UploadMaxBytes: int64(getEnvInt("UPLOAD_MAX_BYTES", 10<<20)), // 10 MiB

		RateLimitEnabled:  getEnvBool("RATE_LIMIT_ENABLED", true),
		AuthRatePerMinute: getEnvInt("AUTH_RATE_PER_MINUTE", 10),
		LeadRatePerMinute: getEnvInt("LEAD_RATE_PER_MINUTE", 20),
		RateLimitBurst:    getEnvInt("RATE_LIMIT_BURST", 5),
	}
}

// getEnv trims the value it reads. A .env file saved with CRLF line endings
// yields values like "mongodb://...\r", which look correct in an editor and
// fail every connection attempt with an error that names neither the file nor
// the character.
func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := getEnv(key, ""); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}

// getEnvDuration parses a Go duration. An unparseable value yields -1 (not the
// fallback) so Validate rejects it by name instead of silently ignoring it.
func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v := getEnv(key, "")
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return -1
	}
	return d
}

func getEnvBool(key string, fallback bool) bool {
	if v := getEnv(key, ""); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}
