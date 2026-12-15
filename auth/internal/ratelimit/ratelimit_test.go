package ratelimit

import "testing"

func TestClientKey(t *testing.T) {
	for in, want := range map[string]string{
		"2001:db8::1":      "2001:db8::/64",
		"2001:db8::ffff:1": "2001:db8::/64",
		"2001:db8:0:1::1":  "2001:db8:0:1::/64",
		"fe80::1%eth0":     "fe80::/64",
		"::ffff:192.0.2.7": "192.0.2.7",
		"192.0.2.7":        "192.0.2.7",
		"not-an-ip":        "not-an-ip",
		"":                 "",
	} {
		if got := ClientKey(in); got != want {
			t.Errorf("ClientKey(%q) = %q, want %q", in, got, want)
		}
	}
}
