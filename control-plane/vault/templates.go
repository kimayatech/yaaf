package vault

// OAuthProviderTemplate describes a curated starter OAuth2 connector that admins can
// instantiate in Studio by supplying only their Client ID and Client Secret.
type OAuthProviderTemplate struct {
	Name          string   `json:"name"`
	DisplayName   string   `json:"displayName"`
	Category      string   `json:"category"`
	AuthURL       string   `json:"authUrl"`
	TokenURL      string   `json:"tokenUrl"`
	DefaultScopes []string `json:"defaultScopes"`
	DocsURL       string   `json:"docsUrl"`
	Notes         string   `json:"notes,omitempty"`
}

// StarterOAuthTemplates returns built-in OAuth2 configuration templates for common SaaS tools.
func StarterOAuthTemplates() []OAuthProviderTemplate {
	return []OAuthProviderTemplate{
		{
			Name:          "github",
			DisplayName:   "GitHub",
			Category:      "Developer",
			AuthURL:       "https://github.com/login/oauth/authorize",
			TokenURL:      "https://github.com/login/oauth/access_token",
			DefaultScopes: []string{"repo:read", "issues:write", "read:user"},
			DocsURL:       "https://docs.github.com/en/apps/oauth-apps",
			Notes:         "Register <public-url>/v1/oauth/callback as the Authorization callback URL.",
		},
		{
			Name:          "google",
			DisplayName:   "Google Workspace",
			Category:      "Productivity",
			AuthURL:       "https://accounts.google.com/o/oauth2/v2/auth",
			TokenURL:      "https://oauth2.googleapis.com/token",
			DefaultScopes: []string{"openid", "email", "https://www.googleapis.com/auth/gmail.readonly", "https://www.googleapis.com/auth/calendar.readonly"},
			DocsURL:       "https://developers.google.com/identity/protocols/oauth2",
			Notes:         "Enable Gmail/Calendar/Drive APIs in Google Cloud Console and add <public-url>/v1/oauth/callback.",
		},
		{
			Name:          "slack",
			DisplayName:   "Slack",
			Category:      "Communication",
			AuthURL:       "https://slack.com/oauth/v2/authorize",
			TokenURL:      "https://slack.com/api/oauth.v2.access",
			DefaultScopes: []string{"channels:read", "chat:write", "users:read"},
			DocsURL:       "https://api.slack.com/authentication/oauth-v2",
			Notes:         "Configure Redirect URL in your Slack App under OAuth & Permissions.",
		},
		{
			Name:          "linear",
			DisplayName:   "Linear",
			Category:      "Project Management",
			AuthURL:       "https://linear.app/oauth/authorize",
			TokenURL:      "https://api.linear.app/oauth/token",
			DefaultScopes: []string{"read", "write", "issues:create"},
			DocsURL:       "https://developers.linear.app/docs/oauth/authentication",
		},
		{
			Name:          "notion",
			DisplayName:   "Notion",
			Category:      "Knowledge",
			AuthURL:       "https://api.notion.com/v1/oauth/authorize",
			TokenURL:      "https://api.notion.com/v1/oauth/token",
			DefaultScopes: []string{},
			DocsURL:       "https://developers.notion.com/docs/authorization",
			Notes:         "Notion manages granular capabilities on the integration settings page.",
		},
		{
			Name:          "microsoft",
			DisplayName:   "Microsoft 365",
			Category:      "Productivity",
			AuthURL:       "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
			TokenURL:      "https://login.microsoftonline.com/common/oauth2/v2.0/token",
			DefaultScopes: []string{"offline_access", "User.Read", "Mail.Read", "Calendars.Read"},
			DocsURL:       "https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-auth-code-flow",
		},
	}
}
