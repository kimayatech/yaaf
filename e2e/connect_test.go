package e2e_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
)

// connectAccount opens a connect link as a browser does, agrees on yaaf's page and follows
// the provider's redirects back to yaaf.
func connectAccount(link string) error {
	_, _, err := connectAccountAt(link)
	return err
}

// connectAccountAt also returns the path that the sign-in ended at, and the page there.
func connectAccountAt(link string) (ended, page string, err error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return "", "", err
	}
	c := &http.Client{Jar: jar}
	read := func(resp *http.Response, err error) (string, error) {
		if err != nil {
			return "", err
		}
		ended = resp.Request.URL.Path
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("%s answered %s: %s", resp.Request.URL.Path, resp.Status, b)
		}
		return string(b), err
	}
	page, err = read(c.Get(link))
	if err != nil {
		return "", "", err
	}
	u, err := url.Parse(link)
	if err != nil {
		return "", "", err
	}
	_, rest, _ := strings.Cut(page, `name="secret" value="`)
	secret, _, _ := strings.Cut(rest, `"`)
	form := url.Values{"state": {u.Query().Get("state")}, "secret": {secret}}
	u.RawQuery = ""
	page, err = read(c.PostForm(u.String(), form))
	return ended, page, err
}
