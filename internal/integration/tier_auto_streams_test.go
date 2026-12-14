//go:build integration

package integration

import (
	"bufio"
	"bytes"
	json "encoding/json/v2"
	"net/http"
	"strings"
	"testing"
)

// streamTierEvent is one SSE frame from a tier-auto stream: the optional
// `event:` name and the `data:` payload that followed it. The OpenAI passthrough
// shape has no event line, so Name stays empty there.
type streamTierEvent struct {
	Name string
	Data string
}

// streamTierParseEvents splits an SSE body into frames without assuming the
// client protocol: both the Anthropic and the Responses envelope are
// `event:` + `data:` pairs, while a raw OpenAI upstream is data-only.
func streamTierParseEvents(t *testing.T, body []byte) []streamTierEvent {
	t.Helper()
	var events []streamTierEvent
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	name := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			events = append(events, streamTierEvent{
				Name: name,
				Data: strings.TrimSpace(strings.TrimPrefix(line, "data:")),
			})
			name = ""
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan SSE body: %v", err)
	}
	return events
}

// streamTierLastIndex is the index of the last frame named name, or -1.
func streamTierLastIndex(events []streamTierEvent, name string) int {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Name == name {
			return i
		}
	}
	return -1
}

// streamTierFirstNamed is the first frame that carries an event name.
func streamTierFirstNamed(events []streamTierEvent) streamTierEvent {
	for _, event := range events {
		if event.Name != "" {
			return event
		}
	}
	return streamTierEvent{}
}

// streamTierRequireTerminal pins the envelope: the opening event, the terminal
// event, and nothing named after it. A trailing data-only [DONE] is allowed
// because the Messages lane emits it after message_stop.
func streamTierRequireTerminal(t *testing.T, events []streamTierEvent, opening, terminal string) {
	t.Helper()
	if first := streamTierFirstNamed(events); first.Name != opening {
		t.Fatalf("first event = %q, want %q", first.Name, opening)
	}
	idx := streamTierLastIndex(events, terminal)
	if idx < 0 {
		t.Fatalf("stream carried no %q terminal; an SSE client waits forever without it", terminal)
	}
	for _, event := range events[idx+1:] {
		if event.Name != "" && event.Name != terminal {
			t.Errorf("event %q after the %q terminal", event.Name, terminal)
		}
	}
}

// streamTierRequireStreamRequested proves the selected child was asked for SSE,
// not that the gateway translated a buffered reply into a stream after the fact.
func streamTierRequireStreamRequested(t *testing.T, up *Upstream) {
	t.Helper()
	last := up.Last(t)
	var sent struct {
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(last.Body, &sent); err != nil {
		t.Fatalf("decode child request: %v (body %s)", err, truncate(last.Body))
	}
	if !sent.Stream {
		t.Error("selected child did not receive stream:true")
	}
}

// TestTierAutoStreamsTerminateEveryEnvelope is the streaming contract for the
// two translated entry points: the chosen child serves, the tier headers name
// it, and the client protocol is closed with its own terminal event.
func TestTierAutoStreamsTerminateEveryEnvelope(t *testing.T) {
	tests := []struct {
		endpoint string
		opening  string
		terminal string
	}{
		{"/v1/messages", "message_start", "message_stop"},
		{"/v1/responses", "response.created", "response.completed"},
	}
	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			probe := newTierProbeWithResponders(t, tierReplyResponder("high"),
				map[string]http.HandlerFunc{"high": streamResponder()})
			body := endpointBody(tt.endpoint, tierParentCombo, "stream this turn")
			body["stream"] = true
			res := probe.env.Post(t, tt.endpoint, body)
			if res.Status != http.StatusOK {
				t.Fatalf("POST %s = %d, want 200 (body: %s)", tt.endpoint, res.Status, truncate(res.Body))
			}
			requireTier(t, res, "high", tierHighCombo, "classifier")
			if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
				t.Errorf("Content-Type = %q, want text/event-stream", ct)
			}
			events := streamTierParseEvents(t, res.Body)
			streamTierRequireTerminal(t, events, tt.opening, tt.terminal)
			if !strings.Contains(string(res.Body), "streamed ") {
				t.Errorf("stream body lost the upstream content delta: %s", truncate(res.Body))
			}
			streamTierRequireStreamRequested(t, probe.high)
			for name, up := range map[string]*Upstream{
				"low": probe.low, "medium": probe.medium, "research": probe.research,
			} {
				if got := up.Count(); got != 0 {
					t.Errorf("%s upstream received %d requests on a high stream, want 0 (models %v)",
						name, got, servedModels(up))
				}
			}
		})
	}
}

// TestTierAutoStreamedUpstreamFailureIsHonest pins the failure contract of a
// stream that already committed its 200: the client must be told the turn
// failed, it must not read a fabricated success terminal, and the failure must
// stay inside the selected child instead of spilling to another tier pool.
func TestTierAutoStreamedUpstreamFailureIsHonest(t *testing.T) {
	tests := []struct {
		endpoint string
		success  string
		failure  string
	}{
		{"/v1/messages", "message_stop", "error"},
		{"/v1/responses", "response.completed", "response.failed"},
	}
	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			probe := newTierProbeWithResponders(t, tierReplyResponder("high"),
				map[string]http.HandlerFunc{"high": midStreamDropResponder()})
			body := endpointBody(tt.endpoint, tierParentCombo, "stream a failing turn")
			body["stream"] = true
			res := probe.env.Post(t, tt.endpoint, body)
			// Headers and the first delta are already on the wire when the
			// upstream dies, so the status cannot become an error.
			if res.Status != http.StatusOK {
				t.Fatalf("POST %s = %d, want the committed 200 (body: %s)", tt.endpoint, res.Status, truncate(res.Body))
			}
			requireTier(t, res, "high", tierHighCombo, "classifier")
			if got := probe.high.Count(); got == 0 {
				t.Error("selected child received no request; the drop was not exercised")
			}
			for name, up := range map[string]*Upstream{
				"low": probe.low, "medium": probe.medium, "research": probe.research,
			} {
				if got := up.Count(); got != 0 {
					t.Errorf("%s upstream received %d requests after a streamed failure, want 0 (models %v)",
						name, got, servedModels(up))
				}
			}
			events := streamTierParseEvents(t, res.Body)
			if streamTierLastIndex(events, tt.failure) < 0 {
				t.Errorf("stream carried no %q failure event; a dropped upstream must not look finished: %s",
					tt.failure, truncate(res.Body))
			}
			if streamTierLastIndex(events, tt.success) >= 0 {
				t.Errorf("stream carried the success terminal %q after an upstream drop: %s",
					tt.success, truncate(res.Body))
			}
		})
	}
}
