package secret

import (
	"net/netip"
	"strings"

	ierr "github.com/flexprice/flexprice/internal/errors"
)

const MaxAllowedCIDRs = 50

// NormalizeAllowedCIDRs canonicalizes and dedupes entries.
func NormalizeAllowedCIDRs(entries []string) ([]string, error) {
	out := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		var p netip.Prefix
		if addr, err := netip.ParseAddr(entry); err == nil {
			addr = addr.Unmap()
			p = netip.PrefixFrom(addr, addr.BitLen())
		} else if p, err = netip.ParsePrefix(entry); err != nil {
			return nil, ierr.NewErrorf("invalid IP or CIDR: %q", raw).
				WithHint("Use an IP address like 203.0.113.7 or a CIDR like 10.0.0.0/8").
				Mark(ierr.ErrValidation)
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		p = p.Masked()
		if p.Bits() == 0 {
			return nil, ierr.NewErrorf("CIDR %q allows every address", raw).
				WithHint("Leave allowed_cidrs empty to allow all IPs").
				Mark(ierr.ErrValidation)
		}
		s := p.String()
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if len(out) > MaxAllowedCIDRs {
		return nil, ierr.NewErrorf("too many allowed CIDRs: %d", len(out)).
			WithHintf("At most %d entries are allowed; use wider CIDRs", MaxAllowedCIDRs).
			Mark(ierr.ErrValidation)
	}
	return out, nil
}

// IPAllowed reports whether ip matches cidrs.
func IPAllowed(cidrs []string, ip string) bool {
	if len(cidrs) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil && p.Contains(addr) {
			return true
		}
	}
	return false
}
