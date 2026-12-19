package backend

import (
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/config"
	"github.com/Stack-Cairn/K-brain/internal/netproxy"
)

const (
	// diagnosticsLogTailBytes is how much of the end of each log file is
	// returned, and diagnosticsLogTotalBytes the limit for all files together.
	diagnosticsLogTailBytes  = 1 << 20
	diagnosticsLogTotalBytes = 3 << 20

	// diagnosticErrorRunes bounds an error text in a log line or a probe step.
	diagnosticErrorRunes = 500

	redactedMark = "[redacted]"
)

// diagnosticsLogFile is the tail of one log file with credentials removed.
type diagnosticsLogFile struct {
	Name string `json:"name"`
	// Content starts at the beginning of a line.
	Content string `json:"content"`
	// Truncated is true when Content is not the whole file.
	Truncated bool `json:"truncated"`
	// OriginalBytes is the size of the file on disk.
	OriginalBytes int64 `json:"originalBytes"`
}

// diagnosticsLogs answers GET /v1/diagnostics/logs with the end of k-brain.log
// and k-brain.log.1, redacted in this process, so a user can read what they
// are about to hand to a developer. Like stack dumps, the logs name files,
// hosts and sessions: besides the bearer token every protected route needs,
// only loopback clients may ask.
func (s *Server) diagnosticsLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !loopbackRemote(r.RemoteAddr) {
		writeJSONError(w, http.StatusForbidden, "diagnostic logs are only served to loopback clients")
		return
	}
	dir, err := config.Dir()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "the data directory is unavailable")
		return
	}
	redact := newDiagnosticRedactor(s.allLiteralSecrets())
	files := make([]diagnosticsLogFile, 0, 2)
	remaining := diagnosticsLogTotalBytes
	for _, name := range config.LogFileNames() {
		if remaining <= 0 {
			break
		}
		raw, size, err := readTail(filepath.Join(dir, name), diagnosticsLogTailBytes)
		if err != nil {
			// A log that does not exist (nothing rotated yet) is left out.
			continue
		}
		redacted := redact.text(strings.ToValidUTF8(string(raw), "?"))
		// Redaction marks can be longer than what they replace.
		content := tailFromLineStart(redacted, min(diagnosticsLogTailBytes, remaining))
		remaining -= len(content)
		files = append(files, diagnosticsLogFile{Name: name, Content: content, Truncated: int64(len(raw)) < size || len(content) < len(redacted), OriginalBytes: size})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

// readTail returns at most limit bytes from the end of the file at path,
// starting at the beginning of a line, and the size of the file.
func readTail(path string, limit int64) ([]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := st.Size()
	if size <= limit {
		raw, err := io.ReadAll(io.LimitReader(f, limit))
		return raw, size, err
	}
	// One byte more than the limit tells whether the tail starts on a line.
	if _, err := f.Seek(size-limit-1, io.SeekStart); err != nil {
		return nil, 0, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, 0, err
	}
	if len(raw) > 0 && raw[0] == '\n' {
		return raw[1:], size, nil
	}
	return dropPartialLine(raw[min(1, len(raw)):]), size, nil
}

// dropPartialLine removes the cut line a tail begins with. A tail that is one
// line longer than the limit is returned whole rather than as nothing.
func dropPartialLine(raw []byte) []byte {
	for i, b := range raw {
		if b == '\n' {
			return raw[i+1:]
		}
	}
	return raw
}

// tailFromLineStart shortens text to at most limit bytes from its end, on a
// line (and so on a character) boundary.
func tailFromLineStart(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	if limit <= 0 {
		return ""
	}
	cut := text[len(text)-limit:]
	if text[len(text)-limit-1] == '\n' {
		return cut
	}
	if i := strings.IndexByte(cut, '\n'); i >= 0 {
		return cut[i+1:]
	}
	for len(cut) > 0 && !utf8.RuneStart(cut[0]) {
		cut = cut[1:]
	}
	return cut
}

// allLiteralSecrets lists the literal keys and header values of every
// configured provider, for removing them from diagnostic text.
func (s *Server) allLiteralSecrets() []string {
	if s.settings == nil {
		return nil
	}
	cfg := s.settings.Snapshot()
	if cfg == nil {
		return nil
	}
	var out []string
	for _, p := range cfg.Providers {
		out = append(out, diagnosticSecrets(p)...)
	}
	return out
}

// diagnosticSecrets lists the literal values of a provider to remove from
// diagnostic text: its key (and what an environment reference resolves to)
// and the values of headers whose name says they are a credential. Other
// header values, such as a content type or an API version, are ordinary words
// that logs use for other things.
func diagnosticSecrets(p config.Provider) []string {
	out := keyLiterals(p.APIKey)
	for _, h := range p.CustomHeaders {
		if len(h.Value) >= 8 && secretField(h.Key) {
			out = append(out, h.Value)
		}
	}
	return out
}

// Credential shapes removed from diagnostic text. The order matters: URL user
// info and Authorization values go before the looser key=value rule.
var diagnosticPatterns = []struct {
	re   *regexp.Regexp
	with string
}{
	// user:password@ in a URL.
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)[^/\s@"'<>]+@`), "${1}" + redactedMark + "@"},
	// Authorization schemes followed by their credential.
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=\-]{8,}`), "${1} " + redactedMark},
	// JSON Web Tokens.
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]*`), redactedMark},
	// Provider and platform API keys by their prefixes.
	{regexp.MustCompile(`\b(?:sk|pk|rk|ak)-[A-Za-z0-9_\-]{8,}`), redactedMark},
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{20,}`), redactedMark},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`), redactedMark},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`), redactedMark},
	{regexp.MustCompile(`\bxox[abeprs]-[A-Za-z0-9\-]{10,}`), redactedMark},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), redactedMark},
	// Credentials in a query string.
	{regexp.MustCompile(`(?i)([?&](?:key|api[_\-]?key|token|access[_\-]?token|auth|sig|signature|secret|password)=)[^&\s"'<>]+`), "${1}" + redactedMark},
	// name=value and name: value pairs whose name says the value is a secret.
	// An Authorization value goes with its scheme.
	// The name must end with the word, so counters such as prompt_tokens=12
	// stay readable.
	{regexp.MustCompile(`(?i)\b([A-Za-z0-9_.\-]*(?:api[_\-]?key|access[_\-]?key|secret[_\-]?key|private[_\-]?key|token|secret|password|passwd|pwd|authorization|credentials?|cookie)"?\s*[=:]\s*"?)(?:(?:bearer|basic)\s+)?[^\s"&,;]+`), "${1}" + redactedMark},
	// Keys of the form <32 hex>.<secret>.
	{regexp.MustCompile(`\b[0-9A-Fa-f]{32}\.[A-Za-z0-9]{8,}\b`), redactedMark},
}

