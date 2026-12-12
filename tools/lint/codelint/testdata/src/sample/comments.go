package sample

// want `CL001: cut this comment to 4 lines or fewer: keep the constraint, drop the background \(lines 3-8\)`
// one
// two
// three
// four
// five
func longComment() {}

// ------------------------------------------------------------ // want `CL001: drop the section divider`
func divider() {}

// Refund handling.
// TODO handle refunds here // want `CL001: link the FLE ticket or issue that tracks this`
// Partial refunds come later.
// TODO and chargebacks after that // want `CL001: link the FLE ticket or issue that tracks this`
func todoWithoutLink() {}

// TODO(FLE-1234): handle refunds here
func todoWithLink() {}

// Retries twice.
// The gateway drops the first call after a deploy (see FLE-999). // want `CL001: drop the ticket reference`
func ticketReference() {}

// quarantine: FLE-1234 flaky until the clock is injected
func quarantineIsFine() {}

// want `CL001: delete commented-out code; git keeps the history \(lines 30-35\)`
// result := compute(x)
//
//	if result > 3 {
//		return result
//	}
func commentedOut() {}

// if the provider omits the currency, keep the invoice currency.
func conditionalProse() {}

// return the row to the caller once the lock is held.
func returnProse() {}

// net == list_rate + tier_delta - entitlement_amount
func formulaProse() {}

// want `CL001: delete commented-out code; git keeps the history \(lines 47-48\)`
// return nil
func commentedReturn() {}

// want `CL001: delete commented-out code; git keeps the history \(lines 51-52\)`
// count = 0
func commentedAssignment() {}

// want `CL001: drop the comment; it only repeats the name below it. Say why, or say nothing \(lines 55-56\)`
// NewLedger creates a new ledger.
func NewLedger() {}

// openLedger reads the row under the tenant lock so a refund cannot race it.
func openLedger() {}

// Copyright 2026 Flexprice
// Licensed under the AGPL, version 3
// You may not use this file except in compliance with the License.
// You may obtain a copy of the License at the repository root.
// Unless required by law, software is distributed on an "AS IS" basis.
func licenseIsFine() {}

//go:generate echo generated
func directiveIsFine() {}

// @Summary Get current user
// @ID getUserInfo
// @Description Use to show the logged-in user's profile in the UI.
// @Tags Users
// @Produce json
// @Security ApiKeyAuth
// @Success 200 {object} dto.UserResponse
// @Failure 401 {object} ierr.ErrorResponse "Unauthorized"
// @Router /users/me [get]
func swaggerAnnotationsAreFine() {}

// want `CL001: cut this comment to 4 lines or fewer: keep the constraint, drop the background \(lines 83-92\)`
// The handler exists because the console polls it every second.
// It used to be slower.
// Then we added a cache.
// Then the cache was removed.
// Now it is fast again.
// @Summary Get current user
// @ID getUserInfoAgain
// @Produce json
// @Router /users/me/again [get]
func swaggerWithLongProse() {}

// one
// two
// three
// four
// five
//
//lint:ignore CL001 the lawyers wrote this header and it stays as they wrote it
func suppressedLongComment() {}

type ledger struct {
	// balance is signed; a refund makes it negative until the wallet settles.
	balance int
	// want `CL001: drop the comment; it only repeats the name below it. Say why, or say nothing \(lines 107-108\)`
	// amountStr: the amount.
	amountStr string // want "CL007: `amountStr` is named after its type; name it for what it holds, such as `amount`"
}

// ============================================================ // want `CL001: drop the section divider`
// Refunds
// TODO wire the refund path // want `CL001: link the FLE ticket or issue that tracks this`
func dividerAndTodoInOneGroup() {}

// ============================================================ // want `CL001: drop the section divider` `CL001: cut this comment to 4 lines or fewer: keep the constraint, drop the background \(lines 117-122\)`
// one
// two
// three
// four
// five
func dividerAndLongGroup() {}
