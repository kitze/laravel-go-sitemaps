package sitemaps

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxURLsPerSitemap is the sitemaps.org 0.9 limit on <url> or <sitemap> entries per file.
	MaxURLsPerSitemap = 50_000
	// MaxImagesPerURL is Google's Image Sitemap limit on <image:image> entries per <url>.
	MaxImagesPerURL = 1_000
	// MaxSitemapBytes is the sitemaps.org 50 MiB uncompressed UTF-8 document byte cap.
	MaxSitemapBytes = 52_428_800
	// MaxURLLength is the exclusive upper bound on <loc> byte length per sitemaps.org (< 2048).
	MaxURLLength = 2048
	// MaxImageMetadataBytes caps <image:title> and <image:caption> metadata length.
	MaxImageMetadataBytes = 512

	sitemapXMLNS        = "http://www.sitemaps.org/schemas/sitemap/0.9"
	imageXMLNS          = "http://www.google.com/schemas/sitemap-image/1.1"
	urlsetCloseTag      = "</urlset>\n"
	sitemapIndexClose   = "</sitemapindex>\n"
	maxInitialXMLBuffer = 1024 * 1024
)

// ChangeFreq represents standard sitemaps.org <changefreq> values.
type ChangeFreq string

const (
	ChangeFreqAlways  ChangeFreq = "always"
	ChangeFreqHourly  ChangeFreq = "hourly"
	ChangeFreqDaily   ChangeFreq = "daily"
	ChangeFreqWeekly  ChangeFreq = "weekly"
	ChangeFreqMonthly ChangeFreq = "monthly"
	ChangeFreqYearly  ChangeFreq = "yearly"
	ChangeFreqNever   ChangeFreq = "never"
)

// IsValid reports whether f is a recognized sitemaps.org <changefreq> token.
func (f ChangeFreq) IsValid() bool {
	switch f {
	case ChangeFreqAlways, ChangeFreqHourly, ChangeFreqDaily, ChangeFreqWeekly, ChangeFreqMonthly, ChangeFreqYearly, ChangeFreqNever:
		return true
	default:
		return false
	}
}

// SitemapImage represents a Google Image Sitemap <image:image> entry.
type SitemapImage struct {
	Loc     string
	Title   string
	Caption string
}

// SitemapURL represents a single <url> entry in an XML sitemap.
type SitemapURL struct {
	Loc        string
	Lastmod    string
	ChangeFreq ChangeFreq
	Priority   *float32
	Images     []SitemapImage
}

// PriorityPtr is a convenience helper returning a pointer to a float32 priority.
func PriorityPtr(v float32) *float32 { return &v }

// SitemapIndexEntry represents a <sitemap> entry inside a <sitemapindex>.
type SitemapIndexEntry struct {
	Loc     string
	Lastmod string
}

func isXML10SafeRune(r rune) bool {
	return r == '\t' || r == '\n' || r == '\r' || (!unicode.IsControl(r) && r != '\uFFFE' && r != '\uFFFF')
}

func writeEscapedXML(b *strings.Builder, input string) {
	for _, r := range input {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			if isXML10SafeRune(r) {
				b.WriteRune(r)
			}
		}
	}
}

func escapedXMLLen(input string) int {
	n := 0
	for _, r := range input {
		switch r {
		case '&':
			n += len("&amp;")
		case '<':
			n += len("&lt;")
		case '>':
			n += len("&gt;")
		case '"':
			n += len("&quot;")
		case '\'':
			n += len("&apos;")
		default:
			if isXML10SafeRune(r) {
				n += utf8.RuneLen(r)
			}
		}
	}
	return n
}

