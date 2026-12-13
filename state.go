package money

// RevenueState is the normalized payment lifecycle state shared across payment
// providers (Stripe, Lemon Squeezy, Polar, Paddle).
type RevenueState string

const (
	StatePending           RevenueState = "pending"
	StatePaid              RevenueState = "paid"
	StatePartiallyRefunded RevenueState = "partially_refunded"
	StateRefunded          RevenueState = "refunded"
	StateDisputed          RevenueState = "disputed"
	StateFailed            RevenueState = "failed"
)

// CountedStates are the only payment states that contribute to revenue totals.
var CountedStates = []RevenueState{StatePaid, StatePartiallyRefunded}

// IsCounted reports whether s contributes positive net revenue.
func (s RevenueState) IsCounted() bool {
	return s == StatePaid || s == StatePartiallyRefunded
}

// RevenueSnapshot is the normalized revenue state and clamped refunded minor units
// for a single transaction.
type RevenueSnapshot struct {
	RevenueState   RevenueState `json:"revenueState"`
	RefundedAmount int64        `json:"refundedAmount"`
}

func nonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func clampRefund(refunded, amount int64) int64 {
	amount = nonNegative(amount)
	if refunded < 0 {
		return 0
	}
	if refunded > amount {
		return amount
	}
	return refunded
}

func snapshotFromRefund(amount, refunded int64) RevenueSnapshot {
	amount = nonNegative(amount)
	refunded = clampRefund(refunded, amount)
	if refunded <= 0 {
		return RevenueSnapshot{RevenueState: StatePaid, RefundedAmount: 0}
	}
	if refunded >= amount {
		return RevenueSnapshot{RevenueState: StateRefunded, RefundedAmount: amount}
	}
	return RevenueSnapshot{RevenueState: StatePartiallyRefunded, RefundedAmount: refunded}
}

// StripeRevenueState maps a captured Stripe charge (and optional dispute status)
// to a normalized RevenueSnapshot. For manual-capture charges where authorization
// and capture are separate, use StripeChargeRevenueState.
func StripeRevenueState(status string, amount, amountRefunded int64, refunded, disputed bool, disputeStatus *string) RevenueSnapshot {
	if status == "pending" {
		return RevenueSnapshot{RevenueState: StatePending, RefundedAmount: 0}
	}
	if status != "succeeded" {
		return RevenueSnapshot{RevenueState: StateFailed, RefundedAmount: 0}
	}
	amount = nonNegative(amount)
	ref := clampRefund(amountRefunded, amount)
	if refunded {
		ref = amount
	}
	snap := snapshotFromRefund(amount, ref)
	if snap.RevenueState == StateRefunded {
		return snap
	}
	disputeOpen := disputed
	if disputeStatus != nil {
		disputeOpen = *disputeStatus != "won" && *disputeStatus != "warning_closed"
	}
	if disputeOpen {
		snap.RevenueState = StateDisputed
	}
	return snap
}

// StripeChargeRevenueState maps a Stripe charge with explicit capture state and
// captured amount so uncaptured authorizations are not recognized as revenue and
// partial captures use amountCaptured as the revenue basis.
func StripeChargeRevenueState(status string, captured bool, amountCaptured, amountRefunded int64, refunded, disputed bool, disputeStatus *string) RevenueSnapshot {
	if status == "pending" {
		return RevenueSnapshot{RevenueState: StatePending, RefundedAmount: 0}
	}
	if status != "succeeded" {
		return RevenueSnapshot{RevenueState: StateFailed, RefundedAmount: 0}
	}
	if !captured {
		return RevenueSnapshot{RevenueState: StatePending, RefundedAmount: 0}
	}
	return StripeRevenueState(status, amountCaptured, amountRefunded, refunded, disputed, disputeStatus)
}

// LemonSqueezyRevenueState maps a Lemon Squeezy order to a normalized RevenueSnapshot.
func LemonSqueezyRevenueState(status string, total int64, refunded bool, refundedAmount int64) RevenueSnapshot {
	total = nonNegative(total)
	switch status {
	case "pending":
		return RevenueSnapshot{RevenueState: StatePending, RefundedAmount: 0}
	case "failed", "fraudulent":
		return RevenueSnapshot{RevenueState: StateFailed, RefundedAmount: 0}
	case "chargeback":
		return RevenueSnapshot{RevenueState: StateDisputed, RefundedAmount: 0}
	case "refunded":
		return RevenueSnapshot{RevenueState: StateRefunded, RefundedAmount: total}
	case "partial_refund":
		r := clampRefund(refundedAmount, total)
		if r <= 0 {
			return RevenueSnapshot{RevenueState: StateFailed, RefundedAmount: 0}
		}
		return snapshotFromRefund(total, r)
	case "paid":
		if refunded && refundedAmount == 0 {
			return RevenueSnapshot{RevenueState: StateRefunded, RefundedAmount: total}
		}
		return snapshotFromRefund(total, clampRefund(refundedAmount, total))
	default:
		return RevenueSnapshot{RevenueState: StateFailed, RefundedAmount: 0}
	}
}

// PolarRevenueState maps a Polar order to a normalized RevenueSnapshot.
func PolarRevenueState(status string, amount, refundedAmount int64) RevenueSnapshot {
	amount = nonNegative(amount)
	switch status {
	case "pending":
		return RevenueSnapshot{RevenueState: StatePending, RefundedAmount: 0}
	case "refunded":
		return RevenueSnapshot{RevenueState: StateRefunded, RefundedAmount: amount}
	case "partially_refunded":
		r := clampRefund(refundedAmount, amount)
		if r <= 0 {
			return RevenueSnapshot{RevenueState: StateFailed, RefundedAmount: 0}
		}
		return snapshotFromRefund(amount, r)
	case "paid":
		return snapshotFromRefund(amount, clampRefund(refundedAmount, amount))
	default:
		return RevenueSnapshot{RevenueState: StateFailed, RefundedAmount: 0}
	}
}

// PaddleRefund represents a Paddle refund entry (full or partial minor units).
type PaddleRefund struct {
	Full   bool
	Amount int64
}

// PaddleRevenueState maps a Paddle payment and optional refund entries to a
// normalized RevenueSnapshot.
func PaddleRevenueState(isPaid bool, amount int64, refunds []PaddleRefund) RevenueSnapshot {
	if !isPaid {
		return RevenueSnapshot{RevenueState: StatePending, RefundedAmount: 0}
	}
	amount = nonNegative(amount)
	var totalRefunded int64
	for _, r := range refunds {
		if r.Full {
			return RevenueSnapshot{RevenueState: StateRefunded, RefundedAmount: amount}
		}
		if r.Amount > 0 {
			if r.Amount >= amount-totalRefunded {
				return RevenueSnapshot{RevenueState: StateRefunded, RefundedAmount: amount}
			}
			totalRefunded += r.Amount
		}
	}
	return snapshotFromRefund(amount, clampRefund(totalRefunded, amount))
}

// NetRevenueAmount returns the revenue a transaction contributes in its own
// currency's minor units (0 for pending, refunded, disputed, or failed).
func NetRevenueAmount(amount int64, state RevenueState, refundedAmount int64) int64 {
	if !state.IsCounted() {
		return 0
	}
	net := amount - clampRefund(refundedAmount, amount)
	if net < 0 {
		return 0
	}
	return net
}
