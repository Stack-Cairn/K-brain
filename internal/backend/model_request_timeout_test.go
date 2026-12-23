package backend

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

// Exercise net/http's own timeout while reading a live Responses body. The
// run stays active, so its terminal and saved reply must both report timeout.
func TestResponsesBodyTimeoutPreservesReplyAndLogsDuration(t *testing.T) {
	logged := captureLogEvents(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial reply\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	client := ai.NewResponses(upstream.URL, "fixture")
	if client.HTTP.Timeout != 10*time.Minute {
		t.Fatalf("unexpected production timeout %s", client.HTTP.Timeout)
	}
	client.HTTP.Timeout = 500 * time.Millisecond
	client.MaxRetries = 1
	store, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s, server := startProviderBackend(t, store, t.TempDir(), client)
	defer s.Close()
	defer server.Close()
	sess := createTestSession(t, server.URL)
	terminal, created := runFailure(t, server.URL, sess.ID, "read-timeout")
	want := protocol.ErrorDetail{Kind: ai.FailureTimeout, Stage: ai.StageStream}
	if terminal.ErrorDetail == nil || *terminal.ErrorDetail != want || terminal.CancelReason != "" {
		t.Fatalf("terminal = %+v, detail = %+v", terminal, terminal.ErrorDetail)
	}
	history := getSession(t, server.URL, sess.ID).Messages
	if len(created) != 1 || len(history) != 2 || history[1].ID != created[0].ID {
		t.Fatalf("created = %+v, history = %+v", created, history)
	}
	for _, m := range []protocol.Message{created[0], history[1]} {
		if m.StopReason != "error" || m.ErrorDetail == nil || *m.ErrorDetail != want || m.Error != terminal.Error || len(m.Content) != 1 || m.Content[0].Text != "partial reply" {
			t.Fatalf("failed reply = %+v", m)
		}
	}
	lines := logged("model.request")
	if len(lines) != 1 || !strings.Contains(lines[0], "kind=timeout stage=stream") || strings.Contains(lines[0], "partial reply") {
		t.Fatalf("model.request = %q", lines)
	}
	match := regexp.MustCompile(` duration_ms=(\d+) last_attempt_ms=(\d+) `).FindStringSubmatch(lines[0])
	if match == nil {
		t.Fatalf("missing durations in %q", lines[0])
	}
	total, _ := strconv.ParseInt(match[1], 10, 64)
	attempt, _ := strconv.ParseInt(match[2], 10, 64)
	if total < client.HTTP.Timeout.Milliseconds()-20 || attempt <= 0 || attempt > total {
		t.Fatalf("unexpected durations in %q", lines[0])
	}
}

func TestWrappedDeadlineBeforeReplyIsTimeout(t *testing.T) {
	logged := captureLogEvents(t)
	store, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	client := &failingStreamClient{err: fmt.Errorf("awaiting headers: %w", context.DeadlineExceeded)}
	s, server := startProviderBackend(t, store, t.TempDir(), client)
	defer s.Close()
	defer server.Close()
	sess := createTestSession(t, server.URL)
	terminal, created := runFailure(t, server.URL, sess.ID, "header-timeout")
	if terminal.ErrorDetail == nil || terminal.ErrorDetail.Kind != ai.FailureTimeout || terminal.ErrorDetail.Stage != "" || len(created) != 1 || created[0].StopReason != "error" {
		t.Fatalf("terminal = %+v, created = %+v", terminal, created)
	}
	if lines := logged("model.request"); len(lines) != 1 || !strings.Contains(lines[0], " duration_ms=") || strings.Contains(lines[0], "last_attempt_ms=") {
		t.Fatalf("unexpected model.request = %q", lines)
	}
}
