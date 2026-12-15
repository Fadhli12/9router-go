package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchKiroReleaseRejectsHTTPError(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ResetKiroRelease()
			t.Cleanup(ResetKiroRelease)
			ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"currentRelease":"1.7.5"}`))
			}))
			defer ok.Close()
			if _, err := fetchKiroReleaseFrom(context.Background(), ok.Client(), ok.URL); err != nil {
				t.Fatal(err)
			}
			before, seen := LastKiroRelease()
			failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"currentRelease":"99.0.0"}`))
			}))
			defer failed.Close()
			rel, err := fetchKiroReleaseFrom(context.Background(), nil, failed.URL)
			if err == nil {
				t.Error("expected HTTP status error")
			}
			if rel.Version != "" {
				t.Errorf("rejected release = %+v, want empty", rel)
			}
			after, afterSeen := LastKiroRelease()
			if after != before || !afterSeen.Equal(seen) {
				t.Errorf("failed poll changed cache: (%+v, %v)", after, afterSeen)
			}
		})
	}
}
