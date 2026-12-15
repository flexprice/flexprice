package secret

import (
	"fmt"
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeAllowedCIDRs(t *testing.T) {
	tooMany := make([]string, MaxAllowedCIDRs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("10.0.%d.1", i)
	}
	exactlyMax := tooMany[:MaxAllowedCIDRs]

	tests := []struct {
		name    string
		in      []string
		want    []string
		wantErr bool
	}{
		{name: "nil is empty", in: nil, want: []string{}},
		{name: "empty is empty", in: []string{}, want: []string{}},
		{name: "bare ipv4 gets /32", in: []string{"1.2.3.4"}, want: []string{"1.2.3.4/32"}},
		{name: "bare ipv6 gets /128", in: []string{"2001:db8::1"}, want: []string{"2001:db8::1/128"}},
		{name: "v4-mapped v6 ip unmapped", in: []string{"::ffff:1.2.3.4"}, want: []string{"1.2.3.4/32"}},
		{name: "v4-mapped v6 prefix unmapped", in: []string{"::ffff:203.0.113.7/128", "::ffff:10.0.0.0/104"}, want: []string{"203.0.113.7/32", "10.0.0.0/8"}},
		{name: "v4-mapped /96 rejected", in: []string{"::ffff:0.0.0.0/96"}, wantErr: true},
		{name: "cidr masked", in: []string{"10.1.2.3/8"}, want: []string{"10.0.0.0/8"}},
		{name: "v6 cidr masked", in: []string{"2001:db8::1/32"}, want: []string{"2001:db8::/32"}},
		{name: "whitespace trimmed", in: []string{"  1.2.3.4 \n"}, want: []string{"1.2.3.4/32"}},
		{name: "dedupe after normalize", in: []string{"1.2.3.4", "1.2.3.4/32", "10.0.0.1/8", "10.0.0.0/8"}, want: []string{"1.2.3.4/32", "10.0.0.0/8"}},
		{name: "exactly max ok", in: exactlyMax, want: nil},
		{name: "garbage rejected", in: []string{"not-an-ip"}, wantErr: true},
		{name: "empty entry rejected", in: []string{""}, wantErr: true},
		{name: "bad prefix len rejected", in: []string{"1.2.3.4/33"}, wantErr: true},
		{name: "v4 any rejected", in: []string{"0.0.0.0/0"}, wantErr: true},
		{name: "v6 any rejected", in: []string{"::/0"}, wantErr: true},
		{name: "masked to any rejected", in: []string{"1.2.3.4/0"}, wantErr: true},
		{name: "over max rejected", in: tooMany, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeAllowedCIDRs(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				assert.True(t, ierr.IsValidation(err))
				return
			}
			require.NoError(t, err)
			if tc.want == nil {
				assert.Len(t, got, len(tc.in))
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestIPAllowed(t *testing.T) {
	cidrs := []string{"1.2.3.4/32", "10.0.0.0/8", "2001:db8::/32"}

	tests := []struct {
		name  string
		cidrs []string
		ip    string
		want  bool
	}{
		{name: "empty list allows", cidrs: nil, ip: "8.8.8.8", want: true},
		{name: "empty list allows bad ip", cidrs: []string{}, ip: "garbage", want: true},
		{name: "v4 exact match", cidrs: cidrs, ip: "1.2.3.4", want: true},
		{name: "v4 in range", cidrs: cidrs, ip: "10.20.30.40", want: true},
		{name: "v4 outside", cidrs: cidrs, ip: "1.2.3.5", want: false},
		{name: "v6 in range", cidrs: cidrs, ip: "2001:db8:abcd::1", want: true},
		{name: "v6 outside", cidrs: cidrs, ip: "2001:db9::1", want: false},
		{name: "v4-mapped v6 matches v4", cidrs: cidrs, ip: "::ffff:10.1.1.1", want: true},
		{name: "v4-mapped v6 outside", cidrs: cidrs, ip: "::ffff:11.1.1.1", want: false},
		{name: "bad ip denies", cidrs: cidrs, ip: "not-an-ip", want: false},
		{name: "empty ip denies", cidrs: cidrs, ip: "", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IPAllowed(tc.cidrs, tc.ip))
		})
	}
}
