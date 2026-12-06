package automation

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Money is an exact amount in one currency.
type Money struct {
	Amount   decimal.Decimal `json:"amount"`
	Currency string          `json:"currency"`
}

// Facts are a target's field values at one moment, keyed by field path. Values are string, decimal.Decimal
// (numbers), Money, time.Time, bool or nil.
type Facts map[string]any

// Get returns a field value, reading metadata maps for paths under "metadata.".
func (f Facts) Get(path string) (any, bool) {
	v, ok := f[path]
	return v, ok
}

// Evaluate reports whether facts satisfy e. A nil expression is true. Comparing a missing field is false
// (except not_exists); comparing money in different currencies is false.
func Evaluate(e *Expr, facts Facts) (bool, error) {
	if e == nil {
		return true, nil
	}
	switch {
	case len(e.All) > 0:
		for _, c := range e.All {
			ok, err := Evaluate(c, facts)
			if err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	case len(e.Any) > 0:
		for _, c := range e.Any {
			ok, err := Evaluate(c, facts)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	case e.Not != nil:
		ok, err := Evaluate(e.Not, facts)
		return !ok, err
	}
	return compare(e, facts)
}

func compare(e *Expr, facts Facts) (bool, error) {
	v, present := facts.Get(e.Field)
	present = present && v != nil
	switch e.Op {
	case OpExists:
		return present && v != "", nil
	case OpNotExists:
		return !present || v == "", nil
	}
	if !present {
		return e.Op == OpNeq || e.Op == OpNotIn, nil
	}
	switch val := v.(type) {
	case string:
		return compareString(e, val)
	case bool:
		var want bool
		if err := json.Unmarshal(e.Value, &want); err != nil {
			return false, fmt.Errorf("%s: expected a boolean value", e.Field)
		}
		switch e.Op {
		case OpEq:
			return val == want, nil
		case OpNeq:
			return val != want, nil
		}
	case decimal.Decimal:
		return compareNumber(e, val)
	case Money:
		want, err := parseMoney(e.Value)
		if err != nil {
			return false, fmt.Errorf("%s: %w", e.Field, err)
		}
		if !strings.EqualFold(want.Currency, val.Currency) {
			return e.Op == OpNeq, nil
		}
		return ordered(e.Op, val.Amount.Cmp(want.Amount))
	case time.Time:
		var s string
		if err := json.Unmarshal(e.Value, &s); err != nil {
			return false, fmt.Errorf("%s: expected an RFC 3339 time", e.Field)
		}
		want, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return false, fmt.Errorf("%s: expected an RFC 3339 time", e.Field)
		}
		return ordered(e.Op, val.Compare(want))
	}
	return false, fmt.Errorf("%s: operator %s does not apply to this field", e.Field, e.Op)
}

func compareString(e *Expr, val string) (bool, error) {
	switch e.Op {
	case OpIn, OpNotIn:
		var list []string
		if err := json.Unmarshal(e.Value, &list); err != nil {
			return false, fmt.Errorf("%s: expected a list of strings", e.Field)
		}
		in := false
		for _, s := range list {
			if s == val {
				in = true
			}
		}
		return in == (e.Op == OpIn), nil
	}
	var want string
	if err := json.Unmarshal(e.Value, &want); err != nil {
		return false, fmt.Errorf("%s: expected a string value", e.Field)
	}
	switch e.Op {
	case OpEq:
		return val == want, nil
	case OpNeq:
		return val != want, nil
	case OpContains:
		return strings.Contains(strings.ToLower(val), strings.ToLower(want)), nil
	}
	return false, fmt.Errorf("%s: operator %s does not apply to text", e.Field, e.Op)
}

func compareNumber(e *Expr, val decimal.Decimal) (bool, error) {
	if e.Op == OpIn || e.Op == OpNotIn {
		var list []decimal.Decimal
		if err := json.Unmarshal(e.Value, &list); err != nil {
			return false, fmt.Errorf("%s: expected a list of numbers", e.Field)
		}
		in := false
		for _, d := range list {
			if d.Equal(val) {
				in = true
			}
		}
		return in == (e.Op == OpIn), nil
	}
	want, err := parseNumber(e.Value)
	if err != nil {
		return false, fmt.Errorf("%s: %w", e.Field, err)
	}
	return ordered(e.Op, val.Cmp(want))
}

func ordered(op string, cmp int) (bool, error) {
	switch op {
	case OpEq:
		return cmp == 0, nil
	case OpNeq:
		return cmp != 0, nil
	case OpGt:
		return cmp > 0, nil
	case OpGte:
		return cmp >= 0, nil
	case OpLt:
		return cmp < 0, nil
	case OpLte:
		return cmp <= 0, nil
	}
	return false, fmt.Errorf("operator %s does not apply to this field", op)
}

func parseNumber(raw json.RawMessage) (decimal.Decimal, error) {
	var d decimal.Decimal
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, fmt.Errorf("expected a number")
	}
	return d, nil
}

func parseMoney(raw json.RawMessage) (Money, error) {
	var m struct {
		Amount   string `json:"amount"`
		Currency string `json:"currency"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return Money{}, fmt.Errorf(`expected {"amount": "…", "currency": "…"}`)
	}
	amount, err := decimal.NewFromString(m.Amount)
	if err != nil || len(m.Currency) != 3 {
		return Money{}, fmt.Errorf("expected a decimal amount and a three-letter currency")
	}
	return Money{Amount: amount, Currency: strings.ToUpper(m.Currency)}, nil
}

var durationRe = regexp.MustCompile(`^(-)?P(?:(\d+)W)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?)?$`)

// ParseDuration reads the ISO 8601 subset the DSL uses: PnW, PnD, PTnH, PTnM, combined, optionally negative.
func ParseDuration(s string) (time.Duration, error) {
	m := durationRe.FindStringSubmatch(s)
	if m == nil || s == "P" || s == "PT" || s == "-P" || strings.HasSuffix(s, "T") {
		return 0, fmt.Errorf("%q is not an ISO 8601 duration such as P3D or PT12H", s)
	}
	n := func(i int) time.Duration {
		if m[i] == "" {
			return 0
		}
		v, _ := strconv.Atoi(m[i])
		return time.Duration(v)
	}
	d := n(2)*7*24*time.Hour + n(3)*24*time.Hour + n(4)*time.Hour + n(5)*time.Minute
	if m[1] == "-" {
		d = -d
	}
	return d, nil
}

var templateRe = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.]+)\s*\}\}`)

// TemplateRefs lists the references in a template string.
func TemplateRefs(s string) []string {
	var out []string
	for _, m := range templateRe.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

// Render fills {{field}} and {{steps.<id>.output.<key>}} references. Unknown references render empty.
func Render(s string, facts Facts, outputs map[string]map[string]any) string {
	return templateRe.ReplaceAllStringFunc(s, func(tok string) string {
		ref := templateRe.FindStringSubmatch(tok)[1]
		if strings.HasPrefix(ref, "steps.") {
			parts := strings.SplitN(ref, ".", 4)
			if len(parts) == 4 && parts[2] == "output" {
				if v, ok := outputs[parts[1]][parts[3]]; ok {
					return FormatValue(v)
				}
			}
			return ""
		}
		v, _ := facts.Get(ref)
		return FormatValue(v)
	})
}

// FormatValue renders a fact for people.
func FormatValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case decimal.Decimal:
		return x.String()
	case Money:
		return x.Amount.StringFixed(2) + " " + x.Currency
	case time.Time:
		return x.Format("2 Jan 2006")
	case bool:
		return strconv.FormatBool(x)
	}
	return fmt.Sprint(v)
}
