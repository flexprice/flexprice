package sample

type amounts map[string]int

func invoices[M ~map[int]int, S ~[]int, T ~struct{ A, B int }]() {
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

	_ = S{
		0: 1, 3: 4,
	}

	_ = M{
		0: 1, 3: 4, // want "warning: CL015:"
	}

	_ = T{
		A: 1, B: 2, // want "warning: CL015:"
	}
}
