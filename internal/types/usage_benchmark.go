package types

import (
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// UsageBenchmarkSource names what a usage benchmark message samples; the benchmark consumer routes on it.
type UsageBenchmarkSource string

const (
	// UsageBenchmarkSourceWalletBalance is a wallet balance read of a tenant served from the usage rollup.
	UsageBenchmarkSourceWalletBalance UsageBenchmarkSource = "wallet_balance"
)

func (s UsageBenchmarkSource) Validate() error {
	if s == UsageBenchmarkSourceWalletBalance {
		return nil
	}
	return ierr.NewError("invalid usage benchmark source").
		WithHintf("Usage benchmark source %q is not supported", string(s)).
		Mark(ierr.ErrValidation)
}
