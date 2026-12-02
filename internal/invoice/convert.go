package invoice

import (
	"fmt"
	"math"
)

// Conversion is an invoice's rate and discount re-expressed in another
// currency. The company keeps its own currency and rate; a converted invoice
// prices every figure at RateCents instead.
type Conversion struct {
	RateCents     int64   // unit rate in the target currency
	DiscountCents int64   // total discount (manual + overnight) in the target currency
	Fx            float64 // 1 base unit = Fx target units (derived by ConvertToAmountDue)
}

// ConvertByFx converts at a given exchange rate: 1 unit of the company
// currency = fx units of the target currency. The manual discount is
// converted; the overnight discount (autoTicks) is priced at the converted
// rate, so it rounds exactly like the line item does.
func ConvertByFx(billingMode string, ticks, autoTicks int64, tickSec int, baseRateCents, baseManualDiscountCents int64, fx float64) (Conversion, error) {
	if fx <= 0 || math.IsNaN(fx) || math.IsInf(fx, 0) {
		return Conversion{}, fmt.Errorf("exchange rate must be positive (got %v)", fx)
	}
	rate := int64(math.RoundToEven(float64(baseRateCents) * fx))
	if rate < 1 {
		return Conversion{}, fmt.Errorf("exchange rate %v rounds the rate to zero; check the rate", fx)
	}
	discount := int64(math.RoundToEven(float64(baseManualDiscountCents)*fx)) +
		overnightCents(billingMode, autoTicks, tickSec, rate)
	if line := ComputeLineItem(billingMode, ticks, tickSec, rate).TotalCents; discount > line {
		return Conversion{}, fmt.Errorf("converted discount %d exceeds the line total %d cents", discount, line)
	}
	return Conversion{RateCents: rate, DiscountCents: discount, Fx: fx}, nil
}

// ConvertToAmountDue converts so the amount due is exactly targetDueCents
// (a figure the client gave). The exchange rate is derived from the
// base-currency amount due; the cents the per-hour rate cannot reach are
// absorbed by the discount, which never goes negative: if rounding leaves the
// line short of the target, the rate is raised a cent at a time.
func ConvertToAmountDue(billingMode string, ticks, autoTicks int64, tickSec int, baseRateCents, baseManualDiscountCents, targetDueCents int64) (Conversion, error) {
	if targetDueCents <= 0 {
		return Conversion{}, fmt.Errorf("amount due must be positive (got %d cents)", targetDueCents)
	}
	baseDue := ComputeLineItem(billingMode, ticks, tickSec, baseRateCents).TotalCents -
		baseManualDiscountCents -
		overnightCents(billingMode, autoTicks, tickSec, baseRateCents)
	if baseDue <= 0 {
		return Conversion{}, fmt.Errorf("nothing due in the company currency (%d cents), so no exchange rate can be derived", baseDue)
	}
	fx := float64(targetDueCents) / float64(baseDue)
	rate := int64(math.RoundToEven(float64(baseRateCents) * fx))
	if rate < 1 {
		rate = 1
	}
	for {
		line := ComputeLineItem(billingMode, ticks, tickSec, rate).TotalCents
		if line >= targetDueCents {
			return Conversion{RateCents: rate, DiscountCents: line - targetDueCents, Fx: fx}, nil
		}
		rate++
	}
}

// overnightCents prices unattended overnight ticks. Zero ticks cost nothing;
// ComputeLineItem alone would bill a monthly_fixed company a full month.
func overnightCents(billingMode string, autoTicks int64, tickSec int, rateCents int64) int64 {
	if autoTicks <= 0 {
		return 0
	}
	return ComputeLineItem(billingMode, autoTicks, tickSec, rateCents).TotalCents
}
