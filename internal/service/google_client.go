package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	googleRequestTimeout = 10 * time.Second
	googleMaxBody        = 1 << 20 // 1 MiB
	googleScope          = "https://www.googleapis.com/auth/business.manage"
	googlePageSize       = "50"
	// googleAccountsPageSize is the documented default and maximum of the
	// accounts list endpoint.
	googleAccountsPageSize = "20"
	googleMaxPages       = 50
)

// ErrGoogleInvalidGrant means the refresh token was revoked or expired.
var ErrGoogleInvalidGrant = errors.New("google: invalid_grant")

// GoogleLocation is a Business Profile location. AccountID and LocationID hold
// the resource names (accounts/123, locations/456).
type GoogleLocation struct{ AccountID, LocationID, Title, PlaceID string }

// GoogleClient talks to Google OAuth and the Business Profile APIs.
type GoogleClient interface {
	AuthURL(state string) string
	Exchange(ctx context.Context, code string) (refreshToken string, err error)
	AccessToken(ctx context.Context, refreshToken string) (string, error)
	ListLocations(ctx context.Context, accessToken string) ([]GoogleLocation, error)
	ListReviews(ctx context.Context, accessToken, accountID, locationID, pageToken string) (reviews []GoogleReview, next string, err error)
}

// GoogleBaseURLs overrides the Google endpoints (tests point these at httptest).
// Empty fields use the production defaults. Accounts is the full list URL;
// Locations and Reviews are bases that the resource names are appended to.
type GoogleBaseURLs struct {
	Auth      string // https://accounts.google.com/o/oauth2/v2/auth
	Token     string // https://oauth2.googleapis.com/token
	Accounts  string // https://mybusinessaccountmanagement.googleapis.com/v1/accounts
	Locations string // https://mybusinessbusinessinformation.googleapis.com/v1
	Reviews   string // https://mybusiness.googleapis.com/v4
}

type googleHTTPClient struct {
	clientID, secret, redirectURL string
	hc                            *http.Client
	urls                          GoogleBaseURLs
}

// NewGoogleHTTPClient builds the stdlib HTTP implementation. A nil hc gets a
// 10 s timeout client.
func NewGoogleHTTPClient(clientID, secret, redirectURL string, hc *http.Client, baseURLs GoogleBaseURLs) GoogleClient {
	if hc == nil {
		hc = &http.Client{Timeout: googleRequestTimeout}
	}
	def := func(v *string, d string) {
		if *v == "" {
			*v = d
		}
	}
	def(&baseURLs.Auth, "https://accounts.google.com/o/oauth2/v2/auth")
	def(&baseURLs.Token, "https://oauth2.googleapis.com/token")
	def(&baseURLs.Accounts, "https://mybusinessaccountmanagement.googleapis.com/v1/accounts")
	def(&baseURLs.Locations, "https://mybusinessbusinessinformation.googleapis.com/v1")
	def(&baseURLs.Reviews, "https://mybusiness.googleapis.com/v4")
	return &googleHTTPClient{clientID: clientID, secret: secret, redirectURL: redirectURL, hc: hc, urls: baseURLs}
}

func (c *googleHTTPClient) AuthURL(state string) string {
	q := url.Values{
		"client_id":     {c.clientID},
		"redirect_uri":  {c.redirectURL},
		"response_type": {"code"},
		"scope":         {googleScope},
		"access_type":   {"offline"},
		"prompt":        {"consent"},
		"state":         {state},
	}
	return c.urls.Auth + "?" + q.Encode()
}

