package recognition

type Scope struct {
	ContractID string
	CustomerID string
}

// ContractLockKey and InvoiceLockKey serialize everything that reads and posts a contract's, or a standalone
// invoice's, deferred revenue: recognition runs and billing posts.
func ContractLockKey(contractID string) string { return "revrec:contract:" + contractID }

func InvoiceLockKey(invoiceID string) string { return "revrec:invoice:" + invoiceID }
