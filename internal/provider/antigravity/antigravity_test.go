package antigravity

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	usageprovider "github.com/durandom/token-burn/internal/provider"
	_ "modernc.org/sqlite"
)

func TestFetchMapsCloudCodeModels(t *testing.T) {
	stateDB := writeStateDB(t, tokenEnvelope("agy-token", time.Date(2026, 6, 19, 12, 0, 0, 0, time.UTC)))
	now := time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC)

	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1internal:loadCodeAssist" {
			// No project ID in this fixture, so fetchSnapshot falls back to
			// the legacy fetchAvailableModels path exercised below.
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if r.URL.Path != "/v1internal:fetchAvailableModels" {
			t.Fatalf("path = %q, want loadCodeAssist or fetchAvailableModels", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{
			"models": {
				"gemini-3-pro": {
					"displayName": "Gemini 3 Pro",
					"model": "gemini-3-pro",
					"quotaInfo": {
						"remainingFraction": 0.8,
						"resetTime": "2026-06-26T10:00:00Z"
					}
				},
				"gemini-3-flash": {
					"displayName": "Gemini 3 Flash",
					"model": "gemini-3-flash",
					"quotaInfo": {
						"remainingFraction": 0.9,
						"resetTime": "2026-06-26T10:00:00Z"
					}
				},
				"claude-sonnet": {
					"displayName": "Claude Sonnet 4.5",
					"model": "claude-sonnet",
					"quotaInfo": {
						"remainingFraction": 0.45,
						"resetTime": "2026-06-19T15:00:00Z"
					}
				},
				"internal": {
					"displayName": "Hidden",
					"model": "internal",
					"isInternal": true,
					"quotaInfo": {"remainingFraction": 0.1}
				}
			}
		}`))
	}))
	defer server.Close()

	snap, err := (&Provider{
		BaseURLs:       []string{server.URL},
		StateDBPaths:   []string{stateDB},
		KeychainSecret: func() (string, error) { return "", nil },
		CLITokenPath:   filepath.Join(t.TempDir(), "missing-cli-token"),
		Now:            func() time.Time { return now },
	}).Fetch(context.Background(), usageprovider.Account{ID: "antigravity-default"})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if gotAuth != "Bearer agy-token" {
		t.Fatalf("Authorization = %q, want bearer token", gotAuth)
	}
	if snap.Provider != "antigravity" || snap.Source != sourceAvailableModels || snap.AccountID != "antigravity-default" {
		t.Fatalf("snapshot metadata = %#v", snap)
	}
	byName := windowsByName(snap.Windows)
	if got := byName["gemini"].UsedPercent; math.Abs(got-20) > 0.0001 {
		t.Fatalf("gemini used = %v, want 20", got)
	}
	if byName["gemini"].ResetAt == nil || byName["gemini"].ResetAt.Format(time.RFC3339) != "2026-06-26T10:00:00Z" {
		t.Fatalf("gemini reset = %v", byName["gemini"].ResetAt)
	}
	if got := byName["claude_and_gpt"].UsedPercent; math.Abs(got-55) > 0.0001 {
		t.Fatalf("claude_and_gpt used = %v, want 55", got)
	}
	if got := snap.Raw["gemini_model"]; got != "gemini-3-pro" {
		t.Fatalf("gemini_model = %#v, want gemini-3-pro", got)
	}
}

// TestFetchPrefersQuotaSummaryOverLegacyModels replays a real
// retrieveUserQuotaSummary payload captured while a Gemini five-hour window
// was genuinely exhausted ("Individual quota reached ... resets in 2h").
// fetchAvailableModels could not represent this: it has no weekly bucket at
// all, and once a pool is blocked it tends to stop reporting real fractions
// for that pool's models rather than reporting them as exhausted.
func TestFetchPrefersQuotaSummaryOverLegacyModels(t *testing.T) {
	stateDB := writeStateDB(t, tokenEnvelope("agy-token", time.Date(2026, 6, 19, 12, 0, 0, 0, time.UTC)))
	now := time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC)

	var fetchAvailableModelsCalled bool
	var gotUserAgent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUserAgent = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1internal:loadCodeAssist":
			_, _ = w.Write([]byte(`{
				"cloudaicompanionProject": "round-yew-rtd9f",
				"currentTier": {"id": "free-tier"},
				"paidTier": {"id": "g1-pro-tier", "name": "Google AI Pro"}
			}`))
		case "/v1internal:retrieveUserQuotaSummary":
			if !strings.HasPrefix(r.Header.Get("User-Agent"), "antigravity/cli/") {
				// Cloud Code omits Gemini 4 quota groups when the CLI surface/version
				// User-Agent is missing.
				_, _ = w.Write([]byte(`{
					"groups": [
						{
							"displayName": "Claude and GPT models",
							"buckets": [
								{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 1},
								{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1}
							]
						}
					]
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"groups": [
					{
						"displayName": "Gemini Models",
						"description": "Models within this group: Gemini Flash, Gemini Pro",
						"buckets": [
							{
								"bucketId": "gemini-weekly",
								"displayName": "Weekly Limit Remaining",
								"window": "weekly",
								"resetTime": "2026-06-26T13:49:38Z",
								"description": "You have hit your 5-hour limit, so the weekly limit does not currently apply.",
								"remainingFraction": 0.5140309
							},
							{
								"bucketId": "gemini-5h",
								"displayName": "Five Hour Limit Remaining",
								"window": "5h",
								"resetTime": "2026-06-19T12:06:27Z",
								"description": "You have hit your 5-hour limit, it will refresh in 2 hours, 22 minutes.",
								"remainingFraction": 0
							}
						]
					},
					{
						"displayName": "Claude and GPT models",
						"description": "Models within this group: Claude Opus, Claude Sonnet, GPT-OSS",
						"buckets": [
							{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "resetTime": "2026-06-27T09:44:05Z", "remainingFraction": 1},
							{"bucketId": "3p-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "resetTime": "2026-06-19T14:44:05Z", "remainingFraction": 1}
						]
					}
				]
			}`))
		case "/v1internal:fetchAvailableModels":
			fetchAvailableModelsCalled = true
			_, _ = w.Write([]byte(`{"models":{}}`))
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	snap, err := (&Provider{
		BaseURLs:       []string{server.URL},
		StateDBPaths:   []string{stateDB},
		KeychainSecret: func() (string, error) { return "", nil },
		CLITokenPath:   filepath.Join(t.TempDir(), "missing-cli-token"),
		Now:            func() time.Time { return now },
	}).Fetch(context.Background(), usageprovider.Account{ID: "antigravity-default"})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if fetchAvailableModelsCalled {
		t.Fatal("fetchAvailableModels was called even though retrieveUserQuotaSummary succeeded")
	}
	if gotUserAgent != "antigravity/cli/1.5.32" {
		t.Fatalf("User-Agent = %q, want antigravity/cli/1.5.32", gotUserAgent)
	}
	if snap.PlanType != "Google AI Pro" {
		t.Fatalf("PlanType = %q, want Google AI Pro", snap.PlanType)
	}

	byName := windowsByName(snap.Windows)
	if got := byName["gemini"].UsedPercent; math.Abs(got-100) > 0.0001 {
		t.Fatalf("gemini (5h) used = %v, want 100 (exhausted)", got)
	}
	if !byName["gemini"].LimitReached {
		t.Fatal("gemini (5h) window should report LimitReached")
	}
	if byName["gemini"].ResetAt == nil || byName["gemini"].ResetAt.Format(time.RFC3339) != "2026-06-19T12:06:27Z" {
		t.Fatalf("gemini (5h) reset = %v", byName["gemini"].ResetAt)
	}
	if got := byName["gemini_weekly"].UsedPercent; math.Abs(got-48.59691) > 0.001 {
		t.Fatalf("gemini_weekly used = %v, want ~48.6 (not exhausted)", got)
	}
	if got := byName["claude_and_gpt"].UsedPercent; got != 0 {
		t.Fatalf("claude_and_gpt (5h) used = %v, want 0", got)
	}
	if got := byName["claude_and_gpt_weekly"].UsedPercent; got != 0 {
		t.Fatalf("claude_and_gpt_weekly used = %v, want 0", got)
	}
	if got := snap.Raw["gemini_status"]; got != "You have hit your 5-hour limit, it will refresh in 2 hours, 22 minutes." {
		t.Fatalf("gemini_status = %#v", got)
	}
}

func TestFetchUsesKeychainWhenStateDBMissing(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"models":{}}`))
	}))
	defer server.Close()

	_, err := (&Provider{
		BaseURLs:       []string{server.URL},
		StateDBPaths:   []string{filepath.Join(t.TempDir(), "missing.vscdb")},
		KeychainSecret: func() (string, error) { return `{"oauth":{"access_token":"keychain-token"}}`, nil },
		CLITokenPath:   filepath.Join(t.TempDir(), "missing-cli-token"),
	}).Fetch(context.Background(), usageprovider.Account{})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if gotAuth != "Bearer keychain-token" {
		t.Fatalf("Authorization = %q, want keychain token", gotAuth)
	}
}

