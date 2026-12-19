package ai

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The most common TLS failure with a relay: the address says https:// but the
// server speaks plain HTTP. The TLS handshake fails (the probe's tls step
// reports it as failed), but net/http turns the tls.RecordHeaderError into the
// plain text "http: server gave HTTP response to HTTPS client", so a real run
// gets no stage. The synthetic case "not a tls server" in
// failure_stage_test.go wraps a bare tls.RecordHeaderError, which the real
// transport never returns for this server.
func TestReviewFailureStageOfHTTPSToAPlainHTTPServer(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()
	client := New(strings.Replace(plain.URL, "http://", "https://", 1), "key")
	client.MaxRetries = 1
	_, _, err := client.Stream(t.Context(), Request{Model: "m", Messages: []Message{{Role: "user", Content: "ping"}}, MaxTokens: 1}, nil, nil, nil)
	if err == nil {
		t.Fatal("request to a plain HTTP server over https succeeded")
	}
	if got := ClassifyError(err); got.Stage != StageTLS {
		t.Fatalf("ClassifyError(%q) = %+v, want stage %q", err, got, StageTLS)
	}
}
