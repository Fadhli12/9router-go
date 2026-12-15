package chat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// boundaryIncompleteScanBody nests a real image past the bounded walk's depth
// cap, so the scan stops with the image unseen and cannot prove the payload
// text-only.
func boundaryIncompleteScanBody() []byte {
	nested := `{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}`
	for range 200 {
		nested = `{"type":"tool_result","content":[` + nested + `]}`
	}
	return []byte(`{"messages":[{"role":"user","content":[` + nested + `]}]}`)
}

// TestValidateRequestBoundaryRefusesIncompleteScan pins the HTTP answer for a
// partial capability report: a typed 400, never a silent admission. The scan
// is bounded and client-driven, so exhaustion is expected input, and the
// request must not reach a cache, classifier or dispatch on it.
func TestValidateRequestBoundaryRefusesIncompleteScan(t *testing.T) {
	rec := httptest.NewRecorder()
	if validateRequestBoundary(rec, boundaryIncompleteScanBody()) {
		t.Fatal("validateRequestBoundary admitted an incomplete scan")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}

	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope %q: %v", rec.Body.String(), err)
	}
	if !strings.Contains(envelope.Error.Message, "capability scan incomplete") {
		t.Errorf("message = %q, want the capability scan refusal", envelope.Error.Message)
	}
	if envelope.Error.Type != "invalid_request" || envelope.Error.Code != "invalid_request" {
		t.Errorf("type/code = %q/%q, want invalid_request/invalid_request",
			envelope.Error.Type, envelope.Error.Code)
	}
}

// TestValidateRequestBoundaryAdmitsCompleteRequest pins the other half: a body
// the scan can finish is admitted unchanged, with no response written.
func TestValidateRequestBoundaryAdmitsCompleteRequest(t *testing.T) {
	rec := httptest.NewRecorder()
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	if !validateRequestBoundary(rec, body) {
		t.Fatalf("validateRequestBoundary refused a complete request: %s", rec.Body.String())
	}
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("admitted request wrote status %d body %q, want no response", rec.Code, rec.Body.String())
	}
}
