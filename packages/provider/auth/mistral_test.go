package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func syntheticJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return hdr + "." + base64.RawURLEncoding.EncodeToString(body) + ".synthetic-sig"
}

func TestMistralAuthorizeURL(t *testing.T) {
	p, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}
	u, state, err := MistralOAuth.AuthorizeURL(p)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	if q.Get("client_id") != MistralOAuth.ClientID {
		t.Fatalf("client_id = %q, want %q", q.Get("client_id"), MistralOAuth.ClientID)
	}
	if q.Get("redirect_uri") != "http://127.0.0.1:8766/callback" {
		t.Fatalf("redirect_uri = %q", q.Get("redirect_uri"))
	}
	if q.Get("audience") != "https://api.mistral.ai" {
		t.Fatalf("audience = %q", q.Get("audience"))
	}
	if q.Get("scope") != "openid offline_access email profile" {
		t.Fatalf("scope = %q", q.Get("scope"))
	}
	if q.Get("code_challenge_method") != "S256" {
		t.Fatalf("code_challenge_method = %q", q.Get("code_challenge_method"))
	}
	if state == "" || state == p.Verifier || q.Get("state") != state {
		t.Fatalf("unexpected state %q (query %q)", state, q.Get("state"))
	}
	if q.Get("nonce") == "" {
		t.Fatal("expected non-empty OIDC nonce parameter")
	}
}

func TestStartManualOAuthRejectsMistral(t *testing.T) {
	m := NewManager(NewStore(filepath.Join(t.TempDir(), "auth.json")))
	defer m.Close()
	if _, err := m.StartManualOAuth("mistral"); err == nil {
		t.Fatal("expected StartManualOAuth(mistral) to fail")
	}
}

func TestMistralOAuthExchangeAndTenantDiscovery(t *testing.T) {
	idExp := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	idToken := syntheticJWT(t, map[string]any{
		"sub": "user-123",
		"exp": idExp.Unix(),
	})

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if r.FormValue("grant_type") != "authorization_code" {
			t.Errorf("grant_type = %q", r.FormValue("grant_type"))
		}
		if r.FormValue("client_id") != MistralOAuth.ClientID {
			t.Errorf("client_id = %q", r.FormValue("client_id"))
		}
		if r.FormValue("code") != "synthetic-code" {
			t.Errorf("code = %q", r.FormValue("code"))
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "synthetic-access",
			"refresh_token": "synthetic-refresh",
			"token_type":    "bearer",
			"expires_in":    7200,
			"id_token":      idToken,
		})
	}))
	defer tokenServer.Close()

	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("authorization"); got != "Bearer "+idToken {
			t.Errorf("workspaces auth = %q, want Bearer %q", got, idToken)
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"workspaces": []map[string]any{
				{"id": "ws-1", "organization_id": "org-1", "name": "Default"},
			},
		})
	}))
	defer wsServer.Close()

	oldTokenURL := MistralOAuth.TokenURL
	oldWSURL := MistralWorkspacesURL
	MistralOAuth.TokenURL = tokenServer.URL
	MistralWorkspacesURL = wsServer.URL
	t.Cleanup(func() {
		MistralOAuth.TokenURL = oldTokenURL
		MistralWorkspacesURL = oldWSURL
	})
	t.Setenv("MISTRAL_ORGANIZATION_ID", "")
	t.Setenv("MISTRAL_WORKSPACE_ID", "")
	t.Setenv("VIBE_CLI_OIDC_ORGANIZATION_ID", "")
	t.Setenv("VIBE_CLI_OIDC_WORKSPACE_ID", "")

	store := NewStore(filepath.Join(t.TempDir(), "auth.json"))
	m := NewManager(store)
	m.openBrowser = false
	defer m.Close()

	loginURL, err := m.StartOAuth("mistral")
	if err != nil {
		t.Fatalf("StartOAuth(mistral): %v", err)
	}
	parsed, err := url.Parse(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	state := parsed.Query().Get("state")

	// Complete via pasted redirect URL using the same PKCE transaction.
	redirectURL := "http://127.0.0.1:8766/callback?code=synthetic-code&state=" + url.QueryEscape(state)
	if err := m.CompleteManualOAuth(context.Background(), redirectURL); err != nil {
		t.Fatalf("CompleteManualOAuth: %v", err)
	}

	creds, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	pc, ok := creds.AdditionalAPIKeyCreds["mistral"]
	if !ok || pc.OAuth == nil {
		t.Fatalf("expected mistral oauth credentials, got %+v", creds.AdditionalAPIKeyCreds)
	}
	if pc.OAuth.IDToken != idToken {
		t.Fatalf("IDToken = %q, want %q", pc.OAuth.IDToken, idToken)
	}
	if pc.OAuth.OrganizationID != "org-1" || pc.OAuth.WorkspaceID != "ws-1" {
		t.Fatalf("tenant = (%q, %q), want (org-1, ws-1)", pc.OAuth.OrganizationID, pc.OAuth.WorkspaceID)
	}
	// Expiry should be capped by the shorter id_token exp (30m vs expires_in 2h).
	if !pc.OAuth.Expiry.Equal(idExp) {
		t.Fatalf("Expiry = %v, want %v (from id_token exp)", pc.OAuth.Expiry, idExp)
	}
}

