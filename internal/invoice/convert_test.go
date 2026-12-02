package invoice

import (
	"math"
	"strings"
	"testing"
)

// ES-0015 (BClouder, CAD 50/h, 164.37 h, CAD 1,542.50 discount, due CAD 6,676.00)
// reissued in USD for the 4,692.00 the client asked for.
func TestConvertToAmountDue_ES0015(t *testing.T) {
	c, err := ConvertToAmountDue("hourly", 118346, 0, 5, 5000, 154250, 469200)
	if err != nil {
		t.Fatal(err)
	}
	if c.RateCents != 3514 || c.DiscountCents != 108396 {
		t.Fatalf("rate %d discount %d, want 3514 / 108396", c.RateCents, c.DiscountCents)
	}
	if due := ComputeLineItem("hourly", 118346, 5, c.RateCents).TotalCents - c.DiscountCents; due != 469200 {
		t.Fatalf("amount due %d, want 469200", due)
	}
	if math.Abs(c.Fx-469200.0/667600.0) > 1e-12 {
		t.Fatalf("fx %v", c.Fx)
	}
}

func TestConvertByFx_ES0015(t *testing.T) {
	c, err := ConvertByFx("hourly", 118346, 0, 5, 5000, 154250, 0.7028)
	if err != nil {
		t.Fatal(err)
	}
	if c.RateCents != 3514 || c.DiscountCents != 108407 || c.Fx != 0.7028 {
		t.Fatalf("got %+v", c)
	}
}

func TestConvertByFx_PricesOvernightAtConvertedRate(t *testing.T) {
	c, err := ConvertByFx("hourly", 7200, 720, 5, 5000, 0, 0.5) // 10 h line, 1 h overnight
	if err != nil {
		t.Fatal(err)
	}
	if c.RateCents != 2500 || c.DiscountCents != 2500 {
		t.Fatalf("got %+v", c)
	}
}

func TestConvertToAmountDue_NeverNegativeDiscount(t *testing.T) {
	// 3 h at 1000: fx = 2101/3000 gives unit 700 and line 2100 < 2101,
	// so the unit rises to 701 (line 2103) and the discount absorbs 2.
	c, err := ConvertToAmountDue("hourly", 2160, 0, 5, 1000, 0, 2101)
	if err != nil {
		t.Fatal(err)
	}
	if c.RateCents != 701 || c.DiscountCents != 2 {
		t.Fatalf("got %+v", c)
	}
}

func TestConvertToAmountDue_ZeroBaseDue(t *testing.T) {
	_, err := ConvertToAmountDue("hourly", 720, 0, 5, 1000, 1000, 500) // discount == line
	if err == nil || !strings.Contains(err.Error(), "nothing due") {
		t.Fatalf("err = %v", err)
	}
}

func TestConvertToAmountDue_RejectsNonPositiveTarget(t *testing.T) {
	if _, err := ConvertToAmountDue("hourly", 720, 0, 5, 1000, 0, 0); err == nil {
		t.Fatal("want error for zero target")
	}
}

func TestConvertByFx_RejectsNonPositiveFx(t *testing.T) {
	for _, fx := range []float64{0, -1} {
		if _, err := ConvertByFx("hourly", 720, 0, 5, 1000, 0, fx); err == nil {
			t.Fatalf("fx %v: want error", fx)
		}
	}
}

func TestConvertToAmountDue_MonthlyFixed(t *testing.T) {
	c, err := ConvertToAmountDue("monthly_fixed", 0, 0, 5, 300000, 0, 210000)
	if err != nil {
		t.Fatal(err)
	}
	if c.RateCents != 210000 || c.DiscountCents != 0 {
		t.Fatalf("got %+v", c)
	}
}

// A typo'd tiny rate must not produce a 0.00/h invoice that burns a number.
func TestConvertByFx_RejectsRateRoundingToZero(t *testing.T) {
	_, err := ConvertByFx("hourly", 720, 0, 5, 5000, 0, 0.00001) // 5000 × 0.00001 = 0.05 cent
	if err == nil || !strings.Contains(err.Error(), "rate to zero") {
		t.Fatalf("err = %v, want a rate-to-zero error", err)
	}
}
