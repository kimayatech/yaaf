package drivers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	googleCloudScope = "https://www.googleapis.com/auth/cloud-platform"
	googleTokenURL   = "https://oauth2.googleapis.com/token"
)

// GoogleAccessToken returns a source of Google Cloud access tokens, refreshed
// as they expire. serviceAccountKey is the JSON key of a service account;
// empty means Application Default Credentials, looked up on first use so a
// plane still starts where they are attached later.
func GoogleAccessToken(serviceAccountKey string) (func(context.Context) (string, error), error) {
	// Sources outlive the run that first uses them, so they never hold its context.
	open := func() (oauth2.TokenSource, error) {
		return google.DefaultTokenSource(context.Background(), googleCloudScope)
	}
	if key := strings.TrimSpace(serviceAccountKey); key != "" {
		// Only service account keys: other credential files can name URLs to call
		// or commands to run, and this one may have been typed into Studio.
		var kind struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(key), &kind); err != nil || kind.Type != "service_account" {
			return nil, errors.New(`Google Cloud credentials must be a service account's JSON key ("type": "service_account")`)
		}
		cfg, err := google.JWTConfigFromJSON([]byte(key), googleCloudScope)
		if err != nil {
			return nil, fmt.Errorf("read the service account key: %w", err)
		}
		cfg.TokenURL = googleTokenURL
		src := cfg.TokenSource(context.Background())
		open = func() (oauth2.TokenSource, error) { return src, nil }
	}
	var mu sync.Mutex
	var src oauth2.TokenSource
	return func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if src == nil {
			s, err := open()
			if err != nil {
				return "", err
			}
			src = s
		}
		tok, err := src.Token()
		if err != nil {
			return "", err
		}
		return tok.AccessToken, nil
	}, nil
}

// ParseEngineName splits an engine's resource name,
// projects/<project>/locations/<region>/reasoningEngines/<id>.
func ParseEngineName(name string) (project, location, id string, ok bool) {
	p := strings.Split(strings.Trim(strings.TrimSpace(name), "/"), "/")
	if len(p) != 6 || p[0] != "projects" || p[2] != "locations" || p[4] != "reasoningEngines" {
		return "", "", "", false
	}
	return p[1], p[3], p[5], true
}

// GoogleIdentity is the service account this process signs in to Google Cloud
// as, and the project it runs in, as far as they can be told: from the key file
// GOOGLE_APPLICATION_CREDENTIALS names, or from the metadata server on Google
// Cloud. Both are empty when neither says.
func GoogleIdentity(ctx context.Context) (serviceAccount, project string) {
	if path := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"); path != "" {
		var key struct {
			Email   string `json:"client_email"`
			Project string `json:"project_id"`
		}
		if raw, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(raw, &key)
		}
		return key.Email, key.Project
	}
	host := os.Getenv("GCE_METADATA_HOST")
	if host == "" {
		host = "169.254.169.254"
	}
	// Elsewhere nothing answers on that address, so don't wait long.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}} // never through a proxy
	get := func(path string) string {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+"/computeMetadata/v1/"+path, nil)
		if err != nil {
			return ""
		}
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := client.Do(req)
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Metadata-Flavor") != "Google" {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	// GKE answers with a workload pool instead when no account is linked.
	if email := get("instance/service-accounts/default/email"); strings.Contains(email, "@") {
		serviceAccount = email
	}
	return serviceAccount, get("project/project-id")
}
