package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

type Responses struct{ *OpenAI }

func NewResponses(baseURL, apiKey string) *Responses {
	return &Responses{OpenAI: New(baseURL, apiKey)}
}

func (c *Responses) Clone() Client { cp := *c.OpenAI; return &Responses{OpenAI: &cp} }

func (c *Responses) Complete(ctx context.Context, req Request) (string, Usage, error) {
	resp, err := c.request(ctx, req, false)
	if err != nil {
		return "", Usage{}, err
	}
	defer resp.Body.Close()
	var wire responsesResult
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return "", Usage{}, err
	}
	usage := responsesUsage(nil, wire.Usage)
	if err := wire.resultError(); err != nil {
		return "", usage, err
	}
	var b strings.Builder
	for _, item := range wire.Output {
		for _, part := range item.Content {
			b.WriteString(part.Text)
		}
	}
	if wire.Status == "incomplete" {
		return b.String(), usage, &OutputLimitError{Reason: wire.stopReason()}
	}
	return b.String(), usage, nil
}

func (c *Responses) request(ctx context.Context, req Request, stream bool) (*http.Response, error) {
	req.Messages = prepareRequestHistory(req.Messages, APIResponses, c.Endpoint(), req.Model)
	if err := validateAttachments(req.Messages, true, "Responses"); err != nil {
		return nil, err
	}
	ctx = c.cacheContext(ctx, req)
	c.applyCache(&req)
	payload, err := responsesPayload(req, stream)
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.ToLower(req.Model), "grok") || req.NativeSearchProvider == "xai" {
		delete(payload, "reasoning")
	}
	if c.ResponsesCacheOptions {
		delete(payload, "prompt_cache_retention")
		if c.CacheRetention == "none" {
			payload["prompt_cache_options"] = map[string]any{"mode": "explicit"}
		}
		if c.CacheRetention == "long" && c.SupportsLongCacheRetention {
			payload["prompt_cache_options"] = map[string]any{"ttl": "30m"}
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.postJSON(ctx, "/responses", body, stream, nil)
	reasoning, _ := payload["reasoning"].(map[string]any)
	if err == nil || ctx.Err() != nil || reasoning["summary"] == nil || !summaryRejected(err) {
		return resp, err
	}
	// Only an explicit parameter rejection before streaming is safe to replay.
	// Keep the original effort, cache settings, tools and input intact.
	delete(reasoning, "summary")
	body, err = json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return c.postJSONOnce(ctx, "/responses", body, stream, nil)
}

func supportsReasoningSummary(model string) bool {
	// Relays often prefix the model with a provider name.
	name := strings.ToLower(strings.TrimSpace(model))
	name = name[strings.LastIndexByte(name, '/')+1:]
	return openAIReasoningModel(name) || strings.HasPrefix(name, "gpt-6")
}

func summaryRejected(err error) bool {
	he, ok := errors.AsType[*HTTPError](err)
	if !ok || (he.StatusCode != http.StatusBadRequest && he.StatusCode != http.StatusUnprocessableEntity) {
		return false
	}
	var wire struct {
		Error struct{ Param, Code, Message string }
	}
	if json.Unmarshal([]byte(he.Body), &wire) != nil {
		return false
	}
	e := wire.Error
	if e.Param != "" && e.Param != "reasoning.summary" {
		return false
	}
	message := strings.ToLower(e.Message)
	if e.Param == "" && !strings.Contains(message, "reasoning.summary") {
		return false
	}
	switch e.Code {
	case "unknown_parameter", "unsupported_parameter", "unsupported_value":
		return true
	}
	return strings.Contains(message, "unknown parameter") || strings.Contains(message, "unrecognized parameter") ||
		strings.Contains(message, "unsupported") || strings.Contains(message, "not supported") || strings.Contains(message, "does not support")
}

func responsesPayload(req Request, stream bool) (map[string]any, error) {
	input, err := responsesInput(req.Messages)
	if err != nil {
		return nil, err
	}
	p := map[string]any{"model": req.Model, "input": input, "stream": stream, "store": false, "include": []string{"reasoning.encrypted_content"}}
	if req.MaxTokens > 0 {
		p["max_output_tokens"] = req.MaxTokens
	}
	if req.ReasoningEffort != "" {
		reasoning := map[string]any{"effort": openAIEffort(req.Model, req.ReasoningEffort)}
		if stream && !reasoningDisabled(req.ReasoningEffort) && supportsReasoningSummary(req.Model) && req.NativeSearchProvider != "xai" {
			reasoning["summary"] = "auto"
		}
		p["reasoning"] = reasoning
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			var params any
			_ = json.Unmarshal(t.Function.Parameters, &params)
			tools = append(tools, map[string]any{"type": "function", "name": t.Function.Name, "description": t.Function.Description, "parameters": params})
		}
		p["tools"] = tools
	}
	if req.NativeWebSearch {
		toolType := "web_search"
		if req.NativeSearchProvider == "xai" {
			toolType = "x_search"
		}
		p["tools"] = appendSearchTool(p["tools"], map[string]any{"type": toolType})
		include := "web_search_call.action.sources"
		if req.NativeSearchProvider == "xai" {
			include = "x_search_call.action.sources"
		}
		p["include"] = append(p["include"].([]string), include)
	}
	if req.PromptCacheKey != "" {
		p["prompt_cache_key"] = req.PromptCacheKey
	}
	if req.PromptCacheRetention != "" {
		p["prompt_cache_retention"] = req.PromptCacheRetention
	}
	return p, nil
}

func responsesInput(msgs []Message) ([]any, error) {
	out := make([]any, 0, len(msgs))
	for _, m := range msgs {
		blocks, err := responsesContent(m)
		if err != nil {
			return nil, err
		}
		switch m.Role {
		case "tool":
			var output any = m.Content
			if len(m.Parts) > 0 {
				output = blocks
			}
			out = append(out, map[string]any{"type": "function_call_output", "call_id": m.ToolCallID, "output": output})
		case "assistant":
			if m.Replay != nil && m.Replay.API == APIResponses {
				for _, raw := range m.Replay.Blocks {
					out = append(out, raw)
				}
			}
			if len(blocks) > 0 {
				out = append(out, map[string]any{"type": "message", "role": "assistant", "content": blocks})
			}
			for _, tc := range m.ToolCalls {
				out = append(out, map[string]any{"type": "function_call", "call_id": tc.ID, "name": tc.Function.Name, "arguments": tc.Function.Arguments})
			}
		default:
			if len(blocks) > 0 {
				out = append(out, map[string]any{"type": "message", "role": m.Role, "content": blocks})
			}
		}
	}
	return out, nil
}

func responsesUsage(response, direct json.RawMessage) Usage {
	raw := direct
	if len(raw) == 0 && len(response) > 0 {
		var x struct {
			Usage json.RawMessage `json:"usage"`
		}
		_ = json.Unmarshal(response, &x)
		raw = x.Usage
	}
	var u struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		InputDetails struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
	}
	_ = json.Unmarshal(raw, &u)
	return Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, PromptCacheHitTokens: u.InputDetails.CachedTokens, PromptCacheWriteTokens: u.InputDetails.CacheWriteTokens}
}
