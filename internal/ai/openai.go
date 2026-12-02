package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/netproxy"
	"github.com/Stack-Cairn/K-brain/internal/privacy"
)

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	// DurationMs, ExitCode, ExitStatus and TimedOut describe how the call ran,
	// for display; requests never carry them.
	DurationMs int64 `json:"duration_ms,omitempty"`
	// ExitCode is nonzero for a failed call: the command's status when a shell
	// tool reported one, else 1 for a result that reads as an error.
	ExitCode int `json:"exit_code,omitempty"`
	// ExitStatus is the exit status a shell tool reported, 0 included (see
	// tools.Result.ExitCode); nil for other calls.
	ExitStatus *int `json:"exit_status,omitempty"`
	TimedOut   bool `json:"timed_out,omitempty"`
	// QuestionAnswers is what the user answered a question tool call, one
	// entry per question; for display, like the fields above.
	QuestionAnswers []QuestionAnswer `json:"question_answers,omitempty"`
	// Elicitations are the forms MCP servers asked the user to fill during
	// the call and how each ended; for display.
	Elicitations []Elicitation `json:"elicitations,omitempty"`
	// MCPApp is the MCP App view of a successful MCP tool call, so a client
	// can render it again from history; for display.
	MCPApp *MCPAppRef `json:"mcp_app,omitempty"`
	// BadArgs is set when the model's arguments for this call were not a
	// JSON object; it holds an excerpt of what was sent. Arguments is then
	// "{}" so the call can be replayed to any provider, and the agent answers
	// it with an error instead of running the tool.
	BadArgs string `json:"bad_args,omitempty"`
}

// MCPAppRef is what history keeps of an MCP tool call's App view: enough to
// read the view (server and ui:// resource) and the call's raw result, which
// is stored beside the session rather than in the transcript.
type MCPAppRef struct {
	// ServerID is the configured MCP server.
	ServerID string `json:"server_id"`
	// Tool is the server's own name for the tool.
	Tool string `json:"tool"`
	// URI is the ui:// resource the tool declares.
	URI string `json:"uri"`
	// ResultStored says the raw CallToolResult was kept for the view.
	ResultStored bool `json:"result_stored,omitempty"`
}

func stripAuthored(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		out[i].Authored, out[i].Origin = false, ""
		out[i].SentAt = nil
		out[i].PromptContext = ""
		out[i].PromptSnapshots = nil
		out[i].Usage = nil
		out[i].Model = ""
		out[i].RewoundFrom = ""
		out[i].StopReason, out[i].RawStopReason, out[i].Error, out[i].ErrorDetail = "", "", "", nil
		out[i].CancelReason = ""
		out[i].ChildReports = nil
		out[i].HostedSearch = nil
		out[i].Reasoning = ""

		if len(out[i].ToolCalls) > 0 {
			calls := make([]ToolCall, len(out[i].ToolCalls))
			copy(calls, out[i].ToolCalls)
			for j := range calls {
				calls[j].DurationMs = 0
				calls[j].ExitCode = 0
				calls[j].ExitStatus = nil
				calls[j].TimedOut = false
				calls[j].QuestionAnswers = nil
				calls[j].Elicitations = nil
				calls[j].MCPApp = nil
				calls[j].BadArgs = ""
			}
			out[i].ToolCalls = calls
		}

		if len(out[i].Parts) > 0 {
			parts := make([]ContentPart, len(out[i].Parts))
			copy(parts, out[i].Parts)
			for j := range parts {
				parts[j].W = 0
				parts[j].H = 0
			}
			out[i].Parts = parts
		}
	}

	names := map[string]string{}
	for _, m := range out {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				names[tc.ID] = tc.Function.Name
			}
		}
	}
	for i := range out {
		if out[i].Role == "tool" && out[i].Name == "" {
			out[i].Name = names[out[i].ToolCallID]
		}
	}
	return out
}

