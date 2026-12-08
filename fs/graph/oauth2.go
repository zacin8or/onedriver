package graph

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"dario.cat/mergo"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// these are default values if not specified
const (
	authClientID    = "3470c3fa-bc10-45ab-a0a9-2d30836485d1"
	authCodeURL     = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
	authTokenURL    = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	authRedirectURL = "https://login.live.com/oauth20_desktop.srf"

	// Refresh access tokens this many seconds before ExpiresAt to absorb
	// minor clock skew, NTP slewing, and request latency.
	tokenRefreshMargin int64 = 300

	// If ExpiresAt is further in the future than ExpiresIn + this tolerance,
	// the system clock jumped backwards since the token was issued (e.g.
	// dual-boot RTC mismatch or NTP step) and the token should be renewed.
	clockJumpTolerance int64 = 60

	// Wait this long before retrying interactive browser re-authentication
	// after a dismissed or failed attempt so background loops do not spam
	// login windows.
	reauthCooldown = 5 * time.Minute
)

var (
	authHTTPClient = &http.Client{Timeout: 30 * time.Second}
	nowFunc        = time.Now
	fetchAuthCode  = getAuthCode
)

func (a *AuthConfig) applyDefaults() error {
	return mergo.Merge(a, AuthConfig{
		ClientID:    authClientID,
		CodeURL:     authCodeURL,
		TokenURL:    authTokenURL,
		RedirectURL: authRedirectURL,
	})
}

// AuthConfig configures the authentication flow
type AuthConfig struct {
	ClientID    string `json:"clientID" yaml:"clientID"`
	CodeURL     string `json:"codeURL" yaml:"codeURL"`
	TokenURL    string `json:"tokenURL" yaml:"tokenURL"`
	RedirectURL string `json:"redirectURL" yaml:"redirectURL"`
}

// Auth represents a set of oauth2 authentication tokens
type Auth struct {
	AuthConfig     `json:"config"`
	Account        string `json:"account"`
	ExpiresIn      int64  `json:"expires_in"` // only used for parsing
	ExpiresAt      int64  `json:"expires_at"`
	AccessToken    string `json:"access_token"`
	RefreshToken   string `json:"refresh_token"`
	mu             sync.Mutex
	path           string    // auth tokens remember their path for use by Refresh()
	lastReauthFail time.Time // cooldown for failed/dismissed interactive reauth
	disableReauth  bool      // prevents recursive interactive reauth during GetUser
}

// AuthError is an authentication error from the Microsoft API. Generally we don't see
// these unless something goes catastrophically wrong with Microsoft's authentication
// services.
type AuthError struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	ErrorCodes       []int  `json:"error_codes"`
	ErrorURI         string `json:"error_uri"`
	Timestamp        string `json:"timestamp"` // json.Unmarshal doesn't like this timestamp format
	TraceID          string `json:"trace_id"`
	CorrelationID    string `json:"correlation_id"`
}

// permanentAuthError indicates the OAuth2 token endpoint explicitly rejected
// the refresh token (e.g. HTTP 400 invalid_grant), as opposed to being offline
// or hitting a transient 5xx/429 server error.
type permanentAuthError struct {
	status int
	body   []byte
}

func (e *permanentAuthError) Error() string {
	return fmt.Sprintf("HTTP %d - token refresh rejected: %s", e.status, string(e.body))
}

func isPermanentAuthError(err error) bool {
	var p *permanentAuthError
	return errors.As(err, &p)
}

// ToFile writes auth tokens to a file
func (a *Auth) ToFile(file string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.toFileLocked(file)
}

func (a *Auth) toFileLocked(file string) error {
	a.path = file
	byteData, err := json.Marshal(a)
	if err != nil {
		return err
	}
	dir := filepath.Dir(file)
	tmp, err := os.CreateTemp(dir, ".auth_tokens-*.tmp")
	if err != nil {
		return os.WriteFile(file, byteData, 0600)
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(byteData); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, file); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// FromFile populates an auth struct from a file
func (a *Auth) FromFile(file string) error {
	contents, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.path = file
	if err := json.Unmarshal(contents, a); err != nil {
		return err
	}
	return a.applyDefaults()
}

func (a *Auth) accessToken() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.AccessToken
}

