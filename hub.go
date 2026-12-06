package sponsors

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// SponsorMonthlyCents is the monthly sponsorship list price in USD cents ($149/month).
	SponsorMonthlyCents int64 = 14_900
	// SponsorYearlyCents is the yearly sponsorship list price in USD cents ($999/year).
	SponsorYearlyCents int64 = 99_900
	// SponsorBFMonthlyCents is the Black Friday first-month promotional price in USD cents ($99/month).
	SponsorBFMonthlyCents int64 = 9_900
	// SponsorBFSaleStartUnix is the Black Friday sale window start (2026-11-24T00:00:00Z).
	SponsorBFSaleStartUnix int64 = 1_795_478_400
	// SponsorBFSaleEndUnix is the Black Friday sale window end (2026-12-02T08:00:00Z).
	SponsorBFSaleEndUnix int64 = 1_796_198_400
	// DefaultPolarSponsorBFMonthlyDiscountID is the production Polar discount ID (SPONSORBF99).
	DefaultPolarSponsorBFMonthlyDiscountID = "e9f51e87-3f2e-4440-8154-a4d2df60679c"
	// DefaultSponsorCheckoutURL is the default checkout landing page linked from public feeds and READMEs.
	DefaultSponsorCheckoutURL = "https://www.kitze.io/sponsors"

	MaxSponsorSiteLen          = 100
	MaxSanitizedRefLen         = 64
	MinSponsorNameChars        = 2
	MaxSponsorNameChars        = 60
	MinSponsorDescriptionChars = 5
	MaxSponsorDescriptionChars = 160
)

var freemailPrefixes = []string{
	"gmail.",
	"googlemail.",
	"yahoo.",
	"ymail.",
	"hotmail.",
	"outlook.",
	"live.",
	"msn.",
	"icloud.",
	"me.",
	"mac.",
	"aol.",
	"proton.",
	"protonmail.",
	"pm.",
	"gmx.",
	"mail.",
	"yandex.",
	"zoho.",
	"hey.",
	"fastmail.",
	"tutanota.",
	"qq.",
	"163.",
}

// SponsorInterval is the billing interval for a master sponsor hub subscription plan.
type SponsorInterval string

const (
	IntervalMonthly SponsorInterval = "monthly"
	IntervalYearly  SponsorInterval = "yearly"
)

// ParseSponsorInterval parses "monthly" or "yearly" case-insensitively.
func ParseSponsorInterval(raw string) (SponsorInterval, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "monthly":
		return IntervalMonthly, true
	case "yearly":
		return IntervalYearly, true
	default:
		return "", false
	}
}

// AmountCents returns the standard pre-tax list price in USD cents for this interval.
func (i SponsorInterval) AmountCents() int64 {
	if i == IntervalYearly {
		return SponsorYearlyCents
	}
	return SponsorMonthlyCents
}

// Label returns the display price label ("$149/month" or "$999/year").
func (i SponsorInterval) Label() string {
	if i == IntervalYearly {
		return "$999/year"
	}
	return "$149/month"
}

// IncludesXShoutout reports whether the interval includes an X shout-out (yearly only).
func (i SponsorInterval) IncludesXShoutout() bool {
	return i == IntervalYearly
}

// SponsorPlanInfo is a public pricing entry serialized inside SponsorPlans.
type SponsorPlanInfo struct {
	AmountCents int64  `json:"amountCents"`
	Interval    string `json:"interval"`
	Label       string `json:"label"`
}

// SponsorPlans is the public plan catalog serialized under plans in PublicSponsorFeed.
type SponsorPlans struct {
	Monthly SponsorPlanInfo `json:"monthly"`
	Yearly  SponsorPlanInfo `json:"yearly"`
}

