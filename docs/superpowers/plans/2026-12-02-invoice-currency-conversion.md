# Invoice Currency Conversion Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `atl invoice generate <company> --currency=USD --fx=RATE | --amount-due=AMOUNT` issues an invoice in a currency other than the company's, converted at the given rate, with that currency's bank block.

**Architecture:** A pure conversion helper in `internal/invoice` turns the base-currency rate and discount into target-currency figures, either from an fx rate or from a target amount due. `InvoiceGenerate` (`internal/daemon/rpc_invoice.go`) calls it when the args name a different currency. It then builds the doc, looks up credit and the bank in the target currency, and stores the fx rate in a new `invoices.fx_rate` column. The CLI adds three flags and validates them.

**Tech Stack:** Go, stdlib `flag`, sqlc (`make sqlc`), modernc SQLite.

**Spec:** `docs/superpowers/specs/2026-12-02-invoice-currency-conversion-design.md`

## Global Constraints

- Company base currency and rate never change. BClouder stays CAD 5000 cents/h.
- `fx` means: 1 unit of the company currency = `fx` units of the invoice currency.
- All money is in integer cents. Rounding uses `math.RoundToEven`, matching `ComputeLineItem`.
- `queries.sql` stays ASCII-only, and `internal/store/*.go` is changed only through `make sqlc`.
- The working tree already holds uncommitted status-cache changes, including in `queries.sql`. Don't revert or rewrite them, and don't commit at all unless Rian asks.
- No vendor attribution anywhere.
- Flags must come before the company name, as in the hand-rolled `flag` CLI. Update `printUsage` and the generate usage line too.

## Review Focus

- **Lowercase currency** (`--currency=usd`): normalise it to uppercase before comparing or doing the bank lookup. Test in Task 4.
- **Comma decimal or garbage in `--fx`** (`0,7028`, `abc`, `0`, `-1`): usage error, exit 64, nothing sent to the daemon. Test in Task 4.
- **Target currency with no bank block** (e.g. `--currency=GBP`): the RPC errors out, and the sender's next number is NOT consumed (non-dry-run). Test in Task 3.
- **Amount due that can't be reached exactly by rate alone**: the discount absorbs the cents and is never negative; the loop raises the unit. Test in Task 1.
- **Base due of zero** (the discount covers the whole line) with `--amount-due`: clear error, not a divide-by-zero. Test in Task 1.

---

### Task 1: Conversion helper

**Files:**
- Create: `internal/invoice/convert.go`
- Test: `internal/invoice/convert_test.go`

**Interfaces:**
- Produces:
  ```go
  type Conversion struct {
      RateCents     int64   // unit rate in the target currency
      DiscountCents int64   // total discount (manual + overnight) in the target currency
      Fx            float64 // 1 base unit = Fx target units (derived when converting to an amount due)
  }
  func ConvertByFx(billingMode string, ticks, autoTicks int64, tickSec int, baseRateCents, baseManualDiscountCents int64, fx float64) (Conversion, error)
  func ConvertToAmountDue(billingMode string, ticks, autoTicks int64, tickSec int, baseRateCents, baseManualDiscountCents, targetDueCents int64) (Conversion, error)
  ```

Rules:
- **`ConvertByFx`:**
  - `RateCents = RoundToEven(base × fx)`.
  - `DiscountCents = RoundToEven(manual × fx) + ComputeLineItem(mode, autoTicks, tickSec, RateCents).TotalCents`. The overnight discount is priced at the converted rate, so it matches the line rounding.
  - Error when `fx <= 0`, or when the discount exceeds the line.
- **`ConvertToAmountDue`:**
  - `baseDue = line(base) − manual − auto(base)`. Error if `baseDue <= 0` or `target <= 0`.
  - `fx = target / baseDue`, then `unit = RoundToEven(base × fx)`.
  - `discount = line(unit) − target`. While `discount < 0`, do `unit++` and recompute.
  - Return the derived `fx`.

- [ ] **Step 1: Write the failing tests**