func (a *Auth) copyFromLocked(src *Auth) {
	if src == nil {
		return
	}
	if src.ClientID != "" {
		a.ClientID = src.ClientID
	}
	if src.CodeURL != "" {
		a.CodeURL = src.CodeURL
	}
	if src.TokenURL != "" {
		a.TokenURL = src.TokenURL
	}
	if src.RedirectURL != "" {
		a.RedirectURL = src.RedirectURL
	}
	if src.Account != "" {
		a.Account = src.Account
	}
	a.ExpiresIn = src.ExpiresIn
	a.ExpiresAt = src.ExpiresAt
	a.AccessToken = src.AccessToken
	if src.RefreshToken != "" {
		a.RefreshToken = src.RefreshToken
	}
}

func (a *Auth) needsRefreshLocked(now int64) bool {
	if a.ExpiresAt <= now+tokenRefreshMargin {
		return true
	}
	if a.ExpiresIn > 0 && a.ExpiresAt > now+a.ExpiresIn+clockJumpTolerance {
		log.Warn().
			Int64("expiresAt", a.ExpiresAt).
			Int64("now", now).
			Int64("expiresIn", a.ExpiresIn).
			Msg("Auth token expiry is further ahead than its lifetime (clock jumped backwards?), forcing renewal.")
		return true
	}
	return false
}

func (a *Auth) refreshWithTokenLocked() error {
	if a.RefreshToken == "" {
		return &permanentAuthError{status: http.StatusBadRequest, body: []byte("empty refresh token")}
	}
	if err := a.applyDefaults(); err != nil {
		return err
	}

	form := url.Values{}
	form.Set("client_id", a.ClientID)
	form.Set("redirect_uri", a.RedirectURL)
	form.Set("refresh_token", a.RefreshToken)
	form.Set("grant_type", "refresh_token")

	resp, err := authHTTPClient.PostForm(a.TokenURL, form)
	if err != nil {
		if IsOffline(err) || resp == nil {
			log.Trace().Err(err).Msg("Network unreachable during token renewal, ignoring.")
		} else {
			log.Error().Err(err).Msg("Could not POST to renew tokens.")
		}
		return err
	}
	defer resp.Body.Close()

	// put here so as to avoid spamming the log when offline
	log.Info().Msg("Auth tokens expired, attempting renewal.")

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Error().Err(err).Msg("Failed to read token renewal response.")
		return err
	}

	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		log.Warn().
			Bytes("response", body).
			Int("http_code", resp.StatusCode).
			Msg("Transient error from token endpoint during renewal; keeping existing tokens.")
		return fmt.Errorf("HTTP %d - transient token endpoint error", resp.StatusCode)
	}

	if resp.StatusCode != http.StatusOK {
		log.Error().
			Bytes("response", body).
			Int("http_code", resp.StatusCode).
			Msg("Token endpoint rejected refresh token.")
		return &permanentAuthError{status: resp.StatusCode, body: body}
	}

	var refreshed Auth
	if err := json.Unmarshal(body, &refreshed); err != nil {
		log.Error().
			Err(err).
			Bytes("response", body).
			Int("http_code", resp.StatusCode).
			Msg("Failed to parse token renewal response.")
		return &permanentAuthError{status: resp.StatusCode, body: body}
	}

	if refreshed.AccessToken == "" {
		log.Error().
			Bytes("response", body).
			Int("http_code", resp.StatusCode).
			Msg("Token renewal response did not contain an access token.")
		return &permanentAuthError{status: resp.StatusCode, body: body}
	}

	if refreshed.ExpiresAt == 0 {
		refreshed.ExpiresAt = nowFunc().Unix() + refreshed.ExpiresIn
	}
	a.AccessToken = refreshed.AccessToken
	if refreshed.RefreshToken != "" {
		a.RefreshToken = refreshed.RefreshToken
	}
	a.ExpiresIn = refreshed.ExpiresIn
	a.ExpiresAt = refreshed.ExpiresAt
	a.lastReauthFail = time.Time{}

	if a.path != "" {
		if err := a.toFileLocked(a.path); err != nil {
			log.Error().Err(err).Str("path", a.path).Msg("Failed to write refreshed auth tokens.")
		}
	}
	return nil
}

