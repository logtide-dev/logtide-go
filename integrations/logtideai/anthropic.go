package logtideai

import "strings"

// Anthropic returns a middleware that records messages calls, beta ones
// included, and so every request of the client's tool runners:
//
//	client := anthropic.NewClient(
//	    option.WithoutOpenTelemetry(),
//	    option.WithMiddleware(logtideai.Anthropic(logtideai.Options{})))
//
// Recent versions of the client start spans of their own when an OpenTelemetry
// provider is registered. Turn them off with option.WithoutOpenTelemetry, or
// every call appears twice and its tokens are counted twice. Add this
// middleware before a cloud platform option (Bedrock, Vertex): those rewrite
// the request path.
func Anthropic(o Options) Middleware {
	return middleware("anthropic", func(path string) *endpoint {
		if strings.HasSuffix(path, "/v1/messages") {
			return &messagesEndpoint
		}
		return nil
	}, o)
}

var messagesEndpoint = endpoint{
	operation: opChat,
	request: func(body map[string]any) ([]Part, []Message) {
		var input []Message
		for _, m := range objects(body["messages"]) {
			input = append(input, Message{Role: str(m, "role"), Parts: anthropicParts(m["content"])})
		}
		return anthropicParts(body["system"]), input
	},
	response: func(c *Call, data map[string]any) {
		if usage := object(data["usage"]); usage != nil {
			c.RecordUsage(anthropicUsage(usage))
		}
		reason := str(data, "stop_reason")
		r := Response{Model: str(data, "model"), ID: str(data, "id"), FinishReasons: []string{reason}}
		if c.capture {
			if parts := anthropicParts(data["content"]); len(parts) > 0 {
				r.OutputMessages = []Message{{Role: "assistant", Parts: parts, FinishReason: reason}}
			}
		}
		c.RecordResponse(r)
	},
	stream: func(capture bool) collector {
		return &messageStream{capture: capture, data: map[string]any{}, usage: map[string]any{}, blocks: map[int]*messageBlock{}}
	},
}

// anthropicUsage returns what is billed: with usage.iterations that is the sum
// of every entry. Anthropic counts cached tokens apart from input_tokens, so
// they are added to it.
func anthropicUsage(usage map[string]any) Usage {
	entries := objects(usage["iterations"])
	sum := func(key string) *int64 {
		var total *int64
		for _, entry := range entries {
			total = add(total, count(entry, key))
		}
		if total == nil {
			return count(usage, key)
		}
		return total
	}
	u := Usage{
		OutputTokens:          sum("output_tokens"),
		CacheReadInputTokens:  sum("cache_read_input_tokens"),
		CacheWriteInputTokens: sum("cache_creation_input_tokens"),
	}
	if input := sum("input_tokens"); input != nil {
		u.InputTokens = add(add(input, u.CacheReadInputTokens), u.CacheWriteInputTokens)
	}
	return u
}

// add sums two counts, either of which may be missing.
func add(a, b *int64) *int64 {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return Int(*a + *b)
}

// file reads the source of an image or document block.
func file(modality string, source map[string]any) Part {
	switch str(source, "type") {
	case "base64":
		return blobPart(modality, str(source, "media_type"), str(source, "data"))
	case "text":
		return Part{Type: "blob", Modality: modality, MIMEType: str(source, "media_type"), Size: len(str(source, "data"))}
	case "url":
		return Part{Type: "uri", Modality: modality}
	case "file":
		return Part{Type: "file", Modality: modality}
	}
	return Part{Type: "blob", Modality: modality}
}

func anthropicPart(block map[string]any) []Part {
	switch kind := str(block, "type"); kind {
	case "text":
		return textParts(block["text"])
	case "thinking":
		if s := str(block, "thinking"); s != "" {
			return []Part{{Type: "reasoning", Content: s}}
		}
		return nil
	case "tool_use", "server_tool_use", "mcp_tool_use":
		return []Part{toolCall(str(block, "id"), str(block, "name"), block["input"])}
	case "tool_result", "mcp_tool_result":
		response := block["content"]
		if _, list := response.([]any); list {
			response = anthropicParts(response)
		}
		return []Part{{Type: "tool_call_response", ID: str(block, "tool_use_id"), Response: response}}
	case "resource":
		return []Part{embedded(block)}
	case "image", "document":
		return []Part{file(kind, object(block["source"]))}
	default:
		// redacted thinking, server tool results, ...: only their kind
		return []Part{{Type: kind}}
	}
}

func anthropicParts(content any) []Part {
	out := textParts(content)
	for _, block := range objects(content) {
		out = append(out, anthropicPart(block)...)
	}
	return out
}

type messageBlock struct {
	start          map[string]any
	text, thinking strings.Builder
	json           strings.Builder
}

type messageStream struct {
	capture     bool
	data, usage map[string]any
	blocks      map[int]*messageBlock
}

func (s *messageStream) merge(usage map[string]any) {
	for key, v := range usage {
		if v != nil {
			s.usage[key] = v
		}
	}
}

func (s *messageStream) add(event map[string]any) {
	switch kind := str(event, "type"); kind {
	case "message_start":
		message := object(event["message"])
		s.data["id"], s.data["model"] = message["id"], message["model"]
		s.merge(object(message["usage"]))
		// provisional until a later event says otherwise
		delete(s.usage, "output_tokens")
		delete(s.usage, "iterations")
	case "message_delta":
		if reason := str(object(event["delta"]), "stop_reason"); reason != "" {
			s.data["stop_reason"] = reason
		}
		s.merge(object(event["usage"]))
	case "content_block_start":
		if !s.capture {
			return
		}
		b := &messageBlock{start: object(event["content_block"])}
		grow(&b.text, str(b.start, "text"))
		grow(&b.thinking, str(b.start, "thinking"))
		s.blocks[index(event, "index")] = b
	case "content_block_delta":
		b := s.blocks[index(event, "index")]
		if b == nil {
			return
		}
		delta := object(event["delta"])
		grow(&b.text, str(delta, "text"))
		grow(&b.thinking, str(delta, "thinking"))
		grow(&b.json, str(delta, "partial_json"))
	}
}

func (s *messageStream) result() map[string]any {
	var content []any
	for _, b := range ordered(s.blocks) {
		if b.start == nil {
			continue
		}
		if b.text.Len() > 0 {
			b.start["text"] = b.text.String()
		}
		if b.thinking.Len() > 0 {
			b.start["thinking"] = b.thinking.String()
		}
		if b.json.Len() > 0 {
			b.start["input"] = b.json.String()
		}
		content = append(content, b.start)
	}
	s.data["content"] = content
	if len(s.usage) > 0 {
		s.data["usage"] = s.usage
	}
	return s.data
}
