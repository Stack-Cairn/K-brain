package ai

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/netproxy"
)

// Kinds of a failed model request, as reported in ErrorDetail.Kind.
const (
	FailureInvalidAPIKey  = "invalid_api_key"
	FailureNotFound       = "not_found"
	FailureRateLimited    = "rate_limited"
	FailureContextLimit   = "context_limit"
	FailureBadRequest     = "bad_request"
	FailureServerError    = "server_error"
	FailureUnreachable    = "unreachable"
	FailureConnectionLost = "connection_lost"
	FailureTimeout        = "timeout"
	FailureProviderError  = "provider_error"
	FailureUnknown        = "unknown"
)

// ErrorDetail classifies the failure that ended a reply, next to its raw text.
type ErrorDetail struct {
	// Kind is one of the Failure* constants.
	Kind string `json:"kind"`
	// UpstreamStatus is the provider's HTTP status when it answered with one.
	UpstreamStatus int `json:"upstream_status,omitempty"`
	// ProviderMessage is the provider's own short error message with
	// credentials removed, when one could be read.
	ProviderMessage string `json:"provider_message,omitempty"`
	// Stage is the step of the request that failed, one of the Stage*
	// constants; empty when it cannot be told.
	Stage string `json:"stage,omitempty"`
}

// Stages of a failed model request, as reported in ErrorDetail.Stage.
const (
	StageDNS     = "dns"
	StageConnect = "connect"
	StageTLS     = "tls"
	StageProxy   = "proxy"
	StageHTTP    = "http"
	StageStream  = "stream"
)

// FailureStage names the step of a model request that err came from: resolving
// the host (dns), opening the connection (connect), the TLS handshake or
// certificate check (tls), the app proxy (proxy), an HTTP error status (http),
// or a response that started and then broke off (stream). It is "" for errors
// that do not say, such as a deadline, or a connection closed before any
// response arrived.
func FailureStage(err error) string {
	if err == nil {
		return ""
	}
	if _, ok := errors.AsType[*HTTPError](err); ok {
		return StageHTTP
	}
	if _, ok := errors.AsType[*ProviderStreamError](err); ok {
		return StageStream
	}
	if _, ok := StreamStall(err); ok {
		return StageStream
	}
	if errors.Is(err, netproxy.ErrInvalidProxy) {
		return StageProxy
	}
	if _, ok := errors.AsType[*netproxy.TunnelError](err); ok {
		return StageProxy
	}
	// The transport wraps every failure to reach or negotiate with a proxy in
	// one of these operations, whatever went wrong underneath.
	for op := range opErrors(err) {
		if op.Op == "proxyconnect" || strings.HasPrefix(op.Op, "socks") {
			return StageProxy
		}
	}
	if tlsFailure(err) {
		return StageTLS
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return StageDNS
	}
	for op := range opErrors(err) {
		if op.Op == "dial" {
			return StageConnect
		}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || connectionBroken(err) {
		// A *url.Error is the HTTP client failing before it had a response:
		// the connection closed during the handshake or while the request was
		// sent, which the error does not tell apart.
		if _, ok := errors.AsType[*url.Error](err); ok {
			return ""
		}
		return StageStream
	}
	return ""
}

// opErrors yields every *net.OpError in err's chain, outermost first.
func opErrors(err error) func(yield func(*net.OpError) bool) {
	return func(yield func(*net.OpError) bool) {
		for err != nil {
			op, ok := errors.AsType[*net.OpError](err)
			if !ok || !yield(op) {
				return
			}
			err = op.Err
		}
	}
}

func tlsFailure(err error) bool {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*tls.ECHRejectionError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.SystemRootsError](err); ok {
		return true
	}
	// Handshake failures the standard library reports as plain text: alerts
	// from the peer ("remote error: tls: …"), protocol errors ("tls: …"), the
	// transport's handshake timeout, and a server that answered the handshake
	// in plain HTTP, which net/http reports in place of the record error. Only
	// errors of a connection are read this way: any other text may mention TLS
	// without being a handshake.
	_, fromClient := errors.AsType[*url.Error](err)
	_, fromConn := errors.AsType[*net.OpError](err)
	if !fromClient && !fromConn {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "tls: ") || strings.Contains(text, "x509: ") || strings.Contains(text, "TLS handshake timeout") ||
		strings.Contains(text, "server gave HTTP response to HTTPS client")
}

// Winsock's codes for a connection reset or aborted by the peer. On Windows
// the errors of a socket carry these numbers, which errors.Is does not match
// against syscall.ECONNRESET and syscall.ECONNABORTED.
const (
	wsaECONNABORTED syscall.Errno = 10053
	wsaECONNRESET   syscall.Errno = 10054
)

// connectionBroken reports a connection the peer reset, aborted or closed
// while it was in use.
func connectionBroken(err error) bool {
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) {
		return true
	}
	errno, ok := errors.AsType[syscall.Errno](err)
	return ok && (errno == wsaECONNRESET || errno == wsaECONNABORTED)
}