func repairToolHistory(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	var pending []ToolCall
	answered := map[string]bool{}
	flush := func() {
		for _, call := range pending {
			if answered[call.ID] {
				continue
			}
			out = append(out, Message{
				Role:       "tool",
				Content:    "(interrupted before execution)",
				ToolCallID: call.ID,
				Name:       call.Function.Name,
			})
		}
		pending = nil
		answered = map[string]bool{}
	}
	for _, m := range msgs {
		if m.Role == "tool" {
			matched := false
			for _, call := range pending {
				if call.ID == m.ToolCallID && !answered[call.ID] {
					answered[call.ID] = true
					if m.Name == "" {
						m.Name = call.Function.Name
					}
					matched = true
					break
				}
			}
			if !matched {
				flush()

				out = append(out, Message{
					Role:    "user",
					Content: "[earlier tool result]\n" + m.Content,
					Parts:   m.Parts,
				})
				continue
			}
			out = append(out, m)
			continue
		}
		flush()
		out = append(out, m)
		if m.Role == "assistant" {
			pending = m.ToolCalls
		}
	}
	flush()
	return out
}

type Tool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

func NewTool(name, desc, schema string) Tool {
	t := Tool{Type: "function"}
	t.Function.Name = name
	t.Function.Description = desc
	t.Function.Parameters = json.RawMessage(schema)
	return t
}

type Client interface {
	Models(context.Context) ([]ModelInfo, error)
	Stream(context.Context, Request, func(string), func(string), func(id, name, args string)) (Message, Usage, error)
	Complete(context.Context, Request) (string, Usage, error)

	Clone() Client

	SetCacheKey(string)

	Endpoint() string
}

type OpenAI struct {
	BaseURL   string
	APIKey    string
	IsFullURL bool
	ModelsURL string
	Headers   http.Header
	HTTP      *http.Client

	MaxRetries int

	// StreamIdle bounds how long a streaming response may deliver no bytes
	// before the connection is treated as stalled. Zero uses the package
	// default; a negative value disables the watchdog. Embedded by the
	// Anthropic and Responses clients, so it covers those APIs too.
	StreamIdle time.Duration

	OnRetry func(RetryEvent)

	CacheKey                   string
	CacheRetention             string
	CacheSessionAffinity       bool
	CacheControlFormat         string
	SupportsLongCacheRetention bool
	SupportsPromptCacheKey     *bool
	CacheSessionAffinityFormat string
	ResponsesCacheOptions      bool
}

func (c *OpenAI) Clone() Client        { cp := *c; cp.Headers = c.Headers.Clone(); return &cp }
func (c *OpenAI) SetCacheKey(k string) { c.CacheKey = k }
func (c *OpenAI) Endpoint() string     { return c.BaseURL }

type CacheOptions struct {
	Retention             string
	SessionAffinity       bool
	ControlFormat         string
	SupportsLong          bool
	SupportsKey           *bool
	AffinityFormat        string
	ResponsesCacheOptions bool
}

func (c *OpenAI) SetCacheOptions(o CacheOptions) {
	if o.Retention == "" {
		o.Retention = "short"
	}
	if o.Retention != "none" && o.Retention != "short" && o.Retention != "long" {
		o.Retention = "short"
	}
	c.CacheRetention = o.Retention
	c.CacheSessionAffinity = o.SessionAffinity
	c.CacheControlFormat = o.ControlFormat
	c.SupportsLongCacheRetention = o.SupportsLong
	c.SupportsPromptCacheKey = nil
	if o.SupportsKey != nil {
		value := *o.SupportsKey
		c.SupportsPromptCacheKey = &value
	}
	c.CacheSessionAffinityFormat = o.AffinityFormat
	c.ResponsesCacheOptions = o.ResponsesCacheOptions
}

func (c *OpenAI) policy() retryPolicy { return newRetryPolicy(c.MaxRetries, c.OnRetry) }

func New(baseURL, apiKey string) *OpenAI {
	return NewWithOptions(baseURL, apiKey, false, "", nil)
}

func NewWithOptions(baseURL, apiKey string, full bool, modelsURL string, headers map[string]string) *OpenAI {
	h := make(http.Header)
	for k, v := range headers {
		h.Set(k, v)
	}
	return &OpenAI{
		BaseURL: strings.TrimRight(baseURL, "/"), APIKey: apiKey, IsFullURL: full, ModelsURL: modelsURL, Headers: h,
		HTTP:           &http.Client{Transport: privacy.WrapTransport(netproxy.Transport(false)), Timeout: 10 * time.Minute},
		CacheRetention: "short",
	}
}

