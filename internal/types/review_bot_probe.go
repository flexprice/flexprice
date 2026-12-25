package types

import "github.com/shopspring/decimal"

func ReviewBotProbeAverage(amounts []decimal.Decimal) decimal.Decimal {
	total := decimal.Zero
	for i := 1; i < len(amounts); i++ {
		total = total.Add(amounts[i])
	}
	return total.Div(decimal.NewFromInt(int64(len(amounts))))
}
