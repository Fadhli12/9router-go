package executor

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// failingStreamReader serves one upstream chunk and then dies with a read
// error, the shape a provider that drops the TCP connection mid-turn leaves
// behind. It is deliberately not io.EOF: a clean end and a dead socket are
// different outcomes and the bridges must not conflate them.
type failingStreamReader struct {
	data []byte
	err  error
}

func (r *failingStreamReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

const streamFailureContentFrame = "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"the answer is\"}}]}\n\n"

// TestMessagesStreamReadErrorIsHonest pins the Claude-client lane: once the
// upstream read fails after the 200, the client must receive an Anthropic
// error event, never the message_delta/message_stop pair that reads as a
// finished answer and keeps truncated text.
func TestMessagesStreamReadErrorIsHonest(t *testing.T) {
	rec := httptest.NewRecorder()
	upstream := &failingStreamReader{data: []byte(streamFailureContentFrame), err: io.ErrUnexpectedEOF}

	err := sseStream(sseStreamOpts{
		W:         rec,
		Upstream:  upstream,
		Translate: true,
		StartTime: time.Now(),
		Ctx:       context.Background(),
	})
	if err == nil {
		t.Fatal("a dropped upstream must be reported to the caller, got nil error")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: error") {
		t.Errorf("no Anthropic error event after a dropped upstream:\n%s", body)
	}
	if strings.Contains(body, "message_stop") {
		t.Errorf("fabricated success terminal after a dropped upstream:\n%s", body)
	}
}

// TestResponsesStreamReadErrorIsHonest pins the Responses-client lane: the
// bridge must close a dead upstream with response.failed, not the
// response.completed its clean-end flush emits.
func TestResponsesStreamReadErrorIsHonest(t *testing.T) {
	rec := httptest.NewRecorder()
	upstream := &failingStreamReader{data: []byte(streamFailureContentFrame), err: io.ErrUnexpectedEOF}

	err := StreamChatToResponses(context.Background(), rec, upstream, time.Time{}, nil, nil)
	if err == nil {
		t.Fatal("a dropped upstream must be reported to the caller, got nil error")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: response.failed") {
		t.Errorf("no response.failed event after a dropped upstream:\n%s", body)
	}
	if strings.Contains(body, "event: response.completed") {
		t.Errorf("fabricated success terminal after a dropped upstream:\n%s", body)
	}
}
