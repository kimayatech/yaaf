package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/spec"
)

// gitHubAPI is the address of the API of GitHub, GitHub Enterprise Cloud with data
// residency, or a GitHub Enterprise Server.
func gitHubAPI(host string) string {
	if host == "github.com" || strings.HasSuffix(host, ".ghe.com") {
		return "https://api." + host
	}
	return "https://" + host + "/api/v3"
}

// signInAsApp makes the short-lived token that a GitHub App calls the API with for itself.
func signInAsApp(a enterprise.GitAccess, key string) (string, error) {
	private, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(key))
	if err != nil {
		return "", errors.New("the GitHub App's private key can't be read")
	}
	now := time.Now()
	// GitHub's clock can be behind.
	token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer: a.AppID, IssuedAt: jwt.NewNumericDate(now.Add(-time.Minute)), ExpiresAt: jwt.NewNumericDate(now.Add(8 * time.Minute)),
	}).SignedString(private)
	if err != nil {
		return "", fmt.Errorf("sign in as the GitHub App: %w", err)
	}
	return token, nil
}

// gitHubToken makes a token that opens one repository for an hour, with a GitHub App's key.
// It can only read if the agent may not push. One for pull requests can't push either, so
// that GitHub's tools are no way around the branches that agents may push.
func (s *Server) gitHubToken(ctx context.Context, a enterprise.GitAccess, key string, repo spec.Repository, pulls bool) (gitproxy.Credential, error) {
	return s.installationToken(ctx, a, key, repo.URL, func(granted map[string]string) (ask map[string]string, needs string) {
		permissions, needs := map[string]string{"contents": "read"}, "Contents (read)"
		if pulls {
			permissions["pull_requests"], needs = "write", "Pull requests (write)"
			for _, extra := range []string{"checks", "statuses"} { // the results of the tests, if the app may see them
				if granted[extra] != "" {
					permissions[extra] = "read"
				}
			}
			// GitHub takes a comment on an issue that is no pull request only with this one.
			if granted["issues"] == "write" {
				permissions["issues"] = "write"
			}
		} else if len(repo.Push) > 0 {
			permissions["contents"], needs = "write", "Contents (write)"
		}
		return permissions, needs
	})
}

// installationToken makes a token for one repository. ask chooses its permissions from those
// that the app has, and names the one to grant if GitHub refuses.
func (s *Server) installationToken(ctx context.Context, a enterprise.GitAccess, key, url string, ask func(granted map[string]string) (permissions map[string]string, needs string)) (gitproxy.Credential, error) {
	none := gitproxy.Credential{}
	app, err := signInAsApp(a, key)
	if err != nil {
		return none, err
	}
	host, name, err := spec.ParseRepositoryURL(url)
	if err != nil {
		return none, err
	}
	owner, short, ok := strings.Cut(name, "/")
	if !ok || strings.Contains(short, "/") {
		return none, fmt.Errorf("%s is not a repository on GitHub", url)
	}
	api := s.GitHubAPI(host)

	var installation struct {
		ID          int64             `json:"id"`
		Permissions map[string]string `json:"permissions"`
	}
	switch status, msg, err := s.callGitHub(ctx, http.MethodGet, api+"/repos/"+owner+"/"+short+"/installation", app, nil, &installation); {
	case err != nil:
		return none, err
	case status == http.StatusUnauthorized:
		return none, fmt.Errorf("GitHub doesn't take the app's ID with this private key: %s", msg)
	case status == http.StatusNotFound:
		return none, fmt.Errorf("the GitHub App isn't installed on %s, or the repository doesn't exist", name)
	case status == http.StatusMovedPermanently:
		return none, fmt.Errorf("%s has moved. Use its new address", name)
	case status != http.StatusOK:
		return none, fmt.Errorf("GitHub answered %d: %s", status, msg)
	}

	permissions, needs := ask(installation.Permissions)
	var token struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	want := map[string]any{"repositories": []string{short}, "permissions": permissions}
	status, msg, err := s.callGitHub(ctx, http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", api, installation.ID), app, want, &token)
	switch {
	case err != nil:
		return none, err
	case status == http.StatusUnprocessableEntity:
		return none, fmt.Errorf("the GitHub App needs the repository permission %s: %s", needs, msg)
	case status != http.StatusCreated || token.Token == "" || token.Expires.IsZero():
		return none, fmt.Errorf("GitHub made no token, and answered %d: %s", status, msg)
	}
	return gitproxy.Credential{Token: token.Token, Expires: token.Expires}, nil
}

// callGitHub returns GitHub's message if the answer isn't a 2xx one.
func (s *Server) callGitHub(ctx context.Context, method, target, bearer string, in, out any) (status int, message string, err error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, "", err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "yaaf")
	resp, err := s.probeClient(false).Do(req)
	if err != nil {
		err = fmt.Errorf("GitHub's API can't be reached: %w", withoutURL(err))
		if errors.Is(err, errNotAllowed) {
			return 0, "", err
		}
		return 0, "", mayPass(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, "", mayPass(fmt.Errorf("GitHub's API: %w", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return 0, "", mayPass(fmt.Errorf("GitHub's API answered %d: %s", resp.StatusCode, truncate(e.Message, 300)))
		}
		return resp.StatusCode, truncate(e.Message, 300), nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return 0, "", fmt.Errorf("GitHub's API sent something else than JSON: %w", err)
	}
	return resp.StatusCode, "", nil
}

// withoutURL leaves the address out of a request's error.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
