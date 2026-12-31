package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/runtime/netguard"
)

// OAuth apps (providers) are stored as internal secrets, one per app. Those of the
// default workspace are shared: other workspaces use one unless they have an app of
// their own with the same name.

const oauthProviderPrefix = "__oauth:provider:"

const (
	// maxTokenResponse and tokenTimeout bound a request to a token endpoint.
	maxTokenResponse = 1 << 20
	tokenTimeout     = 15 * time.Second
)

var (
	providerNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

	errPrivateProvider = errors.New("OAuth provider address is not public, or belongs to the machine yaaf runs on")
	// errGrantEnded is a refresh token the provider no longer accepts.
	errGrantEnded = errors.New("the connection has expired or was revoked")
)

// providerWorkspace is "" for the default workspace and otherwise the workspace's id.
func providerWorkspace(workspace string) string {
	if workspace = strings.TrimSpace(workspace); workspace == "default" {
		return ""
	}
	return workspace
}

// providerPrefix is where a workspace's apps are stored. PurgeTenant relies on it
// starting with tenantSecretPrefix.
func providerPrefix(workspace string) string {
	if workspace == "" {
		return oauthProviderPrefix
	}
	return tenantSecretPrefix + workspace + ":oauth:provider:"
}

func newProviderClient() *http.Client {
	return &http.Client{
		Timeout: tokenTimeout,
		Transport: &http.Transport{
			DialContext:         netguard.Dialer(10*time.Second, true, errPrivateProvider).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        32,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: netguard.NoRedirects,
	}
}

// SetAllowPrivateEndpoints lets OAuth apps of any workspace use http and private
// addresses, for development and tests. The default workspace's always may.
func (v *Vault) SetAllowPrivateEndpoints(allow bool) {
	v.mu.Lock()
	v.allowPrivate = allow
	v.mu.Unlock()
}

// CallbackURL is the redirect URI of a workspace's own OAuth apps. Each workspace has
// its own, so a provider only sends the codes of an app to that app's workspace. None may
// be below another: GitHub accepts any path under the registered one.
func (v *Vault) CallbackURL(workspace string) string {
	if ws := providerWorkspace(workspace); ws != "" {
		return v.PublicBaseURL() + "/v1/oauth/workspaces/" + url.PathEscape(ws) + "/callback"
	}
	return v.PublicBaseURL() + "/v1/oauth/callback"
}

// knownAuthURL reports whether raw is the sign-in page of a provider in the templates.
func knownAuthURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	for _, t := range StarterOAuthTemplates() {
		if k, err := url.Parse(t.AuthURL); err == nil && u.Scheme == k.Scheme && u.Host == k.Host && u.Path == k.Path {
			return true
		}
	}
	return false
}

// RegisterProvider saves an OAuth app that every workspace may use.
func (v *Vault) RegisterProvider(cfg ProviderConfig) error {
	return v.RegisterProviderFor("", cfg)
}

// ErrInvalidProvider wraps what is wrong with an OAuth app's settings.
var ErrInvalidProvider = errors.New("invalid OAuth app")

