package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIsPublicIP(t *testing.T) {
	for _, s := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "0.0.0.0", "100.64.0.1",
		"255.255.255.255", "::1", "fe80::1", "fd00:ec2::254", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "::",
		"64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b::808:808", // NAT64 (well-known prefix)
		"2002:7f00:1::1", "2002:a9fe:a9fe::", "2002:808:808::1", // 6to4
		"::7f00:1", "::a9fe:a9fe", "::808:808", // IPv4-compatible
		"64:ff9b:1::1", "2001:db8::1", "ff02::1",
	} {
		if IsPublicIP(net.ParseIP(s)) {
			t.Errorf("IsPublicIP(%s) = true", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "160.79.104.10", "2606:4700::1111", "::ffff:8.8.8.8", "2a00:1450:4009::200e"} {
		if !IsPublicIP(net.ParseIP(s)) {
			t.Errorf("IsPublicIP(%s) = false", s)
		}
	}
	if IsPublicIP(nil) {
		t.Error("IsPublicIP(nil) = true")
	}
}

func TestDialerRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	sentinel := errors.New("refused for test")
	d := Dialer(time.Second, true, sentinel)
	if _, err := d.DialContext(context.Background(), "tcp", srv.Listener.Addr().String()); !errors.Is(err, sentinel) {
		t.Fatalf("dial loopback: err=%v, want %v", err, sentinel)
	}
	c, err := Dialer(time.Second, false, nil).DialContext(context.Background(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("unguarded dial: %v", err)
	}
	c.Close()
}

func TestRefusesThisMachinesPublicAddresses(t *testing.T) {
	old := interfaceAddrs
	defer func() { interfaceAddrs = old }()
	var failure error
	interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("8.8.4.4"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("2606:4700::1111"), Mask: net.CIDRMask(64, 128)},
		}, failure
	}
	sentinel := errors.New("refused for test")
	check := RefuseNonPublic(sentinel)
	for addr, want := range map[string]error{
		"8.8.4.4:5432": sentinel, "[::ffff:8.8.4.4]:443": sentinel, "[2606:4700::1111]:443": sentinel,
		"8.8.4.5:443": nil, "[2606:4700::1112]:443": nil, // neighbours in the same network
	} {
		if err := check("tcp", addr, nil); !errors.Is(err, want) {
			t.Errorf("%s: err=%v, want %v", addr, err, want)
		}
	}
	failure = errors.New("no interfaces")
	if err := check("tcp", "1.1.1.1:443", nil); !errors.Is(err, sentinel) {
		t.Errorf("when the interfaces can't be read: err=%v, want %v", err, sentinel)
	}
}
