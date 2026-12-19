package backend

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/config"
	"github.com/Stack-Cairn/K-brain/internal/netproxy"
	"github.com/Stack-Cairn/K-brain/internal/routing"
)

const (
	// probeTimeout bounds a whole probe; probeConnectTimeout the part of it
	// that opens the connection (DNS, TCP, TLS).
	probeTimeout        = 30 * time.Second
	probeConnectTimeout = 15 * time.Second

	probeMaxModelRunes = 256
)

// Names of the probe steps, in the order they are reported.
const (
	probeStepDNS     = "dns"
	probeStepConnect = "connect"
	probeStepTLS     = "tls"
	probeStepModels  = "models"
	probeStepChat    = "chat"
)

// Address classes of a provider host.
const (
	addressLoopback = "loopback"
	addressPrivate  = "private"
	addressPublic   = "public"
	addressUnknown  = "unknown"
)

// probeStep is one step of a connection probe. A step that did not run
// (because an earlier one failed, or it does not apply) is skipped and not ok.
type probeStep struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped"`
	// DurationMs is absent on a skipped step.
	DurationMs *int64 `json:"durationMs,omitempty"`
	Detail     string `json:"detail,omitempty"`
	// Error is the redacted error text, at most 500 characters.
	Error string `json:"error,omitempty"`
	// ErrorCode is the failure kind, with the values of error_detail.kind.
	ErrorCode string `json:"errorCode,omitempty"`
	// Status is the provider's HTTP status (models and chat only).
	Status int `json:"status,omitempty"`
}

type probeProxy struct {
	Mode           string `json:"mode"`
	Route          string `json:"route"`
	UseSystemProxy bool   `json:"useSystemProxy"`
}

type probeTLS struct {
	Version  string `json:"version"`
	Issuer   string `json:"issuer"`
	Subject  string `json:"subject"`
	NotAfter string `json:"notAfter"`
}

// probeResult is the body of POST /v1/settings/providers/{id}/probe. It never
// carries the proxy address, a key or a header value.
type probeResult struct {
	ProviderID string `json:"providerId"`
	// Endpoint is the scheme, host and port of the provider address.
	Endpoint     string      `json:"endpoint"`
	AddressClass string      `json:"addressClass"`
	Proxy        probeProxy  `json:"proxy"`
	TLS          *probeTLS   `json:"tls,omitempty"`
	Steps        []probeStep `json:"steps"`
	// OK is true when every step that ran succeeded.
	OK bool `json:"ok"`
}

// handleProviderProbe answers POST /v1/settings/providers/{id}/probe: it
// tests the provider a draft describes step by step — resolving the host,
// connecting, the TLS handshake, the model list and one minimal chat request
// — and reports where the first failure is. The model list and the chat
// request go through the client real chats use, so the proxy route and the
// headers are the same. A request that cannot be probed gets a 4xx; every
// probe that ran gets 200 with the failures in steps.
func (s *Server) handleProviderProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.settings == nil {
		writeJSONError(w, 501, "backend settings are unavailable")
		return
	}
	cfg, id, p, draft, ok := s.providerFromDraft(w, r, "/probe", "probe", true)
	if !ok {
		return
	}
	model := ""
	if draft.Model != nil {
		model = strings.TrimSpace(*draft.Model)
	}
	if len([]rune(model)) > probeMaxModelRunes || strings.ContainsFunc(model, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		writeJSONError(w, 400, "invalid model")
		return
	}
	target, err := url.Parse(strings.TrimSpace(p.BaseURL))
	if err != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") {
		writeJSONError(w, 400, "provider credentials or endpoint are not configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), probeTimeout)
	defer cancel()
	// One attempt: a probe reports the first failure instead of retrying it.
	client, err := routing.ClientForProviderContext(ctx, p, id, 1)
	if err != nil {
		writeJSONError(w, 400, "provider credentials or endpoint are not configured")
		return
	}
	if model == "" {
		model = firstEnabledModel(cfg, id, p)
	}
	// Transport errors name the proxy they went through: its address is
	// removed from every error text along with the credentials.
	redact := newDiagnosticRedactor(append(diagnosticSecrets(p), s.allLiteralSecrets()...)).withProxy(target)
	result := runProviderProbe(ctx, probeInput{id: id, provider: p, target: target, client: client, model: model, secrets: literalSecrets(p), redact: redact})
	failed := "-"
	for _, step := range result.Steps {
		if !step.OK && !step.Skipped {
			failed = step.Name
			break
		}
	}
	logEvent("provider.probe", fmt.Sprintf("provider=%s api=%s host=%s proxy=%s/%s address=%s ok=%t failed=%s",
		logField(id), logField(effectiveAPI(p)), logField(target.Host), result.Proxy.Mode, result.Proxy.Route, result.AddressClass, result.OK, failed))
	writeJSON(w, http.StatusOK, result)
}

