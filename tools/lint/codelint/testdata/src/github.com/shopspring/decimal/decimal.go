package decimal

type Decimal struct{ value, exp int }

func NewFromInt(v int64) Decimal { return Decimal{value: int(v)} }

func (d Decimal) Equal(other Decimal) bool { return d.value == other.value }

func (d Decimal) String() string { return "" }
