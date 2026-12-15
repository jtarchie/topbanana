package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"

	"github.com/jtarchie/topbanana/internal/build"
)

// Unproven claims sit in SiteMeta.PendingDomains, which no index reads, so a squatter's claim neither serves nor blocks the real owner.

const verifyTXTLabel = "_topbanana"

// domainVerifyToken needs no secret: DNS control is the proof, the token only binds it to one site and owner so another tenant cannot reuse it.
func domainVerifyToken(slug, owner, host string) string {
	sum := sha256.Sum256([]byte("topbanana-domain-verify\x00" + slug + "\x00" + owner + "\x00" + host))
	return "topbanana-verify=" + hex.EncodeToString(sum[:16])
}

// verifyRecord is the TXT the owner creates; Name is zone-relative like every other record we hand out.
func (s *Server) verifyRecord(slug, owner, host string) dnsRecord {
	name, apex := zoneRelativeName(host)
	if !apex {
		name = verifyTXTLabel + "." + name
	} else {
		name = verifyTXTLabel
	}
	note := "proves you control " + host
	if s.cnameProvesFor(host) {
		note += "; a CNAME straight to " + s.cnameTarget(slug) + " proves it too"
	}
	return dnsRecord{Type: "TXT", Name: name, Value: domainVerifyToken(slug, owner, host), Note: note}
}

// cnameProves: the CNAME only identifies a site when the target is per-site; a shared --custom-domain-cname override proves nothing about which tenant.
func (s *Server) cnameProves() bool { return s.systemInfo.CustomDomainCNAME == "" }

// cnameProvesFor: an apex takes ALIAS/flattening, which publishes addresses and never shows us a CNAME.
func (s *Server) cnameProvesFor(host string) bool {
	_, apex := zoneRelativeName(host)
	return s.cnameProves() && !apex
}

// maxDomainsPerSite bounds routed plus pending hosts: each pending one costs a DNS round-trip on every check, and pending claims are non-exclusive.
const maxDomainsPerSite = 20

// provesControl accepts a CNAME to the site's own subdomain or the per-site TXT.
// ponytail: the CNAME names only the slug, not the owner, and slugs are reusable, so a deleted site's dangling CNAME proves control for whoever re-registers the slug (reproduced with fakeResolver). Closing it is a product call: TXT-only proof, or slugs that stay reserved to their last owner. Upgrade path: drop the CNAME branch here, or persist a per-slug released-hosts list that deleteApp writes and this refuses (audit, needs-validation).
func (s *Server) provesControl(ctx context.Context, slug, owner, host string) bool {
	ctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	defer cancel()
	if s.cnameProvesFor(host) {
		cname, err := s.dns().LookupCNAME(ctx, host)
		if err == nil && canonicalHost(cname) == canonicalHost(s.cnameTarget(slug)) {
			return true
		}
	}
	txts, err := s.dns().LookupTXT(ctx, verifyTXTLabel+"."+host)
	return err == nil && slices.Contains(txts, domainVerifyToken(slug, owner, host))
}

func containsHost(list []string, host string) bool {
	return slices.ContainsFunc(list, func(d string) bool { return canonicalHost(d) == host })
}

func withoutHost(list []string, host string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(d string) bool { return canonicalHost(d) == host })
}

// verifyPending promotes every pending host whose DNS now proves control and returns the promoted hosts.
func (s *Server) verifyPending(ctx context.Context, slug string) []string {
	meta := s.build.ReadMeta(ctx, slug)
	var proven []string
	for _, h := range meta.PendingDomains {
		if s.provesControl(ctx, slug, meta.OwnerID, canonicalHost(h)) {
			proven = append(proven, canonicalHost(h))
		}
	}
	if len(proven) == 0 {
		return nil
	}
	s.domainMu.Lock()
	defer s.domainMu.Unlock()
	// Re-run the claim guards under the lock: another site may have verified the host first.
	proven = slices.DeleteFunc(proven, func(h string) bool { _, err := s.claimDomain(h, slug); return err != nil })
	if len(proven) == 0 {
		return nil
	}
	var promoted []string
	_, err := s.persistDomains(ctx, slug, func(m *build.SiteMeta) {
		promoted = promoted[:0]
		for _, h := range proven {
			if !containsHost(m.PendingDomains, h) {
				continue
			}
			m.PendingDomains = withoutHost(m.PendingDomains, h)
			if !containsHost(m.Domains, h) {
				m.Domains = append(m.Domains, h)
			}
			promoted = append(promoted, h)
		}
	})
	if err != nil {
		return nil
	}
	return promoted
}

// annotatePending marks statuses for hosts still awaiting proof and says exactly what record proves them.
func (s *Server) annotatePending(slug string, meta build.SiteMeta, statuses []domainStatus) {
	for i := range statuses {
		d := &statuses[i]
		if d.Serves || !containsHost(meta.PendingDomains, d.Domain) {
			continue
		}
		rec := s.verifyRecord(slug, meta.OwnerID, d.Domain)
		d.Pending = true
		d.Verification = &rec
		d.Detail = d.Domain + " is claimed but not verified, so it does not route yet — create TXT " + rec.Name + " = " + rec.Value
		if s.cnameProvesFor(d.Domain) {
			d.Detail += " (or a CNAME to " + s.cnameTarget(slug) + ")"
		}
		d.Detail += ", then re-check"
	}
}