// Long opaque tokens are removed by shape: see opaque.
var (
	opaqueToken   = regexp.MustCompile(`\b[A-Za-z0-9_\-]{32,}\b`)
	canonicalUUID = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	alnumRun      = regexp.MustCompile(`[A-Za-z0-9]+`)
)

// opaque reports whether a word of 32 or more letters, digits, "_" and "-"
// is a credential by its shape: 40 characters or more, or with an unbroken
// run of 30 letters and digits (32 hex digits, hf_… tokens). UUIDs in the
// word do not count, so session and run IDs stay readable, and neither do
// shorter hyphenated names such as model IDs.
func opaque(word string) bool {
	rest := canonicalUUID.ReplaceAllString(word, "")
	if len(rest) < 32 {
		return false
	}
	if len(rest) >= 40 {
		return true
	}
	for _, run := range alnumRun.FindAllString(rest, -1) {
		if len(run) >= 30 {
			return true
		}
	}
	return false
}

// queryInURL is the query string of a URL quoted in an error text.
var queryInURL = regexp.MustCompile(`(https?://[^\s"'<>?]+)\?[^\s"'<>]*`)

// diagnosticRedactor removes credentials and the home directory from text
// that leaves the backend for a person to read: log tails, and the error text
// of a failed model request or probe step.
type diagnosticRedactor struct {
	// secrets are literal credentials, longest first.
	secrets []string
	// proxies match the host and the host:port of the proxies in use where
	// they stand as a whole address, longest first.
	proxies []*regexp.Regexp
	homes   []*regexp.Regexp
}

const proxyMark = "[proxy]"

