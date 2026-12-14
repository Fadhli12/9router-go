package chat

import "testing"

// TestDetectRequiredCapabilitiesToolOutputIsText pins the boundary between
// media a request SENDS and media a tool merely PRINTS. A tool result that
// quotes a data URI is text: arming vision on it steered a text-only turn into
// the vision route (or refused it with 400 when that route could not serve).
// Typed blocks, images arrays and attachments stay capability-bearing on every
// protocol.
//
// Changed contract: plain string content is a text carrier on EVERY role, not
// only on tool roles. The old policy sniffed data: URIs in user (and role-less)
// strings and armed vision; a user asking "what is data:image/png;base64,...?"
// was routed as if they had SENT an image. The two cases below that used to
// expect true now expect false, and fail on the old detector. Structured media
// blocks still arm the capability.
func TestDetectRequiredCapabilitiesToolOutputIsText(t *testing.T) {
	tests := []struct {
		name string
		body string
		cap  string
		want bool
	}{
		{
			name: "tool result string quoting a data URI",
			body: `{"messages":[
				{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"main.go:3: const png = \"data:image/png;base64,AAAA\""}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "tool result string that is exactly a data URI",
			body: `{"messages":[{"role":"assistant","content":"ok"},{"role":"tool","tool_call_id":"c1","content":"data:image/png;base64,AAAA"}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "legacy function role output",
			body: `{"messages":[{"role":"assistant","content":null},{"role":"function","name":"read","content":"data:image/png;base64,AAAA"}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "tool result text listing a pdf data URI",
			body: `{"messages":[{"role":"assistant","content":"ok"},{"role":"tool","tool_call_id":"c1","content":"attached: data:application/pdf;base64,JVBERi0xLjQK"}]}`,
			cap:  "pdf",
			want: false,
		},
		{
			name: "tool result text listing an audio data URI",
			body: `{"messages":[{"role":"assistant","content":"ok"},{"role":"tool","tool_call_id":"c1","content":"data:audio/wav;base64,AAAA"}]}`,
			cap:  "audioInput",
			want: false,
		},
		{
			name: "tool result array with one text part",
			body: `{"messages":[{"role":"assistant","content":"ok"},{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"data:image/png;base64,AAAA"}]}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "tool result typed image block still counts",
			body: `{"messages":[{"role":"assistant","content":"ok"},{"role":"tool","tool_call_id":"c1","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "tool result images array still counts",
			body: `{"messages":[{"role":"assistant","content":"ok"},{"role":"tool","tool_call_id":"c1","content":"see image","images":["data:image/png;base64,AAAA"]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			// Changed contract (see the test comment): a quoted data URI in a
			// user string is prose, not an image the request sends.
			name: "user text quoting a data URI is text",
			body: `{"messages":[{"role":"user","content":"what is data:image/png;base64,AAAA?"}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "message without a role is text",
			body: `{"messages":[{"content":"data:image/png;base64,AAAA"}]}`,
			cap:  "vision",
			want: false,
		},
		{
			name: "chat image_url block",
			body: `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "responses input_image block",
			body: `{"input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "messages image block",
			body: `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "gemini inlineData part",
			body: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"AAAA"}}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "message-level image_url property",
			body: `{"messages":[{"role":"user","image_url":"data:image/png;base64,AAAA","content":"hi"}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "attachment with an image mime",
			body: `{"messages":[{"role":"user","content":"hi","attachments":[{"contentType":"image/png","url":"data:image/png;base64,AAAA"}]}]}`,
			cap:  "vision",
			want: true,
		},
		{
			name: "anthropic tool_result text",
			body: `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"data:image/png;base64,AAAA"}]}]}`,
			cap:  "vision",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := DetectRequiredCapabilities([]byte(tt.body))
			if got := caps[tt.cap]; got != tt.want {
				t.Errorf("%s = %v, want %v (body %s)", tt.cap, got, tt.want, tt.body)
			}
		})
	}
}