// nonChatModelName matches model names that say the model is not a chat
// model: embeddings, speech, images, moderation and the legacy completion
// models.
var nonChatModelName = regexp.MustCompile(`(?i)embed|rerank|tts|whisper|image|dall-e|moderation|babbage|davinci-002`)

// firstEnabledModel is the model a probe's chat step uses when the request
// names none: the first enabled model of the provider that can be chatted
// with — one whose stored metadata does not say it only outputs something
// other than text and whose name is not that of an embedding, speech, image
// or moderation model — or "" when it has none.
func firstEnabledModel(cfg *config.Config, id string, p config.Provider) string {
	chat := func(name string) bool {
		if nonChatModelName.MatchString(name) {
			return false
		}
		meta, ok := cfg.Models[name]
		if !ok {
			return true
		}
		out := meta.ForProvider(id).OutputModalities
		return len(out) == 0 || slices.Contains(out, "text")
	}
	var names []string
	if p.ActiveModels != nil {
		names = slices.Clone(p.ActiveModels)
	} else {
		// No list of enabled models: every model of the provider is enabled.
		for name, meta := range cfg.Models {
			if slices.Contains(meta.Providers, id) {
				names = append(names, name)
			}
		}
		for _, m := range p.Models {
			if m.ID != "" && !slices.Contains(names, m.ID) {
				names = append(names, m.ID)
			}
		}
		sort.Strings(names)
	}
	for _, name := range p.ModelOrder {
		if slices.Contains(names, name) && chat(name) {
			return name
		}
	}
	for _, name := range names {
		if strings.TrimSpace(name) != "" && chat(name) {
			return name
		}
	}
	return ""
}

type probeInput struct {
	id       string
	provider config.Provider
	target   *url.URL
	client   ai.Client
	model    string
	secrets  []string
	redact   *diagnosticRedactor
}

