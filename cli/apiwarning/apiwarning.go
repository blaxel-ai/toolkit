// Package apiwarning shows notices the Blaxel API sends in RFC 7234 Warning
// headers (code 299), such as "this version stops refreshing logins on
// 2027-01-15". Each distinct text is shown once per process, on stderr only.
package apiwarning

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	blaxel "github.com/blaxel-ai/sdk-go"
)

// Reporter writes each distinct warning text once.
type Reporter struct {
	mu     sync.Mutex
	seen   map[string]bool
	out    io.Writer
	prefix string
}

// NewReporter returns a Reporter that writes prefix+text+"\n" lines to out.
func NewReporter(out io.Writer, prefix string) *Reporter {
	return &Reporter{seen: map[string]bool{}, out: out, prefix: prefix}
}

// Report shows every code-299 Warning in h that this Reporter has not shown.
func (r *Reporter) Report(h http.Header) {
	texts := parse(h.Values("Warning"))
	if len(texts) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, text := range texts {
		if r.seen[text] {
			continue
		}
		r.seen[text] = true
		_, _ = fmt.Fprintf(r.out, "%s%s\n", r.prefix, text)
	}
}

// Transport reports the Warning headers of responses that Trusted accepts.
// A nil Trusted accepts every response.
type Transport struct {
	Base     http.RoundTripper
	Reporter *Reporter
	Trusted  func(*url.URL) bool
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err == nil && resp != nil && (t.Trusted == nil || t.Trusted(req.URL)) {
		t.Reporter.Report(resp.Header)
	}
	return resp, err
}

var installOnce sync.Once

// Install wraps http.DefaultTransport so every client built on it — the
// sdk-go client, its token refresh, and the CLI's own requests — reports
// warnings from the Blaxel API host to stderr. Other hosts are ignored.
func Install() {
	installOnce.Do(func() {
		base := http.DefaultTransport
		if t, ok := base.(*http.Transport); ok && t.ResponseHeaderTimeout == 0 {
			// sdk-go sets this timeout only on a plain *http.Transport; keep it.
			t = t.Clone()
			t.ResponseHeaderTimeout = 10 * time.Minute
			base = t
		}
		http.DefaultTransport = &Transport{Base: base, Reporter: NewReporter(os.Stderr, "Warning: "), Trusted: isAPIHost}
	})
}

// isAPIHost reports whether u is on the Blaxel API origin in use. The base
// URL is read per request because the workspace environment is set later.
func isAPIHost(u *url.URL) bool {
	api, err := url.Parse(blaxel.GetBaseURL())
	return err == nil && api.Host != "" && strings.EqualFold(u.Scheme, api.Scheme) && strings.EqualFold(u.Host, api.Host)
}

// parse returns the texts of the well-formed code-299 warning-values in
// headers. Each header may hold several comma-separated values:
// warn-code SP warn-agent SP quoted-text [SP quoted-date].
func parse(headers []string) []string {
	var texts []string
	for _, h := range headers {
		for rest := h; ; {
			rest = strings.TrimLeft(rest, " \t,")
			if rest == "" {
				break
			}
			code, agent, text, after, ok := parseValue(rest)
			if !ok {
				break // A malformed value makes the rest of this header unreadable.
			}
			if code == "299" && agent != "" && text != "" {
				texts = append(texts, text)
			}
			rest = after
		}
	}
	return texts
}

func parseValue(s string) (code, agent, text, rest string, ok bool) {
	if len(s) < 4 || s[3] != ' ' || !isDigits(s[:3]) {
		return "", "", "", "", false
	}
	code, s = s[:3], s[4:]
	space := strings.IndexByte(s, ' ')
	if space <= 0 {
		return "", "", "", "", false
	}
	agent, s = s[:space], s[space+1:]
	text, s, ok = quoted(s)
	if !ok {
		return "", "", "", "", false
	}
	if strings.HasPrefix(s, " \"") {
		if _, s, ok = quoted(s[1:]); !ok {
			return "", "", "", "", false
		}
	}
	if s != "" && s[0] != ',' {
		return "", "", "", "", false
	}
	return code, agent, printable(text), s, true
}

// quoted reads an RFC 7230 quoted-string at the start of s.
func quoted(s string) (text, rest string, ok bool) {
	if s == "" || s[0] != '"' {
		return "", "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; c {
		case '"':
			return b.String(), s[i+1:], true
		case '\\':
			if i+1 == len(s) {
				return "", "", false
			}
			i++
			b.WriteByte(s[i])
		default:
			b.WriteByte(c)
		}
	}
	return "", "", false
}

// printable drops everything except printable ASCII, so a header cannot
// send terminal control sequences.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
