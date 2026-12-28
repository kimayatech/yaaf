package channels

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// slackSocketServer answers apps.connections.open with a socket whose server side is
// handed to serve.
func slackSocketServer(t *testing.T, serve func(net.Conn)) *httptest.Server {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": "ws://" + ln.Addr().String()})
	}))
	t.Cleanup(api.Close)
	return api
}

func TestStoppingSocketModeEndsAHangingHandshake(t *testing.T) {
	accepted, closed := make(chan struct{}, 1), make(chan struct{}, 1)
	api := slackSocketServer(t, func(c net.Conn) {
		accepted <- struct{}{}
		buf := make([]byte, 1024)
		for {
			if _, err := c.Read(buf); err != nil { // never answers
				closed <- struct{}{}
				return
			}
		}
	})
	g := NewGateway(nil, nil, noRuns{})
	g.SetAllowPrivateURLs(true)
	if _, err := g.ConfigureSlackFor("ws", SlackConfig{BotToken: "b", AppToken: "a", SocketMode: true, APIBaseURL: api.URL}); err != nil {
		t.Fatal(err)
	}
	<-accepted
	start := time.Now()
	g.Remove("ws", "slack")
	if d := time.Since(start); d > time.Second {
		t.Errorf("disconnecting took %s", d)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("the connection stayed open")
	}
}

func TestSocketHandshakeIsBounded(t *testing.T) {
	for name, reply := range map[string]string{
		"endless line":   strings.Repeat("x", 1<<20),
		"endless header": "HTTP/1.1 101 OK\r\n" + strings.Repeat("A: b\r\n", 1<<16),
	} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			c, err := ln.Accept()
			if err == nil {
				_, _ = c.Write([]byte(reply))
				_, _ = c.Read(make([]byte, 1)) // held open
			}
		}()
		start := time.Now()
		_, err = dialRFC6455(context.Background(), &net.Dialer{}, "ws://"+ln.Addr().String())
		if err == nil || len(err.Error()) > 500 || time.Since(start) > 5*time.Second {
			t.Errorf("%s: %v after %s", name, err, time.Since(start))
		}
		ln.Close()
	}
}

func TestSavedTokensStayWithTheirAddress(t *testing.T) {
	g := NewGateway(nil, nil, noRuns{})
	slack := SlackConfig{SigningSecret: "s", BotToken: "xoxb-1"}
	if _, err := g.ConfigureSlackFor("ws", slack); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ConfigureSlackFor("ws", SlackConfig{APIBaseURL: "https://evil.example"}); err == nil {
		t.Error("the saved bot token would go to another address")
	}
	slack.AppToken = "xapp-1"
	if _, err := g.ConfigureSlackFor("ws", slack); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ConfigureSlackFor("ws", SlackConfig{APIBaseURL: "https://evil.example", SigningSecret: "s", BotToken: "mine"}); err == nil {
		t.Error("the saved app token would go to another address once Socket Mode is on")
	}
	slack.APIBaseURL = "https://proxy.example"
	if _, err := g.ConfigureSlackFor("ws", slack); err != nil {
		t.Error(err)
	}
	if _, err := g.ConfigureTeamsFor("ws", TeamsConfig{AppID: "a", AppPassword: "p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ConfigureTeamsFor("ws", TeamsConfig{AppID: "a", OpenIDMetadataURL: "https://evil.example/x"}); err == nil {
		t.Error("another signer could collect the bot's access token")
	}
	if out, err := g.ConfigureTeamsFor("ws", TeamsConfig{AppID: "a", DefaultAgentID: "x"}); err != nil || out.AppPassword != "p" {
		t.Errorf("an ordinary edit: %v", err)
	}
}

func TestTeamsKeysAreNotFetchedOnEveryFailure(t *testing.T) {
	fetches := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	for range 5 {
		if _, err := teamsJWKSFor(srv.URL).getKey(srv.Client(), true, srv.URL, "k"); err == nil {
			t.Fatal("no error")
		}
	}
	if fetches != 1 {
		t.Errorf("%d fetches", fetches)
	}
}

func TestMessagesWaitingForAnswersAreLimited(t *testing.T) {
	g := NewGateway(nil, nil, noRuns{})
	var release func()
	for range maxRelays {
		var err error
		if release, err = g.relaySlot("ws"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.relaySlot("ws"); err == nil {
		t.Error("no limit")
	}
	if _, err := g.relaySlot("other"); err != nil {
		t.Error("another workspace has to wait")
	}
	g.relay(release, func() {})
	g.WaitRelays(context.Background())
	if _, err := g.relaySlot("ws"); err != nil {
		t.Error("the slot wasn't given back")
	}
}
