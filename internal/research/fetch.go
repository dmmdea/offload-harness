// Package research is the harness's one-call research lane: fetch public web
// pages DELEGATOR-side, strip them to text, and fan the digests out to the
// free local seats through the ordinary delegation path.
//
// Why it exists (2026-08-30, operator directive): every "web research" leg was
// being handed to a cloud subagent because the seats have no network, while the
// digest work — the expensive part — is exactly what the seats do all day. The
// fetch here is the same act as the operator's own WebFetch: the CALLER names
// the URLs, the harness reads them, and the seats only ever see inline text.
// The seats never gain network access; the agent loop's egress cage is untouched.
package research

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/netguard"
)

// Limits. MaxFetchBytes bounds what is read off the wire (a page past it is
// truncated and flagged, never refused); TextCap bounds what a seat is handed
// (well under the 128 KiB per-doc contract cap so the goal and schema fit).
const (
	MaxFetchBytes  = 2 << 20
	TextCap        = 96 << 10
	DefaultTimeout = 30 * time.Second
	MaxRedirects   = 5
	defaultUA      = "offload-harness-research/1.0 (+https://github.com/dmmdea/offload-harness)"
	maxURLsPerCall = 12
	MaxURLsPerCall = maxURLsPerCall
)

// Fetched is one URL's outcome. Err is set (and Text empty) when the page could
// not be used; the caller reports it as a skipped source, never as a digest.
type Fetched struct {
	URL         string `json:"url"`
	FinalURL    string `json:"final_url,omitempty"`
	Title       string `json:"title,omitempty"`
	Status      int    `json:"status,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Bytes       int    `json:"bytes"`
	TextBytes   int    `json:"text_bytes"`
	Truncated   bool   `json:"truncated,omitempty"`
	Err         string `json:"error,omitempty"`
	// ErrKind names why a source was not read: the failure of a text-source adapter or a page with no content (the ErrKind
	// constants); empty for a page that read.
	ErrKind string `json:"error_kind,omitempty"`
	// CleanupErr is set when the adapter could not remove its per-call scratch directory; it is a note beside a
	// result that may itself have succeeded, never a reason to drop the text.
	CleanupErr string        `json:"cleanup_error,omitempty"`
	Elapsed    time.Duration `json:"-"`
	Text       string        `json:"-"`
}

// Options tunes one Fetch. Zero values take the package defaults.
type Options struct {
	Timeout   time.Duration
	MaxBytes  int
	UserAgent string
	// Client overrides the HTTP client (tests). Its Transport is used as-is;
	// the redirect policy is always ours.
	Client *http.Client
	// YtDlpPath is the absolute path of the yt-dlp executable the subtitle adapter runs; empty = the adapter is
	// off and a YouTube URL is an ordinary page. SubLangs is the subtitle language selection (default en.*).
	// ScratchRoot is where the adapter makes its per-call directory (default: a directory under the OS temp dir).
	YtDlpPath   string
	SubLangs    string
	ScratchRoot string
	// YtDlpSHA256, when set, is the sha256 the file at YtDlpPath must have: it is hashed before every run and a
	// mismatch refuses to run it. Empty = the path is trusted as written and nothing is hashed.
	YtDlpSHA256 string
}

// ValidateURL is the SSRF guard's NAME half: only http(s), only public hosts.
// Loopback, private (RFC 1918 / ULA), link-local, `.local`, `localhost`, and
// the operator's tailnet zone are refused — the research lane must never become
// a way to read a fleet node's admin endpoints or a box's local services
// through the harness. DNS is resolved here (through netguard's single seam)
// and every returned address is judged by netguard.CheckPublicIP, so a public
// name that resolves to a private address is refused too.
//
// It is NOT sufficient on its own and never was: between this lookup and the
// socket, the name can resolve again to something else (DNS rebinding). The
// load-bearing half is netguard.PublicTransport in Fetch below, which resolves
// once more at DIAL time and connects to the vetted IP LITERAL. Keep both:
// this one refuses by NAME (scheme, `.local`, the tailnet zone) where an
// address check has nothing to look at, and it refuses without spending a
// connection.
func ValidateURL(ctx context.Context, raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("bad url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("scheme %q not allowed (http/https only)", u.Scheme)
	}
	host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return nil, errors.New("url has no host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, fmt.Errorf("host %q is not public", host)
	}
	// Every configured zone, not only the primary one: a node shared in from another
	// tailnet lives under that tailnet's zone (ADR 0074), and the research lane must not
	// read it as web either.
	if netguard.InTailnetZone(host) {
		return nil, fmt.Errorf("host %q is on the tailnet — the research lane reads the public web only", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := netguard.CheckPublicIP(ip); err != nil {
			return nil, fmt.Errorf("address %s is not public: %w", ip, err)
		}
		return u, nil
	}
	addrs, err := netguard.LookupIP(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("resolving %s: no addresses", host)
	}
	for _, a := range addrs {
		if err := netguard.CheckPublicIP(net.IP(a.Unmap().AsSlice())); err != nil {
			return nil, fmt.Errorf("host %s resolves to non-public address %s: %w", host, a, err)
		}
	}
	return u, nil
}

// Fetch reads one page under the guard and returns it stripped to text. It
// never panics and never returns an error value — failures live in Err so a
// batch keeps its shape (one row per requested URL).
func Fetch(ctx context.Context, raw string, opt Options) Fetched {
	out := Fetched{URL: raw}
	start := time.Now()
	defer func() { out.Elapsed = time.Since(start) }()

	u, err := ValidateURL(ctx, raw)
	if err != nil {
		out.Err = err.Error()
		return out
	}
	// A YouTube URL goes to the subtitle adapter when the operator has configured one: the guard above has
	// judged the URL's host, and the adapter judges the canonical host it will hand the binary.
	if kind, id := ClassifyURL(u); kind == SourceKindYouTube && opt.YtDlpPath != "" {
		return fetchSubtitles(ctx, raw, id, opt)
	}
	timeout := opt.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxBytes := opt.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxFetchBytes
	}
	ua := opt.UserAgent
	if ua == "" {
		ua = defaultUA
	}
	client := opt.Client
	if client == nil {
		client = &http.Client{}
	}
	// Copy so the caller's client is never mutated, and route every dial —
	// first hop and each redirect hop alike — through netguard's pinned
	// transport. Before 0.117.3 this reconnected BY NAME through a bare
	// http.Client: ValidateURL resolved, approved, threw the address away, and
	// the transport resolved again, so an attacker-controlled record with a
	// 1 s TTL turned an approved public host into a read of a loopback service
	// (register K-01). The transport now dials the address it validated.
	c := *client
	c.Transport = netguard.PublicTransport(c.Transport)
	c.Timeout = timeout
	// Every redirect hop is re-checked by NAME here (scheme, `.local`, the
	// tailnet zone — things an address cannot express) and by ADDRESS in the
	// transport when the hop is dialed. An open redirect to a private address
	// is the classic bypass, and it now has to beat both.
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= MaxRedirects {
			return fmt.Errorf("stopped after %d redirects", MaxRedirects)
		}
		if _, err := ValidateURL(req.Context(), req.URL.String()); err != nil {
			return fmt.Errorf("redirect refused: %w", err)
		}
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, raw, nil)
	if err != nil {
		out.Err = err.Error()
		return out
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain;q=0.9,text/markdown;q=0.9,application/json;q=0.8,*/*;q=0.5")
	resp, err := c.Do(req)
	if err != nil {
		out.Err = err.Error()
		return out
	}
	defer resp.Body.Close()
	out.Status = resp.StatusCode
	out.FinalURL = resp.Request.URL.String()
	out.ContentType = resp.Header.Get("Content-Type")
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		out.Err = fmt.Sprintf("http %d", resp.StatusCode)
		return out
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		out.Err = "reading body: " + err.Error()
		return out
	}
	if len(body) > maxBytes {
		body = body[:maxBytes]
		out.Truncated = true
	}
	out.Bytes = len(body)
	ct := strings.ToLower(out.ContentType)
	var text string
	// A feed is read as items, not as a page of markup. A feed media type is trusted to try the parser; a
	// generic type is sniffed first; a document that then fails to parse falls through to the page path
	// below, so nothing that was readable before this change stops being readable.
	if (isFeedMediaType(ct) || (feedSniffable(ct) && SniffFeed(body))) && !strings.Contains(ct, "html") {
		// the charset the server names for the bytes and the address they came from (after redirects) go to the
		// parser: the first decides how the text is read, the second what a relative item link is relative to
		var charset string
		if _, params, merr := mime.ParseMediaType(out.ContentType); merr == nil {
			charset = params["charset"]
		}
		base, _ := url.Parse(out.FinalURL)
		if fp, ferr := parseFeed(body, charset, base); ferr == nil {
			out.Title = fp.Title
			if fp.Cut {
				out.Truncated = true
			}
			finishText(&out, fp.Text)
			return out
		}
	}
	switch {
	case strings.Contains(ct, "html") || (ct == "" && looksLikeHTML(body)):
		out.Title, text = HTMLToText(string(body))
	case strings.HasPrefix(ct, "text/") || strings.Contains(ct, "json") || strings.Contains(ct, "xml") || ct == "":
		text = normalizeWhitespace(string(body))
	default:
		out.Err = fmt.Sprintf("unsupported content type %q (text/html, text/*, json only)", out.ContentType)
		return out
	}
	finishText(&out, text)
	return out
}

func looksLikeHTML(b []byte) bool {
	head := strings.ToLower(string(b[:min(len(b), 512)]))
	return strings.Contains(head, "<html") || strings.Contains(head, "<!doctype html") || strings.Contains(head, "<body")
}

var (
	reDropBlocks = regexp.MustCompile(`(?is)<(script|style|noscript|svg|template|iframe)\b[^>]*>.*?</\s*(script|style|noscript|svg|template|iframe)\s*>`)
	reDropChrome = regexp.MustCompile(`(?is)<(nav|footer|header|aside)\b[^>]*>.*?</\s*(nav|footer|header|aside)\s*>`)
	reComments   = regexp.MustCompile(`(?s)<!--.*?-->`)
	reTitle      = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	reBlockTag   = regexp.MustCompile(`(?i)</?(p|div|br|li|ul|ol|h[1-6]|pre|tr|td|th|table|section|article|blockquote|dd|dt|dl|hr|figure|figcaption|main)\b[^>]*>`)
	reAnyTag     = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces     = regexp.MustCompile(`[ \t\r\f\v\x{00a0}]+`)
	reBlankLines = regexp.MustCompile(`\n\s*\n+`)
	// Inline tags become a space so words never glue together; that leaves a
	// stray space before punctuation ("/dev/shm ."), which this closes.
	rePunctGap = regexp.MustCompile(` +([.,;:!?)\]])`)
)

// HTMLToText is a deterministic, dependency-free stripper: drops scripts,
// styles and page chrome, turns block boundaries into newlines, removes the
// remaining tags, unescapes entities, and collapses whitespace. It is meant to
// hand a seat readable prose and code blocks, not to render a page.
// maxTitleRunes bounds extracted page titles so untrusted markup cannot flood metadata.
const maxTitleRunes = 200

func sanitizeTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = reSpaces.ReplaceAllString(strings.TrimSpace(s), " ")
	rs := []rune(s)
	if len(rs) > maxTitleRunes {
		return strings.TrimSpace(string(rs[:maxTitleRunes]))
	}
	return s
}

func HTMLToText(src string) (title, text string) {
	if m := reTitle.FindStringSubmatch(src); m != nil {
		title = sanitizeTitle(html.UnescapeString(reAnyTag.ReplaceAllString(m[1], "")))
	}
	s := reComments.ReplaceAllString(src, "")
	s = reDropBlocks.ReplaceAllString(s, "")
	s = reDropChrome.ReplaceAllString(s, "")
	s = reBlockTag.ReplaceAllString(s, "\n")
	s = reAnyTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return title, normalizeWhitespace(s)
}

func normalizeWhitespace(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = reSpaces.ReplaceAllString(s, " ")
	s = rePunctGap.ReplaceAllString(s, "$1")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	s = strings.Join(lines, "\n")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}