// do performs the request and decodes a 2xx JSON body into out. Errors are
// generic: they carry the status code only, never the response body. For a
// non-2xx response the (size-limited) body is returned so the caller can
// recognise invalid_grant; it must never be logged or wrapped into an error.
func (c *googleHTTPClient) do(req *http.Request, out any) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(req.Context(), googleRequestTimeout)
	defer cancel()
	resp, err := c.hc.Do(req.WithContext(ctx))
	if err != nil {
		return 0, nil, errors.New("google: request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, googleMaxBody))
	if err != nil {
		return resp.StatusCode, nil, errors.New("google: read response failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, body, fmt.Errorf("google: unexpected status %d", resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, nil, errors.New("google: decode response failed")
		}
	}
	return resp.StatusCode, nil, nil
}

type googleTokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func (c *googleHTTPClient) tokenRequest(ctx context.Context, form url.Values) (*googleTokenResp, error) {
	form.Set("client_id", c.clientID)
	form.Set("client_secret", c.secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.urls.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errors.New("google: build request failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var tr googleTokenResp
	status, body, err := c.do(req, &tr)
	if err != nil {
		if status == http.StatusBadRequest || status == http.StatusUnauthorized {
			var e struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(body, &e) == nil && e.Error == "invalid_grant" {
				return nil, ErrGoogleInvalidGrant
			}
		}
		return nil, err
	}
	return &tr, nil
}

func (c *googleHTTPClient) Exchange(ctx context.Context, code string) (string, error) {
	tr, err := c.tokenRequest(ctx, url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {c.redirectURL},
	})
	if err != nil {
		return "", err
	}
	if tr.RefreshToken == "" {
		return "", errors.New("google: no refresh token returned")
	}
	return tr.RefreshToken, nil
}

func (c *googleHTTPClient) AccessToken(ctx context.Context, refreshToken string) (string, error) {
	tr, err := c.tokenRequest(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
	if err != nil {
		return "", err
	}
	if tr.AccessToken == "" {
		return "", errors.New("google: no access token returned")
	}
	return tr.AccessToken, nil
}

func (c *googleHTTPClient) get(ctx context.Context, accessToken, rawURL string, q url.Values, out any) error {
	if len(q) > 0 {
		rawURL += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return errors.New("google: build request failed")
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	_, _, err = c.do(req, out)
	return err
}

func (c *googleHTTPClient) ListLocations(ctx context.Context, accessToken string) ([]GoogleLocation, error) {
	var accounts []string
	page := ""
	for i := 0; i < googleMaxPages; i++ {
		var ar struct {
			Accounts []struct {
				Name string `json:"name"`
			} `json:"accounts"`
			NextPageToken string `json:"nextPageToken"`
		}
		q := url.Values{"pageSize": {googleAccountsPageSize}}
		if page != "" {
			q.Set("pageToken", page)
		}
		if err := c.get(ctx, accessToken, c.urls.Accounts, q, &ar); err != nil {
			return nil, err
		}
		for _, a := range ar.Accounts {
			accounts = append(accounts, a.Name)
		}
		if page = ar.NextPageToken; page == "" {
			break
		}
	}
	var out []GoogleLocation
	for _, acc := range accounts {
		page = ""
		for i := 0; i < googleMaxPages; i++ {
			var lr struct {
				Locations []struct {
					Name     string `json:"name"`
					Title    string `json:"title"`
					Metadata struct {
						PlaceID string `json:"placeId"`
					} `json:"metadata"`
				} `json:"locations"`
				NextPageToken string `json:"nextPageToken"`
			}
			q := url.Values{"readMask": {"name,title,metadata"}, "pageSize": {googlePageSize}}
			if page != "" {
				q.Set("pageToken", page)
			}
			u := c.urls.Locations + "/" + strings.Trim(acc, "/") + "/locations"
			if err := c.get(ctx, accessToken, u, q, &lr); err != nil {
				return nil, err
			}
			for _, l := range lr.Locations {
				out = append(out, GoogleLocation{AccountID: acc, LocationID: l.Name, Title: l.Title, PlaceID: l.Metadata.PlaceID})
			}
			if page = lr.NextPageToken; page == "" {
				break
			}
		}
	}
	return out, nil
}

func (c *googleHTTPClient) ListReviews(ctx context.Context, accessToken, accountID, locationID, pageToken string) ([]GoogleReview, string, error) {
	acc := googleResourceName("accounts/", accountID)
	loc := googleResourceName("locations/", locationID)
	q := url.Values{"pageSize": {googlePageSize}}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var rr struct {
		Reviews []struct {
			Name     string `json:"name"`
			Reviewer struct {
				DisplayName     string `json:"displayName"`
				ProfilePhotoURL string `json:"profilePhotoUrl"`
			} `json:"reviewer"`
			StarRating string    `json:"starRating"`
			Comment    string    `json:"comment"`
			CreateTime time.Time `json:"createTime"`
			UpdateTime time.Time `json:"updateTime"`
		} `json:"reviews"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := c.get(ctx, accessToken, c.urls.Reviews+"/"+acc+"/"+loc+"/reviews", q, &rr); err != nil {
		return nil, "", err
	}
	out := make([]GoogleReview, 0, len(rr.Reviews))
	for _, r := range rr.Reviews {
		out = append(out, GoogleReview{
			Name: r.Name, ReviewerName: r.Reviewer.DisplayName, ReviewerPhotoURL: r.Reviewer.ProfilePhotoURL,
			StarRating: r.StarRating, Comment: r.Comment, CreateTime: r.CreateTime, UpdateTime: r.UpdateTime,
		})
	}
	return out, rr.NextPageToken, nil
}

// googleResourceName accepts a bare id or a full resource name and returns the full name.
func googleResourceName(prefix, id string) string {
	id = strings.Trim(id, "/")
	if strings.HasPrefix(id, prefix) {
		return id
	}
	return prefix + id
}