func (a *Auth) tryInteractiveReauthLocked() error {
	if a.disableReauth {
		return errors.New("interactive reauthentication disabled")
	}
	if !a.lastReauthFail.IsZero() && nowFunc().Sub(a.lastReauthFail) < reauthCooldown {
		return errors.New("interactive reauthentication in cooldown after recent failure")
	}
	reauth, err := newAuth(a.AuthConfig, a.path, false)
	if err != nil {
		a.lastReauthFail = nowFunc()
		log.Error().Err(err).Msg("Interactive reauthentication failed; will retry later.")
		return err
	}
	a.copyFromLocked(reauth)
	a.lastReauthFail = time.Time{}
	return nil
}

// Refresh auth tokens if expired.
func (a *Auth) Refresh() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.needsRefreshLocked(nowFunc().Unix()) {
		return
	}

	err := a.refreshWithTokenLocked()
	if err == nil {
		return
	}
	if isPermanentAuthError(err) {
		log.Error().Err(err).Msg("Failed to renew access tokens. Attempting to reauthenticate.")
		_ = a.tryInteractiveReauthLocked()
	}
}

// handleUnauthorized attempts to recover from an HTTP 401 response by first
// reusing a token refreshed by a concurrent goroutine, then renewing via the
// refresh token, and only falling back to interactive reauthentication if the
// refresh token itself is permanently rejected.
func (a *Auth) handleUnauthorized(failedToken string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.AccessToken != "" && a.AccessToken != failedToken {
		return a.AccessToken, nil
	}

	if a.RefreshToken != "" {
		log.Warn().Msg("Authentication token rejected (HTTP 401), attempting refresh token renewal before reauth.")
		err := a.refreshWithTokenLocked()
		if err == nil {
			return a.AccessToken, nil
		}
		if !isPermanentAuthError(err) {
			return "", err
		}
		log.Warn().Err(err).Msg("Refresh token rejected, attempting interactive reauthentication.")
	} else {
		log.Warn().Msg("Authentication token rejected and no refresh token available, attempting interactive reauthentication.")
	}

	if err := a.tryInteractiveReauthLocked(); err != nil {
		return "", err
	}
	return a.AccessToken, nil
}

// Get the appropriate authentication URL for the Graph OAuth2 challenge.
func getAuthURL(a AuthConfig) string {
	return a.CodeURL +
		"?client_id=" + a.ClientID +
		"&scope=" + url.PathEscape("user.read files.readwrite.all offline_access") +
		"&response_type=code" +
		"&redirect_uri=" + a.RedirectURL
}

// getAuthCodeHeadless has the user perform authentication in their own browser
// instead of WebKit2GTK and then input the auth code in the terminal.
func getAuthCodeHeadless(a AuthConfig, accountName string) (string, error) {
	fmt.Printf("Please visit the following URL:\n%s\n\n", getAuthURL(a))
	fmt.Println("Please enter the redirect URL once you are redirected to a " +
		"blank page (after \"Let this app access your info?\"):")
	var response string
	fmt.Scanln(&response)
	return parseAuthCode(response)
}

// parseAuthCode is used to parse the auth code out of the redirect the server gives us
// after successful authentication
func parseAuthCode(authURL string) (string, error) {
	if authURL == "" {
		return "", errors.New("no redirect URL returned (authentication cancelled or window closed)")
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		return "", err
	}
	params := parsed.Query()
	if authErr := params.Get("error"); authErr != "" {
		if desc := params.Get("error_description"); desc != "" {
			return "", fmt.Errorf("oauth error %s: %s", authErr, desc)
		}
		return "", fmt.Errorf("oauth error: %s", authErr)
	}
	code := params.Get("code")
	if code == "" {
		return "", errors.New("no authorization code returned in redirect URL")
	}
	return code, nil
}

