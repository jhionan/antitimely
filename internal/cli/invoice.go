package cli

import (
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rian/antitimely/internal/invoice"
	"github.com/rian/antitimely/internal/rpcapi"
)

func cmdInvoice(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: antitimely invoice <send|list|delete|generate|hours|advance|balance|show-senders|setup> ...")
		return 64
	}
	switch args[0] {
	case "send":
		return invoiceSend(args[1:])
	case "list":
		return invoiceList(args[1:])
	case "delete":
		return invoiceDelete(args[1:])
	case "generate":
		return invoiceGenerate(args[1:])
	case "hours":
		return invoiceHours(args[1:])
	case "advance":
		return invoiceAdvance(args[1:])
	case "balance":
		return invoiceBalance(args[1:])
	case "show-senders":
		return invoiceShowSenders(args[1:])
	case "setup":
		return invoiceSetup(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: invoice %s\n", args[0])
		return 64
	}
}

func invoiceSend(args []string) int {
	fs := flag.NewFlagSet("invoice send", flag.ExitOnError)
	at := fs.String("at", "", "Backdate: YYYY-MM-DD or YYYY-MM-DD HH:MM (default: now)")
	note := fs.String("note", "", "Optional note")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: antitimely invoice send [--at=YYYY-MM-DD] [--note=...] <company>")
		return 64
	}
	company := fs.Arg(0)

	var sentAt int64
	if *at != "" {
		loc := billingLocation()
		formats := []string{"2006-01-02", "2006-01-02 15:04", "2006-01-02T15:04:05"}
		var t time.Time
		var parseErr error
		for _, f := range formats {
			t, parseErr = time.ParseInLocation(f, *at, loc)
			if parseErr == nil {
				break
			}
		}
		if parseErr != nil {
			fmt.Fprintf(os.Stderr, "invalid --at value %q (try YYYY-MM-DD)\n", *at)
			return 64
		}
		sentAt = t.Unix()
	}

	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()
	var reply rpcapi.InvoiceSendReply
	if err := client.Call(rpcapi.ServiceName+".InvoiceSend",
		rpcapi.InvoiceSendArgs{CompanyName: company, SentAtUnix: sentAt, Note: *note}, &reply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	when := "now"
	if *at != "" {
		when = *at
	}
	fmt.Printf("Recorded invoice #%d for company %q at %s\n", reply.ID, company, when)
	return 0
}