func (c *OpenAI) SetOnRetry(fn func(RetryEvent)) {
	c.OnRetry = fn
}

func (c *OpenAI) SetMaxRetries(n int) { c.MaxRetries = n }

// SetUseProxy selects the proxied or direct transport for this provider.
func (c *OpenAI) SetUseProxy(on bool) {
	h := *c.HTTP
	h.Transport = privacy.WrapTransport(netproxy.Transport(on))
	c.HTTP = &h
}

type Request struct {
	NativeWebSearch      bool      `json:"-"`
	NativeSearchProvider string    `json:"-"`
	Model                string    `json:"model"`
	Messages             []Message `json:"messages"`
	Tools                []Tool    `json:"tools,omitempty"`
	MaxTokens            int       `json:"max_tokens,omitempty"`
	ReasoningEffort      string    `json:"reasoning_effort,omitempty"`

	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	Stream      bool     `json:"stream"`

	PromptCacheKey       string `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention string `json:"prompt_cache_retention,omitempty"`
	StreamOptions        *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options,omitempty"`
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`

	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
	PromptCacheHitTokens   int `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheWriteTokens int `json:"prompt_cache_write_tokens,omitempty"`
}

func (u Usage) Cached() int {
	if u.PromptTokensDetails == nil {
		return u.PromptCacheHitTokens
	}
	if u.PromptTokensDetails.CachedTokens > 0 {
		return u.PromptTokensDetails.CachedTokens
	}
	return u.PromptCacheHitTokens
}

func (u Usage) CacheWrite() int {
	if u.PromptCacheWriteTokens > 0 {
		return u.PromptCacheWriteTokens
	}
	return 0
}