func TestMistralRefreshIfNeededPreservesTenantAndReturnsIDToken(t *testing.T) {
	newIDToken := syntheticJWT(t, map[string]any{
		"sub": "user-123",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if r.FormValue("grant_type") != "refresh_token" {
			t.Errorf("grant_type = %q", r.FormValue("grant_type"))
		}
		if r.FormValue("refresh_token") != "old-refresh" {
			t.Errorf("refresh_token = %q", r.FormValue("refresh_token"))
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "new-access",
			"refresh_token": "new-refresh",
			"token_type":    "bearer",
			"expires_in":    3600,
			"id_token":      newIDToken,
		})
	}))
	defer tokenServer.Close()

	oldTokenURL := MistralOAuth.TokenURL
	MistralOAuth.TokenURL = tokenServer.URL
	t.Cleanup(func() { MistralOAuth.TokenURL = oldTokenURL })

	store := NewStore(filepath.Join(t.TempDir(), "auth.json"))
	if err := store.SetOAuth("mistral", OAuthToken{
		AccessToken:    "old-access",
		RefreshToken:   "old-refresh",
		IDToken:        "old-id-token",
		OrganizationID: "org-1",
		WorkspaceID:    "ws-1",
		Expiry:         time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	m := NewManager(store)
	defer m.Close()

	cred, method, err := m.RefreshIfNeeded(context.Background(), "mistral")
	if err != nil {
		t.Fatalf("RefreshIfNeeded: %v", err)
	}
	if method != "oauth" || cred != newIDToken {
		t.Fatalf("got (%q, %q), want (%q, oauth)", cred, method, newIDToken)
	}

	creds, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	got := creds.AdditionalAPIKeyCreds["mistral"].OAuth
	if got == nil || got.OrganizationID != "org-1" || got.WorkspaceID != "ws-1" || got.RefreshToken != "new-refresh" {
		t.Fatalf("persisted token = %+v", got)
	}
}

func TestMistralDiscoverTenantEnvOverride(t *testing.T) {
	t.Run("explicit org and workspace skips network", func(t *testing.T) {
		getenv := func(k string) string {
			switch k {
			case "MISTRAL_ORGANIZATION_ID":
				return "org-env"
			case "MISTRAL_WORKSPACE_ID":
				return "ws-env"
			default:
				return ""
			}
		}
		tenant, err := discoverMistralTenantWithEnv(context.Background(), "", "http://127.0.0.1:1", getenv)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if tenant.OrganizationID != "org-env" || tenant.WorkspaceID != "ws-env" {
			t.Fatalf("tenant = %+v", tenant)
		}
	})

	t.Run("workspace filter selects matching workspace", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/v1/users/me/workspaces") {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"workspaces": []map[string]any{
					{"id": "ws-a", "organization_id": "org-a"},
					{"id": "ws-b", "organization_id": "org-b"},
				},
			})
		}))
		defer srv.Close()

		getenv := func(k string) string {
			if k == "VIBE_CLI_OIDC_WORKSPACE_ID" {
				return "ws-b"
			}
			return ""
		}
		tenant, err := discoverMistralTenantWithEnv(context.Background(), "synthetic-id", srv.URL, getenv)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if tenant.OrganizationID != "org-b" || tenant.WorkspaceID != "ws-b" {
			t.Fatalf("tenant = %+v, want (org-b, ws-b)", tenant)
		}
	})
}
