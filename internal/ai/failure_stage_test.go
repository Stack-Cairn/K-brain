package ai

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/netproxy"
)

func TestFailureStage(t *testing.T) {
	post := func(err error) error {
		return &url.Error{Op: "Post", URL: "https://upstream.invalid/v1/chat/completions", Err: err}
	}
	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"http status", &HTTPError{Status: "401 Unauthorized", StatusCode: 401}, StageHTTP},
		{"wrapped http status", fmt.Errorf("request: %w", &HTTPError{Status: "502 Bad Gateway", StatusCode: 502}), StageHTTP},
		{"error inside the stream", &ProviderStreamError{Code: "overloaded_error", Message: "Overloaded"}, StageStream},
		{"stalled stream", StreamStallError{Idle: time.Minute}, StageStream},
		{"stream ended early", (&sseReader{sawData: true}).endError("Chat Completions"), StageStream},
		{"body cut off", fmt.Errorf("read body: %w", io.ErrUnexpectedEOF), StageStream},
		{"reset while reading", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, StageStream},
		// Winsock reports a reset as errno 10054, which is not syscall.ECONNRESET.
		{"reset while reading on Windows", &net.OpError{Op: "read", Net: "tcp", Err: syscall.Errno(10054)}, StageStream},
		{"aborted while reading on Windows", fmt.Errorf("read body: %w", syscall.Errno(10053)), StageStream},
		{"reset before a response on Windows", post(&net.OpError{Op: "read", Net: "tcp", Err: syscall.Errno(10054)}), ""},
		{"invalid app proxy", post(netproxy.ErrInvalidProxy), StageProxy},
		{"proxy refused", post(&net.OpError{Op: "proxyconnect", Net: "tcp", Err: dial(syscall.ECONNREFUSED)}), StageProxy},
		{"proxy name not found", post(&net.OpError{Op: "proxyconnect", Net: "tcp", Err: dial(&net.DNSError{Err: "no such host", Name: "proxy.invalid", IsNotFound: true})}), StageProxy},
		{"proxy refused the tunnel", post(&netproxy.TunnelError{StatusCode: 502, Status: "502 Bad Gateway"}), StageProxy},
		{"socks proxy", post(&net.OpError{Op: "socks connect", Net: "tcp", Err: errors.New("host unreachable")}), StageProxy},
		{"name not found", post(dial(&net.DNSError{Err: "no such host", Name: "upstream.invalid", IsNotFound: true})), StageDNS},
		{"refused", post(dial(syscall.ECONNREFUSED)), StageConnect},
		{"dial timeout", post(dial(context.DeadlineExceeded)), StageConnect},
		{"unknown authority", post(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), StageTLS},
		{"bare x509 error", post(x509.CertificateInvalidError{Reason: x509.Expired}), StageTLS},
		{"not a tls server", post(tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}), StageTLS},
		{"alert from the peer", post(errors.New("remote error: tls: handshake failure")), StageTLS},
		{"handshake timeout", post(errors.New("net/http: TLS handshake timeout")), StageTLS},
		// Closed before any response: the error does not say during which step.
		{"closed before a response", post(io.EOF), ""},
		{"reset before a response", post(syscall.ECONNRESET), ""},
		{"deadline", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), ""},
		{"not a request failure", errors.New("tool runtime exploded"), ""},
		// Text that mentions TLS without coming from a connection.
		{"tls words in another error", errors.New("read cert.pem: x509: malformed certificate"), ""},
		{"tls words in a tool error", fmt.Errorf("tool failed: %w", errors.New("remote error: tls: handshake failure")), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FailureStage(tc.err); got != tc.want {
				t.Fatalf("FailureStage(%v) = %q, want %q", tc.err, got, tc.want)
			}
			if got := ClassifyError(tc.err).Stage; got != tc.want {
				t.Fatalf("ClassifyError(%v).Stage = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// The stage is optional on the wire: a failure without one has no stage
// field, and one with a stage survives a round trip.
func TestErrorDetailStageOnTheWire(t *testing.T) {
	raw, err := json.Marshal(ErrorDetail{Kind: FailureUnknown})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "stage") {
		t.Fatalf("empty stage was written: %s", raw)
	}
	raw, err = json.Marshal(ErrorDetail{Kind: FailureUnreachable, Stage: StageTLS})
	if err != nil {
		t.Fatal(err)
	}
	var back ErrorDetail
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"stage":"tls"`) || back.Stage != StageTLS {
		t.Fatalf("stage round trip: %s -> %+v", raw, back)
	}
}

// A refused proxy tunnel and a reset reported with Winsock's number get the
// kinds their Unix forms get.
func TestClassifyErrorKindsOfProxyAndWindowsFailures(t *testing.T) {
	tunnel := &url.Error{Op: "Post", URL: "https://upstream.invalid/v1/chat/completions", Err: &netproxy.TunnelError{StatusCode: 403, Status: "403 Forbidden"}}
	if got := ClassifyError(tunnel); got != (ErrorDetail{Kind: FailureUnreachable, Stage: StageProxy}) {
		t.Fatalf("refused tunnel = %+v", got)
	}
	if strings.Contains(tunnel.Error(), "127.0.0.1") || !strings.Contains(tunnel.Error(), "403 Forbidden") {
		t.Fatalf("tunnel error text = %q", tunnel.Error())
	}
	reset := &net.OpError{Op: "read", Net: "tcp", Err: syscall.Errno(10054)}
	if got := ClassifyError(reset); got != (ErrorDetail{Kind: FailureConnectionLost, Stage: StageStream}) {
		t.Fatalf("windows reset = %+v", got)
	}
}
