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
	TokenAuth     string   `json:"tokenAuth,omitempty"` // see ProviderConfig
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
			DefaultScopes: []string{"repo", "read:user"},
			DocsURL:       "https://docs.github.com/en/apps/oauth-apps",
			Notes:         "In GitHub, open Settings, Developer settings, OAuth apps. The repo scope can read and write private repositories.",
		},
		{
			Name:          "google",
			DisplayName:   "Google Workspace",
			Category:      "Productivity",
			AuthURL:       "https://accounts.google.com/o/oauth2/v2/auth?access_type=offline&prompt=consent",
			TokenURL:      "https://oauth2.googleapis.com/token",
			DefaultScopes: []string{"openid", "email", "https://www.googleapis.com/auth/gmail.readonly", "https://www.googleapis.com/auth/calendar.readonly"},
			DocsURL:       "https://developers.google.com/identity/protocols/oauth2",
			Notes:         "Create a web application client in Google Cloud Console, and enable the Gmail and Calendar APIs there.",
		},
		{
			Name:          "slack",
			DisplayName:   "Slack",
			Category:      "Communication",
			AuthURL:       "https://slack.com/oauth/v2_user/authorize",
			TokenURL:      "https://slack.com/api/oauth.v2.user.access",
			DefaultScopes: []string{"channels:read", "chat:write", "users:read"},
			DocsURL:       "https://api.slack.com/authentication/oauth-v2",
			Notes:         "In your Slack app, open OAuth & Permissions, then add the redirect URL and these scopes under User Token Scopes.",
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
			AuthURL:       "https://api.notion.com/v1/oauth/authorize?owner=user",
			TokenURL:      "https://api.notion.com/v1/oauth/token",
			DefaultScopes: []string{},
			DocsURL:       "https://developers.notion.com/docs/authorization",
			Notes:         "Create a public integration. Notion sets what it can do on the integration's settings page, not with scopes.",
			TokenAuth:     TokenAuthBasic,
		},
		{
			Name:          "jira",
			DisplayName:   "Jira",
			Category:      "Project Management",
			AuthURL:       "https://auth.atlassian.com/authorize?audience=api.atlassian.com&prompt=consent",
			TokenURL:      "https://auth.atlassian.com/oauth/token",
			DefaultScopes: []string{"read:jira-work", "write:jira-work", "offline_access"},
			DocsURL:       "https://developer.atlassian.com/cloud/jira/platform/oauth-2-3lo-apps/",
			Notes:         "Create an OAuth 2.0 integration in the Atlassian developer console, and add the Jira API to its permissions.",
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
