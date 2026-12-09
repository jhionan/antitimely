// Package rpcapi defines the shared types for daemon ↔ CLI net/rpc traffic.
// Both daemon and CLI import this package; neither imports the other.
package rpcapi

const ServiceName = "Antitimely"

// --- Status ---

type StatusArgs struct{}

type StatusReply struct {
	// Legacy fields kept for backward compatibility:
	ActiveProjects            []string
	TodayTotalsSeconds        map[string]int64
	UnassignedTodaySeconds    int64
	UnassignedSignaturesCount int
	UserIdleSeconds           int
	TickIntervalSeconds       int
	// "ok" | "accessibility_denied" | "idle_detection_failed" | "unknown".
	// "unknown" means nothing has been probed recently enough to say: the
	// state is only written while an allowlisted app is frontmost, so it goes
	// stale whenever the user is working somewhere the daemon cannot watch.
	PermissionState string

	// New grouped fields:
	TodayTotalSeconds         int64           // sum of all project ticks today (distinct ts)
	Companies                 []CompanyTotals // ordered by company name; unassigned last
	UnassignedBillableSeconds int64           // all-time unassigned ticks in seconds
	DaemonUptimeSeconds       int64           // seconds since the daemon started
}

type CompanyTotals struct {
	Name            string
	LastInvoiceUnix int64 // 0 if no invoices
	BillableSeconds int64 // sum of projects' billable seconds (since last invoice, or all-time if none)
	TodaySeconds    int64 // sum of projects' today seconds
	Projects        []ProjectTotals
}

type ProjectTotals struct {
	Name            string
	BillableSeconds int64 // since company's last invoice (or all-time if no invoice)
	TodaySeconds    int64
	Paused          bool
	Armed           bool
	// SuppressedSeconds is agent time dropped while the project is armed
	// (pending focus / auto-disarm). Surfaced so an armed project that is
	// silently not counting becomes visible instead of just losing the time.
	SuppressedSeconds int64
}

// --- LatestTick: cheap probe for the live status view ---

type LatestTickArgs struct{}

// LatestTickReply carries only the cheap-to-compute live fields. The live
// status view polls this every refresh (~instant: one indexed MAX(ts) plus
// cached idle), and recomputes the expensive grouped totals via Status only
// when LatestTickUnix advances (a new tick was recorded) or the day rolls over.
type LatestTickReply struct {
	LatestTickUnix      int64  // newest tick ts, 0 if no ticks yet
	UserIdleSeconds     int    // same source as StatusReply.UserIdleSeconds
	DaemonUptimeSeconds int64  // same source as StatusReply.DaemonUptimeSeconds
	PermissionState     string // same source as StatusReply.PermissionState
}

// --- Invoices ---

type InvoiceSendArgs struct {
	CompanyName string
	SentAtUnix  int64 // 0 = use server's "now"
	Note        string
}
type InvoiceSendReply struct{ ID int64 }

type InvoiceListArgs struct {
	CompanyName string // empty = list all
}
type InvoiceListReply struct{ Items []InvoiceEntry }
type InvoiceEntry struct {
	ID          int64
	CompanyName string
	SentAtUnix  int64
	Note        string

	Number             string // "" if not yet numbered (legacy anchor rows)
	Kind               string // "hourly" | "advance"
	TotalCents         int64  // 0 if NULL (legacy anchor rows)
	CreditAppliedCents int64
	Currency           string // "" if NULL (legacy anchor rows)
}

type InvoiceDeleteArgs struct {
	ID int64
	// Force bypasses the drawdown-credit guard: without it, deleting an
	// invoice that is kind='advance' or has CreditAppliedCents > 0 is
	// refused, because the derived credit balance would silently re-include
	// money the client's PDF already shows as consumed.
	Force bool
}
type InvoiceDeleteReply struct{}

type InvoiceGenerateArgs struct {
	CompanyName   string
	FromUnix      int64 // 0 = use default period for the company's billing_mode
	ToUnix        int64 // 0 = use default
	IssueDateUnix int64 // 0 = now
	Note          string
	DryRun        bool
	AllowEmpty    bool
	DiscountCents int64 // flat discount in the company's currency; 0 = none
	NoCredit      bool  // skip automatic advance-credit drawdown
	// NoAutoDiscount charges unattended overnight time too. By default an
	// hourly invoice does not charge ticks after each night's last human
	// input (invoice.UnattendedOvernight); they are added to the discount.
	NoAutoDiscount bool

	// Currency, when set and different from the company's, issues the
	// invoice in that currency. Exactly one of FxRate (decimal text: 1 unit
	// of the company currency = FxRate units of Currency) or AmountDueCents
	// (the converted amount due, exchange rate derived) must accompany it.
	Currency       string
	FxRate         string
	AmountDueCents int64
	// AllowStaleDevice bills even when another device could not be brought up
	// to date (or the sync server was unreachable); that device's recent
	// hours may then be missing.
	AllowStaleDevice bool
}

