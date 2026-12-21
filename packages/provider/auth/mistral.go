package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// MistralWorkspacesURL is the Mistral API endpoint used to discover the
// user's organization and workspace memberships after OIDC sign-in.
// Overridable in tests.
var MistralWorkspacesURL = "https://api.mistral.ai/v1/users/me/workspaces"

// MistralTenant identifies the Mistral organization and workspace an OIDC
// ID token acts in. The Mistral API requires x-external-organization-id
// (and optionally x-external-workspace-id) alongside the Bearer ID token.
type MistralTenant struct {
	OrganizationID string
	WorkspaceID    string
}

// MistralTenantEnvOverride returns explicit organization/workspace IDs from
// environment variables, if configured. Supports both ZUT/Mistral names and
// Mistral Vibe's VIBE_CLI_OIDC_* names.
func MistralTenantEnvOverride(getenv func(string) string) MistralTenant {
	if getenv == nil {
		getenv = os.Getenv
	}
	orgID := strings.TrimSpace(getenv("MISTRAL_ORGANIZATION_ID"))
	if orgID == "" {
		orgID = strings.TrimSpace(getenv("VIBE_CLI_OIDC_ORGANIZATION_ID"))
	}
	wsID := strings.TrimSpace(getenv("MISTRAL_WORKSPACE_ID"))
	if wsID == "" {
		wsID = strings.TrimSpace(getenv("VIBE_CLI_OIDC_WORKSPACE_ID"))
	}
	return MistralTenant{
		OrganizationID: orgID,
		WorkspaceID:    wsID,
	}
}

// DiscoverMistralTenant resolves the organization and workspace for a Mistral
// OIDC ID token. Explicit environment overrides take precedence; otherwise
// it queries /v1/users/me/workspaces and picks the matching or first workspace.
func DiscoverMistralTenant(ctx context.Context, idToken, baseURL string) (MistralTenant, error) {
	return discoverMistralTenantWithEnv(ctx, idToken, baseURL, os.Getenv)
}

func discoverMistralTenantWithEnv(ctx context.Context, idToken, baseURL string, getenv func(string) string) (MistralTenant, error) {
	override := MistralTenantEnvOverride(getenv)
	if override.OrganizationID != "" {
		return override, nil
	}
	if strings.TrimSpace(idToken) == "" {
		return MistralTenant{}, fmt.Errorf("missing mistral id_token")
	}

	endpoint := mistralWorkspacesEndpoint(baseURL)
	client := &http.Client{Timeout: 15 * time.Second}
	const pageSize = 100
	const maxPages = 10

	for page := 0; page < maxPages; page++ {
		pageURL := fmt.Sprintf("%s?limit=%d&offset=%d", endpoint, pageSize, page*pageSize)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
		if err != nil {
			return MistralTenant{}, err
		}
		req.Header.Set("authorization", "Bearer "+idToken)
		req.Header.Set("accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return MistralTenant{}, fmt.Errorf("list workspaces: %w", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized {
			return MistralTenant{}, fmt.Errorf("mistral oauth token was refused (http 401); sign in again")
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return MistralTenant{}, fmt.Errorf("list workspaces http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var payload struct {
			Workspaces []struct {
				ID             string `json:"id"`
				OrganizationID string `json:"organization_id"`
				Name           string `json:"name"`
			} `json:"workspaces"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return MistralTenant{}, fmt.Errorf("parse workspaces response: %w", err)
		}
		for _, ws := range payload.Workspaces {
			if ws.OrganizationID == "" {
				continue
			}
			if override.WorkspaceID == "" || ws.ID == override.WorkspaceID {
				return MistralTenant{
					OrganizationID: ws.OrganizationID,
					WorkspaceID:    ws.ID,
				}, nil
			}
		}
		if len(payload.Workspaces) < pageSize {
			break
		}
	}

	return MistralTenant{}, fmt.Errorf("no accessible mistral workspace found; check membership or set MISTRAL_ORGANIZATION_ID")
}

func mistralWorkspacesEndpoint(baseURL string) string {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return MistralWorkspacesURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(baseURL, "/v1") {
		return baseURL + "/users/me/workspaces"
	}
	return baseURL + "/v1/users/me/workspaces"
}