func runProviderProbe(ctx context.Context, in probeInput) probeResult {
	result := probeResult{
		ProviderID:   in.id,
		Endpoint:     in.target.Scheme + "://" + in.target.Host,
		AddressClass: addressClass(in.target.Hostname(), nil),
		Proxy:        probeProxy{Mode: netproxy.Mode(), Route: netproxy.Route(in.target, in.provider.UseSystemProxy), UseSystemProxy: in.provider.UseSystemProxy},
	}
	failure := func(name string, started time.Time, err error) probeStep {
		step := probeStep{Name: name, DurationMs: elapsedMs(started), Error: in.redact.errorText(err), ErrorCode: ai.ClassifyError(err, in.secrets...).Kind}
		if httpErr, ok := errors.AsType[*ai.HTTPError](err); ok {
			step.Status = httpErr.StatusCode
		}
		return step
	}

	conn := probeConnection(ctx, in.target, in.provider.UseSystemProxy, result.Proxy.Route, in.redact, in.secrets)
	result.Steps = append(result.Steps, conn.steps...)
	result.TLS = conn.tls
	if result.Proxy.Route == netproxy.RouteDirect && len(conn.addrs) > 0 {
		result.AddressClass = addressClass(in.target.Hostname(), conn.addrs)
	}

	models := probeStep{Name: probeStepModels, Skipped: true}
	chat := probeStep{Name: probeStepChat, Skipped: true}
	// answered is true while the provider can still be asked: the connection
	// opened, and the model list did not fail below HTTP.
	answered := conn.ok
	if conn.ok {
		started := time.Now()
		var responded atomic.Bool
		list, err := in.client.Models(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotFirstResponseByte: func() { responded.Store(true) }}))
		if err != nil {
			models = failure(probeStepModels, started, err)
			// Many relays serve chat without a model list, answering it with an
			// error status or with their web page: any HTTP response leaves the
			// chat step to run, a failure to get one does not.
			answered = responded.Load() && ctx.Err() == nil
		} else {
			models = probeStep{Name: probeStepModels, OK: true, DurationMs: elapsedMs(started), Detail: fmt.Sprintf("%d models", len(list))}
		}
	}
	switch {
	case !answered:
	case in.model == "":
		chat.Detail = "no chat model is enabled"
	default:
		// A streaming request, as real chats send: some relays reject
		// stream:false. The first piece of the reply is the answer; the stream
		// is closed there.
		started := time.Now()
		chatCtx, stop := context.WithCancel(ctx)
		var replied atomic.Bool
		first := func() { replied.Store(true); stop() }
		_, _, err := in.client.Stream(chatCtx, ai.Request{Model: in.model, Messages: []ai.Message{{Role: "user", Content: "ping"}}, MaxTokens: probeMaxTokens(in.provider)},
			func(string) { first() }, func(string) { first() }, func(string, string, string) { first() })
		stop()
		// A reply cut at the token limit is the expected answer, and so is
		// the error of the stream this probe closed itself.
		if _, limited := errors.AsType[*ai.OutputLimitError](err); err != nil && !limited && !replied.Load() {
			chat = failure(probeStepChat, started, err)
		} else {
			chat = probeStep{Name: probeStepChat, OK: true, DurationMs: elapsedMs(started)}
		}
		chat.Detail = "model " + in.redact.line(in.model)
	}
	result.Steps = append(result.Steps, models, chat)

	result.OK = true
	for _, step := range result.Steps {
		if !step.Skipped && !step.OK {
			result.OK = false
		}
	}
	return result
}

// probeMaxTokens is the smallest output limit the provider's API accepts:
// 1, or 16 for the Responses API, which rejects less.
func probeMaxTokens(p config.Provider) int {
	if effectiveAPI(p) == ai.APIResponses {
		return 16
	}
	return 1
}

func elapsedMs(started time.Time) *int64 {
	ms := time.Since(started).Milliseconds()
	return &ms
}

func durationMs(from, to time.Time) *int64 {
	var ms int64
	if !from.IsZero() && to.After(from) {
		ms = to.Sub(from).Milliseconds()
	}
	return &ms
}

// probePhase is one traced part of opening a connection.
type probePhase struct {
	started, ended time.Time
	done           bool
	err            error
}

func (p *probePhase) seen() bool { return !p.started.IsZero() }

// probeConnResult is the dns, connect and tls steps of a probe.
type probeConnResult struct {
	steps []probeStep
	tls   *probeTLS
	// addrs are the addresses the traced lookup returned.
	addrs []net.IP
	// ok is true when a connection the provider's requests could use opened.
	ok bool
}