type delta struct {
	Content string `json:"content"`

	ReasoningContent string `json:"reasoning_content"`
	Reasoning        string `json:"reasoning"`
	ReasoningText    string `json:"reasoning_text"`
	Refusal          string `json:"refusal"`
	ToolCalls        []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

type chunk struct {
	Choices []struct {
		Delta           delta  `json:"delta"`
		FinishReason    string `json:"finish_reason"`
		ServerToolEvent struct {
			Type string `json:"type"`
		} `json:"server_tool_event"`
	} `json:"choices"`
	Error *apiError `json:"error"`
	Usage *Usage    `json:"usage"`
}

type apiError struct {
	Message string `json:"message"`
}

var contextLimitMarkers = []string{
	"context_length_exceeded",
	"maximum context length",
	"prompt_too_long",
	"prompt is too long",
	"input_too_large",
	"context window",
}

// contextLimitPattern matches the "<used> tokens > <max>" form providers and
// relays use to report an oversized prompt, e.g. Anthropic's
// "prompt is too long: 210000 tokens > 200000 maximum" or a relay's
// "(664630 tokens > 500000 tokens)".
var contextLimitPattern = regexp.MustCompile(`(\d+)\s*tokens?\s*>\s*(\d+)`)

// maxContextPattern matches OpenAI's "maximum context length is 128000 tokens".
var maxContextPattern = regexp.MustCompile(`(?i)maximum context length is\s*(\d+)`)

// ContextLimitFromError returns the context window a provider reported when it
// rejected a prompt as too large, or 0 when the error states none. The window a
// model catalog advertises can exceed what a given endpoint accepts (relays
// often cap it lower), so this is the authoritative figure once seen.
func ContextLimitFromError(err error) int {
	if !IsContextLimit(err) {
		return 0
	}
	text := err.Error()
	if he, ok := errors.AsType[*HTTPError](err); ok && he.Body != "" {
		text = he.Body
	}
	if m := contextLimitPattern.FindStringSubmatch(text); m != nil {
		if n, perr := strconv.Atoi(m[2]); perr == nil && n > 0 {
			return n
		}
	}
	if m := maxContextPattern.FindStringSubmatch(text); m != nil {
		if n, perr := strconv.Atoi(m[1]); perr == nil && n > 0 {
			return n
		}
	}
	return 0
}

func IsContextLimit(err error) bool {
	if err == nil {
		return false
	}
	if he, ok := errors.AsType[*HTTPError](err); ok {
		if strings.HasPrefix(he.Status, "400") || strings.HasPrefix(he.Status, "413") {
			b := strings.ToLower(he.Body)
			for _, m := range contextLimitMarkers {
				if strings.Contains(b, m) {
					return true
				}
			}
		}
		return false
	}
	s := strings.ToLower(err.Error())
	for _, m := range contextLimitMarkers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

type ModelInfo struct {
	ID                  string   `json:"id"`
	ContextLength       int      `json:"context_length,omitempty"`
	MaxCompletionTokens int      `json:"max_completion_tokens,omitempty"`
	ReasoningEfforts    []string `json:"reasoning_efforts,omitempty"`
	Pricing             *Pricing `json:"pricing,omitempty"`

	OutputModalities []string `json:"output_modalities,omitempty"`
	InputModalities  []string `json:"input_modalities,omitempty"`
}

func (mi ModelInfo) SupportsVision() bool {
	return slices.Contains(mi.InputModalities, "image")
}

func (c *OpenAI) Models(ctx context.Context) ([]ModelInfo, error) {
	return c.modelsWithHeaders(ctx, c.Headers)
}

func (c *OpenAI) modelsWithHeaders(ctx context.Context, headers http.Header) ([]ModelInfo, error) {
	endpoints := []string{c.modelCatalogURL()}
	if c.ModelsURL == "" && !c.IsFullURL {
		u, err := url.Parse(endpoints[0])
		if err == nil {
			root := strings.TrimSuffix(u.EscapedPath(), "/models")
			if !modelCatalogVersionSuffix.MatchString(root) {
				path := root + "/v1/models"
				u.Path, _ = url.PathUnescape(path)
				u.RawPath = path
				endpoints = append(endpoints, u.String())
			}
		}
	}
	for i, endpoint := range endpoints {
		models, err := c.modelsAtURL(ctx, endpoint, headers)
		if err == nil || i == len(endpoints)-1 || ctx.Err() != nil {
			return models, err
		}
		// Root relays may expose only /v1/models or serve an HTML landing page.
		var syntax *json.SyntaxError
		httpErr, ok := errors.AsType[*HTTPError](err)
		if !(ok && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed)) && !errors.As(err, &syntax) {
			return nil, err
		}
	}
	return nil, nil
}

func (c *OpenAI) modelsAtURL(ctx context.Context, endpoint string, headers http.Header) ([]ModelInfo, error) {
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	for name, values := range headers {
		hr.Header[name] = append([]string(nil), values...)
	}
	if !hasHeader(headers, "Authorization") {
		hr.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, newHTTPError(resp, string(b))
	}
	var list struct {
		Data []ModelInfo `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}
	return list.Data, nil
}

func hasHeader(headers http.Header, name string) bool {
	for key := range headers {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

func (c *OpenAI) modelCatalogURL() string {
	if c.ModelsURL != "" {
		return c.ModelsURL
	}
	if c.IsFullURL {
		return fullURLModelCatalog(c.BaseURL, "v1")
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return strings.TrimRight(c.BaseURL, "/") + "/models"
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	for _, suffix := range []string{"/chat/completions", "/responses", "/response", "/messages", "/models"} {
		if strings.HasSuffix(strings.ToLower(path), suffix) {
			path = path[:len(path)-len(suffix)]
			break
		}
	}
	path += "/models"
	u.Path, _ = url.PathUnescape(path)
	u.RawPath = path
	return u.String()
}

var modelCatalogVersionSuffix = regexp.MustCompile(`(?i)/v\d+(?:beta)?$`)

// Full generation endpoints use LiveAgent's parent API root, not the generation URL.
func fullURLModelCatalog(endpoint, version string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	u.RawQuery, u.Fragment, u.RawFragment = "", "", ""
	u.ForceQuery = false
	path := strings.TrimRight(u.EscapedPath(), "/")
	lowerPath := strings.ToLower(path)
	root := ""
	for _, marker := range []string{"/v1/", "/v1beta/"} {
		if index := strings.Index(lowerPath, marker); index >= 0 {
			root = path[:index+len(marker)-1]
			break
		}
	}
	if root == "" {
		if index := strings.LastIndex(path, "/"); index > 0 {
			root = path[:index]
		}
	}
	root = modelCatalogVersionSuffix.ReplaceAllString(strings.TrimRight(root, "/"), "")
	if root == "" {
		root = "/"
	}
	if strings.HasSuffix(strings.ToLower(path), "/models") && strings.HasSuffix(strings.ToLower(root), "/"+strings.ToLower(version)) {
		return u.String()
	}
	if strings.HasSuffix(strings.ToLower(root), "/"+strings.ToLower(version)) {
		path = root + "/models"
	} else {
		path = strings.TrimRight(root, "/") + "/" + version + "/models"
	}
	u.Path, _ = url.PathUnescape(path)
	u.RawPath = path
	return u.String()
}

func clampCacheKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 64 {
		return key
	}
	hash := sha256.Sum256([]byte(key))
	return hex.EncodeToString(hash[:])
}

func (c *OpenAI) applyCache(req *Request) {
	retention := c.CacheRetention
	if retention == "" {
		retention = "short"
	}
	if retention == "none" {
		req.PromptCacheKey = ""
		req.PromptCacheRetention = ""
		return
	}
	if req.PromptCacheKey == "" {
		req.PromptCacheKey = c.CacheKey
	}
	req.PromptCacheKey = clampCacheKey(req.PromptCacheKey)
	if c.SupportsPromptCacheKey != nil && !*c.SupportsPromptCacheKey {
		req.PromptCacheKey = ""
	}
	req.PromptCacheRetention = ""
	if retention == "long" && c.SupportsLongCacheRetention {
		req.PromptCacheRetention = "24h"
	}
}

func (c *OpenAI) applyCacheHeaders(req *http.Request) {
	if c.CacheRetention == "none" {
		return
	}
	key, ok := req.Context().Value(cacheRequestKey{}).(string)
	if !ok {
		key = clampCacheKey(c.CacheKey)
	}
	if key == "" {
		return
	}
	format := c.CacheSessionAffinityFormat
	if format == "" && c.CacheSessionAffinity {
		switch CacheEndpointHost(c.BaseURL) {
		case "api.openai.com":
			format = "openai"
		case "openrouter.ai":
			format = "openrouter"
		}
	}
	set := func(name string) {
		if !hasHeader(req.Header, name) {
			req.Header.Set(name, key)
		}
	}
	switch format {
	case "openai":
		set("session_id")
		fallthrough
	case "openai-nosession":
		set("x-client-request-id")
		set("x-session-affinity")
	case "openrouter":
		set("x-session-id")
	}
}

func (c *OpenAI) Stream(ctx context.Context, req Request, onText, onThink func(string), onToolCall func(id, name, args string)) (Message, Usage, error) {
	if deepSeekFunctionSearch(req) {
		return c.streamDeepSeekFunctions(ctx, req, onText, onThink, onToolCall)
	}
	if req.NativeWebSearch && !deepSeekWebToolsModel(req.Model) {
		return Message{}, Usage{}, fmt.Errorf("native web search is unsupported for Chat Completions model %q; use DeepSeek Flash, Responses, Anthropic Messages, or Gemini, or configure webSearch so the web_search tool can search instead", req.Model)
	}
	return c.streamChat(ctx, req, onText, onThink, onToolCall)
}

func (c *OpenAI) streamChat(ctx context.Context, req Request, onText, onThink func(string), onToolCall func(id, name, args string)) (Message, Usage, error) {
	req.Stream = true
	req.StreamOptions = &struct {
		IncludeUsage bool `json:"include_usage"`
	}{IncludeUsage: true}
	req.Messages = prepareRequestHistory(req.Messages, APIChatCompletions, c.Endpoint(), req.Model)
	if err := validateAttachments(req.Messages, false, "Chat Completions"); err != nil {
		return Message{}, Usage{}, err
	}
	ctx = c.cacheContext(ctx, req)
	c.applyCache(&req)
	body, err := c.chatBody(req)
	if err != nil {
		return Message{}, Usage{}, err
	}
	var msg Message
	var usage Usage
	emitted := false
	wrapText := func(text string) {
		emitted = true
		if onText != nil {
			onText(text)
		}
	}
	wrapThink := func(text string) {
		emitted = true
		if onThink != nil {
			onThink(text)
		}
	}
	wrapTool := func(id, name, args string) {
		emitted = true
		if onToolCall != nil && id != "" {
			onToolCall(id, name, args)
		}
	}
	err = c.policy().run(ctx, func() (err error) {
		msg, usage, err = c.streamOnce(ctx, body, wrapText, wrapThink, wrapTool, func() { emitted = true })
		return err
	}, func() bool { return emitted || usage.PromptTokens != 0 || usage.CompletionTokens != 0 })
	if err != nil {
		return Message{}, usage, err
	}
	if msg.Replay != nil {
		msg.Replay.Model = req.Model
	}
	return msg, usage, nil
}

func (c *OpenAI) streamOnce(ctx context.Context, body []byte, onText, onThink func(string), onToolCall func(id, name, args string), onUsage func()) (Message, Usage, error) {
	sctx, idleGuard := newIdleStream(ctx, idleOr(c.StreamIdle), "OpenAI")
	defer idleGuard.close()
	resp, err := c.postJSONOnce(sctx, "/chat/completions", body, true, nil)
	if err != nil {
		return Message{}, Usage{}, idleGuard.stalled(err)
	}
	defer resp.Body.Close()

	msg := Message{Role: "assistant"}
	search := newSearchStream(ctx, "deepseek")
	searchCompleted := false
	defer func() { search.finish(!searchCompleted) }()
	var serverToolCalls json.RawMessage
	// reasoning is what is replayed to the provider; thought is everything the
	// stream showed, kept on the message for display.
	var reasoning strings.Builder
	var thought thoughtText
	onThink = thought.wrap(onThink)
	var usage Usage
	var calls []ToolCall
	callPositions := make(map[int]int)
	var content streamText
	arguments := map[int]*streamText{}
	finish := ""
	completed := false
	sse := newSSEReader(idleGuard.wrap(resp.Body))
	for {
		event, ok := sse.next()
		if !ok {
			break
		}
		data := strings.TrimSpace(event.Data)
		if data == "[DONE]" {
			completed = true
			break
		}
		var ch chunk
		if err := decodeStreamEvent(data, &ch); err != nil {
			return Message{}, usage, err
		}
		if ch.Usage != nil {
			usage = *ch.Usage
			onUsage()
		}
		if ch.Error != nil {

			return Message{}, usage, nonRetryable{fmt.Errorf("api error: %s", ch.Error.Message)}
		}
		if event.Type == "error" {
			return Message{}, usage, providerStreamError(json.RawMessage(data), "Chat Completions request failed")
		}
		if len(ch.Choices) == 0 {
			continue
		}
		if raw := search.acceptDeepSeekChat(data); len(raw) > 0 {
			serverToolCalls = raw
		}
		if len(search.blocks) > 0 {
			onUsage() // Search progress is externally visible; do not replay it on retry.
		}
		if fr := ch.Choices[0].FinishReason; fr != "" {
			finish = fr
		}
		d := ch.Choices[0].Delta
		if d.Refusal != "" {
			return Message{}, usage, providerStreamError(nil, "Chat Completions refusal: "+d.Refusal)
		}
		if delta := firstNonEmpty(d.ReasoningContent, d.Reasoning, d.ReasoningText); delta != "" {
			reasoning.WriteString(delta)
			onThink(delta)
		}
		if ch.Choices[0].ServerToolEvent.Type == "step_reasoning_done" {
			// Earlier thinking belongs to server_tool_calls; only the final
			// step is replayed as message.reasoning_content.
			reasoning.Reset()
		}
		if d.Content != "" {
			msg.Content = content.append(msg.Content, d.Content)
			if onText != nil {
				onText(d.Content)
			}
		}
		for _, tc := range d.ToolCalls {
			pos, ok := callPositions[tc.Index]
			if !ok {
				pos = len(calls)
				callPositions[tc.Index] = pos
				calls = append(calls, ToolCall{Type: "function"})
			}
			cur := &calls[pos]
			if tc.ID != "" {
				cur.ID = tc.ID
			}
			if tc.Function.Name != "" && tc.Function.Name != cur.Function.Name {
				cur.Function.Name += tc.Function.Name
			}
			cur.Function.Arguments = streamTextFor(arguments, pos).append(cur.Function.Arguments, tc.Function.Arguments)

			if onToolCall != nil {
				onToolCall(cur.ID, cur.Function.Name, cur.Function.Arguments)
			}
		}
	}
	if sse.err != nil {
		return Message{}, usage, sse.err
	}
	if !completed && finish == "" {
		return Message{}, usage, sse.endError("Chat Completions")
	}
	if finish == "content_filter" {
		return Message{}, usage, providerStreamError(nil, "Chat Completions content_filter")
	}
	msg.Reasoning = thought.String()
	if reasoning.Len() > 0 {
		raw, _ := json.Marshal(map[string]string{"text": reasoning.String()})
		msg.Replay = &ProviderReplay{API: APIChatCompletions, Endpoint: c.Endpoint(), Blocks: []json.RawMessage{raw}}
	}

	if len(serverToolCalls) > 0 {
		if msg.Replay == nil {
			msg.Replay = &ProviderReplay{API: APIChatCompletions, Endpoint: c.Endpoint()}
		}
		raw, _ := json.Marshal(map[string]json.RawMessage{"server_tool_calls": serverToolCalls})
		msg.Replay.Blocks = append(msg.Replay.Blocks, raw)
	}
	searchCompleted = true
	search.finish(false)
	msg.HostedSearch = search.blocks
	if finish == "length" {
		return finishMessage(msg, calls, finish, onText), usage, nil
	}

	for i, tc := range calls {
		if tc.Function.Arguments != "" && !validToolCallArgs(tc.Function.Arguments) {
			calls[i] = malformedToolCall(tc)
		}
	}
	return finishMessage(msg, calls, finish, onText), usage, nil
}

func validToolCallArgs(s string) bool {
	var obj map[string]any
	return json.Unmarshal([]byte(s), &obj) == nil && obj != nil
}

// malformedToolCall keeps a call whose arguments are not a JSON object rather
// than dropping it: dropping it ended the turn with no visible failure and
// gave the model nothing to correct. The call is answered with an error (see
// ToolCall.BadArgs) so the model can send it again.
func malformedToolCall(tc ToolCall) ToolCall {
	raw := strings.TrimSpace(tc.Function.Arguments)
	if r := []rune(raw); len(r) > 200 {
		raw = string(r[:200]) + "…"
	}
	if raw == "" {
		raw = "(empty)"
	}
	tc.BadArgs = raw
	tc.Function.Arguments = "{}"
	return tc
}

func (c *OpenAI) Complete(ctx context.Context, req Request) (string, Usage, error) {
	req.Stream = false
	req.Messages = prepareRequestHistory(req.Messages, APIChatCompletions, c.Endpoint(), req.Model)
	if err := validateAttachments(req.Messages, false, "Chat Completions"); err != nil {
		return "", Usage{}, err
	}
	ctx = c.cacheContext(ctx, req)
	c.applyCache(&req)
	body, err := c.chatBody(req)
	if err != nil {
		return "", Usage{}, err
	}
	var text string
	var usage Usage
	err = c.policy().run(ctx, func() (err error) {
		text, usage, err = c.completeOnce(ctx, body)
		return err
	}, nil)
	return text, usage, err
}

func (c *OpenAI) completeOnce(ctx context.Context, body []byte) (string, Usage, error) {
	resp, err := c.postJSONOnce(ctx, "/chat/completions", body, false, nil)
	if err != nil {
		return "", Usage{}, err
	}
	defer resp.Body.Close()

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *Usage          `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", Usage{}, err
	}
	var usage Usage
	if out.Usage != nil {
		usage = *out.Usage
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return "", usage, providerStreamError(out.Error, "Chat Completions request failed")
	}
	if len(out.Choices) == 0 {
		return "", usage, nonRetryable{errors.New("no choices in completion response")}
	}
	if out.Choices[0].FinishReason == "length" {
		return out.Choices[0].Message.Content, usage, &OutputLimitError{Reason: "length"}
	}
	if out.Choices[0].FinishReason == "content_filter" || out.Choices[0].Message.Refusal != "" {
		return "", usage, providerStreamError(nil, "Chat Completions response was refused or filtered")
	}
	return out.Choices[0].Message.Content, usage, nil
}
