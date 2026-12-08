package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthCodeFormat(t *testing.T) {
	// faked personal auth code
	code, err := parseAuthCode("https://login.live.com/oauth20_desktop.srf?code=M.R3_BAY.abcd526-817f-*!$d8e9-590c-1227b45c7be2&lc=4105")
	assert.NoError(t, err)
	assert.Equal(t, "M.R3_BAY.abcd526-817f-*!$d8e9-590c-1227b45c7be2", code,
		"Personal auth code did not match expected result.")

	// faked business auth code
	code, err = parseAuthCode("https://login.live.com/oauth20_desktop.srf?code=0.BAAA-AeXRPDP_sEe7XktwiDweriowjeirjcDQQvKtFoKktMINkhdEzAAA.AQABAAAAARWERAB2UyzwtQEKR7-rWbgdcBZICdWKCJnfnPJurxUN_QbF3GS6OQqQiK987AbLAv2QykQMIGAz4XCvkO8kB3XC8RYV10qmnmHcMUgo7u5UubpgpR3OW3TVlMSZ-3vxjkcEHlsnVoBqfUFdcj8fYR_mP6w0xkB8MmLG3i5F-JtcaLKfQu13941lsdjkfdh0acjHBGJHVzpBbuiVfzN6vMygFiS2xAQGF668M_l69dXRmG1tq3ZwU6J0-FWYNfK_Ro4YS2m38bcNmZQ8iEolV78t34HKxCYZnl4iqeYF7b7hkTM7ZIcsDBoeZvW1Cu6dIQ7xC4NZGILltOXY5V6A-kcLCZaYuSFW_R8dEM-cqGr_5Gv1GhgfqyXd-2XYNvGda9ok20JrYEmMiezfnyRV-vc7rdtlLOVI_ubzhrjezAvtAApPEj3dJdcmW_0qns_R27pVDlU1xkDagQAquhrftE_sZHbRGvnAsdfaoim1SjcX7QosTELyoWeAczip4MPYqmJ1uVjpWb533vA5WZMyWatiDuNYhnj48SsfEP2zaUQFU55Aj90hEOhOPl77AOu0-zNfAGXeWAQhTPO2rZ0ZgHottFwLoq8aA52sTW-hf7kB0chFUaUvLkxKr1L-Zi7vyCBoArlciFV3zyMxiQ8kjR3vxfwlerjowicmcgqJD-8lxioiwerwlbrlQWyAA&session_state=3fa7b212-7dbb-44e6-bddd-812fwieojw914341")
	assert.NoError(t, err)
	if code != "0.BAAA-AeXRPDP_sEe7XktwiDweriowjeirjcDQQvKtFoKktMINkhdEzAAA.AQABAAAAARWERAB2UyzwtQEKR7-rWbgdcBZICdWKCJnfnPJurxUN_QbF3GS6OQqQiK987AbLAv2QykQMIGAz4XCvkO8kB3XC8RYV10qmnmHcMUgo7u5UubpgpR3OW3TVlMSZ-3vxjkcEHlsnVoBqfUFdcj8fYR_mP6w0xkB8MmLG3i5F-JtcaLKfQu13941lsdjkfdh0acjHBGJHVzpBbuiVfzN6vMygFiS2xAQGF668M_l69dXRmG1tq3ZwU6J0-FWYNfK_Ro4YS2m38bcNmZQ8iEolV78t34HKxCYZnl4iqeYF7b7hkTM7ZIcsDBoeZvW1Cu6dIQ7xC4NZGILltOXY5V6A-kcLCZaYuSFW_R8dEM-cqGr_5Gv1GhgfqyXd-2XYNvGda9ok20JrYEmMiezfnyRV-vc7rdtlLOVI_ubzhrjezAvtAApPEj3dJdcmW_0qns_R27pVDlU1xkDagQAquhrftE_sZHbRGvnAsdfaoim1SjcX7QosTELyoWeAczip4MPYqmJ1uVjpWb533vA5WZMyWatiDuNYhnj48SsfEP2zaUQFU55Aj90hEOhOPl77AOu0-zNfAGXeWAQhTPO2rZ0ZgHottFwLoq8aA52sTW-hf7kB0chFUaUvLkxKr1L-Zi7vyCBoArlciFV3zyMxiQ8kjR3vxfwlerjowicmcgqJD-8lxioiwerwlbrlQWyAA" {
		t.Error("Business auth code did not match expected result.")
	}

	// dismissed/cancelled auth window returns empty string
	_, err = parseAuthCode("")
	assert.Error(t, err)

	// redirect without code
	_, err = parseAuthCode("https://login.live.com/oauth20_desktop.srf?lc=4105")
	assert.Error(t, err)

	// oauth error redirect
	_, err = parseAuthCode("https://login.live.com/oauth20_desktop.srf?error=access_denied&error_description=cancelled")
	assert.Error(t, err)
}