func invoiceList(args []string) int {
	fs := flag.NewFlagSet("invoice list", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	company := ""
	if fs.NArg() == 1 {
		company = fs.Arg(0)
	}

	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()
	var reply rpcapi.InvoiceListReply
	if err := client.Call(rpcapi.ServiceName+".InvoiceList",
		rpcapi.InvoiceListArgs{CompanyName: company}, &reply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(reply.Items) == 0 {
		fmt.Println("(no invoices)")
		return 0
	}
	fmt.Printf("%-4s  %-20s  %-20s  %-9s  %-4s  %-14s  %s\n",
		"ID", "COMPANY", "SENT", "NUMBER", "KIND", "APPLIED", "NOTE")
	for _, i := range reply.Items {
		number := i.Number
		if number == "" {
			number = "-"
		}
		kind := ""
		if i.Kind == "advance" {
			kind = "ADV"
		}
		applied := "-"
		if i.CreditAppliedCents > 0 {
			currency := i.Currency
			if currency == "" {
				currency = "?"
			}
			applied = invoice.FormatMoney(i.CreditAppliedCents, currency)
		}
		fmt.Printf("%-4d  %-20s  %-20s  %-9s  %-4s  %-14s  %s\n", i.ID, i.CompanyName,
			time.Unix(i.SentAtUnix, 0).Local().Format("2006-01-02 15:04"),
			number, kind, applied, i.Note)
	}
	return 0
}

func invoiceDelete(args []string) int {
	// ContinueOnError, not ExitOnError: this is reachable from the
	// interactive menu with raw typed input ("Invoice ID to delete:"), where
	// a typo like "-1" parses as an unknown flag. ExitOnError would
	// os.Exit(2) out of the whole menu session; returning 64 keeps the loop
	// alive. The fs.Parse error is handled just below.
	fs := flag.NewFlagSet("invoice delete", flag.ContinueOnError)
	force := fs.Bool("force", false, "Delete even if the invoice carries advance credit (kind=advance or credit_applied_cents > 0)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: antitimely invoice delete [--force] <id>")
		return 64
	}
	id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid id")
		return 64
	}
	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()
	if err := client.Call(rpcapi.ServiceName+".InvoiceDelete",
		rpcapi.InvoiceDeleteArgs{ID: id, Force: *force}, &rpcapi.InvoiceDeleteReply{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("Deleted invoice #%d\n", id)
	return 0
}

func invoiceGenerate(args []string) int {
	fs := flag.NewFlagSet("invoice generate", flag.ExitOnError)
	from := fs.String("from", "", "Period start: YYYY-MM-DD or YYYY-MM-DDTHH:MM:SS in the billing zone (defaults per billing mode)")
	to := fs.String("to", "", "Period end (exclusive): YYYY-MM-DD or YYYY-MM-DDTHH:MM:SS in the billing zone; for hourly billing it also becomes the next period's start (defaults per billing mode)")
	issueDate := fs.String("issue-date", "", "Date on the invoice: YYYY-MM-DD (default: today)")
	note := fs.String("note", "", "Stored in invoices.note (not printed on PDF)")
	dryRun := fs.Bool("dry-run", false, "Render PDF to a temp file without DB writes")
	allowEmpty := fs.Bool("allow-empty", false, "For hourly mode, allow 0-tick periods")
	discount := fs.String("discount", "", "Flat discount in the company's currency, e.g. 50 or 50.00 (converted with --currency)")
	currency := fs.String("currency", "", "Issue the invoice in this currency instead of the company's, e.g. USD (needs --fx or --amount-due)")
	fx := fs.String("fx", "", "Exchange rate for --currency: 1 unit of the company currency = this many units, e.g. 0.7028")
	amountDue := fs.String("amount-due", "", "Converted amount due for --currency, e.g. 4692; the exchange rate is derived from it")
	noCredit := fs.Bool("no-credit", false, "Do not apply any outstanding advance credit")
	noAutoDiscount := fs.Bool("no-auto-discount", false, "Charge unattended overnight time too (by default time after each night's last own input is not charged)")
	allowStale := fs.Bool("allow-stale-device", false, "Bill even if another device did not sync (its latest hours may be missing)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	discountCents, err := parseMoneyCents(*discount)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --discount:", err)
		return 64
	}
	cur, fxRate, amountDueCents, err := parseCurrencyFlags(*currency, *fx, *amountDue)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: antitimely invoice generate <company> [--from=YYYY-MM-DD[THH:MM:SS]] [--to=YYYY-MM-DD[THH:MM:SS]] [--issue-date=YYYY-MM-DD] [--note=...] [--discount=AMOUNT] [--currency=CUR --fx=RATE|--amount-due=AMOUNT] [--no-credit] [--no-auto-discount] [--dry-run] [--allow-empty] [--allow-stale-device]")
		return 64
	}
	company := fs.Arg(0)
	loc := billingLocation()
	fromUnix, err := parseOptionalDate(*from, loc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --from:", err)
		return 64
	}
	toUnix, err := parseOptionalDate(*to, loc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --to:", err)
		return 64
	}
	issueUnix, err := parseOptionalDate(*issueDate, loc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --issue-date:", err)
		return 64
	}

	reply, err := invoiceGenerateRPC(rpcapi.InvoiceGenerateArgs{
		CompanyName:      company,
		FromUnix:         fromUnix,
		ToUnix:           toUnix,
		IssueDateUnix:    issueUnix,
		Note:             *note,
		DryRun:           *dryRun,
		AllowEmpty:       *allowEmpty,
		DiscountCents:    discountCents,
		NoCredit:         *noCredit,
		NoAutoDiscount:   *noAutoDiscount,
		Currency:         cur,
		FxRate:           fxRate,
		AmountDueCents:   amountDueCents,
		AllowStaleDevice: *allowStale,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Print(formatGenerateOutput(reply, *dryRun))
	openAndReveal(reply.PDFPath)
	return 0
}

// formatGenerateOutput renders what `invoice generate` prints after the
// daemon answered: the invoice line, the overnight and advance notes, then one
// line per other device (and a warning for each that did not sync).
func formatGenerateOutput(reply rpcapi.InvoiceGenerateReply, dryRun bool) string {
	var b strings.Builder
	tag := ""
	if dryRun {
		tag = " (dry-run)"
	}
	fmt.Fprintf(&b, "Generated %s%s — %s\n", reply.Number, tag, reply.PDFPath)
	if line := conversionLine(reply); line != "" {
		fmt.Fprintln(&b, line)
	}
	if reply.AutoDiscountCents > 0 {
		fmt.Fprintf(&b, "Overnight not charged: %.2f h (%s), included in the discount\n",
			float64(reply.AutoDiscountSeconds)/3600,
			invoice.FormatMoney(reply.AutoDiscountCents, reply.Currency))
	}
	if reply.CreditAppliedCents > 0 {
		fmt.Fprintf(&b, "Advance applied: %s (remaining %s)\n",
			invoice.FormatMoney(reply.CreditAppliedCents, reply.Currency),
			invoice.FormatMoney(reply.CreditRemainingCents, reply.Currency))
	}
	b.WriteString(formatDeviceLines(reply.Devices))
	b.WriteString(formatSyncNotes(reply.StaleOverridden, reply.StaleNotes, reply.SyncNotes))
	return b.String()
}

// formatDeviceLines is one summary line per device. A device taken back
// (revoked) is marked retired: its already-uploaded hours still count.
func formatDeviceLines(devices []rpcapi.DeviceHours) string {
	var b strings.Builder
	for _, d := range devices {
		name := d.Name
		if d.Retired {
			name += " (retired)"
		}
		fmt.Fprintf(&b, "  %s: %s h (untagged %s h, late %s h)\n",
			name, hoursText(d.Seconds), hoursText(d.UntaggedSeconds), hoursText(d.LateSeconds))
	}
	return b.String()
}

// formatSyncNotes prints what the result is missing or what looks wrong about
// the other devices' data. The stale notes appear only when the override was
// used (otherwise the daemon refused and nothing is printed); the sync notes
// are complete WARNING/NOTE lines and always appear.
func formatSyncNotes(staleOverridden bool, staleNotes, syncNotes []string) string {
	var b strings.Builder
	if staleOverridden {
		for _, n := range staleNotes {
			fmt.Fprintf(&b, "WARNING: %s\n", n)
		}
	}
	for _, n := range syncNotes {
		b.WriteString(n + "\n")
	}
	return b.String()
}

// hoursText is seconds as hours with two decimals.
func hoursText(seconds int64) string {
	return fmt.Sprintf("%.2f", float64(seconds)/3600)
}

const invoiceHoursUsage = "usage: antitimely invoice hours --from=YYYY-MM-DD[THH:MM[:SS]] --to=YYYY-MM-DD[THH:MM[:SS]] [--allow-stale-device] <company>"

// invoiceHours prints a company's hours in a window per day and device, the
// union an invoice for that window would bill. Read-only.
func invoiceHours(args []string) int {
	fs := flag.NewFlagSet("invoice hours", flag.ContinueOnError)
	from := fs.String("from", "", "Window start: YYYY-MM-DD or YYYY-MM-DDTHH:MM[:SS] in the billing zone (required)")
	to := fs.String("to", "", "Window end (exclusive), same formats (required)")
	allowStale := fs.Bool("allow-stale-device", false, "Report even if another device did not sync (its latest hours may be missing)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, invoiceHoursUsage)
		return 64
	}
	if fs.NArg() != 1 || *from == "" || *to == "" {
		fmt.Fprintln(os.Stderr, invoiceHoursUsage)
		return 64
	}
	loc := billingLocation()
	fromUnix, err := parseOptionalDate(*from, loc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --from:", err)
		return 64
	}
	toUnix, err := parseOptionalDate(*to, loc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --to:", err)
		return 64
	}
	if toUnix <= fromUnix {
		fmt.Fprintln(os.Stderr, "--to must be after --from")
		return 64
	}

	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()
	announceSyncWait()
	var reply rpcapi.CompanyHoursReply
	if err := client.Call(rpcapi.ServiceName+".CompanyHours", rpcapi.CompanyHoursArgs{
		Company: fs.Arg(0), FromUnix: fromUnix, ToUnix: toUnix, AllowStaleDevice: *allowStale,
	}, &reply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Print(formatHoursTable(reply))
	return 0
}

// formatHoursTable renders the per-day hours: total (the union an invoice
// bills), this machine, and one column per other device, ending with a TOTAL
// row and the per-device summary.
func formatHoursTable(reply rpcapi.CompanyHoursReply) string {
	const dateWidth = 10
	headers := []string{"total", rpcapi.LocalDeviceKey}
	for _, d := range reply.Devices {
		headers = append(headers, d.Name)
	}
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = max(len(h), 5)
	}
	var b strings.Builder
	row := func(label string, cells []string) {
		fmt.Fprintf(&b, "%-*s", dateWidth, label)
		for i, c := range cells {
			fmt.Fprintf(&b, "  %*s", widths[i], c)
		}
		b.WriteByte('\n')
	}
	row("date", headers)
	for _, day := range reply.Days {
		cells := []string{hoursText(day.Seconds), hoursText(day.ByDevice[rpcapi.LocalDeviceKey])}
		for _, d := range reply.Devices {
			cells = append(cells, hoursText(day.ByDevice[d.Name]))
		}
		row(day.Date, cells)
	}
	cells := []string{hoursText(reply.TotalSeconds), hoursText(reply.LocalSeconds)}
	for _, d := range reply.Devices {
		cells = append(cells, hoursText(d.Seconds))
	}
	row("TOTAL", cells)
	b.WriteString(formatDeviceLines(reply.Devices))
	b.WriteString(formatSyncNotes(reply.StaleOverridden, reply.StaleNotes, reply.SyncNotes))
	return b.String()
}

func invoiceAdvance(args []string) int {
	fs := flag.NewFlagSet("invoice advance", flag.ExitOnError)
	amount := fs.String("amount", "", "Prepayment amount in the company's currency, e.g. 20000 or 20000.00 (required)")
	note := fs.String("note", "", "Stored in invoices.note (not printed on PDF)")
	issueDate := fs.String("issue-date", "", "Date on the invoice: YYYY-MM-DD (default: today)")
	dryRun := fs.Bool("dry-run", false, "Render PDF to a temp file without DB writes")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: antitimely invoice advance <company> --amount=AMOUNT [--note=...] [--issue-date=YYYY-MM-DD] [--dry-run]")
		return 64
	}
	company := fs.Arg(0)
	amountCents, err := parseMoneyCents(*amount)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --amount:", err)
		return 64
	}
	if amountCents <= 0 {
		fmt.Fprintln(os.Stderr, "--amount is required and must be positive")
		return 64
	}
	issueUnix, err := parseOptionalDate(*issueDate, billingLocation())
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid --issue-date:", err)
		return 64
	}

	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()
	var reply rpcapi.InvoiceAdvanceReply
	if err := client.Call(rpcapi.ServiceName+".InvoiceAdvance", rpcapi.InvoiceAdvanceArgs{
		CompanyName:   company,
		AmountCents:   amountCents,
		Note:          *note,
		IssueDateUnix: issueUnix,
		DryRun:        *dryRun,
	}, &reply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	tag := ""
	if *dryRun {
		tag = " (dry-run)"
	}
	fmt.Printf("Recorded advance %s%s — %s (%s)\n", reply.Number, tag, reply.PDFPath,
		invoice.FormatMoney(reply.TotalCents, reply.Currency))
	fmt.Printf("Credit remaining: %s\n", invoice.FormatMoney(reply.CreditRemainingCents, reply.Currency))
	openAndReveal(reply.PDFPath)
	return 0
}