```go
func TestConvertToAmountDue_ES0015(t *testing.T) { // the real ES-0015 → USD case
    c, err := ConvertToAmountDue("hourly", 118346, 0, 5, 5000, 154250, 469200)
    // err nil; c.RateCents == 3514; c.DiscountCents == 108396;
    // ComputeLineItem("hourly",118346,5,3514).TotalCents - c.DiscountCents == 469200
    // math.Abs(c.Fx - 469200.0/667600.0) < 1e-12
}
func TestConvertByFx_ES0015(t *testing.T) {
    c, _ := ConvertByFx("hourly", 118346, 0, 5, 5000, 154250, 0.7028)
    // c.RateCents == 3514; c.DiscountCents == 108407; c.Fx == 0.7028
}
func TestConvertByFx_PricesOvernightAtConvertedRate(t *testing.T) {
    c, _ := ConvertByFx("hourly", 7200, 720, 5, 5000, 0, 0.5) // 10h line, 1h overnight
    // c.RateCents == 2500; c.DiscountCents == 2500
}
func TestConvertToAmountDue_NeverNegativeDiscount(t *testing.T) {
    // 3h (2160 ticks) at 1000, target 2101 → fx .700333, unit 700,
    // line 2100 < 2101 → unit 701, line 2103, discount 2.
    c, _ := ConvertToAmountDue("hourly", 2160, 0, 5, 1000, 0, 2101)
    // c.RateCents == 701; c.DiscountCents == 2
}
func TestConvertToAmountDue_ZeroBaseDue(t *testing.T) {
    _, err := ConvertToAmountDue("hourly", 720, 0, 5, 1000, 1000, 500) // discount == line
    // err != nil, message mentions "nothing due"
}
func TestConvertByFx_RejectsNonPositiveFx(t *testing.T) // fx 0 and -1 → error
func TestConvertToAmountDue_MonthlyFixed(t *testing.T) {
    c, _ := ConvertToAmountDue("monthly_fixed", 0, 0, 5, 300000, 0, 210000)
    // c.RateCents == 210000; c.DiscountCents == 0
}
```

- [ ] **Step 2: Run and see them fail.** `go test ./internal/invoice/ -run 'TestConvert' -v` fails with undefined `ConvertToAmountDue`/`ConvertByFx`.
- [ ] **Step 3: Implement `convert.go`** per the rules above, reusing `ComputeLineItem`.
- [ ] **Step 4: Run and see them pass.** `go test ./internal/invoice/ -count=1` passes.

### Task 2: `invoices.fx_rate` column

**Files:**
- Modify: `schema.sql` (`invoices` table: add `fx_rate TEXT` after `discount_cents`)
- Modify: `internal/daemon/daemon.go:92-96` (append `"ALTER TABLE invoices ADD COLUMN fx_rate TEXT"` to `invoiceCreditMigrations`)
- Modify: `queries.sql:320-326` (`InsertInvoiceFull` adds `fx_rate` as the 13th column/placeholder)
- Regenerate: `internal/store/*` via `make sqlc`
- Test: `internal/daemon/migrate_invoice_credit_test.go`

**Interfaces:**
- Produces: `store.InsertInvoiceFullParams.FxRate sql.NullString`. The model `store.Invoice` gets `FxRate sql.NullString`.

- [ ] **Step 1: Write the failing test.** Add `TestMigrate_AddsInvoiceFxRate` next to the existing migration tests and follow their setup. Start from an old-shape `invoices` table without `fx_rate`, run the migrations twice (idempotent), then check that `SELECT fx_rate FROM invoices` works and returns NULL for an existing row.
- [ ] **Step 2: Run and see it fail.** `go test ./internal/daemon/ -run TestMigrate_AddsInvoiceFxRate -v` fails with "no such column: fx_rate".
- [ ] **Step 3: Edit `schema.sql`, the migration list and `queries.sql`, then run `make sqlc`.** Check that `git diff internal/store/` shows only `FxRate` additions besides the pre-existing status-cache hunks.
- [ ] **Step 4: Fix the existing callers of `InsertInvoiceFull`** in `rpc_invoice.go` (generate and advance). Leave `FxRate` zero-valued for now.
- [ ] **Step 5: Run the tests.** `go build ./... && go test ./internal/daemon/ -count=1` passes.

### Task 3: Daemon wiring