// withProxy returns a redactor that also replaces the address and the
// credentials of the proxies requests to target can take. Transport errors
// name the proxy they failed to reach. Both settings of the provider toggle
// are covered: the text may come from a request sent under the other one, by
// another provider of a failover queue or before the toggle was changed.
func (d *diagnosticRedactor) withProxy(target *url.URL) *diagnosticRedactor {
	out := *d
	out.proxies = nil
	var hosts []string
	secrets := slices.Clone(d.secrets)
	for _, useProxy := range []bool{true, false} {
		proxy, err := netproxy.Resolve(target, useProxy)
		if err != nil || proxy == nil {
			continue
		}
		for _, value := range []string{proxy.Host, proxy.Hostname()} {
			// Shorter than this ("::1") would replace parts of other words.
			if len(value) >= 4 && !slices.Contains(hosts, value) {
				hosts = append(hosts, value)
			}
		}
		if proxy.User == nil {
			continue
		}
		if password, ok := proxy.User.Password(); ok && password != "" {
			secrets = append(secrets, password)
		}
		if name := proxy.User.Username(); len(name) >= 4 {
			secrets = append(secrets, name)
		}
	}
	if len(hosts) == 0 && len(secrets) == len(d.secrets) {
		return d
	}
	// The address must stand alone: with a proxy at 10.0.0.1, a provider at
	// 10.0.0.15 or at gpu.10.0.0.1.example keeps its own address. After a
	// port only more digits continue it ("10.0.0.1:7890->upstream:443").
	for _, host := range longestFirst(hosts) {
		after := `([^A-Za-z0-9.\-]|$)`
		if _, _, err := net.SplitHostPort(host); err == nil {
			after = `([^0-9]|$)`
		}
		if re, err := regexp.Compile(`(?mi)(^|[^A-Za-z0-9.\-])` + regexp.QuoteMeta(host) + after); err == nil {
			out.proxies = append(out.proxies, re)
		}
	}
	out.secrets = longestFirst(secrets)
	return &out
}

// longestFirst orders literals so one that contains another is replaced whole.
func longestFirst(values []string) []string {
	slices.SortStableFunc(values, func(a, b string) int { return len(b) - len(a) })
	return values
}

func newDiagnosticRedactor(secrets []string) *diagnosticRedactor {
	home, _ := os.UserHomeDir()
	return newDiagnosticRedactorFor(secrets, home)
}

func newDiagnosticRedactorFor(secrets []string, home string) *diagnosticRedactor {
	d := &diagnosticRedactor{}
	for _, secret := range secrets {
		if secret != "" {
			d.secrets = append(d.secrets, secret)
		}
	}
	d.secrets = longestFirst(d.secrets)
	home = strings.TrimSpace(home)
	// The same directory with either separator, and with the backslashes
	// doubled as JSON and Go quoting write them.
	parts := strings.FieldsFunc(home, func(r rune) bool { return r == '/' || r == '\\' })
	// A home directory of "/" or "C:\" would fold every path.
	if len(parts) == 0 || (len(parts) == 1 && strings.HasSuffix(parts[0], ":")) {
		return d
	}
	windows := strings.Contains(home, `\`) || strings.HasSuffix(parts[0], ":")
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}
	pattern := strings.Join(parts, `(?:/|\\{1,2})`)
	if strings.HasPrefix(home, "/") {
		pattern = "/" + pattern
	}
	// Windows paths compare without case. The directory must start where a
	// path starts (or after the :// of a file URL or the \\?\ of an extended
	// Windows path) and end where a path
	// element ends, so /home/ann folds neither /data/home/ann nor /home/anna.
	flags := "(?m)"
	if windows {
		flags = "(?mi)"
	}
	if re, err := regexp.Compile(flags + `(^|:///?|\?\\{1,2}|[^A-Za-z0-9_.\-/\\])` + pattern + `([^A-Za-z0-9_.\-]|$)`); err == nil {
		d.homes = append(d.homes, re)
	}
	return d
}

// text redacts multi-line text, keeping its line structure.
func (d *diagnosticRedactor) text(text string) string {
	for _, secret := range d.secrets {
		text = strings.ReplaceAll(text, secret, redactedMark)
	}
	for _, proxy := range d.proxies {
		// Twice: a match takes the character on each side, so the second of
		// two addresses one character apart is found on the next pass.
		for range 2 {
			text = proxy.ReplaceAllString(text, "${1}"+proxyMark+"${2}")
		}
	}
	for _, p := range diagnosticPatterns {
		text = p.re.ReplaceAllString(text, p.with)
	}
	text = opaqueToken.ReplaceAllStringFunc(text, func(word string) string {
		if opaque(word) {
			return redactedMark
		}
		return word
	})
	for _, home := range d.homes {
		text = home.ReplaceAllString(text, "${1}~${2}")
	}
	return text
}

// errorText is err's text for a log line or a probe step: one line, URL query
// strings removed, redacted, at most 500 characters.
func (d *diagnosticRedactor) errorText(err error) string {
	if err == nil {
		return ""
	}
	return d.line(err.Error())
}

func (d *diagnosticRedactor) line(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	text = queryInURL.ReplaceAllString(text, "${1}?"+redactedMark)
	text = d.text(text)
	if utf8.RuneCountInString(text) > diagnosticErrorRunes {
		text = string([]rune(text)[:diagnosticErrorRunes-1]) + "…"
	}
	return text
}