func TestFetchUsesCLITokenFileWhenStateDBAndKeychainMissing(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"models":{}}`))
	}))
	defer server.Close()

	cliTokenPath := filepath.Join(t.TempDir(), "antigravity-oauth-token")
	if err := os.WriteFile(cliTokenPath, []byte(`{
		"token": {
			"access_token": "cli-token",
			"token_type": "Bearer",
			"refresh_token": "cli-refresh",
			"expiry": "2026-06-26T10:00:00Z"
		},
		"auth_method": "consumer"
	}`), 0o600); err != nil {
		t.Fatalf("write cli token file: %v", err)
	}

	_, err := (&Provider{
		BaseURLs:       []string{server.URL},
		StateDBPaths:   []string{filepath.Join(t.TempDir(), "missing.vscdb")},
		KeychainSecret: func() (string, error) { return "", nil },
		CLITokenPath:   cliTokenPath,
		Now:            func() time.Time { return time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC) },
	}).Fetch(context.Background(), usageprovider.Account{})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if gotAuth != "Bearer cli-token" {
		t.Fatalf("Authorization = %q, want cli token", gotAuth)
	}
}

func TestFetchExpiredTokenIsTyped(t *testing.T) {
	stateDB := writeStateDB(t, tokenEnvelopeWithRefresh("expired-token", "", time.Date(2026, 6, 19, 9, 0, 0, 0, time.UTC)))
	_, err := (&Provider{
		BaseURLs:       []string{"http://127.0.0.1"},
		StateDBPaths:   []string{stateDB},
		KeychainSecret: func() (string, error) { return "", nil },
		CLITokenPath:   filepath.Join(t.TempDir(), "missing-cli-token"),
		Now:            func() time.Time { return time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC) },
	}).Fetch(context.Background(), usageprovider.Account{})

	var perr *usageprovider.Error
	if !errors.As(err, &perr) || perr.Code != usageprovider.ErrAuthExpired {
		t.Fatalf("error = %#v, want auth_expired", err)
	}
	if strings.Contains(err.Error(), "expired-token") {
		t.Fatalf("error leaks token: %v", err)
	}
}

func TestFetchRefreshesExpiredStateToken(t *testing.T) {
	stateDB := writeStateDB(t, tokenEnvelopeWithRefresh("expired-token", "refresh-token", time.Date(2026, 6, 19, 9, 0, 0, 0, time.UTC)))
	now := time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC)
	cachePath := filepath.Join(t.TempDir(), "cache.json")

	var sawRefresh bool
	var gotModelAuth string
	oauthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRefresh = true
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm() error = %v", err)
		}
		if got := r.Form.Get("refresh_token"); got != "refresh-token" {
			t.Fatalf("refresh_token = %q, want refresh-token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-token","expires_in":3600}`))
	}))
	defer oauthServer.Close()

	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotModelAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"models":{"gemini-3-pro":{"displayName":"Gemini 3 Pro","model":"gemini-3-pro","quotaInfo":{"remainingFraction":0.75}}}}`))
	}))
	defer modelServer.Close()

	snap, err := (&Provider{
		BaseURLs:       []string{modelServer.URL},
		OAuthURL:       oauthServer.URL,
		OAuthClientID:  "client-id",
		OAuthSecret:    "client-secret",
		StateDBPaths:   []string{stateDB},
		TokenCachePath: cachePath,
		KeychainSecret: func() (string, error) { return "", nil },
		CLITokenPath:   filepath.Join(t.TempDir(), "missing-cli-token"),
		Now:            func() time.Time { return now },
	}).Fetch(context.Background(), usageprovider.Account{})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if !sawRefresh {
		t.Fatal("oauth refresh was not called")
	}
	if gotModelAuth != "Bearer fresh-token" {
		t.Fatalf("Authorization = %q, want fresh token", gotModelAuth)
	}
	if got := windowsByName(snap.Windows)["gemini"].UsedPercent; math.Abs(got-25) > 0.0001 {
		t.Fatalf("gemini used = %v, want 25", got)
	}
	if data, err := os.ReadFile(cachePath); err != nil || !strings.Contains(string(data), "fresh-token") {
		t.Fatalf("cache file = %q, err = %v; want fresh-token", data, err)
	}
}

func TestFetchHTTPAuthFailureIsTyped(t *testing.T) {
	stateDB := writeStateDB(t, tokenEnvelope("agy-token", time.Date(2026, 6, 19, 12, 0, 0, 0, time.UTC)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer server.Close()

	_, err := (&Provider{
		BaseURLs:       []string{server.URL},
		StateDBPaths:   []string{stateDB},
		KeychainSecret: func() (string, error) { return "", nil },
		CLITokenPath:   filepath.Join(t.TempDir(), "missing-cli-token"),
		Now:            func() time.Time { return time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC) },
	}).Fetch(context.Background(), usageprovider.Account{})

	var perr *usageprovider.Error
	if !errors.As(err, &perr) || perr.Code != usageprovider.ErrAuthExpired {
		t.Fatalf("error = %#v, want auth_expired", err)
	}
}

func TestAccessTokenFromKeychainSecret(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte(`{"access_token":"wrapped"}`))
	tests := []struct {
		name   string
		secret string
		want   string
	}{
		{name: "json", secret: `{"credentials":{"access_token":"json-token"}}`, want: "json-token"},
		{name: "base64", secret: "go-keyring-base64:" + encoded, want: "wrapped"},
		{name: "bearer", secret: "Bearer plain-token", want: "plain-token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := accessTokenFromKeychainSecret(tt.secret); got != tt.want {
				t.Fatalf("token = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTokenFromKeychainSecretExtractsRefreshToken(t *testing.T) {
	token := tokenFromKeychainSecret(`{"token":{"access_token":"access","refresh_token":"refresh","expiry":"2026-12-16T15:08:25.796172+01:00"}}`)
	if token.AccessToken != "access" || token.RefreshToken != "refresh" {
		t.Fatalf("token = %#v, want access and refresh", token)
	}
	wantExpiry := time.Date(2026, 12, 16, 14, 8, 25, 0, time.UTC).Unix()
	if token.ExpirySeconds != wantExpiry {
		t.Fatalf("ExpirySeconds = %d, want %d", token.ExpirySeconds, wantExpiry)
	}
}

func TestFetchUsesAccountAntigravityCLIVersionOverride(t *testing.T) {
	stateDB := writeStateDB(t, tokenEnvelope("agy-token", time.Date(2026, 6, 19, 12, 0, 0, 0, time.UTC)))
	var gotUA string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":{}}`))
	}))
	defer server.Close()

	_, err := (&Provider{
		BaseURLs:       []string{server.URL},
		StateDBPaths:   []string{stateDB},
		KeychainSecret: func() (string, error) { return "", nil },
		CLITokenPath:   filepath.Join(t.TempDir(), "missing-cli-token"),
		Now:            func() time.Time { return time.Date(2026, 6, 19, 10, 0, 0, 0, time.UTC) },
	}).Fetch(context.Background(), usageprovider.Account{
		ID:                    "antigravity-default",
		AntigravityCLIVersion: "2.0.1",
	})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if gotUA != "antigravity/cli/2.0.1" {
		t.Fatalf("User-Agent = %q, want antigravity/cli/2.0.1", gotUA)
	}
}