func TestAuthFromfile(t *testing.T) {
	t.Parallel()
	require.FileExists(t, ".auth_tokens.json")

	var auth Auth
	auth.FromFile(".auth_tokens.json")
	assert.NotEqual(t, "", auth.AccessToken, "Could not load auth tokens from '.auth_tokens.json'!")
}

func TestAuthRefresh(t *testing.T) {
	t.Parallel()
	require.FileExists(t, ".auth_tokens.json")

	var auth Auth
	auth.FromFile(".auth_tokens.json")
	auth.ExpiresAt = 0 // force an auth refresh
	auth.Refresh()
	if auth.ExpiresAt <= time.Now().Unix() {
		t.Fatal("Auth could not be refreshed successfully!")
	}
}

func TestAuthConfigMerge(t *testing.T) {
	t.Parallel()

	testConfig := AuthConfig{RedirectURL: "test"}
	assert.NoError(t, testConfig.applyDefaults())
	assert.Equal(t, "test", testConfig.RedirectURL)
	assert.Equal(t, authClientID, testConfig.ClientID)
}

func TestRefreshProactiveAndClockJump(t *testing.T) {
	origNow := nowFunc
	origFetch := fetchAuthCode
	t.Cleanup(func() {
		nowFunc = origNow
		fetchAuthCode = origFetch
	})

	baseTime := time.Unix(1_800_000_000, 0)
	nowFunc = func() time.Time { return baseTime }
	fetchAuthCode = func(AuthConfig, string) (string, error) {
		t.Fatal("unexpected interactive reauth")
		return "", errors.New("unexpected")
	}

	var tokenCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		assert.Equal(t, "refresh_token", r.Form.Get("grant_type"))
		n := tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-access-" + string(rune('0'+n)),
			"refresh_token": "fresh-refresh-" + string(rune('0'+n)),
			"expires_in":    3599,
		})
	}))
	defer tokenSrv.Close()

	tokenPath := filepath.Join(t.TempDir(), "auth_tokens.json")

	// 1. Within the proactive refresh margin (2 minutes before expiry) -> refreshes.
	auth := &Auth{
		AuthConfig: AuthConfig{
			ClientID:    "cid",
			TokenURL:    tokenSrv.URL,
			RedirectURL: "https://example.invalid/cb",
		},
		ExpiresIn:    3599,
		ExpiresAt:    baseTime.Unix() + 120,
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		path:         tokenPath,
	}
	auth.Refresh()
	assert.Equal(t, int32(1), tokenCalls.Load())
	assert.Equal(t, "fresh-access-1", auth.AccessToken)
	assert.Equal(t, baseTime.Unix()+3599, auth.ExpiresAt)

	// 2. Fresh token well outside margin -> no refresh.
	auth.Refresh()
	assert.Equal(t, int32(1), tokenCalls.Load())

	// 3. System clock jumped backwards by 11 hours (ExpiresAt > now + ExpiresIn + tolerance) -> refreshes.
	auth.ExpiresAt = baseTime.Unix() + 11*3600
	auth.Refresh()
	assert.Equal(t, int32(2), tokenCalls.Load())
	assert.Equal(t, "fresh-access-2", auth.AccessToken)
	assert.Equal(t, baseTime.Unix()+3599, auth.ExpiresAt)

	// Verify tokens were persisted atomically to disk.
	var reloaded Auth
	require.NoError(t, reloaded.FromFile(tokenPath))
	assert.Equal(t, "fresh-access-2", reloaded.AccessToken)
	assert.Equal(t, "fresh-refresh-2", reloaded.RefreshToken)
}

