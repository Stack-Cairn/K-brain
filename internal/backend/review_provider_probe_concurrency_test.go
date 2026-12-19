package backend

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/config"
)

// Sixteen probes of the same provider at once all finish with a complete,
// passing result, and leave no goroutines behind (run with -race).
func TestReviewProviderProbeConcurrentProbes(t *testing.T) {
	upstream := &probeUpstream{}
	server := httptest.NewServer(upstream)
	defer server.Close()
	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: server.URL, APIKey: probeTestKey},
	}})
	before := runtime.NumGoroutine()
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for range 16 {
		wg.Go(func() {
			status, raw := probeRequest(t, backend, "p", `{"model":"fixture-model"}`)
			if status != http.StatusOK {
				errs <- raw
				return
			}
			if result := decodeProbe(t, raw); !result.OK {
				errs <- raw
			}
		})
	}
	wg.Wait()
	close(errs)
	for raw := range errs {
		t.Errorf("probe failed: %s", raw)
	}
	upstream.mu.Lock()
	chats, models := len(upstream.chats), upstream.models
	upstream.mu.Unlock()
	if chats != 16 || models != 16 {
		t.Fatalf("upstream saw %d model lists and %d chats, want 16 each", models, chats)
	}
	backend.Client().CloseIdleConnections()
	server.CloseClientConnections()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+4 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+4 {
		buf := make([]byte, 1<<20)
		t.Fatalf("goroutines: %d before, %d after\n%s", before, n, buf[:runtime.Stack(buf, true)])
	}
}

// A client that disconnects while the chat step waits for the provider ends
// the probe: the provider's request is cancelled promptly instead of running
// to the 30-second probe limit.
func TestReviewProviderProbeEndsWhenTheClientLeaves(t *testing.T) {
	chatStarted := make(chan struct{})
	chatEnded := make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"fixture-model"}]}`)
			return
		}
		once.Do(func() { close(chatStarted) })
		<-r.Context().Done()
		close(chatEnded)
	}))
	defer upstream.Close()
	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: upstream.URL, APIKey: probeTestKey},
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, backend.URL+"/v1/settings/providers/p/probe", strings.NewReader(`{"model":"fixture-model"}`))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := backend.Client().Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-chatStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("chat step did not start")
	}
	cancel()
	<-done
	select {
	case <-chatEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the provider's chat request kept running after the client left")
	}
}
