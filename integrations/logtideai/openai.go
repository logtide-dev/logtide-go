package logtideai

import (
	"strings"
)

// OpenAI returns a middleware that records chat completions, responses and
// embeddings calls:
//
//	client := openai.NewClient(option.WithMiddleware(logtideai.OpenAI(logtideai.Options{})))
func OpenAI(o Options) Middleware {
	return middleware("openai", func(path string) *endpoint {
		switch {
		case strings.HasSuffix(path, "/chat/completions"):
			return &chatEndpoint
		case strings.HasSuffix(path, "/responses"):
			return &responsesEndpoint
		case strings.HasSuffix(path, "/embeddings"):
			return &embeddingsEndpoint
		}
		return nil
	}, o)
}

var chatEndpoint = endpoint{
	operation: opChat,
	request: func(body map[string]any) ([]Part, []Message) {
		var input []Message
		for _, m := range objects(body["messages"]) {
			input = append(input, chatMessage(m))
		}
		return nil, input
	},
	response: func(c *Call, data map[string]any) {
		if usage := object(data["usage"]); usage != nil {
			details := object(usage["prompt_tokens_details"])
			// OpenAI counts cached tokens in prompt_tokens already
			c.RecordUsage(Usage{
				InputTokens:           count(usage, "prompt_tokens"),
				OutputTokens:          count(usage, "completion_tokens"),
				CacheReadInputTokens:  count(details, "cached_tokens"),
				CacheWriteInputTokens: count(details, "cache_write_tokens"),
			})
		}
		r := Response{Model: str(data, "model"), ID: str(data, "id")}
		for _, choice := range objects(data["choices"]) {
			reason := str(choice, "finish_reason")
			r.FinishReasons = append(r.FinishReasons, reason)
			if answer := object(choice["message"]); c.capture && answer != nil {
				m := chatMessage(answer)
				m.Role, m.FinishReason = "assistant", reason
				if len(m.Parts) > 0 {
					r.OutputMessages = append(r.OutputMessages, m)
				}
			}
		}
		c.RecordResponse(r)
	},
	stream: func(capture bool) collector {
		return &chatStream{capture: capture, data: map[string]any{}, choices: map[int]*chatChoice{}}
	},
}

var responsesEndpoint = endpoint{
	operation: opChat,
	request: func(body map[string]any) ([]Part, []Message) {
		var input []Message
		if s := textParts(body["input"]); s != nil {
			input = []Message{{Role: "user", Parts: s}}
		}
		for _, item := range objects(body["input"]) {
			input = append(input, responseItem(item))
		}
		return textParts(body["instructions"]), input
	},
	response: func(c *Call, data map[string]any) {
		if usage := object(data["usage"]); usage != nil {
			details := object(usage["input_tokens_details"])
			c.RecordUsage(Usage{
				InputTokens:           count(usage, "input_tokens"),
				OutputTokens:          count(usage, "output_tokens"),
				CacheReadInputTokens:  count(details, "cached_tokens"),
				CacheWriteInputTokens: count(details, "cache_write_tokens"),
			})
		}
		// the API has no finish reason: an incomplete answer says why, a
		// finished one that it is
		reason := ""
		switch status := str(data, "status"); status {
		case "completed":
			reason = status
		case "incomplete":
			if reason = str(object(data["incomplete_details"]), "reason"); reason == "" {
				reason = status
			}
		}
		r := Response{Model: str(data, "model"), ID: str(data, "id"), FinishReasons: []string{reason}}
		if c.capture {
			var parts []Part
			for _, item := range objects(data["output"]) {
				parts = append(parts, responseItem(item).Parts...)
			}
			if len(parts) > 0 {
				r.OutputMessages = []Message{{Role: "assistant", Parts: parts, FinishReason: reason}}
			}
		}
		c.RecordResponse(r)
	},
	stream: func(capture bool) collector {
		return &responseStream{capture: capture, items: map[int]map[string]any{}, texts: map[[2]int]*responseText{}, args: map[int]*strings.Builder{}}
	},
}

// The input of an embedding is not a conversation: never recorded.
var embeddingsEndpoint = endpoint{
	operation: opEmbeddings,
	response: func(c *Call, data map[string]any) {
		if usage := object(data["usage"]); usage != nil {
			c.RecordUsage(Usage{InputTokens: count(usage, "prompt_tokens")})
		}
		c.RecordResponse(Response{Model: str(data, "model")})
	},
	// embeddings do not stream
	stream: func(bool) collector { return &responseStream{} },
}