// DefaultSponsorPlans returns the canonical monthly & yearly plan catalog.
func DefaultSponsorPlans() SponsorPlans {
	return SponsorPlans{
		Monthly: SponsorPlanInfo{
			AmountCents: SponsorMonthlyCents,
			Interval:    "month",
			Label:       IntervalMonthly.Label(),
		},
		Yearly: SponsorPlanInfo{
			AmountCents: SponsorYearlyCents,
			Interval:    "year",
			Label:       IntervalYearly.Label(),
		},
	}
}

// PublicSponsorItem matches the GET /api/sponsors camelCase JSON contract.
type PublicSponsorItem struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	URL         string  `json:"url"`
	ImageURL    *string `json:"imageUrl"`
	Sponsored   bool    `json:"sponsored"`
}

// NewPublicSponsorItem constructs a PublicSponsorItem with Sponsored=true.
func NewPublicSponsorItem(id, name, description, targetURL string, imageURL *string) PublicSponsorItem {
	return PublicSponsorItem{
		ID:          id,
		Name:        name,
		Description: description,
		URL:         targetURL,
		ImageURL:    cloneStringPtr(imageURL),
		Sponsored:   true,
	}
}

// PublicSponsorFeed matches GET /api/sponsors?site=... camelCase JSON payload.
type PublicSponsorFeed struct {
	Checkout string              `json:"checkout"`
	Site     *string             `json:"site,omitempty"`
	Plans    SponsorPlans        `json:"plans"`
	Sponsors []PublicSponsorItem `json:"sponsors"`
}

// NewPublicSponsorFeed creates a PublicSponsorFeed populated with DefaultSponsorPlans.
func NewPublicSponsorFeed(checkout string, sponsors []PublicSponsorItem, site *string) PublicSponsorFeed {
	items := sponsors
	if items == nil {
		items = []PublicSponsorItem{}
	}
	return PublicSponsorFeed{
		Checkout: checkout,
		Site:     cloneStringPtr(site),
		Plans:    DefaultSponsorPlans(),
		Sponsors: items,
	}
}

// ValidateSponsorSite validates and normalizes a ?site= query parameter:
// trims whitespace, lowercases ASCII, strips a single leading "www.", enforces 1..=100 chars,
// and verifies each dot-separated label matches [a-z0-9](?:[a-z0-9-]*[a-z0-9])?.
func ValidateSponsorSite(raw string) (string, error) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	normalized := strings.TrimPrefix(lower, "www.")
	if normalized == "" || len(normalized) > MaxSponsorSiteLen {
		return "", invalidInputError(fmt.Sprintf("site must be 1..=%d characters", MaxSponsorSiteLen))
	}
	for _, label := range strings.Split(normalized, ".") {
		if len(label) == 0 {
			return "", invalidInputError("invalid site name")
		}
		first, last := label[0], label[len(label)-1]
		if !isLowerAlnum(first) || !isLowerAlnum(last) {
			return "", invalidInputError("invalid site name")
		}
		for i := 0; i < len(label); i++ {
			b := label[i]
			if !isLowerAlnum(b) && b != '-' {
				return "", invalidInputError("invalid site name")
			}
		}
	}
	return normalized, nil
}

// ValidateSponsorRepo validates a ?repo= query parameter matching ^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$.
func ValidateSponsorRepo(raw string) (string, error) {
	owner, repo, ok := strings.Cut(raw, "/")
	if !ok || owner == "" || repo == "" || strings.ContainsRune(repo, '/') {
		return "", invalidInputError("repo must be in 'owner/name' format")
	}
	for i := 0; i < len(owner); i++ {
		b := owner[i]
		if !isASCIIAlnum(b) && b != '-' {
			return "", invalidInputError("repo owner contains invalid characters")
		}
	}
	for i := 0; i < len(repo); i++ {
		b := repo[i]
		if !isASCIIAlnum(b) && b != '.' && b != '_' && b != '-' {
			return "", invalidInputError("repo name contains invalid characters")
		}
	}
	return raw, nil
}