**Files:**
- Modify: `internal/rpcapi/api.go` (`InvoiceGenerateArgs`, `InvoiceGenerateReply`)
- Modify: `internal/daemon/rpc_invoice.go` (`InvoiceGenerate`, around lines 200-430)
- Test: `internal/daemon/rpc_invoice_test.go`

**Interfaces:**
- Consumes: `invoice.ConvertByFx` and `invoice.ConvertToAmountDue` from Task 1, and `InsertInvoiceFullParams.FxRate` from Task 2.
- Produces:
  - `InvoiceGenerateArgs` gets:
    - `Currency string`: "" means the company currency.
    - `FxRate string`: decimal text; "" means none.
    - `AmountDueCents int64`: 0 means none.
  - `InvoiceGenerateReply` gets:
    - `FxRate string`: "" when not converted.
    - `RateCents int64`: the unit rate printed on the invoice.
    - `BaseCurrency string`.
    - `BaseCreditRemainingCents int64`: credit left in the company currency that a converted invoice did not touch.

Behaviour, when `args.Currency` is non-empty and differs from `co.Currency`. The CLI guarantees exactly one of fx/amount-due, but the RPC still rejects anything else.
- Compute `ticks`, `autoTicks` and the manual discount as today, in the base currency.
- Then call the matching Convert function and use its `RateCents` and `DiscountCents` everywhere `co.RateCents`, `discountCents` and `co.Currency` were used: the line total, `BuildDoc`, and the credit queries (pass the target currency as `Currency`).
- Store `Currency` = target and `FxRate` = `strconv.FormatFloat(conv.Fx, 'f', -1, 64)`.
- Also read `CompanyCreditBalance` in the base currency and return it in `BaseCreditRemainingCents`.
- Check `sender.BankFor(target)` right after `loadValidSender`, before `SeedSenderState`/number allocation, using the error text BuildDoc already uses.
- When there's no conversion, behaviour and storage are unchanged (`FxRate` NULL).

- [ ] **Step 1: Write the failing tests.** Reuse the hourly fixtures and helpers of `TestRPC_InvoiceGenerate_HourlyToAnchorsNextPeriod`/`AutoOvernightDiscount`, and give the test sender a `USD` bank block.
  - `TestRPC_InvoiceGenerate_ConvertsByFx`: CAD 5000/h, 10 h of ticks, `--no-auto-discount`, `Currency:"USD", FxRate:"0.7"`.
    - The reply has `Currency=="USD"`, `RateCents==3500` and `TotalCents==35000`.
    - The stored row has `currency='USD'`, `fx_rate='0.7'` and `total_cents=35000`.
  - `TestRPC_InvoiceGenerate_ConvertsToAmountDue`: same setup with `AmountDueCents: 35123`.
    - `TotalCents==35123`, and the stored `discount_cents` equals the line minus 35123.
  - `TestRPC_InvoiceGenerate_ConversionNeedsBankBeforeNumber`: `Currency:"GBP", FxRate:"0.6"`, no GBP bank.
    - It returns an error naming "GBP".
    - `sender_state.next_invoice_number` is unchanged, and no invoices row exists.
  - `TestRPC_InvoiceGenerate_ConvertedLeavesBaseCreditAlone`: a CAD advance exists, then generate in USD.
    - `CreditAppliedCents==0`, and `BaseCreditRemainingCents` equals the advance.
  - `TestRPC_InvoiceGenerate_SameCurrencyUnchanged`: `Currency:"CAD"` with no fx stores NULL `fx_rate` and the same totals as without the field.
- [ ] **Step 2: Run and see them fail.** `go test ./internal/daemon/ -run 'TestRPC_InvoiceGenerate_(Convert|SameCurrency)' -v` fails to compile on the new fields.
- [ ] **Step 3: Implement** the arg/reply fields and the `InvoiceGenerate` changes above. Factor the "resolve rate and discount" step into one small local function so the no-conversion path reads the same as before.
- [ ] **Step 4: Run the tests.** `go test ./internal/daemon/ -count=1` passes, including all existing invoice tests.

### Task 4: CLI flags, output, docs