func TestRequest401RefreshesWithoutInteractiveAuth(t *testing.T) {
	origGraphURL := graphBaseURL
	origFetch := fetchAuthCode
	t.Cleanup(func() {
		graphBaseURL = origGraphURL
		fetchAuthCode = origFetch
	})

	fetchAuthCode = func(AuthConfig, string) (string, error) {
		t.Fatal("should not open interactive browser when refresh token is valid")
		return "", errors.New("unexpected")
	}

	var tokenCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "renewed-token",
			"refresh_token": "renewed-refresh",
			"expires_in":    3599,
		})
	}))
	defer tokenSrv.Close()

	graphSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "bearer renewed-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken","message":"Access token has expired."}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"root"}`))
	}))
	defer graphSrv.Close()
	graphBaseURL = graphSrv.URL

	// Token appears unexpired locally (e.g. due to clock slew), so Refresh() won't fire first.
	auth := &Auth{
		AuthConfig: AuthConfig{
			ClientID:    "cid",
			TokenURL:    tokenSrv.URL,
			RedirectURL: "https://example.invalid/cb",
		},
		ExpiresIn:    3599,
		ExpiresAt:    time.Now().Unix() + 1800,
		AccessToken:  "stale-token",
		RefreshToken: "valid-refresh",
		path:         filepath.Join(t.TempDir(), "auth_tokens.json"),
	}

	// Fire 8 concurrent requests that all hit 401 with "stale-token".
	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	bodies := make([][]byte, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			bodies[idx], errs[idx] = Get("/me/drive/root", auth)
		}(i)
	}
	wg.Wait()

	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, `{"id":"root"}`, string(bodies[i]))
	}
	// Mutex + failedToken deduplication ensures only ONE refresh call happened.
	assert.Equal(t, int32(1), tokenCalls.Load())
}

func TestStreamContent401RefreshesWithoutInteractiveAuth(t *testing.T) {
	origGraphURL := graphBaseURL
	origFetch := fetchAuthCode
	t.Cleanup(func() {
		graphBaseURL = origGraphURL
		fetchAuthCode = origFetch
	})

	fetchAuthCode = func(AuthConfig, string) (string, error) {
		t.Fatal("should not open interactive browser when refresh token is valid")
		return "", errors.New("unexpected")
	}

	var tokenCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "dl-renewed",
			"refresh_token": "dl-refresh",
			"expires_in":    3599,
		})
	}))
	defer tokenSrv.Close()

	graphSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "bearer dl-renewed" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken","message":"expired"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello world"))
	}))
	defer graphSrv.Close()
	graphBaseURL = graphSrv.URL

	auth := &Auth{
		AuthConfig: AuthConfig{
			ClientID:    "cid",
			TokenURL:    tokenSrv.URL,
			RedirectURL: "https://example.invalid/cb",
		},
		ExpiresIn:    3599,
		ExpiresAt:    time.Now().Unix() + 1800,
		AccessToken:  "dl-stale",
		RefreshToken: "valid-refresh",
	}

	var buf bytes.Buffer
	n, err := GetItemContentStreamContext(context.Background(), "item1", auth, &buf, 11, nil)
	require.NoError(t, err)
	assert.Equal(t, uint64(11), n)
	assert.Equal(t, "hello world", buf.String())
	assert.Equal(t, int32(1), tokenCalls.Load())
}

func TestRefreshTransientServerErrorDoesNotCorruptTokensOrReauth(t *testing.T) {
	origFetch := fetchAuthCode
	t.Cleanup(func() { fetchAuthCode = origFetch })

	fetchAuthCode = func(AuthConfig, string) (string, error) {
		t.Fatal("transient 503 must not open interactive auth")
		return "", errors.New("unexpected")
	}

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"temporarily_unavailable"}`))
	}))
	defer tokenSrv.Close()

	auth := &Auth{
		AuthConfig: AuthConfig{
			ClientID:    "cid",
			TokenURL:    tokenSrv.URL,
			RedirectURL: "https://example.invalid/cb",
		},
		ExpiresIn:    3599,
		ExpiresAt:    100, // expired
		AccessToken:  "existing-access",
		RefreshToken: "existing-refresh",
	}

	auth.Refresh()
	// Existing tokens and expiry must remain untouched (not bumped into the future).
	assert.Equal(t, "existing-access", auth.AccessToken)
	assert.Equal(t, "existing-refresh", auth.RefreshToken)
	assert.Equal(t, int64(100), auth.ExpiresAt)
}