// RegisterProviderFor saves an OAuth app of one workspace, replacing one with the same name.
func (v *Vault) RegisterProviderFor(workspace string, cfg ProviderConfig) error {
	ws := providerWorkspace(workspace)
	cfg.Name = strings.TrimSpace(cfg.Name)
	if cfg.Name == "" || cfg.AuthURL == "" || cfg.TokenURL == "" {
		return fmt.Errorf("%w: name, authUrl, and tokenUrl are required", ErrInvalidProvider)
	}
	if cfg.TokenAuth != "" && cfg.TokenAuth != TokenAuthBasic {
		return fmt.Errorf("%w: tokenAuth must be empty or %q", ErrInvalidProvider, TokenAuthBasic)
	}
	if ws != "" {
		if strings.Contains(ws, ":") {
			return fmt.Errorf("%w: workspace %q", ErrInvalidProvider, ws)
		}
		if !providerNameRe.MatchString(cfg.Name) {
			return fmt.Errorf("%w: name may only have letters, digits, dots, dashes and underscores, up to 64", ErrInvalidProvider)
		}
		v.mu.RLock()
		allowPrivate := v.allowPrivate
		v.mu.RUnlock()
		for field, raw := range map[string]string{"authUrl": cfg.AuthURL, "tokenUrl": cfg.TokenURL} {
			if err := checkProviderURL(raw, allowPrivate); err != nil {
				return fmt.Errorf("%w: %s %v", ErrInvalidProvider, field, err)
			}
		}
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return v.StoreWorkspaceSecret(providerPrefix(ws)+cfg.Name, string(b), "OAuth provider "+cfg.Name)
}

func checkProviderURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("must be a valid URL")
	}
	if allowPrivate && u.Scheme == "http" {
		return nil
	}
	if u.Scheme != "https" {
		return errors.New("must use https://")
	}
	if allowPrivate {
		return nil
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	ip := net.ParseIP(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") ||
		(ip != nil && !netguard.IsPublicIP(ip)) {
		return errors.New("must be a public address")
	}
	return nil
}

// DeleteProviderFor removes one of a workspace's own OAuth apps, and reports whether it
// had one with that name.
func (v *Vault) DeleteProviderFor(workspace, name string) (bool, error) {
	return v.RemoveWorkspaceSecret(providerPrefix(providerWorkspace(workspace)) + name)
}

// ListProvidersFor returns the OAuth apps a workspace's agents can use, without their
// secrets: its own, and the shared ones it has no app of the same name for.
func (v *Vault) ListProvidersFor(workspace string) ([]ProviderConfig, error) {
	ws := providerWorkspace(workspace)
	out := []ProviderConfig{}
	seen := map[string]bool{}
	owners := []string{ws}
	if ws != "" {
		owners = append(owners, "")
	}
	for _, owner := range owners {
		prefix := providerPrefix(owner)
		names, err := v.WorkspaceSecretNames(prefix)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			name := strings.TrimPrefix(n, prefix)
			if seen[name] {
				continue
			}
			seen[name] = true
			cfg, ok, err := v.storedProvider(context.Background(), owner, name)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			cfg.ClientSecret = ""
			out = append(out, cfg)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// provider finds the OAuth app that connects an end user, whose id is scoped to their
// workspace: the workspace's own, or else a shared one.
func (v *Vault) provider(ctx context.Context, scopedUser, name string) (ProviderConfig, bool, error) {
	workspace, _, _, ok := mcpproxy.SplitScopedEndUser(scopedUser)
	if !ok {
		return ProviderConfig{}, false, fmt.Errorf("invalid end user %q", scopedUser)
	}
	if ws := providerWorkspace(workspace); ws != "" {
		if cfg, ok, err := v.storedProvider(ctx, ws, name); ok || err != nil {
			return cfg, ok, err
		}
	}
	return v.storedProvider(ctx, "", name)
}

func (v *Vault) storedProvider(ctx context.Context, workspace, name string) (ProviderConfig, bool, error) {
	var cfg ProviderConfig
	// Strict: an app that can't be read must not look like one that was removed, which ends
	// its connections.
	raw, ok, err := v.GetWorkspaceSecretStrict(ctx, providerPrefix(workspace)+name)
	if err == nil && ok {
		err = json.Unmarshal([]byte(raw), &cfg)
	}
	if err != nil {
		return ProviderConfig{}, false, fmt.Errorf("reading OAuth provider %s: %w", name, err)
	}
	cfg.Workspace = workspace
	return cfg, ok, nil
}

// postToken sends a grant to an app's token endpoint, signed in as the app, and returns
// the answer's body and status.
func (v *Vault) postToken(ctx context.Context, prov ProviderConfig, form url.Values) ([]byte, int, error) {
	if prov.TokenAuth != TokenAuthBasic {
		form.Set("client_id", prov.ClientID)
		form.Set("client_secret", prov.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, prov.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	if prov.TokenAuth == TokenAuthBasic {
		req.SetBasicAuth(url.QueryEscape(prov.ClientID), url.QueryEscape(prov.ClientSecret))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	v.mu.RLock()
	client := v.httpClient
	if prov.Workspace != "" && !v.allowPrivate {
		client = v.guardedClient
	}
	v.mu.RUnlock()
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse))
	return body, resp.StatusCode, err
}