**Files:**
- Modify: `internal/cli/invoice.go` (`invoiceGenerate`, around lines 182-257, plus the usage string; `printUsage` if it lists generate flags)
- Create test: `internal/cli/invoice_currency_test.go`
- Modify: `README.md` (invoice generate section), `docs/billing-runbook.md` (Step 1 area)

**Interfaces:**
- Consumes: the Task 3 arg/reply fields.
- Produces: `func parseCurrencyFlags(currency, fx, amountDue string) (cur string, fxRate string, amountDueCents int64, err error)`, which is pure. `cur` is uppercased. `fxRate` is the trimmed text after `strconv.ParseFloat` confirms it is > 0. `amountDueCents` comes via `parseMoneyCents` and must be > 0.

Validation, all of which exit 64 with `invalid --fx:` and similar prefixes:
- fx or amount-due without currency is an error, and so is both at once.
- currency that isn't 3 letters is an error.
- The "same as company currency" case is checked in the daemon, since the CLI doesn't know the company currency. Add `TestRPC_InvoiceGenerate_SameCurrencyRejectsFx` to Task 3's tests if it isn't there: `Currency:"CAD", FxRate:"0.7"` errors.

- [ ] **Step 1: Write the failing tests.** Table test `TestParseCurrencyFlags`:
  - `("usd","0.7028","")` gives `("USD","0.7028",0,nil)`.
  - `("USD","","4692")` gives `("USD","",469200,nil)`.
  - `("","0.7","")` errors.
  - `("USD","0.7","4692")` errors.
  - `("USD","0,7028","")` errors.
  - `("USD","0","")` errors, and `("USD","-1","")` errors.
  - `("USD","abc","")` errors.
  - `("US","0.7","")` errors.
  - `("USD","","")` gives `("USD","",0,nil)`; the daemon decides whether that's allowed.
  - `("","","")` gives `("","",0,nil)`.
- [ ] **Step 2: Run and see it fail.** `go test ./internal/cli/ -run TestParseCurrencyFlags -v` fails with undefined `parseCurrencyFlags`.
- [ ] **Step 3: Implement the flags and the parser.**
  - Add `--currency`, `--fx` and `--amount-due`, and pass the results into `InvoiceGenerateArgs`.
  - After "Generated …", when `reply.FxRate != ""`, print `Converted at 1 <BaseCurrency> = <fx with 6 decimals> <Currency> (rate <FormatMoney(RateCents)>/h)`. For monthly_fixed, print without the `/h`.
  - When `BaseCreditRemainingCents > 0`, print `<FormatMoney> advance credit not applied (it is in <BaseCurrency>)`.
  - Change the `--discount` help text to "Flat discount in the company's currency (converted with --currency)".
- [ ] **Step 4: Update the docs.** README gets the flags plus one example for each mode. The runbook gets a short "Invoice in another currency" note: the bank block comes from `bank_accounts.<CUR>`, use `--amount-due` when the client gives the converted figure, `--fx` for a bank rate.
- [ ] **Step 5: Verify everything.** `go vet ./... && make test` passes.

### Task 5: End-to-end check on real data

- [ ] **Step 1: Build.** `make build` gives a signed binary (`codesign -dv ./antitimely` shows `Identifier=com.rian.antitimely`).
- [ ] **Step 2: Restart the daemon so it serves the new RPC fields.** `make rebuild`, then `pgrep -f "antitimely daemon"`. The rebuild also ships the uncommitted status-cache changes already in the tree. Tell Rian this before running it.
- [ ] **Step 3: Reproduce ES-0015-USD as a dry run.**
  ```
  ./antitimely invoice generate --from=2026-11-16T... --to=<ES-0015 cutoff local> --issue-date=2026-12-01 --currency=USD --amount-due=4692 --dry-run BClouder
  ```
  Take the exact `--from`/`--to` local times from epochs 1794823602 and 1796117255. Expected output: amount due 4,692.00 USD, rate 35.14 USD/h, the Revolut USD bank block in the PDF, and no DB row (`atl invoice list BClouder` unchanged). If the tracked ticks moved since 1 Dec, quantities may differ slightly; note it, it isn't a failure.
- [ ] **Step 4: Run the same with `--currency=GBP --fx=0.6 --dry-run`.** Expected: the error about no bank for "GBP".