func TestFetchPrefersUnifiedKeychainAndUsesUnifiedOAuthClient(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	cachePath := filepath.Join(t.TempDir(), "antigravity-auth.json")
	// Write an expired orphan cache file to ensure it is dropped rather than
	// causing a spurious auth_expired or shadowing vendor refresh.
	if err := os.WriteFile(cachePath, []byte(`{"access_token":"stale-cache","expiry_seconds":1797431473}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var refreshedClientID string
	var refreshedToken string
	var refreshCalls int
	oauthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls++
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		refreshedClientID = r.Form.Get("client_id")
		refreshedToken = r.Form.Get("refresh_token")
		if refreshedClientID != "unified-client-id" {
			http.Error(w, `{"error":"unauthorized_client"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh-unified-access","expires_in":3600}`))
	}))
	defer oauthServer.Close()

	var gotBearer string
	var gotTrack string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBearer = r.Header.Get("Authorization")
		gotTrack = r.Header.Get("X-Aicode-Account-Track")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1internal:loadCodeAssist" {
			if gotTrack != "consumer" {
				// Unified tokens without X-Aicode-Account-Track: consumer return no project.
				_, _ = w.Write([]byte(`{"ineligibleTiers":[{"reasonCode":"GOOGLE_TOS_NOT_SUPPORTED_BY_CLIENT"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"aicode-consumers","paidTier":{"name":"Google AI Ultra"}}`))
			return
		}
		if r.URL.Path == "/v1internal:retrieveUserQuotaSummary" && gotTrack == "consumer" {
			_, _ = w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.6}]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"models":{}}`))
	}))
	defer apiServer.Close()

	provider := &Provider{
		BaseURLs:             []string{apiServer.URL},
		OAuthURL:             oauthServer.URL,
		OAuthClientID:        "legacy-client-id",
		OAuthSecret:          "legacy-secret",
		UnifiedOAuthClientID: "unified-client-id",
		UnifiedOAuthSecret:   "unified-secret",
		StateDBPaths:         []string{filepath.Join(t.TempDir(), "missing.vscdb")},
		CLITokenPath:         filepath.Join(t.TempDir(), "missing-cli-token"),
		TokenCachePath:       cachePath,
		Now:                  func() time.Time { return now },
		KeychainAccountSecret: func(account string) (string, error) {
			switch account {
			case "antigravity-unified":
				return `{"token":{"access_token":"expired-unified","refresh_token":"unified-rt","expiry":"2026-12-17T07:00:00Z"},"unified":true}`, nil
			case "antigravity":
				return `{"token":{"access_token":"expired-legacy","refresh_token":"legacy-rt","expiry":"2026-12-16T15:00:00Z"}}`, nil
			default:
				return "", nil
			}
		},
	}

	snap, err := provider.Fetch(context.Background(), usageprovider.Account{ID: "antigravity-default"})
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if refreshedClientID != "unified-client-id" || refreshedToken != "unified-rt" {
		t.Fatalf("refresh used client=%q token=%q, want unified-client-id / unified-rt", refreshedClientID, refreshedToken)
	}
	if gotBearer != "Bearer fresh-unified-access" {
		t.Fatalf("Authorization = %q, want Bearer fresh-unified-access", gotBearer)
	}
	if got := windowsByName(snap.Windows)["gemini"].UsedPercent; math.Abs(got-40) > 0.0001 {
		t.Fatalf("gemini used = %v, want 40", got)
	}

	// Next poll within the 1h cache TTL must reuse the cached access token
	// instead of calling the OAuth token endpoint again.
	if _, err := provider.Fetch(context.Background(), usageprovider.Account{ID: "antigravity-default"}); err != nil {
		t.Fatalf("second Fetch() error = %v", err)
	}
	if refreshCalls != 1 {
		t.Fatalf("refreshCalls = %d, want 1 (cached access token should be reused)", refreshCalls)
	}
}

func TestFetchDropsExpiredCacheWhenVendorCredentialsMissing(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	cachePath := filepath.Join(t.TempDir(), "antigravity-auth.json")
	if err := os.WriteFile(cachePath, []byte(`{"access_token":"stale-cache","expiry_seconds":1797431473}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := (&Provider{
		BaseURLs:       []string{"http://127.0.0.1"},
		StateDBPaths:   []string{filepath.Join(t.TempDir(), "missing.vscdb")},
		CLITokenPath:   filepath.Join(t.TempDir(), "missing-cli-token"),
		TokenCachePath: cachePath,
		KeychainSecret: func() (string, error) { return "", nil },
		Now:            func() time.Time { return now },
	}).Fetch(context.Background(), usageprovider.Account{})

	var perr *usageprovider.Error
	if !errors.As(err, &perr) || perr.Code != usageprovider.ErrAuthMissing {
		t.Fatalf("error = %#v, want auth_missing when only an expired cache file exists", err)
	}
}