// openaiPart reads a content part of the chat completions or responses API.
func openaiPart(block map[string]any) []Part {
	switch kind := str(block, "type"); kind {
	case "text", "input_text", "output_text":
		return textParts(block["text"])
	case "refusal":
		return textParts(block["refusal"])
	case "resource":
		return []Part{embedded(block)}
	case "image_url":
		return []Part{urlPart("image", str(object(block["image_url"]), "url"))}
	case "input_image":
		if url := str(block, "image_url"); url != "" {
			return []Part{urlPart("image", url)}
		}
		return []Part{{Type: "file", Modality: "image"}}
	case "input_audio":
		audio := object(block["input_audio"])
		return []Part{blobPart("audio", "audio/"+str(audio, "format"), str(audio, "data"))}
	case "file", "input_file":
		data := str(object(block["file"]), "file_data")
		if data == "" {
			data = str(block, "file_data")
		}
		switch {
		case strings.HasPrefix(data, "data:"):
			return []Part{urlPart("file", data)}
		case data != "":
			return []Part{blobPart("file", "", data)}
		case str(block, "file_url") != "":
			return []Part{{Type: "uri", Modality: "file"}}
		}
		return []Part{{Type: "file", Modality: "file"}}
	default:
		return []Part{{Type: kind}}
	}
}

func openaiParts(content any) []Part {
	out := textParts(content)
	for _, block := range objects(content) {
		out = append(out, openaiPart(block)...)
	}
	return out
}

func toolResponse(id string, response any) Part {
	// a list of content parts, else whatever the tool returned
	if blocks := objects(response); len(blocks) > 0 && str(blocks[0], "type") != "" {
		response = openaiParts(response)
	}
	return Part{Type: "tool_call_response", ID: id, Response: response}
}

func toolCall(id, name string, args any) Part {
	return Part{Type: "tool_call", ID: id, Name: name, Arguments: arguments(args)}
}

func chatMessage(m map[string]any) Message {
	role := str(m, "role")
	if role == "tool" || role == "function" {
		id := str(m, "tool_call_id")
		if id == "" {
			id = str(m, "name")
		}
		return Message{Role: role, Parts: []Part{toolResponse(id, m["content"])}}
	}
	parts := append(openaiParts(m["content"]), textParts(m["refusal"])...)
	if audio := object(m["audio"]); audio != nil {
		if data := str(audio, "data"); data != "" {
			parts = append(append(parts, blobPart("audio", "", data)), textParts(audio["transcript"])...)
		} else {
			parts = append(parts, Part{Type: "file", Modality: "audio"})
		}
	}
	for _, call := range objects(m["tool_calls"]) {
		fn := object(call["function"])
		if fn == nil {
			fn = object(call["custom"])
		}
		args := fn["arguments"]
		if args == nil {
			args = fn["input"]
		}
		parts = append(parts, toolCall(str(call, "id"), str(fn, "name"), args))
	}
	if fn := object(m["function_call"]); fn != nil {
		parts = append(parts, toolCall("", str(fn, "name"), fn["arguments"]))
	}
	return Message{Role: role, Parts: parts}
}

// responseItem reads an item of the responses API input or output.
func responseItem(item map[string]any) Message {
	switch kind := str(item, "type"); kind {
	case "", "message":
		return Message{Role: str(item, "role"), Parts: openaiParts(item["content"])}
	case "function_call", "custom_tool_call":
		args := item["arguments"]
		if args == nil {
			args = item["input"]
		}
		return Message{Role: "assistant", Parts: []Part{toolCall(str(item, "call_id"), str(item, "name"), args)}}
	case "function_call_output", "custom_tool_call_output":
		return Message{Role: "tool", Parts: []Part{toolResponse(str(item, "call_id"), item["output"])}}
	case "reasoning":
		var parts []Part
		for _, summary := range objects(item["summary"]) {
			if text := str(summary, "text"); text != "" {
				parts = append(parts, Part{Type: "reasoning", Content: text})
			}
		}
		return Message{Role: "assistant", Parts: parts}
	default:
		// other tools and references: only their kind
		return Message{Role: "assistant", Parts: []Part{{Type: kind}}}
	}
}