func TestRefreshPermanentFailureUpdatesInPlaceAndRespectsCooldown(t *testing.T) {
	origGraphURL := graphBaseURL
	origNow := nowFunc
	origFetch := fetchAuthCode
	t.Cleanup(func() {
		graphBaseURL = origGraphURL
		nowFunc = origNow
		fetchAuthCode = origFetch
	})

	curTime := time.Unix(1_800_000_000, 0)
	nowFunc = func() time.Time { return curTime }

	graphSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/me" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"userPrincipalName":"user@example.com"}`))
			return
		}
		if r.Header.Get("Authorization") != "bearer interactive-access" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer graphSrv.Close()
	graphBaseURL = graphSrv.URL

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		if r.Form.Get("grant_type") == "refresh_token" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"revoked"}`))
			return
		}
		assert.Equal(t, "authorization_code", r.Form.Get("grant_type"))
		assert.Equal(t, "good-code", r.Form.Get("code"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "interactive-access",
			"refresh_token": "interactive-refresh",
			"expires_in":    3599,
		})
	}))
	defer tokenSrv.Close()

	// 1. Dismissed popup returns an error cleanly (no fatal exit) and triggers cooldown.
	var popupCalls atomic.Int32
	fetchAuthCode = func(AuthConfig, string) (string, error) {
		popupCalls.Add(1)
		return "", errors.New("window closed")
	}

	tokenPath := filepath.Join(t.TempDir(), "auth_tokens.json")
	auth := &Auth{
		AuthConfig: AuthConfig{
			ClientID:    "cid",
			TokenURL:    tokenSrv.URL,
			RedirectURL: "https://example.invalid/cb",
		},
		ExpiresIn:    3599,
		ExpiresAt:    curTime.Unix() + 1800,
		AccessToken:  "dead-access",
		RefreshToken: "revoked-refresh",
		path:         tokenPath,
	}

	_, err := Get("/me/drive/root", auth)
	require.Error(t, err)
	assert.Equal(t, int32(1), popupCalls.Load())

	// Second call during cooldown must not spawn another popup.
	_, err = Get("/me/drive/root", auth)
	require.Error(t, err)
	assert.Equal(t, int32(1), popupCalls.Load())

	// 2. After cooldown expires, successful interactive reauth updates *auth in place.
	curTime = curTime.Add(reauthCooldown + time.Second)
	fetchAuthCode = func(AuthConfig, string) (string, error) {
		popupCalls.Add(1)
		return "good-code", nil
	}

	body, err := Get("/me/drive/root", auth)
	require.NoError(t, err)
	assert.Equal(t, `{"ok":true}`, string(body))
	assert.Equal(t, int32(2), popupCalls.Load())
	assert.Equal(t, "interactive-access", auth.AccessToken)
	assert.Equal(t, "interactive-refresh", auth.RefreshToken)
	assert.Equal(t, "user@example.com", auth.Account)

	// Also verify Refresh() updates *auth in place when falling back to interactive reauth.
	auth.ExpiresAt = 0
	auth.RefreshToken = "revoked-refresh"
	auth.Refresh()
	assert.Equal(t, "interactive-access", auth.AccessToken)
	assert.Equal(t, "interactive-refresh", auth.RefreshToken)
	assert.Equal(t, int32(3), popupCalls.Load())
}