const (
	xmlDeclLine        = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n"
	urlsetOpenBase     = "<urlset xmlns=\"" + sitemapXMLNS + "\">\n"
	urlsetImageNSAttr  = " xmlns:image=\"" + imageXMLNS + "\""
	sitemapIndexOpen   = "<sitemapindex xmlns=\"" + sitemapXMLNS + "\">\n"
	urlsetBaseOverhead = len(xmlDeclLine) + len(urlsetOpenBase) + len(urlsetCloseTag)
	indexBaseOverhead  = len(xmlDeclLine) + len(sitemapIndexOpen) + len(sitemapIndexClose)
)

// EscapeXML strictly escapes text for XML 1.0 text nodes, stripping disallowed C0/C1 control
// characters and XML 1.0 illegal noncharacters (U+FFFE, U+FFFF).
func EscapeXML(input string) string {
	var b strings.Builder
	b.Grow(len(input) + 16)
	writeEscapedXML(&b, input)
	return b.String()
}

func sameOrigin(a, b *url.URL) bool {
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return ""
}

func parseAndResolveURL(baseURL *url.URL, raw string) (*url.URL, error) {
	if hasControlOrIllegalUnicode(raw) {
		return nil, wrapError(ErrInvalidURL, "URL must not contain control or illegal Unicode characters", nil)
	}
	if strings.Contains(raw, `\`) {
		return nil, wrapError(ErrInvalidURL, "URL must not contain backslashes", nil)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, wrapError(ErrInvalidURL, "URL must not be empty", nil)
	}
	if strings.HasPrefix(trimmed, "//") {
		return nil, wrapError(ErrInvalidURL, "protocol-relative URLs are not permitted", nil)
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, wrapError(ErrInvalidURL, "invalid URL syntax", err)
	}

	var resolved *url.URL
	if parsed.Scheme != "" {
		scheme := strings.ToLower(parsed.Scheme)
		if scheme != "http" && scheme != "https" {
			return nil, wrapError(ErrInvalidURL, fmt.Sprintf("disallowed URL scheme %q; only http and https are allowed", parsed.Scheme), nil)
		}
		if parsed.Hostname() == "" {
			return nil, wrapError(ErrInvalidURL, "absolute URL must include a host", nil)
		}
		resolved = parsed
	} else {
		// Reject scheme-like prefixes before path/query/fragment delimiters (e.g. "foo:bar").
		delim := strings.IndexAny(trimmed, "/?#")
		prefix := trimmed
		if delim >= 0 {
			prefix = trimmed[:delim]
		}
		if strings.Contains(prefix, ":") {
			return nil, wrapError(ErrInvalidURL, "disallowed or malformed relative URL", nil)
		}
		resolved = baseURL.ResolveReference(parsed)
	}

	scheme := strings.ToLower(resolved.Scheme)
	if (scheme != "http" && scheme != "https") || resolved.Hostname() == "" {
		return nil, wrapError(ErrInvalidURL, "resolved URL must use http or https with a valid host", nil)
	}
	if resolved.User != nil {
		return nil, wrapError(ErrInvalidURL, "URL must not contain userinfo credentials", nil)
	}
	if resolved.Fragment != "" || strings.Contains(trimmed, "#") {
		return nil, wrapError(ErrInvalidURL, "URL must not contain a fragment", nil)
	}
	resolved.Scheme = scheme
	resolved.Host = strings.ToLower(resolved.Host)
	if resolved.Path == "" {
		resolved.Path = "/"
	}
	normQuery, err := normalizeRawQuery(resolved.RawQuery)
	if err != nil {
		return nil, wrapError(ErrInvalidURL, err.Error(), nil)
	}
	resolved.RawQuery = normQuery
	return resolved, nil
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isRFC3986QueryChar(b byte) bool {
	if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '-', '.', '_', '~',
		'!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=',
		':', '@',
		'/', '?':
		return true
	}
	return false
}

// normalizeRawQuery validates percent-encoding in raw and percent-encodes any characters not
// permitted literally in an RFC 3986 query component, preserving existing valid percent-escapes,
// parameter order, repeated parameters, and literal '+' semantics.
func normalizeRawQuery(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	const upperHex = "0123456789ABCDEF"
	var b strings.Builder
	needsWrite := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '%' {
			if i+2 >= len(raw) || !isHexDigit(raw[i+1]) || !isHexDigit(raw[i+2]) {
				return "", fmt.Errorf("malformed percent-encoding in query string")
			}
			if needsWrite {
				b.WriteString(raw[i : i+3])
			}
			i += 2
			continue
		}
		if isRFC3986QueryChar(c) {
			if needsWrite {
				b.WriteByte(c)
			}
			continue
		}
		if !needsWrite {
			b.Grow(len(raw) + 16)
			b.WriteString(raw[:i])
			needsWrite = true
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0F])
	}
	if !needsWrite {
		return raw, nil
	}
	return b.String(), nil
}

// ResolveAndValidateURL resolves a relative path or validates an absolute http(s) URL against baseURL,
// enforcing same-origin pinning, no control chars/backslashes/credentials/fragments, and < 2048 bytes.
func ResolveAndValidateURL(baseURL *url.URL, raw string) (string, error) {
	resolved, err := parseAndResolveURL(baseURL, raw)
	if err != nil {
		return "", err
	}
	if !sameOrigin(resolved, baseURL) {
		return "", wrapError(ErrInvalidURL, "URL origin does not match configured base URL origin", nil)
	}
	finalStr := resolved.String()
	if len(finalStr) >= MaxURLLength {
		return "", wrapError(ErrInvalidURL, fmt.Sprintf("URL length %d must be less than %d bytes", len(finalStr), MaxURLLength), nil)
	}
	return finalStr, nil
}

func resolveAndValidateImageURL(baseURL *url.URL, allowedHosts map[string]struct{}, raw string) (string, error) {
	resolved, err := parseAndResolveURL(baseURL, raw)
	if err != nil {
		return "", err
	}
	allowed := sameOrigin(resolved, baseURL)
	if !allowed {
		host := strings.ToLower(resolved.Hostname())
		_, okHost := allowedHosts[host]
		if !okHost && strings.Contains(host, ":") {
			_, okHost = allowedHosts["["+host+"]"]
		}
		okHostPort := false
		if resolved.Port() != "" {
			_, okHostPort = allowedHosts[hostWithOptionalPort(resolved)]
		}
		allowed = okHost || okHostPort
	}
	if !allowed {
		return "", wrapError(ErrInvalidURL, "image URL origin does not match base URL or any allowed image host", nil)
	}
	finalStr := resolved.String()
	if len(finalStr) >= MaxURLLength {
		return "", wrapError(ErrInvalidURL, fmt.Sprintf("image URL length %d must be less than %d bytes", len(finalStr), MaxURLLength), nil)
	}
	return finalStr, nil
}

// ValidateLastmod validates and normalizes a W3C Datetime string (YYYY-MM-DD or
// YYYY-MM-DDTHH:MM[:SS[.frac]](Z|±HH:MM)), normalizing lowercase t/z to T/Z.
func ValidateLastmod(raw string) (string, error) {
	if hasControlOrIllegalUnicode(raw) {
		return "", wrapError(ErrInvalidLastmod, "contains control or illegal characters", nil)
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 10 || len(trimmed) > 64 {
		return "", wrapError(ErrInvalidLastmod, "invalid length", nil)
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] > 0x7f {
			return "", wrapError(ErrInvalidLastmod, "non-ASCII characters", nil)
		}
	}

	year, ok := parseUintDigits(trimmed[0:4])
	if !ok || year == 0 || trimmed[4] != '-' {
		return "", wrapError(ErrInvalidLastmod, "invalid year", nil)
	}
	month, ok := parseUintDigits(trimmed[5:7])
	if !ok || trimmed[7] != '-' {
		return "", wrapError(ErrInvalidLastmod, "invalid month", nil)
	}
	day, ok := parseUintDigits(trimmed[8:10])
	if !ok || month < 1 || month > 12 || day < 1 || day > daysInMonth(year, month) {
		return "", wrapError(ErrInvalidLastmod, "calendar date out of range", nil)
	}
	if len(trimmed) == 10 {
		return trimmed, nil
	}

	if trimmed[10] != 'T' && trimmed[10] != 't' {
		return "", wrapError(ErrInvalidLastmod, "expected 'T' date-time separator", nil)
	}
	if len(trimmed) < 17 {
		return "", wrapError(ErrInvalidLastmod, "incomplete datetime", nil)
	}
	hour, ok := parseUintDigits(trimmed[11:13])
	if !ok || trimmed[13] != ':' {
		return "", wrapError(ErrInvalidLastmod, "invalid hour", nil)
	}
	minute, ok := parseUintDigits(trimmed[14:16])
	if !ok || hour > 23 || minute > 59 {
		return "", wrapError(ErrInvalidLastmod, "time out of range", nil)
	}

	pos := 16
	hasSeconds := false
	if pos < len(trimmed) && trimmed[pos] == ':' {
		hasSeconds = true
		if pos+3 > len(trimmed) {
			return "", wrapError(ErrInvalidLastmod, "incomplete seconds", nil)
		}
		second, ok := parseUintDigits(trimmed[pos+1 : pos+3])
		if !ok || second > 59 {
			return "", wrapError(ErrInvalidLastmod, "second out of range", nil)
		}
		pos += 3
		if pos < len(trimmed) && trimmed[pos] == '.' {
			pos++
			fracStart := pos
			for pos < len(trimmed) && trimmed[pos] >= '0' && trimmed[pos] <= '9' {
				pos++
			}
			fracLen := pos - fracStart
			if fracLen == 0 || fracLen > 9 {
				return "", wrapError(ErrInvalidLastmod, "invalid fractional seconds", nil)
			}
		}
	}

	tz := trimmed[pos:]
	switch {
	case tz == "Z" || tz == "z":
		tz = "Z"
	case len(tz) == 6 && (tz[0] == '+' || tz[0] == '-') && tz[3] == ':':
		tzH, ok1 := parseUintDigits(tz[1:3])
		tzM, ok2 := parseUintDigits(tz[4:6])
		if !ok1 || !ok2 || tzH > 14 || tzM > 59 || (tzH == 14 && tzM != 0) {
			return "", wrapError(ErrInvalidLastmod, "timezone offset out of range", nil)
		}
	default:
		return "", wrapError(ErrInvalidLastmod, "missing or invalid timezone designator", nil)
	}

	var out strings.Builder
	out.Grow(len(trimmed) + 3)
	out.WriteString(trimmed[:10])
	out.WriteByte('T')
	out.WriteString(trimmed[11:pos])
	if !hasSeconds {
		out.WriteString(":00")
	}
	out.WriteString(tz)
	return out.String(), nil
}

func parseUintDigits(s string) (uint32, bool) {
	if len(s) == 0 {
		return 0, false
	}
	var val uint32
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		val = val*10 + uint32(s[i]-'0')
	}
	return val, true
}

func isLeapYear(y uint32) bool {
	return (y%4 == 0 && y%100 != 0) || y%400 == 0
}

func daysInMonth(y, m uint32) uint32 {
	switch m {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if isLeapYear(y) {
			return 29
		}
		return 28
	default:
		return 0
	}
}

// ValidatePriority validates a sitemaps.org priority value in 0.0..=1.0 and formats it to 1-2 decimal places.
func ValidatePriority(p float32) (string, error) {
	f64 := float64(p)
	if math.IsNaN(f64) || math.IsInf(f64, 0) || f64 < 0.0 || f64 > 1.0 {
		return "", wrapError(ErrInvalidPriority, strconv.FormatFloat(f64, 'g', -1, 32), nil)
	}
	hundredths := int(math.Round(f64 * 100.0))
	if hundredths%10 == 0 {
		return fmt.Sprintf("%d.%d", hundredths/100, (hundredths%100)/10), nil
	}
	return fmt.Sprintf("%d.%02d", hundredths/100, hundredths%100), nil
}

func validateImageMetadata(field, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > MaxImageMetadataBytes {
		return "", wrapError(ErrInvalidInput, fmt.Sprintf("image %s length %d exceeds maximum %d bytes", field, len(trimmed), MaxImageMetadataBytes), nil)
	}
	return trimmed, nil
}

type validatedImage struct {
	loc     string
	title   string
	caption string
}

type validatedURL struct {
	loc        string
	lastmod    string
	changefreq ChangeFreq
	priority   string
	images     []validatedImage
}

// SitemapBuilder builds a spec-compliant XML <urlset> document with origin pinning,
// Google Image Sitemap support, and sitemaps.org count & 50 MiB byte limits.
type SitemapBuilder struct {
	baseURL           *url.URL
	allowedImageHosts map[string]struct{}
	entries           []validatedURL
	hasImages         bool
	estimatedBytes    int
}

// NewBuilder creates a SitemapBuilder pinned to the origin baseURL.
func NewBuilder(baseURL string) (*SitemapBuilder, error) {
	parsed, err := ValidateBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	return &SitemapBuilder{
		baseURL:           parsed,
		allowedImageHosts: make(map[string]struct{}),
		estimatedBytes:    urlsetBaseOverhead,
	}, nil
}

// BuilderFromConfig creates a SitemapBuilder from Config.
func BuilderFromConfig(cfg *Config) (*SitemapBuilder, error) {
	base, err := cfg.ResolvedBaseURL()
	if err != nil {
		return nil, err
	}
	b := &SitemapBuilder{
		baseURL:           base,
		allowedImageHosts: make(map[string]struct{}),
		estimatedBytes:    urlsetBaseOverhead,
	}
	for _, h := range cfg.ParsedAllowedImageHosts() {
		b.AllowImageHost(h)
	}
	return b, nil
}

// AllowImageHost permits an external CDN hostname (e.g. "cdn.example.com") in <image:loc>.
func (b *SitemapBuilder) AllowImageHost(host string) *SitemapBuilder {
	norm := strings.ToLower(strings.TrimSpace(host))
	if norm == "" || hasControlOrIllegalUnicode(norm) || strings.ContainsAny(norm, " \t\r\n/\\?#") {
		return b
	}
	b.allowedImageHosts[norm] = struct{}{}
	return b
}

func (b *SitemapBuilder) Len() int { return len(b.entries) }

// Add validates and appends one SitemapURL entry.
func (b *SitemapBuilder) Add(entry SitemapURL) error {
	if len(b.entries) >= MaxURLsPerSitemap {
		return wrapError(ErrTooManyURLs, fmt.Sprintf("%d exceeds maximum of %d", len(b.entries)+1, MaxURLsPerSitemap), nil)
	}
	if len(entry.Images) > MaxImagesPerURL {
		return wrapError(ErrTooManyImages, fmt.Sprintf("%d exceeds maximum of %d", len(entry.Images), MaxImagesPerURL), nil)
	}
	loc, err := ResolveAndValidateURL(b.baseURL, entry.Loc)
	if err != nil {
		return err
	}
	var lastmod string
	if strings.TrimSpace(entry.Lastmod) != "" {
		lastmod, err = ValidateLastmod(entry.Lastmod)
		if err != nil {
			return err
		}
	}
	if entry.ChangeFreq != "" && !entry.ChangeFreq.IsValid() {
		return wrapError(ErrInvalidInput, fmt.Sprintf("invalid changefreq %q", entry.ChangeFreq), nil)
	}
	var priority string
	if entry.Priority != nil {
		priority, err = ValidatePriority(*entry.Priority)
		if err != nil {
			return err
		}
	}

	entryBytes := len("  <url>\n    <loc>") + escapedXMLLen(loc) + len("</loc>\n") + len("  </url>\n")
	if lastmod != "" {
		entryBytes += len("    <lastmod>") + escapedXMLLen(lastmod) + len("</lastmod>\n")
	}
	if entry.ChangeFreq != "" {
		entryBytes += len("    <changefreq>") + len(entry.ChangeFreq) + len("</changefreq>\n")
	}
	if priority != "" {
		entryBytes += len("    <priority>") + len(priority) + len("</priority>\n")
	}
	nsDelta := 0
	if !b.hasImages && len(entry.Images) > 0 {
		nsDelta = len(urlsetImageNSAttr)
	}
	if b.estimatedBytes+nsDelta+entryBytes > MaxSitemapBytes {
		return wrapError(ErrDocumentTooLarge, fmt.Sprintf("%d exceeds %d bytes", b.estimatedBytes+nsDelta+entryBytes, MaxSitemapBytes), nil)
	}

	var imgs []validatedImage
	for _, img := range entry.Images {
		imgLoc, err := resolveAndValidateImageURL(b.baseURL, b.allowedImageHosts, img.Loc)
		if err != nil {
			return err
		}
		title, err := validateImageMetadata("title", img.Title)
		if err != nil {
			return err
		}
		caption, err := validateImageMetadata("caption", img.Caption)
		if err != nil {
			return err
		}
		imgBytes := len("    <image:image>\n      <image:loc>") + escapedXMLLen(imgLoc) + len("</image:loc>\n") + len("    </image:image>\n")
		if title != "" {
			imgBytes += len("      <image:title>") + escapedXMLLen(title) + len("</image:title>\n")
		}
		if caption != "" {
			imgBytes += len("      <image:caption>") + escapedXMLLen(caption) + len("</image:caption>\n")
		}
		entryBytes += imgBytes
		if b.estimatedBytes+nsDelta+entryBytes > MaxSitemapBytes {
			return wrapError(ErrDocumentTooLarge, fmt.Sprintf("%d exceeds %d bytes", b.estimatedBytes+nsDelta+entryBytes, MaxSitemapBytes), nil)
		}
		imgs = append(imgs, validatedImage{loc: imgLoc, title: title, caption: caption})
	}
	if len(imgs) > 0 {
		b.hasImages = true
	}
	b.estimatedBytes += nsDelta + entryBytes

	b.entries = append(b.entries, validatedURL{
		loc:        loc,
		lastmod:    lastmod,
		changefreq: entry.ChangeFreq,
		priority:   priority,
		images:     imgs,
	})
	return nil
}

// AddAll validates and appends all entries, stopping at the first invalid entry.
func (b *SitemapBuilder) AddAll(entries []SitemapURL) error {
	for _, e := range entries {
		if err := b.Add(e); err != nil {
			return err
		}
	}
	return nil
}

// Build serializes the sitemap to UTF-8 XML 1.0, enforcing the 50 MiB sitemaps.org byte limit.
func (b *SitemapBuilder) Build() (string, error) {
	return b.BuildWithMaxBytes(MaxSitemapBytes)
}

// BuildWithMaxBytes serializes the sitemap enforcing an explicit byte budget (including closing tag).
func (b *SitemapBuilder) BuildWithMaxBytes(maxBytes int) (string, error) {
	if len(b.entries) == 0 {
		return "", wrapError(ErrEmptySitemap, "sitemap must contain at least one URL entry", nil)
	}
	reserve := min(128+len(b.entries)*140, maxInitialXMLBuffer, maxBytes)
	var xml strings.Builder
	if reserve > 0 {
		xml.Grow(reserve)
	}

	xml.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	if b.hasImages {
		fmt.Fprintf(&xml, "<urlset xmlns=%q xmlns:image=%q>\n", sitemapXMLNS, imageXMLNS)
	} else {
		fmt.Fprintf(&xml, "<urlset xmlns=%q>\n", sitemapXMLNS)
	}

	if xml.Len()+len(urlsetCloseTag) > maxBytes {
		return "", wrapError(ErrDocumentTooLarge, fmt.Sprintf("%d exceeds %d bytes", xml.Len()+len(urlsetCloseTag), maxBytes), nil)
	}

	for _, entry := range b.entries {
		xml.WriteString("  <url>\n    <loc>")
		writeEscapedXML(&xml, entry.loc)
		xml.WriteString("</loc>\n")
		if entry.lastmod != "" {
			xml.WriteString("    <lastmod>")
			writeEscapedXML(&xml, entry.lastmod)
			xml.WriteString("</lastmod>\n")
		}
		if entry.changefreq != "" {
			xml.WriteString("    <changefreq>")
			xml.WriteString(string(entry.changefreq))
			xml.WriteString("</changefreq>\n")
		}
		if entry.priority != "" {
			xml.WriteString("    <priority>")
			xml.WriteString(entry.priority)
			xml.WriteString("</priority>\n")
		}
		for _, img := range entry.images {
			xml.WriteString("    <image:image>\n      <image:loc>")
			writeEscapedXML(&xml, img.loc)
			xml.WriteString("</image:loc>\n")
			if img.title != "" {
				xml.WriteString("      <image:title>")
				writeEscapedXML(&xml, img.title)
				xml.WriteString("</image:title>\n")
			}
			if img.caption != "" {
				xml.WriteString("      <image:caption>")
				writeEscapedXML(&xml, img.caption)
				xml.WriteString("</image:caption>\n")
			}
			xml.WriteString("    </image:image>\n")
			if xml.Len()+len(urlsetCloseTag) > maxBytes {
				return "", wrapError(ErrDocumentTooLarge, fmt.Sprintf("%d exceeds %d bytes", xml.Len()+len(urlsetCloseTag), maxBytes), nil)
			}
		}
		xml.WriteString("  </url>\n")
		if xml.Len()+len(urlsetCloseTag) > maxBytes {
			return "", wrapError(ErrDocumentTooLarge, fmt.Sprintf("%d exceeds %d bytes", xml.Len()+len(urlsetCloseTag), maxBytes), nil)
		}
	}

	xml.WriteString(urlsetCloseTag)
	return xml.String(), nil
}

// SitemapIndexBuilder builds a spec-compliant XML <sitemapindex> document.
type SitemapIndexBuilder struct {
	baseURL        *url.URL
	entries        []SitemapIndexEntry
	estimatedBytes int
}

// NewIndexBuilder creates a SitemapIndexBuilder pinned to baseURL.
func NewIndexBuilder(baseURL string) (*SitemapIndexBuilder, error) {
	parsed, err := ValidateBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	return &SitemapIndexBuilder{baseURL: parsed, estimatedBytes: indexBaseOverhead}, nil
}

// IndexBuilderFromConfig creates a SitemapIndexBuilder from Config.
func IndexBuilderFromConfig(cfg *Config) (*SitemapIndexBuilder, error) {
	base, err := cfg.ResolvedBaseURL()
	if err != nil {
		return nil, err
	}
	return &SitemapIndexBuilder{baseURL: base, estimatedBytes: indexBaseOverhead}, nil
}

func (b *SitemapIndexBuilder) Len() int { return len(b.entries) }

// Add validates and appends one child sitemap entry.
func (b *SitemapIndexBuilder) Add(entry SitemapIndexEntry) error {
	if len(b.entries) >= MaxURLsPerSitemap {
		return wrapError(ErrTooManyURLs, fmt.Sprintf("%d exceeds maximum of %d", len(b.entries)+1, MaxURLsPerSitemap), nil)
	}
	loc, err := ResolveAndValidateURL(b.baseURL, entry.Loc)
	if err != nil {
		return err
	}
	var lastmod string
	if strings.TrimSpace(entry.Lastmod) != "" {
		lastmod, err = ValidateLastmod(entry.Lastmod)
		if err != nil {
			return err
		}
	}
	entryBytes := len("  <sitemap>\n    <loc>") + escapedXMLLen(loc) + len("</loc>\n") + len("  </sitemap>\n")
	if lastmod != "" {
		entryBytes += len("    <lastmod>") + escapedXMLLen(lastmod) + len("</lastmod>\n")
	}
	if b.estimatedBytes+entryBytes > MaxSitemapBytes {
		return wrapError(ErrDocumentTooLarge, fmt.Sprintf("%d exceeds %d bytes", b.estimatedBytes+entryBytes, MaxSitemapBytes), nil)
	}
	b.estimatedBytes += entryBytes
	b.entries = append(b.entries, SitemapIndexEntry{Loc: loc, Lastmod: lastmod})
	return nil
}

// AddSitemap is a convenience wrapper around Add.
func (b *SitemapIndexBuilder) AddSitemap(loc, lastmod string) error {
	return b.Add(SitemapIndexEntry{Loc: loc, Lastmod: lastmod})
}

// Build serializes the sitemap index to UTF-8 XML 1.0 enforcing the 50 MiB cap.
func (b *SitemapIndexBuilder) Build() (string, error) {
	return b.BuildWithMaxBytes(MaxSitemapBytes)
}

// BuildWithMaxBytes serializes the sitemap index enforcing an explicit byte budget.
func (b *SitemapIndexBuilder) BuildWithMaxBytes(maxBytes int) (string, error) {
	if len(b.entries) == 0 {
		return "", wrapError(ErrEmptySitemap, "sitemap index must contain at least one sitemap entry", nil)
	}
	reserve := min(128+len(b.entries)*110, maxInitialXMLBuffer, maxBytes)
	var xml strings.Builder
	if reserve > 0 {
		xml.Grow(reserve)
	}
	xml.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	fmt.Fprintf(&xml, "<sitemapindex xmlns=%q>\n", sitemapXMLNS)
	if xml.Len()+len(sitemapIndexClose) > maxBytes {
		return "", wrapError(ErrDocumentTooLarge, fmt.Sprintf("%d exceeds %d bytes", xml.Len()+len(sitemapIndexClose), maxBytes), nil)
	}
	for _, entry := range b.entries {
		xml.WriteString("  <sitemap>\n    <loc>")
		writeEscapedXML(&xml, entry.Loc)
		xml.WriteString("</loc>\n")
		if entry.Lastmod != "" {
			xml.WriteString("    <lastmod>")
			writeEscapedXML(&xml, entry.Lastmod)
			xml.WriteString("</lastmod>\n")
		}
		xml.WriteString("  </sitemap>\n")
		if xml.Len()+len(sitemapIndexClose) > maxBytes {
			return "", wrapError(ErrDocumentTooLarge, fmt.Sprintf("%d exceeds %d bytes", xml.Len()+len(sitemapIndexClose), maxBytes), nil)
		}
	}
	xml.WriteString(sitemapIndexClose)
	return xml.String(), nil
}

// SplitIntoChunks slices urls into chunks of at most MaxURLsPerSitemap (50,000) items.
func SplitIntoChunks[T any](urls []T, chunkSize int) ([][]T, error) {
	if chunkSize <= 0 {
		return nil, wrapError(ErrInvalidInput, "chunkSize must be at least 1", nil)
	}
	if len(urls) == 0 {
		return nil, nil
	}
	effective := min(chunkSize, MaxURLsPerSitemap)
	chunks := make([][]T, 0, (len(urls)+effective-1)/effective)
	for start := 0; start < len(urls); start += effective {
		end := min(start+effective, len(urls))
		chunks = append(chunks, urls[start:end:end])
	}
	return chunks, nil
}