// probeConnection opens one connection to target the way provider requests
// do — a copy of their transport, so the proxy selection, the system roots
// and SNI are the same — and reports the DNS lookup, the TCP connection and
// the TLS handshake as steps. Through a proxy the lookup and the connection
// are those of the proxy, and the handshake runs through its tunnel. The
// attempt is a HEAD for the address root that is cancelled as soon as the
// connection is ready, so at most that one request reaches the provider and
// its answer is not read.
func probeConnection(ctx context.Context, target *url.URL, useProxy bool, route string, redact *diagnosticRedactor, secrets []string) probeConnResult {
	via := ""
	if route == netproxy.RouteProxy {
		via = "via proxy"
	}
	detail := func(parts ...string) string {
		var out []string
		for _, part := range append(parts, via) {
			if part != "" {
				out = append(out, part)
			}
		}
		return strings.Join(out, ", ")
	}
	secure := target.Scheme == "https"

	var (
		mu                sync.Mutex
		dns, dial, shake  probePhase
		addrs             []net.IP
		state             *tls.ConnectionState
		connected, gotten bool
	)
	connCtx, cancel := context.WithTimeout(ctx, probeConnectTimeout)
	defer cancel()
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			mu.Lock()
			defer mu.Unlock()
			if !dns.seen() {
				dns.started = time.Now()
			}
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			mu.Lock()
			defer mu.Unlock()
			dns.ended, dns.done, dns.err = time.Now(), true, info.Err
			if info.Err == nil {
				for _, addr := range info.Addrs {
					addrs = append(addrs, addr.IP)
				}
			}
		},
		ConnectStart: func(string, string) {
			mu.Lock()
			defer mu.Unlock()
			if !dial.seen() {
				dial.started = time.Now()
			}
		},
		// Several addresses may be tried: one success is a connection.
		ConnectDone: func(_, _ string, err error) {
			mu.Lock()
			defer mu.Unlock()
			if connected {
				return
			}
			dial.ended, dial.done, dial.err = time.Now(), true, err
			connected = err == nil
		},
		// An HTTPS proxy has a handshake of its own before the target's: the
		// last one is the target's.
		TLSHandshakeStart: func() {
			mu.Lock()
			defer mu.Unlock()
			shake = probePhase{started: time.Now()}
			state = nil
		},
		TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
			mu.Lock()
			defer mu.Unlock()
			shake.ended, shake.done, shake.err = time.Now(), true, err
			if err == nil {
				state = &cs
			}
		},
		GotConn: func(httptrace.GotConnInfo) {
			mu.Lock()
			gotten = true
			mu.Unlock()
			cancel()
		},
	}
	transport := netproxy.ConnectionTransport(useProxy)
	defer transport.CloseIdleConnections()
	began := time.Now()
	var roundErr error
	root := target.Scheme + "://" + target.Host + "/"
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(connCtx, trace), http.MethodHead, root, nil)
	if err != nil {
		roundErr = err
	} else if resp, err := transport.RoundTrip(req); err != nil {
		roundErr = err
	} else {
		resp.Body.Close()
	}
	finished := time.Now()
	mu.Lock()
	defer mu.Unlock()
	if gotten {
		roundErr = nil
	} else if roundErr == nil {
		// An answer without a connection event cannot happen; treat it as one.
		gotten = true
	}
	fail := func(name string, phase probePhase, err error, parts ...string) probeStep {
		from, to := phase.started, phase.ended
		if from.IsZero() {
			from = began
		}
		if !phase.done {
			to = finished
		}
		if err == nil {
			err = errors.New("the connection could not be opened")
		}
		// As the HTTP client reports it for a real request, so the text and
		// the failure kind are the ones a failed chat shows.
		if _, wrapped := errors.AsType[*url.Error](err); !wrapped {
			err = &url.Error{Op: "Head", URL: root, Err: err}
		}
		return probeStep{Name: name, DurationMs: durationMs(from, to), Detail: detail(parts...), Error: redact.errorText(err), ErrorCode: ai.ClassifyError(err, secrets...).Kind}
	}
	skipped := func(name string, parts ...string) probeStep {
		return probeStep{Name: name, Skipped: true, Detail: strings.Join(parts, ", ")}
	}

	out := probeConnResult{addrs: addrs}
	stopped := false // a step failed: the ones after it are skipped

	// dns
	switch {
	case dns.done && dns.err == nil:
		text := fmt.Sprintf("%d addresses", len(addrs))
		if via == "" && len(addrs) > 0 {
			shown := make([]string, 0, 4)
			for _, addr := range addrs[:min(len(addrs), 4)] {
				shown = append(shown, addr.String())
			}
			text += ": " + strings.Join(shown, ", ")
		}
		out.steps = append(out.steps, probeStep{Name: probeStepDNS, OK: true, DurationMs: durationMs(dns.started, dns.ended), Detail: detail(text)})
	case dns.seen():
		// The lookup failed, or did not finish in time.
		lookupErr := dns.err
		if lookupErr == nil {
			lookupErr = roundErr
		}
		out.steps = append(out.steps, fail(probeStepDNS, dns, lookupErr))
		stopped = true
	case dial.seen() || gotten:
		// No lookup was needed: the host is an IP address.
		zero := int64(0)
		out.steps = append(out.steps, probeStep{Name: probeStepDNS, OK: true, DurationMs: &zero, Detail: detail("no lookup needed")})
	default:
		// Nothing was attempted, for example with an invalid app proxy: the
		// reason is reported by the connect step.
		out.steps = append(out.steps, skipped(probeStepDNS, via))
	}

	// connect
	switch {
	case stopped:
		out.steps = append(out.steps, skipped(probeStepConnect))
	case gotten || (connected && secure):
		out.steps = append(out.steps, probeStep{Name: probeStepConnect, OK: true, DurationMs: durationMs(dial.started, dial.ended), Detail: detail()})
	default:
		// Without TLS there is no later step to carry what went wrong after
		// the TCP connection: a proxy that was reached and then did not open
		// the way to the target (a failed SOCKS negotiation) fails this one.
		dialErr, note := dial.err, ""
		if connected {
			dialErr = roundErr
			if via != "" {
				note = "proxy tunnel failed"
			}
		}
		if dialErr == nil {
			dialErr = roundErr
		}
		out.steps = append(out.steps, fail(probeStepConnect, dial, dialErr, note))
		stopped = true
	}

	// tls
	switch {
	case !secure:
		out.steps = append(out.steps, skipped(probeStepTLS, "plain http"))
		out.ok = !stopped && gotten
	case stopped:
		out.steps = append(out.steps, skipped(probeStepTLS))
	case gotten && state != nil:
		out.tls = describeTLS(state)
		out.steps = append(out.steps, probeStep{Name: probeStepTLS, OK: true, DurationMs: durationMs(shake.started, shake.ended), Detail: detail(out.tls.Version)})
		out.ok = true
	default:
		shakeErr := shake.err
		if shakeErr == nil {
			shakeErr = roundErr
		}
		note := ""
		if via != "" && !shake.seen() {
			// Connected to the proxy, but the proxy did not open the tunnel.
			note = "proxy tunnel failed"
		}
		out.steps = append(out.steps, fail(probeStepTLS, shake, shakeErr, note))
	}
	return out
}