// SanitizeRef trims whitespace, strips any char outside [A-Za-z0-9._\-/:@], truncates to 64 chars,
// and returns "" if nothing remains.
func SanitizeRef(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range trimmed {
		if count >= MaxSanitizedRefLen {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '-' || r == '/' || r == ':' || r == '@' {
			b.WriteRune(r)
			count++
		}
	}
	return b.String()
}

// ValidatePublicSponsorURL validates a public HTTPS sponsor URL: https://, <= 2048 bytes,
// no embedded credentials, no control chars, and a hostname containing at least one dot.
func ValidatePublicSponsorURL(raw string) (string, error) {
	parsed, err := ValidateHTTPSURL(raw)
	if err != nil {
		return "", invalidInputError(err.Error())
	}
	host := parsed.Hostname()
	if host == "" || !strings.ContainsRune(host, '.') {
		return "", invalidInputError("Use a public HTTPS website URL without credentials.")
	}
	return strings.TrimSpace(raw), nil
}

// IsOwnArtworkURL reports whether value is a content-addressed sponsor artwork URL under
// artworkPublicURL (<base>/sponsors/<24 hex>/<64 hex>.(webp|gif)).
func IsOwnArtworkURL(value, artworkPublicURL string) bool {
	base := strings.TrimSpace(artworkPublicURL)
	if base == "" {
		return false
	}
	prefix := strings.TrimRight(base, "/") + "/"
	if !strings.HasPrefix(value, prefix) {
		return false
	}
	return isValidArtworkKey(strings.TrimPrefix(value, prefix))
}

func isValidArtworkKey(key string) bool {
	rest, ok := strings.CutPrefix(key, "sponsors/")
	if !ok {
		return false
	}
	ownerHex, filename, ok := strings.Cut(rest, "/")
	if !ok || len(ownerHex) != 24 || !allLowerHex(ownerHex) {
		return false
	}
	fileHex, ext, ok := strings.Cut(filename, ".")
	if !ok || (ext != "webp" && ext != "gif") {
		return false
	}
	return len(fileHex) == 64 && allLowerHex(fileHex)
}

func allLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')) {
			return false
		}
	}
	return true
}

// IsSponsorAdConfigured returns true once both brand name and URL are non-empty.
func IsSponsorAdConfigured(name, targetURL string) bool {
	return strings.TrimSpace(name) != "" && strings.TrimSpace(targetURL) != ""
}

// IsSponsorBFSaleActive returns true when nowUnixSecs falls in the Black Friday sale window.
func IsSponsorBFSaleActive(nowUnixSecs int64) bool {
	return nowUnixSecs >= SponsorBFSaleStartUnix && nowUnixSecs < SponsorBFSaleEndUnix
}

// ConfiguredBFMonthlyDiscountID resolves the active Polar Black Friday monthly discount ID.
// Explicit wins ("off"/"none" case-insensitive disables); otherwise "production" defaults to
// DefaultPolarSponsorBFMonthlyDiscountID and "sandbox" returns "".
func ConfiguredBFMonthlyDiscountID(polarEnv, explicit string) string {
	val := strings.TrimSpace(explicit)
	if val != "" {
		if strings.EqualFold(val, "off") || strings.EqualFold(val, "none") {
			return ""
		}
		return val
	}
	if strings.EqualFold(strings.TrimSpace(polarEnv), "production") {
		return DefaultPolarSponsorBFMonthlyDiscountID
	}
	return ""
}

// RenderSponsorReadme renders the GitHub README sponsor Markdown/HTML table matching
// laravel-rust-sponsors byte-for-byte.
func RenderSponsorReadme(items []PublicSponsorItem, repo string) string {
	return RenderSponsorReadmeWithCheckout(items, repo, DefaultSponsorCheckoutURL)
}

