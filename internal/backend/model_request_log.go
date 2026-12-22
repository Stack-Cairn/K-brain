package backend

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/config"
	"github.com/Stack-Cairn/K-brain/internal/netproxy"
)

// logEvent is replaced in tests.
var logEvent = config.LogEvent

// effectiveAPI is the API a provider's requests use, with the defaults
// routing.ClientForProviderContext applies to a provider that names none.
func effectiveAPI(p config.Provider) string {
	if p.API != "" {
		return p.API
	}
	switch p.Type {
	case "claude_code":
		return ai.APIMessages
	case "gemini":
		return ai.APIGemini
	case "xai":
		return ai.APIResponses
	case "codex":
		if p.RequestFormat != "" {
			return p.RequestFormat
		}
		return ai.APIResponses
	}
	return ai.APIChatCompletions
}

// logField is value as one word of a log line.
func logField(value string) string {
	value = strings.Join(strings.Fields(value), "_")
	if value == "" {
		return "-"
	}
	return value
}

// proxyLabel names how requests to target leave for the provider toggle, as
// <managed|standalone>/<direct|proxy|invalid>, without the proxy address.
func proxyLabel(target *url.URL, useProxy bool) string {
	return netproxy.Mode() + "/" + netproxy.Route(target, useProxy)
}

// attemptReporter is a client that sends a request to one of several
// providers and knows which one the latest request went to.
type attemptReporter interface {
	LastAttempt() (name string, provider config.Provider, endpoint string, ok bool)
}

type failedModelRequest struct {
	err                         error
	started, lastAttempt, ended time.Time
}

// The model call includes retries. The last transport attempt starts at
// GetConn, which custom transports may not report. Omit unavailable times.
func (r *failedModelRequest) logFields(err error) string {
	if r == nil || !errors.Is(err, r.err) {
		return ""
	}
	fields := fmt.Sprintf(" duration_ms=%d", r.ended.Sub(r.started).Milliseconds())
	if !r.lastAttempt.IsZero() {
		fields += fmt.Sprintf(" last_attempt_ms=%d", r.ended.Sub(r.lastAttempt).Milliseconds())
	}
	return fields
}

// logModelRequestFailure writes the model.request line of a run that failed:
//
//	provider=<id> api=<kind> host=<host[:port]> proxy=<mode>/<route> [duration_ms=N] [last_attempt_ms=N] kind=<kind> stage=<stage|-> status=<code|-> err=<text>
//
// The text is one line of at most 500 characters with credentials, URL query
// strings and the proxy's address removed; for an HTTP error status it is the
// status and the provider's short message. Request and response bodies, the
// proxy address and keys are never written. After a failover the line
// describes the provider whose request failed, not the one the run selected.
func (s *Server) logModelRequestFailure(provider string, client ai.Client, err error, detail ai.ErrorDetail, request *failedModelRequest) {
	var p config.Provider
	if s.settings != nil {
		if cfg := s.settings.Snapshot(); cfg != nil {
			p = cfg.Providers[provider]
		}
	}
	endpoint := p.BaseURL
	if client != nil {
		if used := client.Endpoint(); used != "" {
			endpoint = used
		}
	}
	if reporter, ok := client.(attemptReporter); ok {
		if name, attempted, used, ok := reporter.LastAttempt(); ok {
			provider, p = name, attempted
			if used != "" {
				endpoint = used
			}
		}
	}
	redact := newDiagnosticRedactor(append(diagnosticSecrets(p), s.allLiteralSecrets()...))
	host, proxy := "-", netproxy.Mode()+"/-"
	if u, parseErr := url.Parse(endpoint); parseErr == nil && u.Host != "" {
		host, proxy = u.Host, proxyLabel(u, p.UseSystemProxy)
		redact = redact.withProxy(u)
	}
	status := "-"
	if detail.UpstreamStatus != 0 {
		status = strconv.Itoa(detail.UpstreamStatus)
	}
	text := redact.errorText(err)
	if httpErr, ok := errors.AsType[*ai.HTTPError](err); ok {
		// The error text of an HTTP status is the response body, which is not
		// logged: only the status and the provider's own short message.
		text = httpErr.Status
		if detail.ProviderMessage != "" {
			text += ": " + detail.ProviderMessage
		}
		text = redact.line(text)
	}
	logEvent("model.request", fmt.Sprintf("provider=%s api=%s host=%s proxy=%s%s kind=%s stage=%s status=%s err=%s",
		logField(provider), logField(effectiveAPI(p)), logField(host), proxy, request.logFields(err), logField(detail.Kind), logField(detail.Stage), status, text))
}
