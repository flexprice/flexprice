package sample

func suppressed() int {
	//lint:ignore CL007 the Stripe payload calls this field priceMap and the key must match
	priceMap := map[string]int{}
	return len(priceMap)
}

func suppressedTrailing() int {
	priceMap := map[string]int{} //lint:ignore CL007 same payload field as above
	return len(priceMap)
}

func suppressedWithoutReason() int {
	/*lint:ignore CL007*/        // want `CL000: give the reason after the code`
	priceMap := map[string]int{} // want "CL007: `priceMap` is named after its type; name it for what it holds, such as `priceByID`"
	return len(priceMap)
}
