package mcpproxy

import "testing"

func TestScopedEndUserRoundTrips(t *testing.T) {
	for _, c := range []struct{ tenant, id, want string }{
		{"default", "alice", "alice"},
		{"", "alice", "alice"},
		{"ws_a", "alice", "tenant:ws_a:user:alice"},
		{"ws_a", "tenant:ws_b:user:alice", "tenant:ws_a:user:tenant:ws_b:user:alice"},
		// An id that looks scoped must not become another workspace's end user.
		{"default", "tenant:ws_a:user:alice", "tenant:default:user:tenant:ws_a:user:alice"},
	} {
		got := ScopedEndUser(c.tenant, c.id)
		if got != c.want {
			t.Errorf("ScopedEndUser(%q, %q) = %q, want %q", c.tenant, c.id, got, c.want)
		}
		tenant, id, ok := SplitScopedEndUser(got)
		want := c.tenant
		if want == "" {
			want = "default"
		}
		if !ok || tenant != want || id != c.id {
			t.Errorf("SplitScopedEndUser(%q) = %q, %q, %v", got, tenant, id, ok)
		}
	}
	if ScopedEndUser("ws_a", "") != "" {
		t.Error("an empty id must stay empty")
	}
	for _, bad := range []string{"", "tenant:", "tenant:ws_a", "tenant::user:x", "tenant:ws_a:user:", "tenant:a:b:user:x"} {
		if _, _, ok := SplitScopedEndUser(bad); ok {
			t.Errorf("SplitScopedEndUser(%q) accepted", bad)
		}
	}
}
