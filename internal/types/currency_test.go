package types

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

func TestFormatMoney(t *testing.T) {
	assert.Equal(t, "$1,234,567.50", FormatMoney(decimal.RequireFromString("1234567.5"), "usd"))
	assert.Equal(t, "$0.00", FormatMoney(decimal.Zero, "USD"))
	assert.Equal(t, "-$12.00", FormatMoney(decimal.NewFromInt(-12), "usd"))
	assert.Equal(t, "XYZ 1,000.00", FormatMoney(decimal.NewFromInt(1000), "XYZ"))
	assert.Equal(t, "1,000.00", FormatMoney(decimal.NewFromInt(1000), ""), "no currency yet")
}

func TestFormatMoneyShort(t *testing.T) {
	assert.Equal(t, "$37,000", FormatMoneyShort(decimal.NewFromInt(37000), "usd"))
	assert.Equal(t, "$1,234.50", FormatMoneyShort(decimal.RequireFromString("1234.5"), "usd"))
}