// DeviceHours reports one other device's contribution to an invoice window.
type DeviceHours struct {
	Name string
	// Seconds is the device's own time inside [from, to), not what it added
	// to the union.
	Seconds         int64
	UntaggedSeconds int64 // time that never received a company, so was never uploaded
	// LateSeconds is synced time dated before the window start that changed
	// after the previous invoice was created and so is not on any invoice.
	LateSeconds int64
	Stale       bool // did not acknowledge the sync request
	// Retired marks a revoked device: its already-uploaded hours stay in the
	// union and it is never stale.
	Retired bool
}

type InvoiceGenerateReply struct {
	InvoiceID     int64 // 0 when DryRun=true
	Number        string
	PDFPath       string
	TotalCents    int64
	Currency      string
	SenderKey     string
	IssueDateUnix int64
	DueDateUnix   int64
	FromUnix      int64  // resolved billing-period start
	ToUnix        int64  // resolved billing-period end (exclusive)
	Ticks         int64  // billed tick count (0 for monthly_fixed)
	BillingMode   string // "hourly" | "monthly_fixed"

	CreditAppliedCents   int64 // advance credit consumed by this invoice
	CreditRemainingCents int64 // remaining balance after this invoice

	AutoDiscountCents   int64 // overnight not-charged amount included in the discount
	AutoDiscountSeconds int64 // tracked seconds that amount covers

	RateCents    int64  // unit rate printed on the invoice, in Currency
	BaseCurrency string // the company's own currency
	FxRate       string // exchange rate used; "" when not converted
	// BaseCreditRemainingCents is advance credit in BaseCurrency that a
	// converted invoice left untouched (credit is kept per currency).
	BaseCreditRemainingCents int64
	Devices                  []DeviceHours // other devices that fed the union; empty without sync
	StaleOverridden          bool          // billed although a device was stale or the sync server unreachable
	// StaleNotes says what is missing when StaleOverridden is set (a stale
	// device, an unreachable server); the CLI prints each as a WARNING.
	StaleNotes []string
	// SyncNotes are complete "WARNING: ..." / "NOTE: ..." lines about the other
	// devices' data (a company name that does not exist here, untagged time).
	SyncNotes []string
}

// LocalDeviceKey is the DayHours.ByDevice key for the machine that served the
// request; the other devices are keyed by their own names.
const LocalDeviceKey = "this machine"

// CompanyHoursArgs asks for a company's tracked hours in [FromUnix, ToUnix),
// merged across devices exactly as an invoice would bill them. Read-only.
type CompanyHoursArgs struct {
	Company          string
	FromUnix, ToUnix int64 // both required
	AllowStaleDevice bool
}

// DayHours is one calendar day in the billing zone.
type DayHours struct {
	Date    string // 2006-01-02
	Seconds int64  // union of every device: what an invoice would bill
	// ByDevice holds each source's own seconds that day, keyed by device name
	// (LocalDeviceKey for this machine). Overlap makes them sum to more than
	// Seconds.
	ByDevice map[string]int64
}

type CompanyHoursReply struct {
	TotalSeconds    int64 // union; the Days sum to it
	LocalSeconds    int64 // this machine's own time in the window
	Days            []DayHours
	Devices         []DeviceHours
	StaleOverridden bool
	StaleNotes      []string // see InvoiceGenerateReply.StaleNotes
	SyncNotes       []string // see InvoiceGenerateReply.SyncNotes
}

type InvoiceAdvanceArgs struct {
	CompanyName   string
	AmountCents   int64
	Note          string
	IssueDateUnix int64 // 0 = now
	DryRun        bool
}

type InvoiceAdvanceReply struct {
	Number               string
	PDFPath              string
	Currency             string
	TotalCents           int64
	CreditRemainingCents int64
}

type InvoiceBalanceArgs struct{ CompanyName string }

type InvoiceBalanceReply struct {
	Currency       string
	RemainingCents int64
	RateCents      int64
	Rows           []InvoiceBalanceRow
}

type InvoiceBalanceRow struct {
	Number             string
	Kind               string
	TotalCents         int64
	CreditAppliedCents int64
}

// --- Allowlist ---

type WatchAddArgs struct {
	Kind       string // "bundle" | "binary"
	Identifier string
}
type WatchAddReply struct{}

type WatchRemoveArgs struct {
	Kind       string
	Identifier string
}
type WatchRemoveReply struct{}

type WatchListArgs struct{}
type WatchListReply struct {
	Items []WatchedItem
}
type WatchedItem struct {
	Kind       string
	Identifier string
}

// --- Projects ---

type ProjectAddArgs struct {
	Name        string
	CompanyName string // optional; empty = no company at creation
}
type ProjectAddReply struct{ ID int64 }

type ProjectListArgs struct{}
type ProjectListReply struct{ Items []Project }
type Project struct {
	ID          int64
	Name        string
	CompanyName string // empty if no company
	Paused      bool
}