type chatTool struct {
	id, name string
	args     strings.Builder
}

type chatChoice struct {
	reason           string
	content, refusal strings.Builder
	tools            map[int]*chatTool
}

type chatStream struct {
	capture bool
	data    map[string]any
	choices map[int]*chatChoice
}

func (s *chatStream) add(chunk map[string]any) {
	for _, key := range []string{"id", "model"} {
		if v := str(chunk, key); v != "" {
			s.data[key] = v
		}
	}
	if usage := object(chunk["usage"]); usage != nil {
		s.data["usage"] = usage
	}
	for _, c := range objects(chunk["choices"]) {
		i := index(c, "index")
		choice := s.choices[i]
		if choice == nil {
			choice = &chatChoice{tools: map[int]*chatTool{}}
			s.choices[i] = choice
		}
		if reason := str(c, "finish_reason"); reason != "" {
			choice.reason = reason
		}
		delta := object(c["delta"])
		if !s.capture || delta == nil {
			continue
		}
		grow(&choice.content, str(delta, "content"))
		grow(&choice.refusal, str(delta, "refusal"))
		for _, t := range objects(delta["tool_calls"]) {
			j := index(t, "index")
			tool := choice.tools[j]
			if tool == nil {
				tool = &chatTool{}
				choice.tools[j] = tool
			}
			if id := str(t, "id"); id != "" {
				tool.id = id
			}
			fn := object(t["function"])
			if name := str(fn, "name"); name != "" {
				tool.name = name
			}
			grow(&tool.args, str(fn, "arguments"))
		}
	}
}

func (s *chatStream) result() map[string]any {
	var choices []any
	for _, c := range ordered(s.choices) {
		var calls []any
		for _, t := range ordered(c.tools) {
			calls = append(calls, map[string]any{"id": t.id, "function": map[string]any{"name": t.name, "arguments": t.args.String()}})
		}
		choices = append(choices, map[string]any{"finish_reason": c.reason, "message": map[string]any{
			"role": "assistant", "content": c.content.String(), "refusal": c.refusal.String(), "tool_calls": calls,
		}})
	}
	s.data["choices"] = choices
	return s.data
}

type responseText struct {
	kind string
	text strings.Builder
}

type responseStream struct {
	capture  bool
	response map[string]any
	// items, texts and args rebuild the output of a stream cut short
	items map[int]map[string]any
	texts map[[2]int]*responseText
	args  map[int]*strings.Builder
}

func (s *responseStream) add(event map[string]any) {
	if response := object(event["response"]); response != nil {
		s.response = response
		return
	}
	if !s.capture {
		return
	}
	i := index(event, "output_index")
	text := func(kind string) {
		key := [2]int{i, index(event, "content_index")}
		t := s.texts[key]
		if t == nil {
			t = &responseText{kind: kind}
			s.texts[key] = t
		}
		grow(&t.text, str(event, "delta"))
	}
	switch str(event, "type") {
	case "response.output_item.added", "response.output_item.done":
		if item := object(event["item"]); item != nil {
			s.items[i] = item
		}
	case "response.output_text.delta":
		text("output_text")
	case "response.refusal.delta":
		text("refusal")
	case "response.function_call_arguments.delta":
		if s.args[i] == nil {
			s.args[i] = &strings.Builder{}
		}
		grow(s.args[i], str(event, "delta"))
	}
}

func (s *responseStream) result() map[string]any {
	response := s.response
	if response == nil {
		return nil
	}
	if len(objects(response["output"])) > 0 {
		return response
	}
	keys := map[[2]int]int{}
	for key := range s.texts {
		keys[key] = 0
		if s.items[key[0]] == nil {
			s.items[key[0]] = map[string]any{"type": "message", "role": "assistant"}
		}
	}
	for i, item := range s.items {
		var content []any
		for j := range len(keys) {
			if t := s.texts[[2]int{i, j}]; t != nil {
				field := "text"
				if t.kind == "refusal" {
					field = "refusal"
				}
				content = append(content, map[string]any{"type": t.kind, field: t.text.String()})
			}
		}
		if content != nil {
			item["content"] = content
		}
		if args := s.args[i]; args != nil && str(item, "arguments") == "" {
			item["arguments"] = args.String()
		}
	}
	var output []any
	for _, item := range ordered(s.items) {
		output = append(output, item)
	}
	response["output"] = output
	return response
}