func writeStateDB(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open test sqlite: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE ItemTable (key TEXT, value TEXT)`); err != nil {
		t.Fatalf("create ItemTable: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ItemTable(key, value) VALUES(?, ?)`, oauthTokenKey, value); err != nil {
		t.Fatalf("insert token: %v", err)
	}
	return path
}

func tokenEnvelope(accessToken string, expiry time.Time) string {
	return tokenEnvelopeWithRefresh(accessToken, "refresh-token", expiry)
}

func tokenEnvelopeWithRefresh(accessToken, refreshToken string, expiry time.Time) string {
	ts := protoMessage(protoVarint(1, uint64(expiry.Unix())))
	parts := [][]byte{protoString(1, accessToken)}
	if refreshToken != "" {
		parts = append(parts, protoString(3, refreshToken))
	}
	parts = append(parts, protoBytes(4, ts))
	inner := protoMessage(parts...)
	payload := protoMessage(protoString(1, base64.StdEncoding.EncodeToString(inner)))
	wrapper := protoMessage(protoString(1, oauthTokenSentinel), protoBytes(2, payload))
	outer := protoMessage(protoBytes(1, wrapper))
	return base64.StdEncoding.EncodeToString(outer)
}

func protoMessage(parts ...[]byte) []byte {
	var out []byte
	for _, part := range parts {
		out = append(out, part...)
	}
	return out
}

func protoString(field int, value string) []byte {
	return protoBytes(field, []byte(value))
}

func protoBytes(field int, value []byte) []byte {
	out := append(protoVarintBytes(uint64(field<<3|2)), protoVarintBytes(uint64(len(value)))...)
	return append(out, value...)
}

func protoVarint(field int, value uint64) []byte {
	return append(protoVarintBytes(uint64(field<<3)), protoVarintBytes(value)...)
}

func protoVarintBytes(value uint64) []byte {
	var out []byte
	for value >= 0x80 {
		out = append(out, byte(value)|0x80)
		value >>= 7
	}
	return append(out, byte(value))
}

func windowsByName(windows []usageprovider.Window) map[string]usageprovider.Window {
	out := make(map[string]usageprovider.Window, len(windows))
	for _, win := range windows {
		out[win.Name] = win
	}
	return out
}

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "token-burn-antigravity-test-cache-*")
	if err == nil {
		_ = os.Setenv("XDG_CACHE_HOME", tmp)
	}
	code := m.Run()
	if tmp != "" {
		_ = os.RemoveAll(tmp)
	}
	os.Exit(code)
}