type ProjectDeleteArgs struct{ Name string }
type ProjectDeleteReply struct{}

type ProjectPauseArgs struct{ Name string }
type ProjectPauseReply struct{}

type ProjectResumeArgs struct{ Name string }
type ProjectResumeReply struct{}

type ProjectPauseAllArgs struct{}
type ProjectPauseAllReply struct{ Count int64 }

type ProjectResumeAllArgs struct{}
type ProjectResumeAllReply struct{ Count int64 }

// --- Review ---

type PendingReviewArgs struct{ Limit int }
type PendingReviewReply struct{ Signatures []Signature }
type Signature struct {
	ObservationID int64
	Source        string
	BundleID      string
	WindowTitle   string
	BinaryName    string
	CWD           string
	// SpaceID is the herdr workspace the signal came from, "" for work not
	// under herdr. Observations fork by space, so two rows that are
	// otherwise byte-identical can appear for the same cwd in different
	// spaces; `atl review` must show this or the two are indistinguishable.
	SpaceID      string
	Ticks        int64
	LastSeenUnix int64
}

type TagSignatureArgs struct {
	ObservationID int64
	ProjectName   string
	CreateProject bool
	Rule          *ProposedRule
}
type ProposedRule struct {
	Priority         int64
	MatchBundleID    string
	MatchTitleSubstr string
	MatchBinaryName  string
	MatchCWDPrefix   string
}
type TagSignatureReply struct {
	RuleCreated   bool
	RuleID        int64
	TicksRetagged int64
}

type IgnoreSignatureArgs struct{ ObservationID int64 }
type IgnoreSignatureReply struct{}

// --- Rules ---

type RulesListArgs struct{}
type RulesListReply struct{ Items []Rule }
type Rule struct {
	ID               int64
	ProjectName      string
	Priority         int64
	MatchBundleID    string
	MatchTitleSubstr string
	MatchBinaryName  string
	MatchCWDPrefix   string
	MatchSpaceID     string
}

type RuleDeleteArgs struct{ ID int64 }
type RuleDeleteReply struct{}

type RuleAddArgs struct {
	ProjectName      string
	Priority         int64
	MatchBundleID    string
	MatchTitleSubstr string
	MatchBinaryName  string
	MatchCWDPrefix   string
	MatchSpaceID     string
}
type RuleAddReply struct{ ID int64 }

// --- Reporting ---

type ReportArgs struct {
	FromUnix int64
	ToUnix   int64
}
type ReportReply struct {
	Totals     map[string]int64
	Unassigned int64
	// Companies holds per-company deduped seconds over the report range:
	// COUNT(DISTINCT ts) per company, so a second worked on two projects of
	// one company appears once. Only Name and BillableSeconds are populated;
	// LastInvoiceUnix/Projects are Status concepts and stay zero here.
	Companies []CompanyTotals
}

// --- Summary ---

type SummaryArgs struct {
	FromUnix    int64
	ToUnix      int64
	ProjectName string // optional filter
	CompanyName string // optional filter
}
type SummaryReply struct {
	Companies         []SummaryCompany
	UnassignedSeconds int64
}
type SummaryCompany struct {
	Name     string
	Projects []SummaryProject
}
type SummaryProject struct {
	Name        string
	Seconds     int64
	CwdPrefixes []string // from cwd-prefix rules; may be empty if project has no cwd rules
}

// --- Companies ---

type CompanyAddArgs struct{ Name string }
type CompanyAddReply struct{ ID int64 }

type CompanyListArgs struct{}
type CompanyListReply struct{ Items []Company }
type Company struct {
	ID   int64
	Name string
}

type CompanyDeleteArgs struct {
	Name string
	// Force bypasses the guard that refuses to delete a company with any
	// invoices: companies.company_id -> invoices is ON DELETE CASCADE, so an
	// unguarded delete would vaporise any advance credit along with the row.
	Force bool
}
type CompanyDeleteReply struct{}

type ProjectSetCompanyArgs struct {
	ProjectName string
	CompanyName string // empty = unassign
}
type ProjectSetCompanyReply struct{}

type SetCompanyBillingArgs struct {
	Name        string
	BillingMode string
	Currency    string
	RateCents   int64
	BilledFrom  string
}
type SetCompanyBillingReply struct{}

// --- Transcript import ---

type TranscriptImportArgs struct{ FromUnix, ToUnix int64 }
type TranscriptImportReply struct{ Inserted int }

// HumanInputImport records the person's own prompts in [FromUnix, ToUnix)
// from the transcripts (no ticks), for nights the live watcher missed.
type HumanInputImportArgs struct{ FromUnix, ToUnix int64 }
type HumanInputImportReply struct{ Found int }

type SyncStatusArgs struct{}

type SyncStatusReply struct {
	Configured      bool
	Pending         int64
	LastSuccessUnix int64
	Error           string
}
