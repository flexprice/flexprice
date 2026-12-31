package sample

type amounts map[string]int

func invoices() {
	_ = amounts{
		"paid": 1, "pending": 2, "voided": 3, // want "warning: CL015:"
		"due": 4, "draft": 5, // want "warning: CL015:"
	}

	_ = []*item{
		{
			name: "credit", amount: 10, // want "warning: CL015:"
		},
		{name: "fee", amount: 2},
	}

	_ = map[string]item{
		"credit": {name: "credit", amount: 10},
		"fee":    {name: "fee", amount: 2},
	}

	_ = [...]int{
		0: 1, 3: 4,
	}
}
