package cli

import (
	"testing"

	"github.com/rian/antitimely/internal/rpcapi"
)

func TestParseCurrencyFlags(t *testing.T) {
	for _, c := range []struct {
		currency, fx, amount string
		wantCur, wantFx      string
		wantCents            int64
		wantErr              bool
	}{
		{"usd", "0.7028", "", "USD", "0.7028", 0, false},
		{"USD", "", "4692", "USD", "", 469200, false},
		{"USD", "", "", "USD", "", 0, false}, // the daemon decides if a rate is needed
		{"", "", "", "", "", 0, false},
		{"", "0.7", "", "", "", 0, true},
		{"", "", "4692", "", "", 0, true},
		{"USD", "0.7", "4692", "", "", 0, true},
		{"USD", "0,7028", "", "", "", 0, true},
		{"USD", "0", "", "", "", 0, true},
		{"USD", "-1", "", "", "", 0, true},
		{"USD", "abc", "", "", "", 0, true},
		{"USD", "", "0", "", "", 0, true},
		{"US", "0.7", "", "", "", 0, true},
	} {
		cur, fx, cents, err := parseCurrencyFlags(c.currency, c.fx, c.amount)
		if (err != nil) != c.wantErr {
			t.Errorf("(%q,%q,%q): err = %v, wantErr %v", c.currency, c.fx, c.amount, err, c.wantErr)
			continue
		}
		if !c.wantErr && (cur != c.wantCur || fx != c.wantFx || cents != c.wantCents) {
			t.Errorf("(%q,%q,%q) = (%q,%q,%d), want (%q,%q,%d)", c.currency, c.fx, c.amount, cur, fx, cents, c.wantCur, c.wantFx, c.wantCents)
		}
	}
}

func TestConversionLine(t *testing.T) {
	if got := conversionLine(rpcapi.InvoiceGenerateReply{Currency: "CAD"}); got != "" {
		t.Errorf("unconverted: %q, want empty", got)
	}
	got := conversionLine(rpcapi.InvoiceGenerateReply{
		Currency: "USD", BaseCurrency: "CAD", FxRate: "0.7028160575194727", RateCents: 3514,
		BillingMode: "hourly", BaseCreditRemainingCents: 12000,
	})
	want := "Converted at 1 CAD = 0.702816 USD (rate 35.14 USD/h)\n120.00 CAD advance credit not applied (it is in CAD)"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}
