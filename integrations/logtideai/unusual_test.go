package logtideai_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
)

func contains(t *testing.T, got string, wanted ...string) {
	t.Helper()
	if !json.Valid([]byte(got)) {
		t.Errorf("not json: %q", got)
	}
	for _, w := range wanted {
		if !strings.Contains(got, w) {
			t.Errorf("%s missing from %s", w, got)
		}
	}
}

// A value of the wrong kind costs itself and nothing else.
func TestUnusualRequestValues(t *testing.T) {
	cases := map[string]struct {
		mw            func(logtideai.Options) logtideai.Middleware
		path, request string
	}{
		"chat": {logtideai.OpenAI, "/v1/chat/completions", `{"model":"m","stream":"yes","messages":[null,7,"x",
			{"role":["user"],"content":5},{"role":"user","content":[null,3,{"type":"text","text":["a","b"]},{"type":["x"]},
			{"type":"image_url","image_url":"not an object"},{"type":"input_audio","input_audio":[1]},{"type":"text","text":"kept"}]},
			{"role":"assistant","tool_calls":{"not":"a list"},"audio":"x","function_call":[1]},
			{"role":"tool","tool_call_id":9,"content":{"odd":true}},{"role":"user","content":"last"}]}`},
		"responses": {logtideai.OpenAI, "/v1/responses", `{"model":"m","instructions":["a"],"input":[5,
			{"type":["message"]},{"role":"user","content":{"text":"x"}},{"type":"reasoning","summary":"x"},
			{"type":"function_call","name":["f"],"arguments":7},{"role":"user","content":"kept"},{"role":"user","content":"last"}]}`},
		"messages": {logtideai.Anthropic, "/v1/messages", `{"model":"m","system":{"a":1},"messages":[4,
			{"role":"user","content":[{"type":"text","text":{}},{"type":"image","source":"x"},{"type":"tool_use","input":[1]},
			{"type":"tool_result","content":17},{"type":"text","text":"kept"}]},{"role":"user","content":"last"}]}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tp, rec := recorder()
			answer := `{"id":"r1","model":["m"],"choices":"none","output":5,"content":{},"usage":{"prompt_tokens":"9","input_tokens":[1],"output_tokens":2,"completion_tokens":2}}`
			consume(t, send(t, tc.mw(logtideai.Options{TracerProvider: tp, CaptureContent: true}), tc.path, tc.request, 200, "application/json", answer), answer)
			s := one(t, rec)
			got, _ := attrs(s)["gen_ai.input.messages"].(string)
			contains(t, got, `"kept"`, `"last"`)
			wantAttr(t, s, "gen_ai.response.id", "r1")
			wantAttr(t, s, "gen_ai.usage.output_tokens", 2)
			wantAttr(t, s, "gen_ai.usage.input_tokens", nil)
			wantAttr(t, s, "gen_ai.request.model", "m")
		})
	}
}

func TestUnusualManualValues(t *testing.T) {
	tp, rec := recorder()
	cycle := map[string]any{"name": "a"}
	cycle["self"] = cycle
	odd := map[string]any{"channel": make(chan int), "nan": math.NaN(), "cycle": cycle, "bytes": []byte("SECRETBYTES"), "kept": "yes"}
	_, call := logtideai.StartCall(context.Background(), logtideai.CallInfo{
		Operation: "execute_tool", ToolName: "f", TracerProvider: tp, CaptureContent: true, ToolArguments: odd,
		InputMessages: []logtideai.Message{
			{Role: "tool", Parts: []logtideai.Part{{Type: "tool_call_response", Response: odd}, {Type: "text", Content: "beside"}}},
			{Role: "user", Parts: []logtideai.Part{{Type: "tool_call", Arguments: func() {}}, {Type: "text", Content: "after"}}},
		},
		SystemInstructions: []logtideai.Part{{Type: "tool_call", Arguments: make(chan int)}, {Type: "text", Content: "system"}},
	})
	call.RecordResponse(logtideai.Response{ToolResult: []byte("SECRETBYTES")})
	call.End()
	s := one(t, rec)
	a := attrs(s)
	args, _ := a["gen_ai.tool.call.arguments"].(string)
	contains(t, args, `"kept":"yes"`, "[circular]", "[unreadable]")
	in, _ := a["gen_ai.input.messages"].(string)
	contains(t, in, `"beside"`, `"after"`, `"kept":"yes"`)
	system, _ := a["gen_ai.system_instructions"].(string)
	contains(t, system, `"system"`)
	result, _ := a["gen_ai.tool.call.result"].(string)
	contains(t, result, `"size":11`)
	if strings.Contains(dump(s), "U0VDUkVU") {
		t.Errorf("bytes exported: %s", dump(s))
	}
}

// Embedded resources of MCP results become their type and size.
func TestEmbeddedResources(t *testing.T) {
	const resources = `[{"type":"resource","resource":{"uri":"file:///LEAKPATH","mimeType":"text/plain","text":"LEAKTEXT"}},
		{"type":"resource","resource":{"uri":"https://x.invalid/LEAK","mimeType":"application/pdf","blob":"TEVBSw=="}},
		{"type":"text","text":"ordinary"}]`
	check := func(t *testing.T, got string) {
		t.Helper()
		for _, want := range []string{`"ordinary"`, `text/plain`, `application/pdf`, `"size":8`, `"size":4`} {
			if !strings.Contains(got, want) {
				t.Errorf("%s missing from %s", want, got)
			}
		}
		for _, leak := range []string{"LEAK", "TEVBSw"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s present in %s", leak, got)
			}
		}
	}
	quoted, _ := json.Marshal(resources)
	cases := map[string]struct {
		mw            func(logtideai.Options) logtideai.Middleware
		path, request string
	}{
		"mcp tool result":   {logtideai.Anthropic, "/v1/messages", `{"messages":[{"role":"user","content":[{"type":"mcp_tool_result","tool_use_id":"t","content":` + resources + `}]}]}`},
		"chat tool message": {logtideai.OpenAI, "/v1/chat/completions", `{"messages":[{"role":"tool","tool_call_id":"t","content":` + resources + `}]}`},
		"json in a string":  {logtideai.OpenAI, "/v1/chat/completions", `{"messages":[{"role":"tool","tool_call_id":"t","content":` + string(quoted) + `}]}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tp, rec := recorder()
			consume(t, send(t, tc.mw(logtideai.Options{TracerProvider: tp, CaptureContent: true}), tc.path, tc.request, 200, "application/json", `{}`), `{}`)
			got, _ := attrs(one(t, rec))["gen_ai.input.messages"].(string)
			// a string result stays a string: look inside it
			check(t, strings.ReplaceAll(got, `\"`, `"`))
		})
	}
	t.Run("manual", func(t *testing.T) {
		tp, rec := recorder()
		var value any
		_ = json.Unmarshal([]byte(resources), &value)
		_, call := logtideai.StartCall(context.Background(), logtideai.CallInfo{Operation: "execute_tool", ToolName: "f", TracerProvider: tp, CaptureContent: true})
		call.RecordResponse(logtideai.Response{ToolResult: value})
		call.End()
		got, _ := attrs(one(t, rec))["gen_ai.tool.call.result"].(string)
		check(t, got)
	})
}