// Exchange an auth code for a set of access tokens (returned as a new Auth struct).
func getAuthTokens(a AuthConfig, authCode string) (*Auth, error) {
	if authCode == "" {
		return nil, errors.New("cannot exchange empty authorization code for tokens")
	}
	form := url.Values{}
	form.Set("client_id", a.ClientID)
	form.Set("redirect_uri", a.RedirectURL)
	form.Set("code", authCode)
	form.Set("grant_type", "authorization_code")

	resp, err := authHTTPClient.PostForm(a.TokenURL, form)
	if err != nil {
		log.Error().Err(err).Msg("Could not POST to obtain auth tokens.")
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var auth Auth
	_ = json.Unmarshal(body, &auth)
	if auth.ExpiresAt == 0 {
		auth.ExpiresAt = nowFunc().Unix() + auth.ExpiresIn
	}
	auth.AuthConfig = a

	if resp.StatusCode != http.StatusOK || auth.AccessToken == "" || auth.RefreshToken == "" {
		var authErr AuthError
		var fields zerolog.Logger
		if err := json.Unmarshal(body, &authErr); err == nil && authErr.Error != "" {
			// we got a parseable error message out of microsoft's servers
			fields = log.With().
				Int("status", resp.StatusCode).
				Str("error", authErr.Error).
				Str("errorDescription", authErr.ErrorDescription).
				Str("helpUrl", authErr.ErrorURI).
				Logger()
			fields.Error().Msg("Failed to retrieve access tokens.")
			return nil, fmt.Errorf("HTTP %d - %s: %s", resp.StatusCode, authErr.Error, authErr.ErrorDescription)
		}
		// things are extra broken and this is an error type we haven't seen before
		fields = log.With().
			Int("status", resp.StatusCode).
			Bytes("response", body).
			Logger()
		fields.Error().Msg("Failed to retrieve access tokens.")
		return nil, fmt.Errorf("HTTP %d - failed to retrieve access tokens", resp.StatusCode)
	}
	return &auth, nil
}

// newAuth performs initial authentication flow and saves tokens to disk. The headless
// parameter determines if we will try to auth directly in the terminal instead of
// doing it via embedded browser.
func newAuth(config AuthConfig, path string, headless bool) (*Auth, error) {
	// load the old account name
	old := Auth{}
	if path != "" {
		_ = old.FromFile(path)
	}

	if err := config.applyDefaults(); err != nil {
		return nil, err
	}
	var (
		code string
		err  error
	)
	if headless {
		code, err = getAuthCodeHeadless(config, old.Account)
	} else {
		// in a build without CGO, this will be the same as above
		code, err = fetchAuthCode(config, old.Account)
	}
	if err != nil {
		return nil, err
	}

	auth, err := getAuthTokens(config, code)
	if err != nil {
		return nil, err
	}

	auth.disableReauth = true
	if user, err := GetUser(auth); err == nil {
		auth.Account = user.UserPrincipalName
	}
	auth.disableReauth = false

	if path != "" {
		if err := auth.ToFile(path); err != nil {
			log.Error().Err(err).Str("path", path).Msg("Failed to save auth tokens.")
		}
	}
	return auth, nil
}

// Authenticate performs authentication to Graph or load auth/refreshes it
// from an existing file. If headless is true, we will authenticate in the
// terminal.
func Authenticate(config AuthConfig, path string, headless bool) *Auth {
	auth := &Auth{}
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		// no tokens found, gotta start oauth flow from beginning
		auth, err = newAuth(config, path, headless)
		if err != nil {
			log.Fatal().Err(err).Msg("Authentication failed and cannot continue.")
		}
	} else {
		// we already have tokens, no need to force a new auth flow
		if err := auth.FromFile(path); err != nil {
			log.Error().Err(err).Str("path", path).Msg("Failed to read auth tokens from disk.")
		}
		auth.Refresh()
	}
	return auth
}
