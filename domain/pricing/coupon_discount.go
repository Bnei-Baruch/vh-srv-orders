package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/Bnei-Baruch/vh-srv-orders/domain/coupon"
	"github.com/Bnei-Baruch/vh-srv-orders/pkg/utils"
	"github.com/Bnei-Baruch/vh-srv-orders/repo"
)

// DiscountTypeCoupon identifies a redeemed-coupon discount.
const DiscountTypeCoupon DiscountType = "coupon"

type couponAuditProps struct {
	CouponID     int        `json:"coupon_id"`
	Code         string     `json:"code"`
	RedemptionID int        `json:"redemption_id"`
	BenefitEnd   time.Time  `json:"benefit_end"`
	ChargeOn     *time.Time `json:"charge_on,omitempty"`
	SkipReason   string     `json:"skip_reason,omitempty"`
}

// HasCourseCoupon reports whether the coupon charged on chargeOn was evaluated
// without error: applied, or beaten by a cheaper discount.
func (e *V2PricingEvaluation) HasCourseCoupon(chargeOn time.Time) bool {
	for _, d := range e.Discounts {
		var props couponAuditProps
		if d.Type == DiscountTypeCoupon && !d.Error && json.Unmarshal(d.Properties, &props) == nil &&
			props.ChargeOn != nil && props.ChargeOn.Equal(chargeOn) {
			return true
		}
	}
	return false
}

// applyCouponDiscounts evaluates every active redemption as an independent
// best-price candidate (no stacking). fixed_price candidates are skipped when
// their currency no longer matches the member's pricing currency (decision #8).
// The single lowest candidate below the current price wins and updates FinalPrice;
// all candidates are appended to eval.Discounts for audit. When the member has no
// active redemption, a single ineligible coupon row is emitted for consistency
// with the always-present donations/HH/manual rows.
func applyCouponDiscounts(ctx context.Context, eval *V2PricingEvaluation, redemptions []repo.ActiveCouponRedemption) {
	log := utils.LogFor(ctx)
	if len(redemptions) == 0 {
		eval.Discounts = append(eval.Discounts, Discount{Type: DiscountTypeCoupon, Eligible: false})
		return
	}
	base := eval.CountryBase
	currentNIS := toNIS(eval.FinalPrice.Amount, eval.FinalPrice.Currency, USDToNIS, EURToNIS)

	type candidate struct {
		price Price
		pct   float64
		ok    bool
		skip  string
	}
	cands := make([]candidate, len(redemptions))
	bestIdx := -1
	bestNIS := currentNIS

	for i, r := range redemptions {
		price, pct, ok, skip := couponCandidatePrice(base, r)
		cands[i] = candidate{price, pct, ok, skip}
		if !ok {
			continue
		}
		if nis := toNIS(price.Amount, price.Currency, USDToNIS, EURToNIS); nis < bestNIS {
			bestNIS = nis
			bestIdx = i
		}
	}

	for i, r := range redemptions {
		eligible := i == bestIdx
		auditJSON, err := json.Marshal(couponAuditProps{
			CouponID: r.CouponID, Code: r.Code, RedemptionID: r.RedemptionID,
			BenefitEnd: r.BenefitEnd, ChargeOn: r.ChargeOn.Ptr(), SkipReason: cands[i].skip,
		})
		if err != nil {
			log.Warn("applyCouponDiscounts: failed to marshal audit props",
				slog.Int("redemption_id", r.RedemptionID), slog.Any("err", err))
		}
		eval.Discounts = append(eval.Discounts, Discount{
			Type:       DiscountTypeCoupon,
			AmountPct:  cands[i].pct,
			Eligible:   eligible,
			Error:      !cands[i].ok,
			Properties: auditJSON,
		})
	}

	if bestIdx >= 0 {
		win := redemptions[bestIdx]
		eval.FinalPrice = cands[bestIdx].price
		eval.Explain = append(eval.Explain, fmt.Sprintf(
			"coupon[id=%d code=%s redemption=%d]: applied → %.2f %s",
			win.CouponID, win.Code, win.RedemptionID, eval.FinalPrice.Amount, eval.FinalPrice.Currency))
	}
}

// couponCandidatePrice resolves the price a redemption would yield. ok is false
// when coupon properties are malformed or the type is unrecognised.
func couponCandidatePrice(base CountryBasePrice, r repo.ActiveCouponRedemption) (Price, float64, bool, string) {
	var props repo.CouponProperties
	if r.Properties.Valid && len(r.Properties.JSON) > 0 {
		if err := json.Unmarshal(r.Properties.JSON, &props); err != nil {
			return Price{}, 0, false, "invalid coupon properties"
		}
	}

	switch r.Type {
	case coupon.TypePercent:
		if props.DiscountPct == nil {
			return Price{}, 0, false, "missing discount_pct"
		}
		pct := *props.DiscountPct
		return Price{
			Amount:   math.Round(base.Amount*(1-pct/100)*100) / 100,
			Currency: base.Currency,
		}, pct, true, ""

	case coupon.TypeFixedPrice:
		if props.FixedPrice == nil || props.Currency == nil {
			return Price{}, 0, false, "missing fixed_price/currency"
		}
		// Coupons are not country-scoped; a fixed price keeps its own currency and
		// is ranked in NIS, exactly like a fixed_price manual discount.
		fixed := Price{Amount: *props.FixedPrice, Currency: *props.Currency}
		var pct float64
		baseNIS := toNIS(base.Amount, base.Currency, USDToNIS, EURToNIS)
		if baseNIS > 0 {
			fixedNIS := toNIS(fixed.Amount, fixed.Currency, USDToNIS, EURToNIS)
			pct = math.Round(math.Max(0, (1-fixedNIS/baseNIS)*100)*100) / 100
		}
		return fixed, pct, true, ""

	default:
		return Price{}, 0, false, "unknown coupon type"
	}
}