// RenderSponsorReadmeWithCheckout renders the GitHub README sponsor table with a custom checkout CTA URL.
func RenderSponsorReadmeWithCheckout(items []PublicSponsorItem, repo, checkoutURL string) string {
	cells := make([]string, 0, len(items)+1)
	for _, sp := range items {
		href := escapeSponsorHTML(appendSponsorRef(sp.URL, repo))
		image := ""
		if sp.ImageURL != nil && *sp.ImageURL != "" {
			image = fmt.Sprintf(
				"      <a href=\"%s\"><img src=\"%s\" width=\"40\" alt=\"%s logo\"></a><br>\n",
				href,
				escapeSponsorHTML(*sp.ImageURL),
				escapeSponsorHTML(sp.Name),
			)
		}
		cells = append(cells, fmt.Sprintf(
			"%s      <strong><a href=\"%s\">%s</a></strong><br>\n      %s",
			image,
			href,
			escapeSponsorHTML(sp.Name),
			escapeSponsorHTML(sp.Description),
		))
	}

	checkout := escapeSponsorHTML(appendSponsorRef(checkoutURL, repo))
	cells = append(cells, fmt.Sprintf(
		"      <strong><a href=\"%s\">Your product here</a></strong><br>\n      Reach developers in every kitze repo.",
		checkout,
	))

	lines := []string{"<h3>Sponsors</h3>", "<table>"}
	for start := 0; start < len(cells); start += 3 {
		end := start + 3
		if end > len(cells) {
			end = len(cells)
		}
		row := cells[start:end]
		lines = append(lines, "  <tr>")
		for idx, cell := range row {
			remaining := 1
			if len(row) < 3 && idx == len(row)-1 {
				remaining = 4 - len(row)
			}
			width := "33%"
			switch remaining {
			case 3:
				width = "100%"
			case 2:
				width = "67%"
			}
			colspan := ""
			if remaining > 1 {
				colspan = fmt.Sprintf(" colspan=\"%d\"", remaining)
			}
			lines = append(lines, fmt.Sprintf("    <td width=\"%s\"%s valign=\"top\">", width, colspan))
			lines = append(lines, cell)
			lines = append(lines, "    </td>")
		}
		lines = append(lines, "  </tr>")
	}
	lines = append(lines, "</table>")
	return strings.Join(lines, "\n") + "\n"
}

func escapeSponsorHTML(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for _, ch := range value {
		switch ch {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&#39;")
		default:
			b.WriteRune(ch)
		}
	}
	return b.String()
}