func describeTLS(state *tls.ConnectionState) *probeTLS {
	out := &probeTLS{Version: tls.VersionName(state.Version)}
	if len(state.PeerCertificates) > 0 {
		leaf := state.PeerCertificates[0]
		out.Issuer, out.Subject, out.NotAfter = certName(leaf, true), certName(leaf, false), leaf.NotAfter.UTC().Format(time.RFC3339)
	}
	return out
}

func certName(cert *x509.Certificate, issuer bool) string {
	name := cert.Subject
	if issuer {
		name = cert.Issuer
	}
	text := strings.Join(strings.Fields(name.String()), " ")
	if len([]rune(text)) > 300 {
		text = string([]rune(text)[:299]) + "…"
	}
	return text
}

// addressClass sorts a provider host into loopback, private (RFC 1918,
// carrier-grade NAT, link-local, unique local, .local and .lan names), public
// or unknown. A name that says nothing is classed by the addresses it
// resolved to, when there are any.
func addressClass(host string, resolved []net.IP) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i] // IPv6 zone
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return addressLoopback
	}
	if ip := net.ParseIP(host); ip != nil {
		return ipClass(ip)
	}
	if strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") {
		return addressPrivate
	}
	class := addressUnknown
	for _, ip := range resolved {
		switch ipClass(ip) {
		case addressLoopback:
			return addressLoopback
		case addressPrivate:
			class = addressPrivate
		case addressPublic:
			if class == addressUnknown {
				class = addressPublic
			}
		}
	}
	return class
}

var carrierGradeNAT = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func ipClass(ip net.IP) string {
	switch {
	case ip == nil || ip.IsUnspecified() || ip.IsMulticast():
		return addressUnknown
	case ip.IsLoopback():
		return addressLoopback
	case ip.IsPrivate() || ip.IsLinkLocalUnicast() || carrierGradeNAT.Contains(ip):
		return addressPrivate
	}
	return addressPublic
}
