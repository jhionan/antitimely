package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rian/antitimely/internal/domain"
	"github.com/rian/antitimely/internal/invoice"
	"github.com/rian/antitimely/internal/rpcapi"
	"github.com/rian/antitimely/internal/store"
)

// configPath returns the senders/invoice config path. Honors ANTITIMELY_CONFIG
// for tests; otherwise defaults to ~/.antitimely/config.yaml.
func configPath() (string, error) {
	if p := os.Getenv("ANTITIMELY_CONFIG"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".antitimely", "config.yaml"), nil
}

// loadValidSender loads the senders/invoice config, validates it, and
// resolves senderKey to its Sender entry. Shared by every RPC handler that
// issues an invoice (InvoiceGenerate, InvoiceAdvance): each needs the same
// config-load-validate-lookup sequence and must fail the same way when the
// config is missing/invalid or the sender key isn't registered.
func loadValidSender(senderKey string) (*invoice.SendersConfig, invoice.Sender, error) {
	cfgPath, err := configPath()
	if err != nil {
		return nil, invoice.Sender{}, err
	}
	cfg, err := invoice.LoadSendersConfig(cfgPath)
	if err != nil {
		return nil, invoice.Sender{}, err
	}
	if issues := cfg.Validate(); len(issues) > 0 {
		return nil, invoice.Sender{}, fmt.Errorf("invalid senders config: %v", issues)
	}
	sender, ok := cfg.Senders[senderKey]
	if !ok {
		return nil, invoice.Sender{}, fmt.Errorf("sender %q not in config (run `atl invoice show-senders`)", senderKey)
	}
	return cfg, sender, nil
}

// allocateInvoiceNumber returns the invoice number to stamp on this
// document. On a real run it durably allocates+increments the sender's
// counter inside the caller's transaction. On a dry run it only *peeks* at
// the counter (no mutation) so a preview never consumes a real number;
// sender_state may not have a row yet (never-invoiced sender), in which
// case it falls back to the config's configured next number.
func allocateInvoiceNumber(ctx context.Context, tx *sql.Tx, qtx *store.Queries, dryRun bool, senderKey string, configuredNext int64) (int64, error) {
	if !dryRun {
		return qtx.AllocateNextInvoiceNumber(ctx, senderKey)
	}
	row := tx.QueryRowContext(ctx, "SELECT next_invoice_number FROM sender_state WHERE sender_key = ?", senderKey)
	var allocated int64
	if err := row.Scan(&allocated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return configuredNext, nil
		}
		return 0, err
	}
	return allocated, nil
}