// ProviderStreamError is an error the provider reported inside a stream
// rather than as an HTTP status.
type ProviderStreamError struct {
	Code    string
	Message string
}

func (e *ProviderStreamError) Error() string {
	detail := e.Message
	if e.Code != "" {
		detail = e.Code + ": " + detail
	}
	return "API stream error: " + detail
}

const maxProviderMessageRunes = 200

// secretLike matches words that look like credentials, so a provider that
// echoes part of a key in its error text does not leak it to the client.
var secretLike = regexp.MustCompile(`(?i)\b(?:sk|pk|rk|ak|key|token|bearer)[-_][A-Za-z0-9_\-]{8,}|[A-Za-z0-9_\-]{32,}`)

// ClassifyError describes err for clients. secrets are literal values (API
// keys, header values) that must never appear in the provider message.
func ClassifyError(err error, secrets ...string) ErrorDetail {
	out := classifyError(err, secrets...)
	out.Stage = FailureStage(err)
	return out
}

func classifyError(err error, secrets ...string) ErrorDetail {
	if err == nil {
		return ErrorDetail{Kind: FailureUnknown}
	}
	if he, ok := errors.AsType[*HTTPError](err); ok {
		out := ErrorDetail{Kind: httpFailureKind(he.StatusCode), UpstreamStatus: he.StatusCode, ProviderMessage: ProviderMessage(he.Body, secrets...)}
		if IsContextLimit(err) {
			out.Kind = FailureContextLimit
		}
		return out
	}
	if se, ok := errors.AsType[*ProviderStreamError](err); ok {
		return ErrorDetail{Kind: streamFailureKind(se.Code, se.Message), ProviderMessage: RedactProviderMessage(se.Message, secrets...)}
	}
	if IsContextLimit(err) {
		return ErrorDetail{Kind: FailureContextLimit}
	}
	if _, ok := StreamStall(err); ok {
		return ErrorDetail{Kind: FailureTimeout}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || connectionBroken(err) {
		return ErrorDetail{Kind: FailureConnectionLost}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorDetail{Kind: FailureTimeout}
	}
	if ne, ok := errors.AsType[net.Error](err); ok {
		if ne.Timeout() {
			return ErrorDetail{Kind: FailureTimeout}
		}
		return ErrorDetail{Kind: FailureUnreachable}
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return ErrorDetail{Kind: FailureUnreachable}
	}
	return ErrorDetail{Kind: FailureUnknown}
}

func httpFailureKind(status int) string {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return FailureInvalidAPIKey
	case status == http.StatusNotFound:
		return FailureNotFound
	case status == http.StatusTooManyRequests:
		return FailureRateLimited
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return FailureTimeout
	case status >= 500:
		return FailureServerError
	case status >= 400:
		return FailureBadRequest
	}
	return FailureUnknown
}

func streamFailureKind(code, message string) string {
	text := strings.ToLower(code + " " + message)
	for _, m := range contextLimitMarkers {
		if strings.Contains(text, m) {
			return FailureContextLimit
		}
	}
	code = strings.ToLower(code)
	switch {
	case strings.Contains(code, "rate_limit") || strings.Contains(code, "quota"):
		return FailureRateLimited
	case strings.Contains(code, "auth") || strings.Contains(code, "api_key") || strings.Contains(code, "permission"):
		return FailureInvalidAPIKey
	case strings.Contains(code, "not_found"):
		return FailureNotFound
	case strings.Contains(code, "overloaded") || strings.Contains(code, "server") || strings.Contains(code, "busy") || strings.Contains(code, "internal") || strings.Contains(code, "unavailable"):
		return FailureServerError
	case strings.Contains(code, "invalid_request"):
		return FailureBadRequest
	}
	return FailureProviderError
}

// ProviderMessage is the provider's own error message from a JSON error body,
// shortened and with credentials removed. Non-JSON bodies (HTML pages,
// proxies) give no message.
func ProviderMessage(body string, secrets ...string) string {
	var payload struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil {
		return ""
	}
	message := payload.Message
	if len(payload.Error) > 0 {
		var text string
		var nested struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(payload.Error, &text) == nil && text != "" {
			message = text
		} else if json.Unmarshal(payload.Error, &nested) == nil && nested.Message != "" {
			message = nested.Message
		}
	}
	if message == "" {
		message = payload.Detail
	}
	return RedactProviderMessage(message, secrets...)
}

// RedactProviderMessage collapses whitespace, removes the literal secrets and
// anything that looks like a credential, and shortens message to at most 200
// characters.
func RedactProviderMessage(message string, secrets ...string) string {
	message = strings.Join(strings.Fields(message), " ")
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	message = secretLike.ReplaceAllString(message, "[redacted]")
	if utf8.RuneCountInString(message) > maxProviderMessageRunes {
		message = string([]rune(message)[:maxProviderMessageRunes-1]) + "…"
	}
	return message
}
