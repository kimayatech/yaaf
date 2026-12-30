package mcpproxy

import (
	"strings"
	"testing"
)

func TestScopedEndUserRoundTrips(t *testing.T) {
	seen := map[string]string{}
	for _, c := range []struct{ tenant, account, id, want string }{
		{"default", "", "alice", "alice"},
		{"", "", "alice", "alice"},
		{"ws_a", "", "alice", "tenant:ws_a:user:alice"},
		{"ws_a", "", "tenant:ws_b:user:alice", "tenant:ws_a:user:tenant:ws_b:user:alice"},
		// An id that looks scoped must not become another workspace's end user.
		{"default", "", "tenant:ws_a:user:alice", "tenant:default:user:tenant:ws_a:user:alice"},
		{"ws_a", "globex", "alice", "tenant:ws_a:account:globex:user:alice"},
		{"default", "globex", "alice", "tenant:default:account:globex:user:alice"},
		// Nor another account's, whichever way the id is spelled.
		{"ws_a", "", "account:globex:user:alice", "tenant:ws_a:user:account:globex:user:alice"},
		{"default", "", "tenant:default:account:globex:user:alice", "tenant:default:user:tenant:default:account:globex:user:alice"},
		{"ws_a", "globex", "x:account:y:user:alice", "tenant:ws_a:account:globex:user:x:account:y:user:alice"},
	} {
		got := ScopedEndUser(c.tenant, c.account, c.id)
		if got != c.want {
			t.Errorf("ScopedEndUser(%q, %q, %q) = %q, want %q", c.tenant, c.account, c.id, got, c.want)
		}
		tenant, account, id, ok := SplitScopedEndUser(got)
		want := c.tenant
		if want == "" {
			want = "default"
		}
		if !ok || tenant != want || account != c.account || id != c.id {
			t.Errorf("SplitScopedEndUser(%q) = %q, %q, %q, %v", got, tenant, account, id, ok)
		}
		who := want + "|" + c.account + "|" + c.id
		if other, taken := seen[got]; taken && other != who {
			t.Errorf("%q and %q share the id %q", who, other, got)
		}
		seen[got] = who
		if c.account != "" && !strings.HasPrefix(got, AccountScope(c.tenant, c.account)) {
			t.Errorf("%q isn't under its account's %q", got, AccountScope(c.tenant, c.account))
		}
	}
	if ScopedEndUser("ws_a", "", "") != "" || ScopedEndUser("ws_a", "globex", "") != "" {
		t.Error("an empty id must stay empty")
	}
	if strings.HasPrefix(ScopedEndUser("ws_a", "globex-eu", "alice"), AccountScope("ws_a", "globex")) {
		t.Error("an account's scope covers another whose id starts the same")
	}
	for _, bad := range []string{"", "tenant:", "tenant:ws_a", "tenant::user:x", "tenant:ws_a:user:", "tenant:a:b:user:x",
		"tenant:ws_a:account:globex", "tenant:ws_a:account::user:x", "tenant:ws_a:account:globex:user:"} {
		if _, _, _, ok := SplitScopedEndUser(bad); ok {
			t.Errorf("SplitScopedEndUser(%q) accepted", bad)
		}
	}
}
