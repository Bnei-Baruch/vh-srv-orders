package common

import "fmt"

var (
	ErrInvalidValues  = fmt.Errorf("invalid values")
	ErrNoRowsAffected = fmt.Errorf("no rows affected")

	// ErrAlreadyPaid: the payment was already marked successful, so the write
	// was not made. A confirmed payment is written once; whoever comes second
	// (a repeated notify, a late browser return, a racing one) changes nothing.
	ErrAlreadyPaid = fmt.Errorf("payment already marked successful")

	// ErrPaymentNotPending: a renewal payment is finalized only while it is
	// pending. Another status means it was settled already, and writing it
	// again could undo that, for example turn a renewed order back to
	// nosuccess.
	ErrPaymentNotPending = fmt.Errorf("payment is not pending")

	// ErrAccountKeyTaken: the keycloak id already has an account, and
	// accounts_userkey_uniq allows one per key.
	ErrAccountKeyTaken = fmt.Errorf("an account already exists for this keycloak id")

	// ErrOperationNotFound: no operation_trace row for this email pair.
	ErrOperationNotFound = fmt.Errorf("operation not found")

	// ErrOperationReverted: the latest operation for this email pair was
	// already reverted.
	ErrOperationReverted = fmt.Errorf("operation already reverted")

	// ErrOperationNoAccount: no account has the email and keycloak id the
	// rename (or its revert) starts from, so nothing was changed.
	ErrOperationNoAccount = fmt.Errorf("no account matches this email and keycloak id")

	// ErrOperationIncomplete: the stored operation lacks what a revert is
	// built from, so it cannot be reverted automatically.
	ErrOperationIncomplete = fmt.Errorf("operation cannot be reverted: incomplete input")

	// ErrPrePayment wraps errors that occur before any payment is attempted
	// (DB lookups, missing card details). No money moved. No point retrying
	// on another terminal since the same issue will occur.
	ErrPrePayment = fmt.Errorf("pre-payment error")

	// ErrPostPayment wraps errors that occur after the payment gateway call
	// (DB updates after successful/failed payment). Money may have moved.
	// MUST NOT retry on another terminal to avoid double-charging.
	ErrPostPayment = fmt.Errorf("post-payment error")

	// Coupon redemption outcomes. ErrCouponInvalid is the uniform response for
	// unknown/disabled/out-of-window codes (details stay in logs); the rest are
	// specific because a legitimate member's clarity outweighs the disclosure.
	ErrCouponInvalid         = fmt.Errorf("invalid or expired code")
	ErrCouponAlreadyRedeemed = fmt.Errorf("coupon already redeemed")
	ErrCouponExhausted       = fmt.Errorf("coupon no longer available")
	ErrCouponCountryMismatch = fmt.Errorf("coupon not available in your country")
	ErrCouponCountryRequired = fmt.Errorf("set your country first")
	ErrCouponCodeConflict    = fmt.Errorf("coupon code already exists")
	ErrCouponActiveMember    = fmt.Errorf("this coupon is for new members; you already have a membership")
	ErrCouponHelphaver       = fmt.Errorf("this coupon is not available with a helphaver membership")
	ErrNoScheduledCoupon     = fmt.Errorf("no pay-at-course-end coupon to register with")
	ErrScheduledUnsettled    = fmt.Errorf("the course registration is being charged; retry later")
)

// Stable machine-readable codes for coupon redemption errors.
// Clients map these to localised strings; the error field is the English fallback.
const (
	CodeCouponInvalid         = "coupon_invalid"
	CodeCouponAlreadyRedeemed = "coupon_already_redeemed"
	CodeCouponExhausted       = "coupon_exhausted"
	CodeCouponCountryMismatch = "coupon_country_mismatch"
	CodeCouponCountryRequired = "coupon_country_required"
	CodeCouponActiveMember    = "coupon_active_member"
	CodeCouponHelphaver       = "coupon_helphaver"
	CodeNoScheduledCoupon     = "no_scheduled_coupon"
	CodeCardExpiresTooSoon    = "card_expires_before_charge"
)
