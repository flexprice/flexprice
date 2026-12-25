package sample

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

type invoice struct {
	Total   decimal.Decimal
	Credits *decimal.Decimal
	Number  string
}

type paymentGateway struct {
	calls       int
	chargeCalls []string
	listCalls   atomic.Int32
}

func (g *paymentGateway) AssertNumberOfCalls(t *testing.T, method string, n int) {}

func (g *paymentGateway) AssertActivityCalled(t *testing.T, name string) {}

func TestAmounts(t *testing.T) {
	assertions := &assert.Assertions{}
	want, got := decimal.NewFromInt(20), invoice{Number: "INV-1"}

	assert.Equal(t, want, got.Total)      // want `warning: CL015: compare amounts by value with want.Equal\(got\)`
	assertions.Equal(&want, got.Credits)  // want `warning: CL015: compare amounts by value`
	assert.True(t, want.Equal(got.Total)) // by value
	assert.Equal(t, "20", want.String())  // the text a customer reads
	assert.Equal(t, "INV-1", got.Number)
}

func TestCallCounts(t *testing.T) {
	assertions := &assert.Assertions{}
	gateway := &paymentGateway{}

	assert.Equal(t, 1, gateway.calls)             // want `warning: CL016: assert what the calls left behind`
	assert.Len(t, gateway.chargeCalls, 1)         // want `warning: CL016: assert what the calls left behind`
	assert.Equal(t, 1, len(gateway.chargeCalls))  // want `warning: CL016: assert what the calls left behind`
	assertions.Equal(2, gateway.listCalls.Load()) // want `warning: CL016: assert what the calls left behind`
	gateway.AssertNumberOfCalls(t, "Charge", 1)   // want `warning: CL016: assert what the call left behind`
	gateway.AssertActivityCalled(t, "Charge")     // want `warning: CL016: assert what the call left behind`

	// The requests a payment provider received are the outcome, and so is that it received none.
	assert.Equal(t, []string{"pay_1"}, gateway.chargeCalls)
	assert.Equal(t, 0, gateway.calls)
	assertions.Zero(gateway.calls)
	assert.Equal(t, 1, gateway.calls, "attempt %d", 0) // want `warning: CL016: assert what the calls left behind`
	gateway.AssertNumberOfCalls(t, "Refund", 0)
}

func TestCalendar(t *testing.T) {
	now := time.Now().UTC()
	_ = now.AddDate(0, 1, 0)                                       // want `warning: CL017: this gives another answer near midnight or a month end`
	_ = time.Date(now.Year(), time.March, 1, 0, 0, 0, 0, time.UTC) // want `warning: CL017: this gives another answer`
	_ = time.Now().Truncate(24 * time.Hour)                        // want `warning: CL017: this gives another answer`
	_ = now.AddDate(0, 0, -10)                                     // days are always as long
	_ = now.Add(-time.Hour).Truncate(time.Second)                  // so are hours

	now = time.Date(2026, time.January, 31, 0, 0, 0, 0, time.UTC)
	_ = now.AddDate(0, 1, 0) // no longer today
}
