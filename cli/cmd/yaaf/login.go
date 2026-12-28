package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const cloudURL = "https://app.yaaf.ai"

// login is what `yaaf login` saves.
type login struct {
	URL    string `json:"url"`
	APIKey string `json:"apiKey"`
}

func loginPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "yaaf", "login.json"), nil
}

// readLogin returns the saved login, or an empty one.
func readLogin() login {
	var l login
	path, err := loginPath()
	if err != nil {
		return l
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l
	}
	if err == nil {
		err = json.Unmarshal(b, &l)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "note: can't read the saved login in %s: %v\n", path, err)
		return login{}
	}
	return l
}

func saveLogin(l login) (string, error) {
	path, err := loginPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	b, _ := json.MarshalIndent(l, "", "  ")
	// Written beside it and renamed, so a key never lands in a file others can read.
	tmp, err := os.CreateTemp(filepath.Dir(path), "login-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(b, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}

// runLogin checks an API key and saves it with the control plane's address.
func runLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	base, err := parseWithLeadingArg(fs, args)
	if err != nil {
		return err
	}
	if base == "" {
		base = cloudURL
	}
	base = strings.TrimRight(base, "/")
	if u, err := url.Parse(base); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%q is not a URL like %s", base, cloudURL)
	}
	if strings.HasPrefix(base, "http://") && !isLoopback(base) {
		fmt.Fprintf(os.Stderr, "warning: %s is not encrypted, so others on the network can read the key\n", base)
	}
	fmt.Fprintf(os.Stderr, "Create an API key at %s/developers and paste it here: ", base)
	key, err := readSecret(os.Stdin)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return err
	}
	if key == "" {
		return errors.New("no API key given")
	}
	c := &apiClient{base: base, key: key, http: newHTTPClient(60 * time.Second)}
	var me struct {
		Workspace struct {
			Name string `json:"name"`
		} `json:"workspace"`
	}
	if err := c.do(http.MethodGet, "/v1/me", nil, &me); err != nil {
		return err
	}
	path, err := saveLogin(login{URL: base, APIKey: key})
	if err != nil {
		return err
	}
	fmt.Printf("Logged in to %s, workspace %q. Saved in %s\n", base, me.Workspace.Name, path)
	if os.Getenv("YAAF_URL") != "" || os.Getenv("YAAF_API_KEY") != "" {
		fmt.Fprintln(os.Stderr, "note: YAAF_URL or YAAF_API_KEY is set, and is used instead")
	}
	return nil
}

// isLoopback reports whether a URL points at this machine.
func isLoopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() == "localhost" || (ip != nil && (ip.IsLoopback() || ip.IsUnspecified()))
}

func runLogout([]string) error {
	path, err := loginPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Println("Logged out. The API key still works until you revoke it in Studio under Developers.")
	return nil
}

// readSecret reads one line, without showing it when f is a terminal that stty can control.
func readSecret(f *os.File) (string, error) {
	if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		stty := func(arg string) error {
			cmd := exec.Command("stty", arg)
			cmd.Stdin = f
			return cmd.Run()
		}
		if stty("-echo") == nil {
			defer func() { _ = stty("echo") }()
		}
	}
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}
