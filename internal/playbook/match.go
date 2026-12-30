package playbook

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"github.com/shopspring/decimal"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// Candidate is an enabled Playbook's current version, in match order.
type Candidate struct {
	PlaybookID string
	VersionID  string
	Name       string
	IsDefault  bool
	Config     Config
}

// Subject is what conditions read about an overdue invoice.
type Subject struct {
	Invoice  InvoiceFacts  `expr:"invoice"`
	Customer CustomerFacts `expr:"customer"`
}

type InvoiceFacts struct {
	// AmountDue is the decimal text of the amount still due.
	AmountDue         string `expr:"amount_due"`
	Currency          string `expr:"currency"`
	PaymentMethodType string `expr:"payment_method_type"`
}

type CustomerFacts struct {
	Tags            []string          `expr:"tags"`
	Metadata        map[string]string `expr:"metadata"`
	BillingEntityID string            `expr:"billing_entity_id"`
}

// NewSubject builds a Subject with the amount as decimal text and the currency lowercased, as conditions store them.
func NewSubject(amountDue decimal.Decimal, currency, paymentMethodType string, tags []string, metadata map[string]string, billingEntityID string) Subject {
	if metadata == nil {
		metadata = map[string]string{}
	}
	return Subject{
		Invoice: InvoiceFacts{
			AmountDue:         amountDue.String(),
			Currency:          strings.ToLower(currency),
			PaymentMethodType: paymentMethodType,
		},
		Customer: CustomerFacts{
			Tags:            tags,
			Metadata:        metadata,
			BillingEntityID: billingEntityID,
		},
	}
}

// amountCmp compares two decimal texts; it exists so amounts never pass through float64.
func amountCmp(params ...any) (any, error) {
	a, err := decimal.NewFromString(params[0].(string))
	if err != nil {
		return nil, err
	}
	b, err := decimal.NewFromString(params[1].(string))
	if err != nil {
		return nil, err
	}
	return a.Cmp(b), nil
}

// maxCachedPrograms bounds the compiled-program cache, because preview compiles unsaved drafts.
const maxCachedPrograms = 256

var (
	programsMu       sync.Mutex
	programsBySource = map[string]*vm.Program{}
)

// CompileConditions compiles all conditions into one type-checked boolean expr program; no conditions match everything.
func CompileConditions(conds []Condition) (*vm.Program, error) {
	src := ConditionSource(conds)

	programsMu.Lock()
	cached, ok := programsBySource[src]
	programsMu.Unlock()
	if ok {
		return cached, nil
	}

	p, err := expr.Compile(src,
		expr.Env(Subject{}),
		expr.AsBool(),
		expr.Function("amountCmp", amountCmp, new(func(string, string) int)),
	)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("The Playbook conditions could not be compiled.").
			Mark(ierr.ErrValidation)
	}

	programsMu.Lock()
	if len(programsBySource) >= maxCachedPrograms {
		clear(programsBySource)
	}
	programsBySource[src] = p
	programsMu.Unlock()

	return p, nil
}

// ConditionSource is the expr program text of the conditions, joined with &&.
func ConditionSource(conds []Condition) string {
	if len(conds) == 0 {
		return "true"
	}
	parts := make([]string, 0, len(conds))
	for _, c := range conds {
		parts = append(parts, "("+conditionExpr(c)+")")
	}
	return strings.Join(parts, " && ")
}

func conditionExpr(c Condition) string {
	value := strconv.Quote(string(c.Value))
	switch c.Field {
	case FieldInvoiceAmountDue:
		return fmt.Sprintf("invoice.currency == %s && amountCmp(invoice.amount_due, %s) %s 0", strconv.Quote(c.Currency), value, compareOp(c.Op))
	case FieldCustomerTags:
		if c.Op == types.PlaybookConditionOpNotContains {
			return fmt.Sprintf("not (%s in customer.tags)", value)
		}
		return fmt.Sprintf("%s in customer.tags", value)
	}

	left := c.Field
	if key, ok := strings.CutPrefix(c.Field, FieldCustomerMetadataPrefix); ok {
		left = fmt.Sprintf("customer.metadata[%s]", strconv.Quote(key))
	}
	return fmt.Sprintf("%s %s %s", left, compareOp(c.Op), value)
}

func compareOp(op types.PlaybookConditionOp) string {
	switch op {
	case types.PlaybookConditionOpNeq:
		return "!="
	case types.PlaybookConditionOpGt:
		return ">"
	case types.PlaybookConditionOpGte:
		return ">="
	case types.PlaybookConditionOpLt:
		return "<"
	case types.PlaybookConditionOpLte:
		return "<="
	}
	return "=="
}

// MatchPlaybook returns the first candidate whose conditions the subject passes; candidates are in match order.
func MatchPlaybook(candidates []Candidate, s Subject) (Candidate, bool, error) {
	for _, c := range candidates {
		ok, err := Matches(c.Config.Conditions, s)
		if err != nil {
			return Candidate{}, false, err
		}
		if ok {
			return c, true, nil
		}
	}
	return Candidate{}, false, nil
}

// Matches reports whether the subject passes every condition.
func Matches(conds []Condition, s Subject) (bool, error) {
	p, err := CompileConditions(conds)
	if err != nil {
		return false, err
	}
	out, err := expr.Run(p, s)
	if err != nil {
		return false, ierr.WithError(err).
			WithHint("The Playbook conditions could not be evaluated.").
			Mark(ierr.ErrInternal)
	}
	return out.(bool), nil
}
