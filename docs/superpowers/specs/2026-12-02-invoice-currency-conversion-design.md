# Invoice in another currency: design

Date: 2026-12-02. Size: small change.

## Intent

Companies are configured with one currency and rate (BClouder: CAD, 50/h). Sometimes an
invoice has to go out in another currency (USD for ES-0015), converted at that day's bank
rate. Today that takes a hand-written script. `atl invoice generate` should do it, and the
PDF should carry the bank account for that currency (EUR → N26, USD → Revolut).

## Goals

- `atl invoice generate <company> --currency=USD` plus exactly one of:
  - `--fx=0.7028`: 1 unit of the company currency = 0.7028 of the invoice currency.
  - `--amount-due=4692`: the converted total the client gave. The tool derives the
    exchange rate, and the Amount Due lands exactly on that figure.
- The hourly rate, the manual `--discount` and the automatic overnight discount are all
  converted at the same rate. The PDF reads as a normal USD invoice: hours × USD rate,
  discount, amount due.
- The bank block comes from the existing `senders.<key>.bank_accounts.<CURRENCY>`, looked
  up by `Sender.BankFor`. Currency-to-bank linking already exists and is kept as is. If the
  target currency has no bank, the command fails before any number is used.
- The invoice row stores the invoice currency and amounts, plus the exchange rate used.

## Non-goals

- Changing a company's base currency or rate. BClouder stays CAD 50/h.
- Fetching exchange rates automatically. You get the bank's conversion and type it in.
- Converting an invoice that was already issued under the same number, which is what
  ES-0015-USD was. That stays a one-off.

## Approaches considered

1. `--amount-due` (target figure): picked.
2. `--fx` (rate): picked.
3. Auto-fetch ECB rate: dropped. It can differ from the bank's conversion, which is the
   figure that counts.

## Design

- **CLI** (`internal/cli/invoice.go`): add `--currency`, `--fx` and `--amount-due`. These
  rules are checked with usage exit 64:
  - `--fx` or `--amount-due` without `--currency` is an error.
  - `--currency` different from the company's needs exactly one of them.
  - `--currency` equal to the company's must not have either.
- **RPC args**: `Currency string`, `FxRate string` (decimal text, so no float drift in
  the args) and `AmountDueCents int64`.
- **Conversion** (pure helper in `internal/invoice`, unit-tested):
  - With `--fx`: unit = round(base rate × fx) cents. Discount = round(base discount × fx).
    The line total is computed by the existing `ComputeLineItem` at the converted unit.
  - With `--amount-due`:
    - Compute the base-currency invoice (line − discount).
    - fx = target / base due. Unit = round(base rate × fx).
    - Discount = line(unit) − target. This absorbs the cent rounding: for ES-0015 it is
      −0.11 USD versus the exact conversion.
    - If that would make the discount negative, raise the unit by 1 cent at a time until
      it is not.
    - The stored fx is the derived one (target / base due).
- **Advance credit**: credit is kept per currency, so a USD invoice only draws down USD
  credit. If the company has credit in its base currency, generation prints a line saying
  it was not applied.
- **Storage**: new nullable column `invoices.fx_rate TEXT`, the rate as a decimal string,
  NULL when no conversion happened. It is added with the same ALTER-TABLE migration
  pattern as `currency` in `daemon.go` and goes in `schema.sql`. Only `InsertInvoiceFull`
  changes in `queries.sql`, which must stay ASCII-only.
- **Output**: `Generated ES-0016 — …` is followed by a line of the form
  `Converted at 1 CAD = 0.702816 USD (rate 35.14 USD/h)`.
- **Docs**: `docs/billing-runbook.md` and README gain the new flags and one example.

## Left to the builder

- Flag parsing details, and how many fx decimal places are printed (6 is fine).
- Whether `invoice list` shows the fx. It is not required.