// resolvePDFPath returns the path a rendered invoice PDF should be written
// to. On a dry run it's a throwaway temp file (never surfaced to the
// client's directory). On a real run it's <senderDir>/<number>[-<CUR>].pdf (see
// invoiceFileName), where
// senderDir is the sender's own output_dir if set, else the global
// output_dir with a <senderKey>/ subfolder — creating that directory as
// needed.
func resolvePDFPath(cfg *invoice.SendersConfig, sender invoice.Sender, senderKey, number, currency string, dryRun bool) (string, error) {
	if dryRun {
		f, err := os.CreateTemp("", "atl-dryrun-*.pdf")
		if err != nil {
			return "", err
		}
		f.Close()
		return f.Name(), nil
	}
	var senderDir string
	if sender.OutputDir != "" {
		d, err := expandHome(sender.OutputDir)
		if err != nil {
			return "", err
		}
		senderDir = d
	} else {
		outDir, err := expandHome(cfg.Invoice.OutputDir)
		if err != nil {
			return "", err
		}
		senderDir = filepath.Join(outDir, senderKey)
	}
	if err := os.MkdirAll(senderDir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(senderDir, invoiceFileName(number, currency)), nil
}

// invoiceFileName is the PDF's file name: the invoice number, plus the
// currency when it is not EUR (ES-0016-USD.pdf), so a non-euro invoice is
// recognisable in the invoices folder.
func invoiceFileName(number, currency string) string {
	if currency == "" || currency == "EUR" {
		return number + ".pdf"
	}
	return number + "-" + currency + ".pdf"
}

// renderInvoicePDF renders doc and returns the path it was actually written
// to. On a real run that is a hidden, dot-prefixed temp file beside pdfPath
// (same directory => same filesystem, so the later os.Rename in
// finalizeInvoicePDF is atomic) — never pdfPath itself. A numbered PDF must
// not exist at its final, client-facing path until the invoice row that
// describes it has committed: otherwise a daemon crash or handler-deadline
// abort between render and commit leaves a complete, numbered PDF on disk
// with no corresponding row, and a client-facing filename that looks final
// while nothing durable backs it. On a dry run pdfPath is already a
// throwaway os.CreateTemp file (see resolvePDFPath) with no client-facing
// counterpart, so it renders straight to it.
func renderInvoicePDF(doc invoice.InvoiceDoc, pdfPath string, dryRun bool) (renderedAt string, err error) {
	if dryRun {
		if err := invoice.RenderPDF(doc, pdfPath); err != nil {
			_ = os.Remove(pdfPath)
			return "", err
		}
		return pdfPath, nil
	}
	tmpPath := filepath.Join(filepath.Dir(pdfPath), "."+filepath.Base(pdfPath)+".tmp")
	if err := invoice.RenderPDF(doc, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}

// finalizeInvoicePDF moves a rendered PDF into its final, client-facing path
// after the transaction that inserted its row has committed. Must only be
// called post-commit: the row is the source of truth, and this is what
// lands the file to match it. If the rename itself fails, the invoice row
// already exists (the caller should NOT retry the whole operation, which
// would allocate and consume credit against a second number) — the error
// names both paths so the file can be moved into place by hand.
func finalizeInvoicePDF(renderedAt, pdfPath, number string) error {
	if renderedAt == pdfPath {
		return nil // dry run: rendered straight to its (temp) destination
	}
	if err := os.Rename(renderedAt, pdfPath); err != nil {
		return fmt.Errorf(
			"invoice %s committed but its PDF could not be moved from %s into place at %s: %w "+
				"(the invoice row already exists — move the file by hand rather than retrying)",
			number, renderedAt, pdfPath, err)
	}
	return nil
}

// oldestUnexhaustedAdvance returns the invoice number of the advance a new
// drawdown is actually drawing from, i.e. the oldest advance that still has
// credit left (FIFO) — that is the number printed on the client's PDF.
//
// rows come from CompanyCreditRows, newest first, and hold both sides of the
// ledger: advances (credits) and invoices that drew credit down (debits).
// Credit is consumed in issue order, so walking the advances oldest-first and
// accumulating their totals, the first one whose running total exceeds
// everything already drawn down is the one still being spent. Naming the
// oldest advance unconditionally instead would keep citing an advance the
// client's bookkeeper can see was fully consumed.
//
// Returns "" when the ledger is exhausted (or holds no numbered advance);
// the caller also blanks the reference when nothing is applied.
func oldestUnexhaustedAdvance(rows []store.CompanyCreditRowsRow) string {
	var drawnDown int64
	for _, r := range rows {
		drawnDown += r.CreditAppliedCents
	}
	var advanced int64
	for i := len(rows) - 1; i >= 0; i-- { // oldest first
		r := rows[i]
		if r.Kind != "advance" {
			continue
		}
		advanced += r.TotalCents.Int64 // legacy NULL total counts as 0
		if advanced > drawnDown && r.Number.Valid {
			return r.Number.String
		}
	}
	return ""
}

// InvoiceGenerate implements the full generation flow per the design spec.
func (s *AntitimelyService) InvoiceGenerate(args rpcapi.InvoiceGenerateArgs, reply *rpcapi.InvoiceGenerateReply) error {
	ctx, cancel := handlerCtx()
	// A closure: ctx and cancel are replaced below, and the final context's
	// cancel is the one that must run.
	defer func() { cancel() }()

	co, err := s.Q.GetCompanyForInvoice(ctx, args.CompanyName)
	if err != nil {
		return fmt.Errorf("company %q not found: %w", args.CompanyName, err)
	}
	if co.BillingMode == "none" {
		return fmt.Errorf("company %q is not billable (billing_mode='none')", co.Name)
	}
	if !co.BilledFrom.Valid || co.BilledFrom.String == "" {
		return fmt.Errorf("company %q has no billed_from sender", co.Name)
	}

	senderKey := co.BilledFrom.String
	cfg, sender, err := loadValidSender(senderKey)
	if err != nil {
		return err
	}
	cur, err := resolveInvoiceCurrency(co.Currency.String, args)
	if err != nil {
		return err
	}
	// Checked before a number is allocated: a missing bank block would
	// otherwise only surface in BuildDoc, after the number cursor moved.
	if _, ok := sender.BankFor(cur.target); !ok {
		return fmt.Errorf("sender has no bank account for currency %q (and no also_accepts fallback)", cur.target)
	}

	loc := s.billingLoc()
	var now time.Time
	if args.IssueDateUnix > 0 {
		now = time.Unix(args.IssueDateUnix, 0).In(loc)
	} else {
		now = time.Now().In(loc)
	}
	lastSent, err := s.Q.LastInvoiceSentForCompany(ctx, co.ID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		lastSent = 0
	case err != nil:
		return err
	}
	from, to := invoice.DefaultPeriod(co.BillingMode, now, lastSent)
	if args.FromUnix > 0 {
		from = time.Unix(args.FromUnix, 0).In(loc)
	}
	if args.ToUnix > 0 {
		to = time.Unix(args.ToUnix, 0).In(loc)
	}
	if from.IsZero() && co.BillingMode == "hourly" {
		from = time.Unix(co.CreatedAt, 0).In(loc)
	}
	// The anchor (sent_at) is where the next hourly period starts. With an
	// explicit --to it must be that cutoff: anchoring at the generation
	// instant would drop any work logged between the two from both invoices.
	anchor := now.Unix()
	if co.BillingMode == "hourly" && args.ToUnix > 0 {
		anchor = to.Unix()
	}

	var ticks int64
	var billed companyTime
	if co.BillingMode == "hourly" {
		// Everything that can wait on the network happens before any invoice
		// state is touched, so a refusal leaves no row, no PDF and no consumed
		// number. The wait for the other devices can outlast the handler
		// deadline: it gets its own budget, and the handler context is
		// re-created afterwards for the writes.
		cancel()
		gctx, gcancel := context.WithTimeout(context.Background(), gatherBudget)
		billed, err = s.gatherCompanyTime(gctx, co.ID, co.Name, from.Unix(), to.Unix(), args.AllowStaleDevice)
		gcancel()
		if err != nil {
			return err
		}
		ctx, cancel = handlerCtx()

		ticks = int64(len(billed.Ticks))
		if ticks == 0 && !args.AllowEmpty {
			return fmt.Errorf("no time tracked for %q in %s..%s; pass --allow-empty to override",
				co.Name, from.Format("2006-01-02"), to.Format("2006-01-02"))
		}
	}

	// Unattended overnight time is listed but not charged: it joins the
	// discount, priced with the line item's own rounding.
	var autoTicks, autoCents int64
	if co.BillingMode == "hourly" && !args.NoAutoDiscount && ticks > 0 {
		autoTicks, err = s.unattendedOvernightTicks(ctx, co.ID, from.Unix(), to.Unix(), billed.Ticks, billed.RemoteInputs)
		if err != nil {
			return fmt.Errorf("overnight discount: %w", err)
		}
		autoCents = invoice.ComputeLineItem(co.BillingMode, autoTicks, s.TickIntervalSeconds, co.RateCents.Int64).TotalCents
	}
	discountCents := args.DiscountCents + autoCents
	rateCents := co.RateCents.Int64
	if cur.converted {
		conv, err := cur.convert(co.BillingMode, ticks, autoTicks, s.TickIntervalSeconds, rateCents, args.DiscountCents)
		if err != nil {
			return err
		}
		rateCents, discountCents = conv.RateCents, conv.DiscountCents
		if autoTicks > 0 {
			autoCents = invoice.ComputeLineItem(co.BillingMode, autoTicks, s.TickIntervalSeconds, rateCents).TotalCents
		}
		reply.FxRate = strconv.FormatFloat(conv.Fx, 'f', -1, 64)
	}
	invoiceCurrency := sql.NullString{String: cur.target, Valid: true}

	if !args.DryRun {
		if err := s.Q.SeedSenderState(ctx, store.SeedSenderStateParams{
			SenderKey:         senderKey,
			NextInvoiceNumber: sender.Invoice.NextNumber,
		}); err != nil {
			return err
		}
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	qtx := s.Q.WithTx(tx)

	// The period was resolved from lastSent before the gather, which can wait
	// a minute for other devices, and net/rpc keeps running a handler after
	// its client disconnects. A re-run in that window would read the same
	// anchor and invoice the same period twice, so check it again on the
	// transaction's own connection. An explicit --from and --to do not use
	// the anchor.
	if co.BillingMode == "hourly" && !(args.FromUnix > 0 && args.ToUnix > 0) {
		cur, err := qtx.LastInvoiceSentForCompany(ctx, co.ID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			cur = 0
		case err != nil:
			return err
		}
		if cur != lastSent {
			return fmt.Errorf("billing anchor moved while syncing (another invoice was issued for %q); run generate again", co.Name)
		}
	}

	// Read the credit balance and ledger INSIDE the transaction, on qtx.
	//
	// It must not be read before BeginTx: the drawdown is a
	// read-modify-write (observe the balance, then insert a row that
	// consumes it), and reading outside the transaction lets two concurrent
	// generates for the same company both see the full credit and both
	// spend it. The resulting negative balance is clamped to 0 by
	// ApplyCredit, so a double-spend would silently self-heal rather than
	// surface. Reading on qtx serialises the observation with the insert.
	//
	// The distinction that matters here: the DB is SetMaxOpenConns(1), so
	// issuing this through s.Q while the transaction holds that single
	// connection WOULD deadlock until the handler's deadline. qtx runs on
	// the transaction's own connection and does not. Do not "simplify"
	// these back to s.Q.
	//
	// The balance is read even under --no-credit: it is reported to the
	// caller either way (only the drawdown itself is suppressed).
	creditRemaining, err := qtx.CompanyCreditBalance(ctx, store.CompanyCreditBalanceParams{
		CompanyID: co.ID,
		Currency:  invoiceCurrency,
	})
	if err != nil {
		return fmt.Errorf("read credit balance: %w", err)
	}
	if cur.converted {
		// Credit is kept per currency: a converted invoice cannot draw down
		// the company-currency balance, so report it instead.
		reply.BaseCreditRemainingCents, err = qtx.CompanyCreditBalance(ctx, store.CompanyCreditBalanceParams{
			CompanyID: co.ID,
			Currency:  co.Currency,
		})
		if err != nil {
			return fmt.Errorf("read credit balance: %w", err)
		}
	}
	creditRows, err := qtx.CompanyCreditRows(ctx, store.CompanyCreditRowsParams{
		CompanyID: co.ID,
		Currency:  invoiceCurrency,
	})
	if err != nil {
		return fmt.Errorf("read credit rows: %w", err)
	}
	creditRef := oldestUnexhaustedAdvance(creditRows)

	allocatedNumber, err := allocateInvoiceNumber(ctx, tx, qtx, args.DryRun, senderKey, sender.Invoice.NextNumber)
	if err != nil {
		return fmt.Errorf("allocate invoice number: %w", err)
	}

	number := invoice.FormatInvoiceNumber(sender.Invoice.NumberPrefix, sender.Invoice.NumberPad, allocatedNumber)

	lineTotal := invoice.ComputeLineItem(co.BillingMode, ticks, s.TickIntervalSeconds, rateCents).TotalCents
	var applied int64
	if !args.NoCredit {
		applied = invoice.ApplyCredit(creditRemaining, lineTotal, discountCents)
	}
	if applied == 0 {
		creditRef = ""
	}

	doc, err := invoice.BuildDoc(invoice.BuildDocInput{
		Now:        now,
		ClientName: co.Name,
		Client:     cfg.Clients[co.Name], // zero value if no clients entry

		BillingMode:   co.BillingMode,
		Currency:      cur.target,
		RateCents:     rateCents,
		Sender:        sender,
		InvoiceNumber: number,
		PeriodFrom:    from,
		PeriodTo:      to,
		DueDays:       cfg.Invoice.DueDays,
		LineItemLabel: cfg.Invoice.LineItemLabel,
		Ticks:         ticks,
		TickSec:       s.TickIntervalSeconds,
		DiscountCents: discountCents,

		CreditAppliedCents: applied,
		CreditAppliedRef:   creditRef,
	})
	if err != nil {
		return err
	}

	pdfPath, err := resolvePDFPath(cfg, sender, senderKey, number, cur.target, args.DryRun)
	if err != nil {
		return err
	}
	renderedAt, err := renderInvoicePDF(doc, pdfPath, args.DryRun)
	if err != nil {
		return err
	}

	var invoiceID int64
	if !args.DryRun {
		id, err := qtx.InsertInvoiceFull(ctx, store.InsertInvoiceFullParams{
			CompanyID:  co.ID,
			SentAt:     anchor,
			Note:       args.Note,
			CreatedAt:  time.Now().Unix(),
			Number:     sql.NullString{String: number, Valid: true},
			PdfPath:    sql.NullString{String: pdfPath, Valid: true},
			TotalCents: sql.NullInt64{Int64: doc.AmountDueCents(), Valid: true},
			Currency:   invoiceCurrency,
			SenderKey:  sql.NullString{String: senderKey, Valid: true},

			Kind:               "hourly",
			CreditAppliedCents: applied,
			DiscountCents:      discountCents,
			FxRate:             sql.NullString{String: reply.FxRate, Valid: reply.FxRate != ""},
		})
		if err != nil {
			_ = os.Remove(renderedAt)
			return err
		}
		invoiceID = id
	}

	if err := tx.Commit(); err != nil {
		_ = os.Remove(renderedAt)
		return fmt.Errorf("commit: %w", err)
	}
	committed = true

	if err := finalizeInvoicePDF(renderedAt, pdfPath, number); err != nil {
		return err
	}

	reply.InvoiceID = invoiceID
	reply.Number = number
	reply.PDFPath = pdfPath
	reply.TotalCents = doc.AmountDueCents()
	reply.Currency = doc.Currency
	reply.SenderKey = senderKey
	reply.IssueDateUnix = doc.IssueDate.Unix()
	reply.DueDateUnix = doc.DueDate.Unix()
	reply.FromUnix = from.Unix()
	reply.ToUnix = to.Unix()
	reply.Ticks = ticks
	reply.BillingMode = co.BillingMode
	reply.CreditAppliedCents = applied
	reply.CreditRemainingCents = creditRemaining - applied
	reply.AutoDiscountCents = autoCents
	reply.RateCents = rateCents
	reply.BaseCurrency = co.Currency.String
	reply.AutoDiscountSeconds = autoTicks * int64(s.TickIntervalSeconds)
	reply.Devices = billed.Devices
	reply.StaleOverridden = len(billed.StaleNames) > 0
	reply.StaleNotes = billed.StaleNotes
	reply.SyncNotes = billed.SyncNotes
	return nil
}

// InvoiceAdvance records a prepayment: a company pays money up front, before
// any hours are billed. It mirrors InvoiceGenerate's config/sender/number/
// render/insert sequence but deliberately differs in three ways: it never
// reads or applies existing credit (a fresh advance must not be discounted
// by a balance that predates it), it never moves the billing anchor (an
// advance bills no hours, so LastInvoiceSentForCompany already excludes
// kind='advance' rows — see Task 5), and its LineItem is constructed
// directly from the amount rather than derived from tick counts.
func (s *AntitimelyService) InvoiceAdvance(args rpcapi.InvoiceAdvanceArgs, reply *rpcapi.InvoiceAdvanceReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()

	if args.AmountCents <= 0 {
		return fmt.Errorf("advance amount must be positive (got %d cents)", args.AmountCents)
	}

	co, err := s.Q.GetCompanyForInvoice(ctx, args.CompanyName)
	if err != nil {
		return fmt.Errorf("company %q not found: %w", args.CompanyName, err)
	}
	if co.BillingMode == "none" {
		return fmt.Errorf("company %q is not billable (billing_mode='none')", co.Name)
	}
	if !co.BilledFrom.Valid || co.BilledFrom.String == "" {
		return fmt.Errorf("company %q has no billed_from sender", co.Name)
	}
	if co.RateCents.Int64 <= 0 {
		return fmt.Errorf("company %q has no rate; cannot express an advance in hours", co.Name)
	}

	senderKey := co.BilledFrom.String
	cfg, sender, err := loadValidSender(senderKey)
	if err != nil {
		return err
	}

	var now time.Time
	if args.IssueDateUnix > 0 {
		now = time.Unix(args.IssueDateUnix, 0).Local()
	} else {
		now = time.Now()
	}

	if !args.DryRun {
		if err := s.Q.SeedSenderState(ctx, store.SeedSenderStateParams{
			SenderKey:         senderKey,
			NextInvoiceNumber: sender.Invoice.NextNumber,
		}); err != nil {
			return err
		}
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	qtx := s.Q.WithTx(tx)

	// Read the pre-advance balance inside the transaction, on qtx (see the
	// note in InvoiceGenerate: qtx shares the transaction's connection and
	// is safe; s.Q here would deadlock on SetMaxOpenConns(1)). The reply
	// reports the balance *after* this advance; this advance itself never
	// draws credit down, but reading in-transaction keeps the reported
	// figure consistent with a concurrent generate's drawdown.
	creditBefore, err := qtx.CompanyCreditBalance(ctx, store.CompanyCreditBalanceParams{
		CompanyID: co.ID,
		Currency:  co.Currency,
	})
	if err != nil {
		return fmt.Errorf("read credit balance: %w", err)
	}

	allocatedNumber, err := allocateInvoiceNumber(ctx, tx, qtx, args.DryRun, senderKey, sender.Invoice.NextNumber)
	if err != nil {
		return fmt.Errorf("allocate invoice number: %w", err)
	}

	number := invoice.FormatInvoiceNumber(sender.Invoice.NumberPrefix, sender.Invoice.NumberPad, allocatedNumber)

	// Hourly line shape: amount / rate hours at rate. Exact when the amount is
	// a whole multiple of the rate's cents-per-hour; the LineItem carries the
	// authoritative total either way.
	li := invoice.LineItem{
		QuantityHoursTimes100: args.AmountCents * 100 / co.RateCents.Int64,
		UnitCents:             co.RateCents.Int64,
		TotalCents:            args.AmountCents,
	}

	bank, ok := sender.BankFor(co.Currency.String)
	if !ok {
		return fmt.Errorf("sender has no bank account for currency %q (and no also_accepts fallback)", co.Currency.String)
	}
	// Advances have no billing period (no ticks are being billed), but the
	// PDF renders the period line unconditionally. To keep an advance
	// visually consistent with a normal invoice, show the issue date through
	// the end of that calendar month: PeriodFrom = issue date, PeriodTo =
	// first day of the following month (exclusive — RenderPDF prints
	// PeriodTo.AddDate(0,0,-1) as the shown end date).
	periodFrom := now
	periodTo := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, 1, 0)
	doc := invoice.InvoiceDoc{
		Number:        number,
		IssueDate:     now,
		DueDate:       now.AddDate(0, 0, cfg.Invoice.DueDays),
		PeriodFrom:    periodFrom,
		PeriodTo:      periodTo,
		Currency:      co.Currency.String,
		ClientName:    co.Name,
		Client:        cfg.Clients[co.Name], // zero value if no clients entry
		Sender:        sender,
		LineItemLabel: cfg.Invoice.LineItemLabel,
		LineItem:      li,
		Bank:          bank,
		LogoPath:      sender.LogoPath,
	}

	pdfPath, err := resolvePDFPath(cfg, sender, senderKey, number, co.Currency.String, args.DryRun)
	if err != nil {
		return err
	}
	renderedAt, err := renderInvoicePDF(doc, pdfPath, args.DryRun)
	if err != nil {
		return err
	}

	if !args.DryRun {
		if _, err := qtx.InsertInvoiceFull(ctx, store.InsertInvoiceFullParams{
			CompanyID:  co.ID,
			SentAt:     now.Unix(),
			Note:       args.Note,
			CreatedAt:  time.Now().Unix(),
			Number:     sql.NullString{String: number, Valid: true},
			PdfPath:    sql.NullString{String: pdfPath, Valid: true},
			TotalCents: sql.NullInt64{Int64: doc.AmountDueCents(), Valid: true},
			Currency:   sql.NullString{String: co.Currency.String, Valid: true},
			SenderKey:  sql.NullString{String: senderKey, Valid: true},

			Kind:               "advance",
			CreditAppliedCents: 0,
			DiscountCents:      0,
		}); err != nil {
			_ = os.Remove(renderedAt)
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		_ = os.Remove(renderedAt)
		return fmt.Errorf("commit: %w", err)
	}
	committed = true

	if err := finalizeInvoicePDF(renderedAt, pdfPath, number); err != nil {
		return err
	}

	reply.Number = number
	reply.PDFPath = pdfPath
	reply.Currency = doc.Currency
	reply.TotalCents = doc.AmountDueCents()
	reply.CreditRemainingCents = creditBefore + doc.AmountDueCents()
	return nil
}

// InvoiceBalance is a read-only report of a company's remaining advance
// credit and the ledger of advances/drawdowns that produced it. It never
// writes rows, allocates an invoice number, or moves the billing anchor.
func (s *AntitimelyService) InvoiceBalance(args rpcapi.InvoiceBalanceArgs, reply *rpcapi.InvoiceBalanceReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()

	co, err := s.Q.GetCompanyForInvoice(ctx, args.CompanyName)
	if err != nil {
		return fmt.Errorf("company %q not found: %w", args.CompanyName, err)
	}

	remaining, err := s.Q.CompanyCreditBalance(ctx, store.CompanyCreditBalanceParams{
		CompanyID: co.ID,
		Currency:  co.Currency,
	})
	if err != nil {
		return fmt.Errorf("read credit balance: %w", err)
	}
	rows, err := s.Q.CompanyCreditRows(ctx, store.CompanyCreditRowsParams{
		CompanyID: co.ID,
		Currency:  co.Currency,
	})
	if err != nil {
		return fmt.Errorf("read credit rows: %w", err)
	}

	reply.Currency = co.Currency.String
	reply.RemainingCents = remaining
	reply.RateCents = co.RateCents.Int64
	reply.Rows = make([]rpcapi.InvoiceBalanceRow, 0, len(rows))
	for _, r := range rows {
		if !r.Number.Valid {
			continue
		}
		reply.Rows = append(reply.Rows, rpcapi.InvoiceBalanceRow{
			Number:             r.Number.String,
			Kind:               r.Kind,
			TotalCents:         r.TotalCents.Int64,
			CreditAppliedCents: r.CreditAppliedCents,
		})
	}
	return nil
}

// overnightInputLookbackSec reaches back one day before the period so the
// night that straddles its start is cut at that night's last input.
const overnightInputLookbackSec = 24 * 60 * 60

// unattendedOvernightTicks counts the billed ticks that invoice.UnattendedOvernight
// leaves uncharged. ticks are the company's union ticks in [from, to). The
// nights are cut at the last human input on any device: remoteInputs from the
// other devices plus the local inputs whose cwd the current rules attribute to
// one of this company's projects (a late prompt for another client says
// nothing about this company's agents). Nights are the billing zone's.
func (s *AntitimelyService) unattendedOvernightTicks(ctx context.Context, companyID, from, to int64, ticks, remoteInputs []int64) (int64, error) {
	if len(ticks) == 0 {
		return 0, nil
	}
	rows, err := s.Q.HumanInputsInRange(ctx, store.HumanInputsInRangeParams{Ts: from - overnightInputLookbackSec, Ts_2: to})
	if err != nil {
		return 0, err
	}
	inputs := slices.Clone(remoteInputs)
	if len(rows) > 0 {
		m, err := s.newInputMatcher(ctx)
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			if id, _ := m.company(r.Cwd, r.SessionID); id == companyID {
				inputs = append(inputs, r.Ts)
			}
		}
	}
	return int64(len(invoice.UnattendedOvernight(ticks, inputs, s.billingLoc()))), nil
}

// inputMatcher attributes human inputs to companies with the current rules.
type inputMatcher struct {
	rules     []domain.RuleSpec
	companyOf map[int64]int64 // project id -> company id
	names     map[int64]string
}

func (s *AntitimelyService) newInputMatcher(ctx context.Context) (*inputMatcher, error) {
	m := &inputMatcher{companyOf: map[int64]int64{}, names: map[int64]string{}}
	snap := s.Cache.Snapshot()
	if snap == nil {
		return m, nil
	}
	m.rules = snap.Rules
	projects, err := s.Q.ListProjectsWithCompany(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if p.CompanyID.Valid {
			m.companyOf[p.ID] = p.CompanyID.Int64
			m.names[p.CompanyID.Int64] = p.CompanyName.String
		}
	}
	return m, nil
}

// company returns the company a transcript input belongs to (0 and "" if none).
// A matching rule decides; with none, a parent folder that holds only one
// company's tracked folders is that company's.
func (m *inputMatcher) company(cwd, sessionID string) (int64, string) {
	sig := domain.Signal{Source: domain.SourceTranscript, Cwd: cwd, WindowTitle: sessionID}
	var id int64
	if pid := domain.MatchRules(sig, m.rules); pid != nil {
		id = m.companyOf[*pid]
	} else {
		id = companyParentFolder(cwd, m.rules, m.companyOf)
	}
	return id, m.names[id]
}

// companyForInput names the company a human input belongs to, or "".
func (s *AntitimelyService) companyForInput(cwd, sessionID string) string {
	resolve, err := s.inputResolver()
	if err != nil {
		return ""
	}
	return resolve(cwd, sessionID)
}

// inputResolver snapshots the rules once and returns a function that names the
// company of any number of inputs, so a batch costs one query instead of one
// per input.
func (s *AntitimelyService) inputResolver() (func(cwd, sessionID string) string, error) {
	ctx, cancel := handlerCtx()
	defer cancel()
	m, err := s.newInputMatcher(ctx)
	if err != nil {
		return nil, err
	}
	return func(cwd, sessionID string) string {
		_, name := m.company(cwd, sessionID)
		return name
	}, nil
}

// companyParentFolder returns the company whose tracked folders are the only
// ones beneath cwd, or 0. Codex sessions are often opened on a client's parent
// folder (~/focaApp/bclouder), which no rule covers because it spans several
// projects; a prompt there is still that company's. A folder holding several
// companies' work (~/focaApp) belongs to none.
func companyParentFolder(cwd string, rules []domain.RuleSpec, companyOf map[int64]int64) int64 {
	cwd = strings.TrimRight(cwd, "/")
	if cwd == "" {
		return 0
	}
	var found int64
	for _, r := range rules {
		if r.MatchCwdPrefix == nil {
			continue
		}
		prefix := strings.TrimRight(strings.TrimSuffix(*r.MatchCwdPrefix, "*"), "/")
		if !strings.HasPrefix(prefix+"/", cwd+"/") || prefix == cwd {
			continue
		}
		c := companyOf[r.ProjectID]
		if c == 0 || (found != 0 && found != c) {
			return 0
		}
		found = c
	}
	return found
}

// invoiceCurrency is the currency an invoice is issued in and, when that
// differs from the company's, how to convert to it.
type invoiceCurrency struct {
	target         string
	converted      bool
	fx             float64 // set when converting by rate
	amountDueCents int64   // set when converting to a given amount due
}

// resolveInvoiceCurrency validates the generate args' currency options
// against the company currency.
func resolveInvoiceCurrency(base string, args rpcapi.InvoiceGenerateArgs) (invoiceCurrency, error) {
	target := strings.ToUpper(strings.TrimSpace(args.Currency))
	if target == "" || target == base {
		if args.FxRate != "" || args.AmountDueCents != 0 {
			return invoiceCurrency{}, fmt.Errorf("an exchange rate or converted amount only applies with a currency other than the company's (%s)", base)
		}
		return invoiceCurrency{target: base}, nil
	}
	c := invoiceCurrency{target: target, converted: true}
	switch {
	case args.FxRate != "" && args.AmountDueCents != 0:
		return c, fmt.Errorf("give either an exchange rate or a converted amount due, not both")
	case args.FxRate != "":
		fx, err := strconv.ParseFloat(strings.TrimSpace(args.FxRate), 64)
		if err != nil || fx <= 0 || math.IsInf(fx, 0) || math.IsNaN(fx) {
			return c, fmt.Errorf("exchange rate %q must be a positive number like 0.7028", args.FxRate)
		}
		c.fx = fx
	case args.AmountDueCents > 0:
		c.amountDueCents = args.AmountDueCents
	default:
		return c, fmt.Errorf("an invoice in %s needs an exchange rate or the converted amount due (company currency is %s)", target, base)
	}
	return c, nil
}

func (c invoiceCurrency) convert(billingMode string, ticks, autoTicks int64, tickSec int, baseRateCents, baseManualDiscountCents int64) (invoice.Conversion, error) {
	if c.amountDueCents > 0 {
		return invoice.ConvertToAmountDue(billingMode, ticks, autoTicks, tickSec, baseRateCents, baseManualDiscountCents, c.amountDueCents)
	}
	return invoice.ConvertByFx(billingMode, ticks, autoTicks, tickSec, baseRateCents, baseManualDiscountCents, c.fx)
}
