package channels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const defaultTeamsLoginURL = "https://login.microsoftonline.com"

var entraTenantRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)

type teamsToken struct {
	value   string
	expires time.Time
}

// teamsConversation is where a reply goes.
type teamsConversation struct {
	cfg        TeamsConfig
	serviceURL string
	id         string
	trusted    bool // serviceURL came in a token that Microsoft signed
	unverified bool // anyone could have sent the activity, and so chosen serviceURL
}

// teamsAccessToken returns the bot's token for the Bot Connector service.
func (g *Gateway) teamsAccessToken(cfg TeamsConfig) (string, error) {
	tenant := cfg.TenantID
	if tenant == "" {
		tenant = "botframework.com"
	}
	sum := sha256.Sum256([]byte(tenant + "\x00" + cfg.AppID + "\x00" + cfg.AppPassword))
	key := hex.EncodeToString(sum[:])
	now := time.Now()
	g.mu.Lock()
	tok := g.teamsTokens[key]
	for k, t := range g.teamsTokens {
		if now.After(t.expires) {
			delete(g.teamsTokens, k)
		}
	}
	g.mu.Unlock()
	if now.Before(tok.expires) {
		return tok.value, nil
	}

	base := g.TeamsLoginURL
	if base == "" {
		base = defaultTeamsLoginURL
	}
	resp, err := g.httpClient.PostForm(base+"/"+tenant+"/oauth2/v2.0/token", url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {cfg.AppID},
		"client_secret": {cfg.AppPassword},
		"scope":         {"https://api.botframework.com/.default"},
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
	if resp.StatusCode != http.StatusOK || out.AccessToken == "" {
		return "", fmt.Errorf("HTTP %d %s", resp.StatusCode, out.Error)
	}
	// Renewed five minutes early, so it doesn't expire on the way.
	life := time.Duration(out.ExpiresIn)*time.Second - 5*time.Minute
	g.mu.Lock()
	g.teamsTokens[key] = teamsToken{value: out.AccessToken, expires: now.Add(life)}
	g.mu.Unlock()
	return out.AccessToken, nil
}

func (g *Gateway) postTeamsActivity(to teamsConversation, activity map[string]any) error {
	if to.serviceURL == "" {
		return errNoConversation
	}
	endpoint := fmt.Sprintf("%s/v3/conversations/%s/activities", strings.TrimRight(to.serviceURL, "/"), to.id)
	b, _ := json.Marshal(activity)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	ws := to.cfg.workspace
	if to.trusted && to.cfg.AppPassword != "" {
		tok, err := g.teamsAccessToken(to.cfg)
		if err != nil {
			log.Printf("teams: getting the access token of workspace %s's bot: %v", ws, err)
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := g.clientFor(ws)
	if to.unverified {
		client, _ = g.jwksClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("teams: posting a reply for workspace %s: %v", ws, err)
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Printf("teams: posting a reply for workspace %s: HTTP %d", ws, resp.StatusCode)
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
