package server

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
)

type fakeResolver struct {
	hosts map[string][]string
	cname map[string]string
	txt   map[string][]string
}

func (f fakeResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	if a, ok := f.hosts[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, Server: "10.0.0.53:53", IsNotFound: true}
}

func (f fakeResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	if c, ok := f.cname[host]; ok {
		return c + ".", nil
	}
	return host + ".", nil
}

func (f fakeResolver) LookupTXT(_ context.Context, host string) ([]string, error) {
	if t, ok := f.txt[host]; ok {
		return t, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// The server's resolver sees split-horizon names (Fly 6PN .internal); its private answers must not reach the caller.
func TestCheckDNS_HidesPrivateAnswersAndResolverAddress(t *testing.T) {
	t.Parallel()
	s := &Server{domain: "localhost", resolver: fakeResolver{
		hosts: map[string][]string{"db.corp.example": {"10.42.7.9"}, "v6.corp.example": {"fd00::1"}, "cg.corp.example": {"100.64.1.2"}},
		cname: map[string]string{"db.corp.example": "db.svc.internal"},
	}}
	target := dnsTarget{Host: "site.localhost", Addrs: []string{"203.0.113.7"}}
	for _, host := range []string{"db.corp.example", "v6.corp.example", "cg.corp.example", "missing.example"} {
		got := s.checkDNSAgainst(context.Background(), "site", host, target)
		raw, _ := json.Marshal(got)
		if got.Status != dnsUnresolved || len(got.Resolved) != 0 || got.CNAME != "" {
			t.Errorf("%s: got %s; want unresolved with no addresses or CNAME", host, raw)
		}
		for _, leak := range []string{"10.42.7.9", "fd00::1", "100.64.1.2", "10.0.0.53", "internal"} {
			if strings.Contains(string(raw), leak) {
				t.Errorf("%s: status leaks %q: %s", host, leak, raw)
			}
		}
	}
}

func TestClaimDomain_RefusesInternalNames(t *testing.T) {
	t.Parallel()
	s, _ := newDomainTestServer(t)
	for _, raw := range []string{"db.internal", "printer.local", "1.0.0.10.in-addr.arpa", "box.home.arpa"} {
		_, err := s.claimDomain(raw, "site")
		if err == nil {
			t.Errorf("claimDomain(%q) accepted an internal name", raw)
		}
	}
}