func invoiceBalance(args []string) int {
	fs := flag.NewFlagSet("invoice balance", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 64
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: antitimely invoice balance <company>")
		return 64
	}
	company := fs.Arg(0)

	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()
	var reply rpcapi.InvoiceBalanceReply
	if err := client.Call(rpcapi.ServiceName+".InvoiceBalance",
		rpcapi.InvoiceBalanceArgs{CompanyName: company}, &reply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	fmt.Printf("%s\n", company)
	if len(reply.Rows) == 0 {
		fmt.Println("  (no advances on record)")
	}
	for _, r := range reply.Rows {
		if r.Kind == "advance" {
			fmt.Printf("  Advance issued   %14s   %s\n", invoice.FormatMoney(r.TotalCents, reply.Currency), r.Number)
		} else {
			fmt.Printf("  Applied          %14s   %s\n", invoice.FormatMoney(r.CreditAppliedCents, reply.Currency), r.Number)
		}
	}
	fmt.Printf("  %s\n", strings.Repeat("─", 46))
	if reply.RateCents > 0 {
		hours := float64(reply.RemainingCents) / float64(reply.RateCents)
		fmt.Printf("  Remaining credit %14s   ≈ %.2f h @ %s/h\n",
			invoice.FormatMoney(reply.RemainingCents, reply.Currency), hours,
			invoice.FormatMoney(reply.RateCents, reply.Currency))
	} else {
		fmt.Printf("  Remaining credit %14s\n", invoice.FormatMoney(reply.RemainingCents, reply.Currency))
	}
	return 0
}

func invoiceShowSenders(args []string) int {
	_ = args
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfgPath := filepath.Join(home, ".antitimely", "config.yaml")
	if env := os.Getenv("ANTITIMELY_CONFIG"); env != "" {
		cfgPath = env
	}
	cfg, err := invoice.LoadSendersConfig(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	issues := cfg.Validate()
	fmt.Printf("Config: %s\n\n", cfgPath)
	for key, s := range cfg.Senders {
		fmt.Printf("[%s] %s\n  %s %s\n  %s\n  Invoice cursor (config seed): %s%0*d\n",
			key, s.LegalName, s.TaxIDLabel, s.TaxID,
			strings.Join(s.AddressLines, ", "),
			s.Invoice.NumberPrefix, s.Invoice.NumberPad, s.Invoice.NextNumber)
		for ccy, bk := range s.BankAccounts {
			extra := ""
			if len(bk.AlsoAccepts) > 0 {
				extra = " (also accepts: " + strings.Join(bk.AlsoAccepts, ", ") + ")"
			}
			fmt.Printf("  Bank for %s%s: %d field(s)\n", ccy, extra, len(bk.Fields))
		}
		fmt.Println()
	}
	if len(issues) > 0 {
		fmt.Println("Issues:")
		for _, iss := range issues {
			fmt.Println("  -", iss)
		}
		return 1
	}
	fmt.Println("Config OK.")
	return 0
}

// parseMoneyCents parses a decimal amount ("50", "50.00", "50.5") into integer
// cents. Empty string ⇒ 0 (no amount). Rejects negatives and >2 decimal places
// so we never silently drop sub-cent precision.
func parseMoneyCents(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number", s)
	}
	if f < 0 {
		return 0, fmt.Errorf("must not be negative")
	}
	if dot := strings.IndexByte(s, '.'); dot >= 0 && len(s)-dot-1 > 2 {
		return 0, fmt.Errorf("%q has more than 2 decimal places", s)
	}
	return int64(math.Round(f * 100)), nil
}

// parseOptionalDate parses a date (YYYY-MM-DD, midnight) or a date-time
// (YYYY-MM-DDTHH:MM[:SS]) read in loc, the billing zone, so the same text names
// the same instant on every device. The time forms let a billing window end
// mid-day, e.g. when an invoice is reissued with its original cutoff.
func parseOptionalDate(s string, loc *time.Location) (int64, error) {
	if s == "" {
		return 0, nil
	}
	var firstErr error
	for _, layout := range []string{"2006-01-02", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		t, err := time.ParseInLocation(layout, s, loc)
		if err == nil {
			return t.Unix(), nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return 0, firstErr
}

func invoiceSetup(args []string) int {
	_ = args
	client, code := dialOrExit()
	if client == nil {
		return code
	}
	defer client.Close()

	// Step 1: Ensure Dentix company exists.
	if err := client.Call(rpcapi.ServiceName+".CompanyAdd",
		rpcapi.CompanyAddArgs{Name: "Dentix"}, &rpcapi.CompanyAddReply{}); err != nil {
		// Ignore "UNIQUE constraint" errors — company already exists.
		if !strings.Contains(err.Error(), "UNIQUE") && !strings.Contains(err.Error(), "already exists") {
			fmt.Fprintln(os.Stderr, "CompanyAdd Dentix:", err)
			return 1
		}
	}

	// Step 2: Move project Dentix → company Dentix.
	if err := client.Call(rpcapi.ServiceName+".ProjectSetCompany",
		rpcapi.ProjectSetCompanyArgs{ProjectName: "Dentix", CompanyName: "Dentix"},
		&rpcapi.ProjectSetCompanyReply{}); err != nil {
		fmt.Fprintln(os.Stderr, "ProjectSetCompany Dentix → Dentix:", err)
		return 1
	}

	// Step 3: Configure billing for BClouder and Dentix.
	plans := []rpcapi.SetCompanyBillingArgs{
		{Name: "BClouder", BillingMode: "hourly", Currency: "CAD", RateCents: 5000, BilledFrom: "es"},
		{Name: "Dentix", BillingMode: "monthly_fixed", Currency: "EUR", RateCents: 300000, BilledFrom: "br"},
	}
	for _, p := range plans {
		if err := client.Call(rpcapi.ServiceName+".SetCompanyBilling",
			p, &rpcapi.SetCompanyBillingReply{}); err != nil {
			fmt.Fprintf(os.Stderr, "SetCompanyBilling %s: %v\n", p.Name, err)
			return 1
		}
		fmt.Printf("  set %s → mode=%s currency=%s rate=%d billed_from=%s\n",
			p.Name, p.BillingMode, p.Currency, p.RateCents, p.BilledFrom)
	}

	fmt.Println("\nSetup complete. Next steps:")
	fmt.Println("  1. Edit ~/.antitimely/config.yaml to add `senders:` block (see docs/superpowers/specs/2026-05-27-invoice-pdf-design.md)")
	fmt.Println("  2. Run `atl invoice show-senders` to validate.")
	fmt.Println("  3. Run `atl invoice generate <company>` to produce your first PDF.")
	return 0
}

// parseCurrencyFlags validates generate's --currency/--fx/--amount-due.
// Whether the currency differs from the company's (and so needs a rate) is
// the daemon's call: only it knows the company currency.
func parseCurrencyFlags(currency, fx, amountDue string) (cur, fxRate string, amountDueCents int64, err error) {
	cur = strings.ToUpper(strings.TrimSpace(currency))
	fxRate = strings.TrimSpace(fx)
	if cur == "" {
		if fxRate != "" || strings.TrimSpace(amountDue) != "" {
			return "", "", 0, fmt.Errorf("--fx and --amount-due need --currency")
		}
		return "", "", 0, nil
	}
	if len(cur) != 3 || strings.Trim(cur, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return "", "", 0, fmt.Errorf("invalid --currency: %q is not a 3-letter code like USD", currency)
	}
	if fxRate != "" && strings.TrimSpace(amountDue) != "" {
		return "", "", 0, fmt.Errorf("give either --fx or --amount-due, not both")
	}
	if fxRate != "" {
		f, perr := strconv.ParseFloat(fxRate, 64)
		if perr != nil || f <= 0 || math.IsInf(f, 0) || math.IsNaN(f) {
			return "", "", 0, fmt.Errorf("invalid --fx: %q must be a positive number like 0.7028 (use a dot for decimals)", fx)
		}
	}
	if strings.TrimSpace(amountDue) != "" {
		amountDueCents, err = parseMoneyCents(amountDue)
		if err != nil {
			return "", "", 0, fmt.Errorf("invalid --amount-due: %w", err)
		}
		if amountDueCents <= 0 {
			return "", "", 0, fmt.Errorf("invalid --amount-due: must be more than zero")
		}
	}
	return cur, fxRate, amountDueCents, nil
}

// conversionLine describes a converted invoice's exchange rate, and any
// company-currency advance credit it could not use; "" when not converted.
func conversionLine(r rpcapi.InvoiceGenerateReply) string {
	if r.FxRate == "" {
		return ""
	}
	fx, _ := strconv.ParseFloat(r.FxRate, 64)
	per := ""
	if r.BillingMode == "hourly" {
		per = "/h"
	}
	line := fmt.Sprintf("Converted at 1 %s = %.6f %s (rate %s%s)",
		r.BaseCurrency, fx, r.Currency, invoice.FormatMoney(r.RateCents, r.Currency), per)
	if r.BaseCreditRemainingCents > 0 {
		line += fmt.Sprintf("\n%s advance credit not applied (it is in %s)",
			invoice.FormatMoney(r.BaseCreditRemainingCents, r.BaseCurrency), r.BaseCurrency)
	}
	return line
}
