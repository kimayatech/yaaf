package egress

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

func client(t *testing.T, proxy *httptest.Server, token string) *http.Client {
	t.Helper()
	u, err := url.Parse(URL(proxy.Listener.Addr().String(), token))
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}}
}

func get(t *testing.T, c *http.Client, url string) (int, string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestProxy(t *testing.T) {
	var seen http.Header
	site := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.Header; io.WriteString(w, "hello from "+r.Host) })
	plain, secure := httptest.NewServer(site), httptest.NewTLSServer(site)
	defer plain.Close()
	defer secure.Close()

	p := New(false)
	// The hosts of this test are all on this machine.
	at := func(ctx context.Context, network, addr string) (net.Conn, error) {
		to := plain.Listener.Addr().String()
		if strings.HasSuffix(addr, ":443") {
			to = secure.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, to)
	}
	p.named.dial, p.named.transport.DialContext = at, at
	proxy := httptest.NewServer(p)
	defer proxy.Close()

	var refused []string
	token, end := p.Register(spec.SandboxNetwork{AllowedHosts: []string{"ok.example.com"}}, func(h string) { refused = append(refused, h) })
	c := client(t, proxy, token)
	if code, body := get(t, c, "http://ok.example.com/a"); code != 200 || body != "hello from ok.example.com" {
		t.Errorf("http: %d %s", code, body)
	}
	if seen.Get("Proxy-Authorization") != "" {
		t.Error("the site saw the sandbox's token")
	}
	if code, body := get(t, c, "https://ok.example.com/a"); code != 200 || body != "hello from ok.example.com" {
		t.Errorf("https: %d %s", code, body)
	}
	for range 2 {
		if code, body := get(t, c, "http://no.example.com/"); code != 403 || !strings.Contains(body, "no.example.com isn't among") {
			t.Errorf("a refused host: %d %s", code, body)
		}
	}
	if code, _ := get(t, c, "https://no.example.com:8443/"); code != 0 {
		t.Errorf("a refused tunnel: %d", code)
	}
	if got := strings.Join(refused, " "); got != "no.example.com no.example.com:8443" {
		t.Errorf("reported: %q", got)
	}
	// The Host header doesn't choose the server.
	auth := &http.Request{Header: http.Header{}}
	auth.SetBasicAuth("yaaf", token)
	raw := func(request string) (net.Conn, string) {
		t.Helper()
		conn, err := net.Dial("tcp", proxy.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, request+"\r\nProxy-Authorization: "+auth.Header.Get("Authorization")+"\r\n\r\n")
		b := make([]byte, 100)
		n, err := conn.Read(b)
		if err != nil {
			t.Fatal(err)
		}
		return conn, string(b[:n])
	}
	conn, answer := raw("GET http://no.example.com/ HTTP/1.1\r\nHost: ok.example.com")
	conn.Close()
	if !strings.Contains(answer, " 403 ") {
		t.Errorf("a false Host header: %s", answer)
	}
	if code, _ := get(t, client(t, proxy, "wrong"), "http://ok.example.com/"); code != http.StatusProxyAuthRequired {
		t.Errorf("a wrong token: %d", code)
	}

	// A tunnel ends with its sandbox.
	conn, answer = raw("CONNECT ok.example.com:443 HTTP/1.1\r\nHost: ok.example.com:443")
	defer conn.Close()
	if !strings.Contains(answer, " 200 ") {
		t.Fatal(answer)
	}
	end()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Errorf("the tunnel is still open: %v", err)
	}
	if code, _ := get(t, c, "http://ok.example.com/"); code != http.StatusProxyAuthRequired {
		t.Errorf("after the end: %d", code)
	}
}

func TestPrivateAddressesStayOutOfReach(t *testing.T) {
	site := httptest.NewServer(http.NotFoundHandler())
	defer site.Close()
	_, port, _ := net.SplitHostPort(site.Listener.Addr().String())
	for _, private := range []bool{false, true} {
		p := New(private)
		proxy := httptest.NewServer(p)
		token, end := p.Register(spec.SandboxNetwork{Access: spec.NetworkOpen}, nil)
		c := client(t, proxy, token)
		// localhost is a name for an address that is only known once it is looked up.
		for _, host := range []string{"127.0.0.1", "localhost", "169.254.169.254", "[::ffff:169.254.169.254]", "168.63.129.16", "0.0.0.0"} {
			if code, body := get(t, c, "http://"+host+":"+port+"/"); code != 403 {
				t.Errorf("private=%v %s: %d %s", private, host, code, body)
			}
		}
		end()
		proxy.Close()
	}
	// The machine's own address in its network, which here is the only private host there is.
	own := ""
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			own = n.IP.String()
		}
	}
	if own != "" {
		p := New(true)
		proxy := httptest.NewServer(p)
		defer proxy.Close()
		token, end := p.Register(spec.SandboxNetwork{AllowedHosts: []string{own + ":" + port}}, nil)
		defer end()
		if code, body := get(t, client(t, proxy, token), "http://"+own+":"+port+"/"); code != 403 || !strings.Contains(body, "the machine that yaaf runs on") {
			t.Errorf("this machine at %s: %d %s", own, code, body)
		}
	}
	for ip, want := range map[string][2]bool{"10.1.2.3": {false, true}, "192.168.1.1": {false, true}, "8.8.8.8": {true, true}, "::1": {false, false}, "fd00:ec2::254": {false, false}, "fd00::1": {false, true}, "100.100.100.200": {false, false}} {
		if got := [2]bool{reachable(net.ParseIP(ip), false), reachable(net.ParseIP(ip), true)}; got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
}

// The operator allows private hosts, but only those that an environment names.
func TestPrivateHostsMustBeNamed(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "intranet") }))
	defer site.Close()
	p := New(true)
	at := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, site.Listener.Addr().String())
	}
	p.named.dial, p.named.transport.DialContext = at, at
	proxy := httptest.NewServer(p)
	defer proxy.Close()
	for _, c := range []struct {
		rules spec.SandboxNetwork
		want  int
	}{
		{spec.SandboxNetwork{Access: spec.NetworkOpen, AllowedHosts: []string{"192.0.2.1", "10.255.255.1"}}, 200},
		{spec.SandboxNetwork{Access: spec.NetworkOpen}, 403}, // also after the other has a connection
	} {
		token, end := p.Register(c.rules, nil)
		if code, body := get(t, client(t, proxy, token), "http://10.255.255.1/"); code != c.want {
			t.Errorf("%v: %d %s", c.rules, code, body)
		}
		end()
	}
}
