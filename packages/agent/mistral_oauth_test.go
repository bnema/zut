package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bnema/zut/packages/provider"
	"github.com/bnema/zut/packages/provider/auth"
)

func TestMistralOAuthResolveRefreshAndClientHeaders(t *testing.T) {
	t.Setenv("ZUT_HOME", t.TempDir())
	t.Setenv("MISTRAL_API_KEY", "")
	t.Setenv("MISTRAL_ORGANIZATION_ID", "")
	t.Setenv("MISTRAL_WORKSPACE_ID", "")
	t.Setenv("VIBE_CLI_OIDC_ORGANIZATION_ID", "")
	t.Setenv("VIBE_CLI_OIDC_WORKSPACE_ID", "")

	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	body, _ := json.Marshal(map[string]any{"sub": "u1", "exp": time.Now().Add(time.Hour).Unix()})
	refreshedIDToken := hdr + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "new-access",
			"refresh_token": "new-refresh",
			"token_type":    "bearer",
			"expires_in":    3600,
			"id_token":      refreshedIDToken,
		})
	}))
	defer tokenSrv.Close()

	oldTokenURL := auth.MistralOAuth.TokenURL
	auth.MistralOAuth.TokenURL = tokenSrv.URL
	t.Cleanup(func() { auth.MistralOAuth.TokenURL = oldTokenURL })

	if err := AuthStoreFor().SetOAuth("mistral", auth.OAuthToken{
		AccessToken:    "old-access",
		RefreshToken:   "old-refresh",
		IDToken:        "old-id-token",
		OrganizationID: "org-abc",
		WorkspaceID:    "ws-xyz",
		Expiry:         time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	cred, method, _, err := ResolveCredentialFull("mistral", "")
	if err != nil {
		t.Fatalf("ResolveCredentialFull(mistral): %v", err)
	}
	if method != "oauth" || cred != refreshedIDToken {
		t.Fatalf("got (%q, %q), want (%q, oauth)", cred, method, refreshedIDToken)
	}

	var gotAuth, gotOrg, gotWS string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("authorization")
		gotOrg = r.Header.Get("x-external-organization-id")
		gotWS = r.Header.Get("x-external-workspace-id")
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer apiSrv.Close()

	r := Resolved{
		Provider:   "mistral",
		Model:      "mistral-large-4",
		Credential: cred,
		AuthMethod: method,
		BaseURL:    apiSrv.URL,
	}
	ch, err := r.NewClient().Stream(context.Background(), provider.Request{
		Model:    "mistral-large-4",
		Messages: []provider.Message{{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for range ch {
	}

	if gotAuth != "Bearer "+refreshedIDToken {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotOrg != "org-abc" || gotWS != "ws-xyz" {
		t.Errorf("tenant headers = (%q, %q), want (org-abc, ws-xyz)", gotOrg, gotWS)
	}
}