func appendSponsorRef(rawURL, repo string) string {
	if repo == "" {
		return rawURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return rawURL
	}
	q := parsed.Query()
	q.Add("ref", repo)
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

// SponsorProducts holds Polar product IDs and optional Black Friday discount ID used to verify order entitlement.
type SponsorProducts struct {
	Monthly             string `json:"monthly,omitempty"`
	Yearly              string `json:"yearly,omitempty"`
	BFMonthlyDiscountID string `json:"bfMonthlyDiscountId,omitempty"`
}

// SponsorOrderInput is the subset of Polar order fields evaluated by CheckSponsorEntitlement.
type SponsorOrderInput struct {
	ProductID   string `json:"productId,omitempty"`
	Currency    string `json:"currency,omitempty"`
	DiscountID  string `json:"discountId,omitempty"`
	NetAmount   *int64 `json:"netAmount,omitempty"`
	TaxAmount   *int64 `json:"taxAmount,omitempty"`
	TotalAmount *int64 `json:"totalAmount,omitempty"`
}

// PreTaxAmount computes the pre-tax order amount preferring NetAmount, then TotalAmount - TaxAmount.
func (o SponsorOrderInput) PreTaxAmount() *int64 {
	return SponsorOrderPreTaxAmountWithNet(o.NetAmount, o.TotalAmount, o.TaxAmount)
}

// SponsorEntitlementRejection identifies why a Polar order did not entitle a sponsorship.
type SponsorEntitlementRejection string

const (
	RejectionUnknownProduct   SponsorEntitlementRejection = "unknown-product"
	RejectionAmountMismatch   SponsorEntitlementRejection = "amount-mismatch"
	RejectionCurrencyMismatch SponsorEntitlementRejection = "currency-mismatch"
)

// SponsorEntitlement is the result of verifying whether a paid Polar order entitles a sponsor row.
type SponsorEntitlement struct {
	Entitled  bool
	Interval  SponsorInterval
	Rejection SponsorEntitlementRejection
}

// SponsorOrderPreTaxAmount computes pre-tax amount from totalAmount and optional taxAmount.
func SponsorOrderPreTaxAmount(totalAmount, taxAmount *int64) *int64 {
	if totalAmount == nil {
		return nil
	}
	val := *totalAmount
	if taxAmount != nil {
		val -= *taxAmount
	}
	return &val
}

// SponsorOrderPreTaxAmountWithNet prefers Polar's netAmount, falling back to totalAmount - taxAmount.
func SponsorOrderPreTaxAmountWithNet(netAmount, totalAmount, taxAmount *int64) *int64 {
	if netAmount != nil {
		v := *netAmount
		return &v
	}
	return SponsorOrderPreTaxAmount(totalAmount, taxAmount)
}

// SponsorIntervalFromProduct maps a Polar product ID to a SponsorInterval.
func SponsorIntervalFromProduct(productID string, products SponsorProducts) (SponsorInterval, bool) {
	if productID == "" {
		return "", false
	}
	if products.Yearly != "" && products.Yearly == productID {
		return IntervalYearly, true
	}
	if products.Monthly != "" && products.Monthly == productID {
		return IntervalMonthly, true
	}
	return "", false
}

// CheckSponsorEntitlement checks whether a paid Polar order entitles a sponsor row:
// 1. product_id matches yearly or monthly product
// 2. pre-tax amount equals plan list price, OR SponsorBFMonthlyCents for monthly with exact discount ID
// 3. currency (trimmed, case-insensitive) is "usd"
func CheckSponsorEntitlement(order SponsorOrderInput, products SponsorProducts) SponsorEntitlement {
	interval, ok := SponsorIntervalFromProduct(order.ProductID, products)
	if !ok {
		return SponsorEntitlement{Rejection: RejectionUnknownProduct}
	}

	preTax := order.PreTaxAmount()
	amountOK := false
	if preTax != nil {
		if *preTax == interval.AmountCents() {
			amountOK = true
		} else if interval == IntervalMonthly && *preTax == SponsorBFMonthlyCents {
			if products.BFMonthlyDiscountID != "" && order.DiscountID == products.BFMonthlyDiscountID {
				amountOK = true
			}
		}
	}
	if !amountOK {
		return SponsorEntitlement{Rejection: RejectionAmountMismatch}
	}

	if !strings.EqualFold(strings.TrimSpace(order.Currency), "usd") {
		return SponsorEntitlement{Rejection: RejectionCurrencyMismatch}
	}

	return SponsorEntitlement{
		Entitled: true,
		Interval: interval,
	}
}

// PendingSponsorChanges represents a queued self-serve ad edit awaiting admin moderation.
type PendingSponsorChanges struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	URL         string  `json:"url"`
	ImageURL    *string `json:"imageUrl"`
}

// Validate trims and validates all fields of PendingSponsorChanges.
func (p PendingSponsorChanges) Validate(artworkPublicURL string) (PendingSponsorChanges, error) {
	name, err := validateAdText("name", p.Name, MinSponsorNameChars, MaxSponsorNameChars)
	if err != nil {
		return PendingSponsorChanges{}, err
	}
	desc, err := validateAdText("description", p.Description, MinSponsorDescriptionChars, MaxSponsorDescriptionChars)
	if err != nil {
		return PendingSponsorChanges{}, err
	}
	u, err := ValidatePublicSponsorURL(p.URL)
	if err != nil {
		return PendingSponsorChanges{}, err
	}
	var img *string
	if p.ImageURL != nil {
		validImg, err := validateAdImageURL(*p.ImageURL, artworkPublicURL)
		if err != nil {
			return PendingSponsorChanges{}, err
		}
		img = &validImg
	}
	return PendingSponsorChanges{
		Name:        name,
		Description: desc,
		URL:         u,
		ImageURL:    img,
	}, nil
}

