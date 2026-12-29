package customer

import (
	"strings"
	"unicode"

	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// NewCustomerRecord is the matching view of a customer.
func NewCustomerRecord(c *domainCustomer.Customer) *CustomerRecord {
	return &CustomerRecord{
		ID:         c.ID,
		Name:       c.Name,
		Email:      c.Email,
		ExternalID: c.ExternalID,
		Contact:    contactName(c),
		City:       c.AddressCity,
		Country:    c.AddressCountry,
		Currency:   lo.FromPtr(c.BillingCurrency),
		CreatedAt:  c.CreatedAt,
	}
}

func contactName(c *domainCustomer.Customer) string {
	for _, p := range c.ContactPersons {
		if p != nil && p.IsPrimary {
			return strings.TrimSpace(p.FirstName + " " + p.LastName)
		}
	}
	if len(c.ContactPersons) > 0 && c.ContactPersons[0] != nil {
		return strings.TrimSpace(c.ContactPersons[0].FirstName + " " + c.ContactPersons[0].LastName)
	}
	return ""
}

// NormalizeName lowercases a name, drops periods, turns other punctuation into spaces and strips
// trailing legal suffixes. Letters and digits of every script are kept.
func NormalizeName(name string) string {
	n := strings.Map(func(r rune) rune {
		switch {
		case r == '.':
			return -1
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			return r
		default:
			return ' '
		}
	}, strings.ToLower(name))
	words := strings.Fields(n)
	for len(words) > 1 && isLegalSuffix(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	return strings.Join(words, " ")
}

// AliasKey is the last form a name is matched under: the normalized name, less leading payment-rail prefixes of one or
// two whole words on a bank payment; a lone rail is kept.
func AliasKey(name string, subject types.SuggestionSubject) string {
	forms := aliasKeyForms(name, subject)
	return forms[len(forms)-1]
}

// aliasKeyForms is the normalized name, then each shorter form stripping rail prefixes passes through, ending with the
// AliasKey. A name is matched in this order, so its full form wins: a confirmed bank payer is stored in full, and an
// alias stored less a rail prefix still resolves.
func aliasKeyForms(name string, subject types.SuggestionSubject) []string {
	words := strings.Fields(NormalizeName(name))
	forms := []string{strings.Join(words, " ")}
	for subject == types.SuggestionSubjectBankPayment && len(words) > 1 {
		switch {
		case len(words) > 2 && lo.Contains(bankPrefixes, strings.ToUpper(words[0]+" "+words[1])):
			words = words[2:]
		case lo.Contains(bankPrefixes, strings.ToUpper(words[0])):
			words = words[1:]
		default:
			return forms
		}
		forms = append(forms, strings.Join(words, " "))
	}
	return forms
}

// PayerAliasKey is the key a confirmed bank payer is stored under, the one confirmations have always written: the
// normalized name less leading storedRailPrefixes. aliasKeyForms always passes through it, so lookup finds it.
func PayerAliasKey(name string) string {
	words := strings.Fields(NormalizeName(name))
	for len(words) > 1 && lo.Contains(storedRailPrefixes, strings.ToUpper(words[0])) {
		words = words[1:]
	}
	return strings.Join(words, " ")
}

// CompanyDomain is an email's domain, or "" for a free mail provider.
func CompanyDomain(email string) string {
	_, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok || domain == "" || isFreeMailDomain(domain) {
		return ""
	}
	return domain
}

func isFreeMailDomain(domain string) bool {
	switch domain {
	case "gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "yahoo.com", "icloud.com",
		"proton.me", "protonmail.com", "aol.com":
		return true
	}
	return false
}

func isLegalSuffix(word string) bool {
	switch word {
	case "incorporated", "inc", "llc", "ltd", "limited", "corp", "corporation", "co", "company",
		"plc", "gmbh", "pvt", "private", "llp", "lp", "sa", "ag", "bv", "pty":
		return true
	}
	return false
}
