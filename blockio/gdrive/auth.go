package gdrive

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	tokenRefreshMargin = 2 * time.Minute
	jwtLifetime        = time.Hour
	googleAuthBaseURL  = "https://accounts.google.com/o/oauth2/v2/auth"
)

type tokenExchanger func(ctx context.Context) (string, time.Duration, error)

type cachedTokenSource struct {
	mu          sync.Mutex
	accessToken string
	expiresAt   time.Time
	now         func() time.Time
	exchange    tokenExchanger
}

func newCachedTokenSource(exchange tokenExchanger) *cachedTokenSource {
	return &cachedTokenSource{
		now:      time.Now,
		exchange: exchange,
	}
}

func (s *cachedTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.accessToken != "" && now.Add(tokenRefreshMargin).Before(s.expiresAt) {
		return s.accessToken, nil
	}
	token, ttl, err := s.exchange(ctx)
	if err != nil {
		return "", err
	}
	if ttl <= 0 {
		ttl = 55 * time.Minute
	}
	s.accessToken = token
	s.expiresAt = s.now().Add(ttl)
	return token, nil
}

func (s *cachedTokenSource) Invalidate(failedToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if failedToken == "" || s.accessToken == failedToken {
		s.accessToken = ""
		s.expiresAt = time.Time{}
	}
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Error        string `json:"error"`
}

func newOAuth2Exchanger(
	client *http.Client,
	tokenURL, clientID, clientSecret, refreshToken string,
) tokenExchanger {
	return func(ctx context.Context) (string, time.Duration, error) {
		form := url.Values{
			"grant_type":    {"refresh_token"},
			"client_id":     {clientID},
			"client_secret": {clientSecret},
			"refresh_token": {refreshToken},
		}
		resp, err := postTokenForm(ctx, client, tokenURL, form)
		if err != nil {
			return "", 0, err
		}
		return resp.AccessToken, time.Duration(resp.ExpiresIn) * time.Second, nil
	}
}

func newServiceAccountExchanger(
	client *http.Client,
	tokenURL, email, subject string,
	privateKey *rsa.PrivateKey,
	now func() time.Time,
) tokenExchanger {
	return func(ctx context.Context) (string, time.Duration, error) {
		assertion, err := signServiceAccountJWT(email, subject, tokenURL, serviceAccountScope, privateKey, now())
		if err != nil {
			return "", 0, err
		}
		form := url.Values{
			"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
			"assertion":  {assertion},
		}
		resp, err := postTokenForm(ctx, client, tokenURL, form)
		if err != nil {
			return "", 0, err
		}
		return resp.AccessToken, time.Duration(resp.ExpiresIn) * time.Second, nil
	}
}

func signServiceAccountJWT(
	email, subject, audience, scope string,
	privateKey *rsa.PrivateKey,
	issuedAt time.Time,
) (string, error) {
	headerJSON, err := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	})
	if err != nil {
		return "", fmt.Errorf("encode JWT header: %w", err)
	}
	claims := map[string]any{
		"iss":   email,
		"scope": scope,
		"aud":   audience,
		"iat":   issuedAt.Unix(),
		"exp":   issuedAt.Add(jwtLifetime).Unix(),
	}
	if subject != "" {
		claims["sub"] = subject
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("encode JWT claims: %w", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign service account JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func postTokenForm(
	ctx context.Context,
	client *http.Client,
	tokenURL string,
	form url.Values,
) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, &operationError{operation: "token request creation", cause: err}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, &operationError{operation: "token request", cause: err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil {
		return nil, &operationError{operation: "token response read", status: resp.StatusCode, cause: err}
	}
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	var parsed tokenResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, &operationError{
			operation:  "token response decode",
			status:     resp.StatusCode,
			retryAfter: retryAfter,
			cause:      errTokenExchange,
		}
	}
	if resp.StatusCode/100 != 2 || parsed.AccessToken == "" {
		return nil, &operationError{
			operation:  "token exchange",
			status:     resp.StatusCode,
			reason:     strings.TrimSpace(parsed.Error),
			retryAfter: retryAfter,
			cause:      errTokenExchange,
		}
	}
	return &parsed, nil
}

// AuthCodeExchangeResult holds the tokens obtained during interactive OAuth2 setup.
type AuthCodeExchangeResult struct {
	AccessToken  string
	RefreshToken string
}

// BuildOAuth2AuthURL constructs a Google OAuth2 authorization URL using PKCE (S256).
func BuildOAuth2AuthURL(clientID, redirectURI, state, codeChallenge, scope string) string {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = DefaultDriveFileScope
	}
	query := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"scope":                 {scope},
		"access_type":           {"offline"},
		"prompt":                {"consent"},
		"state":                 {state},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"S256"},
	}
	return googleAuthBaseURL + "?" + query.Encode()
}

// ExchangeAuthCode trades an OAuth2 authorization code for an access and refresh token.
func ExchangeAuthCode(
	ctx context.Context,
	client *http.Client,
	tokenURL, clientID, clientSecret, redirectURI, code, codeVerifier string,
) (*AuthCodeExchangeResult, error) {
	if client == nil {
		client = defaultHTTPClient
	}
	if tokenURL == "" {
		tokenURL = defaultOAuthEndpoint
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"redirect_uri":  {redirectURI},
		"code":          {code},
		"code_verifier": {codeVerifier},
	}
	resp, err := postTokenForm(ctx, client, tokenURL, form)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errAuthCodeExchange, err)
	}
	return &AuthCodeExchangeResult{
		AccessToken:  resp.AccessToken,
		RefreshToken: resp.RefreshToken,
	}, nil
}

// CreateFolder creates a Google Drive folder owned by the authenticated OAuth2 client.
func CreateFolder(
	ctx context.Context,
	client *http.Client,
	apiBaseURL, accessToken, name, parentID string,
) (string, error) {
	if client == nil {
		client = defaultHTTPClient
	}
	if apiBaseURL == "" {
		apiBaseURL = defaultAPIBaseURL
	}
	payload := map[string]any{
		"name":     name,
		"mimeType": folderMIMEType,
	}
	if parentID != "" {
		payload["parents"] = []string{parentID}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode gdrive folder metadata: %w", err)
	}
	endpoint := strings.TrimRight(apiBaseURL, "/") + "/files?fields=id&supportsAllDrives=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(encoded)))
	if err != nil {
		return "", &operationError{operation: "folder creation request", cause: err}
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	resp, err := client.Do(req)
	if err != nil {
		return "", &operationError{operation: "folder creation", cause: err}
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode/100 != 2 {
		reason := parseDriveErrorReason(resp.Body)
		return "", &operationError{
			operation: "folder creation",
			status:    resp.StatusCode,
			reason:    reason,
			cause:     ErrUnexpectedHTTPStatus,
		}
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBodyBytes)).Decode(&created); err != nil {
		return "", fmt.Errorf("decode gdrive folder response: %w", err)
	}
	if !isValidDriveID(created.ID) {
		return "", errInvalidRootFolder
	}
	return created.ID, nil
}
