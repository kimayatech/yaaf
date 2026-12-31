package enterprise

import "github.com/kimayatech/yaaf/spec"

// MCPGalleryEntry is a tool server yaaf knows the address and sign-in of, so an admin adds
// it to the catalog without looking either up. Key names the entry and doesn't change.
type MCPGalleryEntry struct {
	Key         string           `json:"key"`
	Name        string           `json:"name"` // the name the server gets in the catalog
	DisplayName string           `json:"displayName"`
	Description string           `json:"description"`
	Category    string           `json:"category"`
	URL         string           `json:"url"`
	Auth        spec.MCPAuthSpec `json:"auth"`
	DocsURL     string           `json:"docsUrl"`
	Notes       string           `json:"notes,omitempty"`
}

// MCPGallery lists the known tool servers. Each is run by the service it is for, and takes
// a credential yaaf can hold for the workspace: a connected account or a stored key.
func MCPGallery() []MCPGalleryEntry {
	return []MCPGalleryEntry{
		{
			Key:         "github",
			Name:        "github",
			DisplayName: "GitHub",
			Description: "Repositories, issues, pull requests and code search on GitHub.",
			Category:    "Developer",
			URL:         "https://api.githubcopilot.com/mcp/",
			Auth:        spec.MCPAuthSpec{Type: "workspace-oauth", Provider: "github"},
			DocsURL:     "https://docs.github.com/en/copilot/how-tos/provide-context/use-mcp/set-up-the-github-mcp-server",
			Notes:       "Uses the workspace's GitHub account. Add a GitHub OAuth app under OAuth providers, then connect the account there. The server isn't available for GitHub Enterprise Server.",
		},
		{
			Key:         "linear",
			Name:        "linear",
			DisplayName: "Linear",
			Description: "Issues, projects and comments in Linear.",
			Category:    "Project Management",
			URL:         "https://mcp.linear.app/mcp",
			Auth:        spec.MCPAuthSpec{Type: "workspace-oauth", Provider: "linear"},
			DocsURL:     "https://linear.app/docs/mcp",
			Notes:       "Uses the workspace's Linear account. Add a Linear OAuth app under OAuth providers, then connect the account there. To use a Linear API key instead, store it as a secret and switch the sign-in to Workspace secret.",
		},
		{
			Key:         "stripe",
			Name:        "stripe",
			DisplayName: "Stripe",
			Description: "Customers, payments, invoices and subscriptions in Stripe.",
			Category:    "Payments",
			URL:         "https://mcp.stripe.com",
			Auth:        spec.MCPAuthSpec{Type: "workspace-secret", SecretRef: "stripe-api-key"},
			DocsURL:     "https://docs.stripe.com/mcp",
			Notes:       "Uses a Stripe agent API key. When you create the key in Stripe, choose Giving an AI agent access to operate your account, and grant only the permissions the agent needs. Store it under Secrets as stripe-api-key. Stripe's server refuses other kinds of key.",
		},
	}
}