// ToJSON validates and serializes PendingSponsorChanges as compact JSON.
func (p PendingSponsorChanges) ToJSON(artworkPublicURL string) (string, error) {
	validated, err := p.Validate(artworkPublicURL)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(validated)
	if err != nil {
		return "", invalidInputError(fmt.Sprintf("failed to serialize pending sponsor changes: %v", err))
	}
	return string(raw), nil
}

// ParsePendingSponsorChangesJSON strictly decodes (disallowing unknown fields) and validates JSON.
func ParsePendingSponsorChangesJSON(raw, artworkPublicURL string) (PendingSponsorChanges, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var parsed PendingSponsorChanges
	if err := dec.Decode(&parsed); err != nil {
		return PendingSponsorChanges{}, invalidInputError(fmt.Sprintf("invalid pending sponsor changes JSON: %v", err))
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return PendingSponsorChanges{}, invalidInputError("pending sponsor changes must contain a single JSON object")
	}
	return parsed.Validate(artworkPublicURL)
}

// ParseOptionalPendingSponsorChangesJSON is the fault-tolerant parser returning nil if empty/invalid.
func ParseOptionalPendingSponsorChangesJSON(raw, artworkPublicURL string) *PendingSponsorChanges {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parsed, err := ParsePendingSponsorChangesJSON(raw, artworkPublicURL)
	if err != nil {
		return nil
	}
	return &parsed
}

func validateAdText(field, raw string, minChars, maxChars int) (string, error) {
	trimmed := strings.TrimSpace(raw)
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", invalidInputError(fmt.Sprintf("%s must not contain control characters", field))
		}
	}
	count := utf8.RuneCountInString(trimmed)
	if count < minChars || count > maxChars {
		return "", invalidInputError(fmt.Sprintf("%s must be %d..=%d characters", field, minChars, maxChars))
	}
	return trimmed, nil
}

func validateAdImageURL(raw, artworkPublicURL string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxURLBytes || hasASCIIControl(trimmed) {
		return "", invalidInputError("Use a public HTTPS image URL or upload an image.")
	}
	if _, err := ValidatePublicSponsorURL(trimmed); err == nil || IsOwnArtworkURL(trimmed, artworkPublicURL) {
		return trimmed, nil
	}
	return "", invalidInputError("Use a public HTTPS image URL or upload an image.")
}

// CheckoutPrefill holds prefilled brand name and URL derived from Polar checkout details.
type CheckoutPrefill struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// PrefillFromCheckout derives brand name and website from Polar checkout fields,
// never prefilling freemail domains.
func PrefillFromCheckout(billingName, customerName, email string) CheckoutPrefill {
	rawName := billingName
	if rawName == "" {
		rawName = customerName
	}
	rawName = strings.TrimSpace(rawName)
	var nameBuf strings.Builder
	count := 0
	for _, r := range rawName {
		if count >= MaxSponsorNameChars {
			break
		}
		nameBuf.WriteRune(r)
		count++
	}

	domain := ""
	if _, d, ok := strings.Cut(email, "@"); ok {
		domain = strings.ToLower(strings.TrimSpace(d))
	}

	isFreemail := false
	for _, prefix := range freemailPrefixes {
		if strings.HasPrefix(domain, prefix) {
			isFreemail = true
			break
		}
	}

	siteURL := ""
	if domain != "" && strings.ContainsRune(domain, '.') && !isFreemail {
		siteURL = "https://" + domain
	}

	return CheckoutPrefill{
		Name: nameBuf.String(),
		URL:  siteURL,
	}
}

func isLowerAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func isASCIIAlnum(b byte) bool {
	return isLowerAlnum(b) || (b >= 'A' && b <= 'Z')
}
