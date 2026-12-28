package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// withStdin runs f with text as standard input.
func withStdin(t *testing.T, text string, f func() error) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = old; in.Close() }()
	return f()
}

func tempLogin(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(k, dir)
	}
	t.Setenv("YAAF_URL", "")
	t.Setenv("YAAF_API_KEY", "")
}

func TestLoginKeyGoesOnlyToItsControlPlane(t *testing.T) {
	tempLogin(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Yaaf-API-Key") != "good" {
			http.Error(w, `{"error":"bad key"}`, http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"workspace":{"name":"Acme"}}`)
	}))
	defer srv.Close()

	if err := withStdin(t, "wrong\n", func() error { return runLogin([]string{srv.URL}) }); err == nil {
		t.Fatal("a refused key was accepted")
	}
	if l := readLogin(); l != (login{}) {
		t.Fatalf("a refused key was saved: %+v", l)
	}
	if err := withStdin(t, "good\n", func() error { return runLogin([]string{srv.URL + "/"}) }); err != nil {
		t.Fatal(err)
	}
	path, _ := loginPath()
	if st, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o600) {
		t.Fatalf("login file: %v %v", st, err)
	}
	if c := newAPIClient(); c.base != srv.URL || c.key != "good" {
		t.Fatalf("saved login not used: %s %q", c.base, c.key)
	}
	t.Setenv("YAAF_URL", "https://other.example.com")
	if c := newAPIClient(); c.base != "https://other.example.com" || c.key != "" {
		t.Fatalf("saved key would go to %s", c.base)
	}
	if err := runLogout(nil); err != nil {
		t.Fatal(err)
	}
	if l := readLogin(); l != (login{}) {
		t.Fatalf("still logged in: %+v", l)
	}
}

func TestClusterCreateAndUpgradeRunHelm(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as helm")
	}
	tempLogin(t)
	online, version := false, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cl := map[string]any{"id": "cls-1", "name": "Prod, EU", "region": "eu", "driver": "kubernetes", "mode": "byoc", "status": "provisioning", "namespace": "agents"}
		if online {
			cl["status"] = "online"
			if version != "9.9.9" {
				cl["upgradeTo"] = "9.9.9"
			}
		}
		if r.Method == http.MethodPost {
			online = true
			json.NewEncoder(w).Encode(map[string]any{"cluster": cl, "joinToken": "tok-secret", "deployment": map[string]any{"commands": map[string]string{"helm": "helm x"}}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"clusters": []any{cl}, "version": "9.9.9"})
	}))
	defer srv.Close()
	t.Setenv("YAAF_URL", srv.URL)

	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "helm"), []byte("#!/bin/sh\necho \"$@\" > "+bin+"/args\ncat > "+bin+"/stdin\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(bin, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	if err := runCluster([]string{"create", "Prod, EU", "-namespace", "agents", "-apply", "-control-plane-url", "https://yaaf.example.com", "-context", "prod"}); err != nil {
		t.Fatal(err)
	}
	args := read("args")
	if !strings.Contains(args, "upgrade --install yaaf-dataplane-cls-1 oci://ghcr.io/kimayatech/charts/yaaf-dataplane --version 9.9.9 --namespace agents") || !strings.Contains(args, "--kube-context prod") {
		t.Errorf("helm %s", args)
	}
	if strings.Contains(args, "tok-secret") {
		t.Error("the join token is on helm's command line")
	}
	var values struct {
		Cluster      struct{ Name, Driver string }
		ControlPlane struct{ URL, ClusterToken string }
	}
	if err := json.Unmarshal([]byte(read("stdin")), &values); err != nil || values.Cluster.Name != "Prod, EU" || values.ControlPlane.ClusterToken != "tok-secret" || values.ControlPlane.URL != "https://yaaf.example.com" {
		t.Errorf("values %+v, %v", values, err)
	}

	if err := runCluster([]string{"create", "x", "-apply"}); err == nil || !strings.Contains(err.Error(), "-control-plane-url") {
		t.Errorf("installed an agent plane that dials its own pod: %v", err)
	}
	if err := runCluster([]string{"upgrade", "cls-1", "-apply"}); err != nil {
		t.Fatal(err)
	}
	if args := read("args"); !strings.Contains(args, "upgrade yaaf-dataplane-cls-1") || !strings.Contains(args, "--namespace agents --reset-then-reuse-values") || !strings.Contains(args, "image.tag=9.9.9") {
		t.Errorf("helm %s", args)
	}
	if err := withStdin(t, "n\n", func() error { return runCluster([]string{"delete", "cls-1"}) }); err == nil {
		t.Error("deleted without a yes")
	}
}

func TestKeyDoesNotFollowRedirects(t *testing.T) {
	tempLogin(t)
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = true
		io.WriteString(w, `{}`)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusMovedPermanently))
	defer srv.Close()

	login := withStdin(t, "key\n", func() error { return runLogin([]string{srv.URL}) })
	t.Setenv("YAAF_URL", srv.URL)
	t.Setenv("YAAF_API_KEY", "key")
	for name, err := range map[string]error{
		"login":  login,
		"create": runCluster([]string{"create", "x", "-target", "docker"}),
		"stream": newAPIClient().streamRun("t", "r", 0, io.Discard),
	} {
		if err == nil || !strings.Contains(err.Error(), "redirects to "+other.URL) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if leaked {
		t.Error("a request followed the redirect")
	}
}

func TestPrintedCommandsQuoteOtherPeoplesText(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	words := []string{"a b", "x; touch y #", "it's", "$(id)", "", "plain-1.2"}
	out, err := exec.Command("sh", "-c", "printf '%s\\n' "+shellLine(words...)).Output()
	if err != nil || string(out) != strings.Join(words, "\n")+"\n" {
		t.Errorf("sh read %q back as %q, %v", shellLine(words...), out, err)
	}

	tempLogin(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"clusters": []any{map[string]any{"id": "cls-1", "name": "\x1b]0;owned\x07Prod\u202e", "mode": "byoc", "namespace": "yaaf; touch y #"}}})
	}))
	defer srv.Close()
	t.Setenv("YAAF_URL", srv.URL)
	cl, err := newAPIClient().cluster("cls-1")
	if err != nil || cl.Name != "]0;ownedProd" {
		t.Errorf("name %q, %v", cl.Name, err)
	}
	stdout := os.Stdout
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wr
	err = runCluster([]string{"delete", "cls-1", "-yes"})
	os.Stdout = stdout
	wr.Close()
	printed, _ := io.ReadAll(rd)
	if err != nil || !strings.Contains(string(printed), "--namespace 'yaaf; touch y #'") {
		t.Errorf("printed %q, %v", printed, err)
	}
}
