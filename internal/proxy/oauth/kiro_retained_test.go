package oauth

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// bodyErrorTransport answers 200 with a body whose Read fails, the
// mid-response drop the fail-soft path must also survive.
type bodyErrorTransport struct{}

type bodyErrorReader struct{}

func (bodyErrorReader) Read([]byte) (int, error) { return 0, errors.New("unexpected EOF") }
func (bodyErrorReader) Close() error             { return nil }

func (bodyErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       bodyErrorReader{},
		Request:    req,
	}, nil
}

func assertRetainedTokenResult(t *testing.T, got *TokenResult, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("fail-soft case returned an error: %v", err)
	}
	if got == nil {
		t.Fatal("fail-soft case returned no result")
	}
	if got.AccessToken != "current-access-token" {
		t.Errorf("AccessToken = %q, want the current token", got.AccessToken)
	}
	if got.ExpiresIn != 0 {
		t.Errorf("ExpiresIn = %d, want 0 (unknown)", got.ExpiresIn)
	}
	if !got.RetainedToken {
		t.Error("RetainedToken = false, want true: callers must not persist this as a rotation")
	}
}

func TestKiroRefreshFailSoftMarksRetainedToken(t *testing.T) {
	cases := []struct {
		name      string
		transport http.RoundTripper
	}{
		{name: "transport failure", transport: &statusTransport{err: errors.New("dial tcp: i/o timeout")}},
		{name: "read failure", transport: bodyErrorTransport{}},
		{name: "parse failure", transport: &statusTransport{status: http.StatusOK, body: "not json at all"}},
	}
	for _, tc := range cases {
		t.Run("aws/"+tc.name, func(t *testing.T) {
			got, err := refreshKiroAWS(context.Background(), &http.Client{Transport: tc.transport},
				"rt-secret", "current-access-token", "cid-secret", "cs-secret", "us-east-1")
			assertRetainedTokenResult(t, got, err)
		})
		t.Run("social/"+tc.name, func(t *testing.T) {
			got, err := refreshKiroSocial(context.Background(), &http.Client{Transport: tc.transport},
				"rt-secret", "current-access-token")
			assertRetainedTokenResult(t, got, err)
		})
	}
}

func TestKiroRefreshSuccessIsNotMarkedRetained(t *testing.T) {
	t.Run("aws", func(t *testing.T) {
		tr := &statusTransport{status: http.StatusOK, body: `{"accessToken":"new-at","refreshToken":"new-rt","expiresIn":3600}`}
		got, err := refreshKiroAWS(context.Background(), &http.Client{Transport: tr},
			"rt-secret", "current-access-token", "cid-secret", "cs-secret", "us-east-1")
		if err != nil {
			t.Fatalf("refreshKiroAWS error: %v", err)
		}
		if got.RetainedToken {
			t.Error("a real rotation must not be marked retained")
		}
		if got.AccessToken != "new-at" || got.ExpiresIn != 3600 {
			t.Errorf("result = %+v, want the minted token and its expiry", got)
		}
	})
	t.Run("social", func(t *testing.T) {
		tr := &statusTransport{status: http.StatusOK, body: `{"accessToken":"new-at","refreshToken":"new-rt","expiresIn":3600}`}
		got, err := refreshKiroSocial(context.Background(), &http.Client{Transport: tr},
			"rt-secret", "current-access-token")
		if err != nil {
			t.Fatalf("refreshKiroSocial error: %v", err)
		}
		if got.RetainedToken {
			t.Error("a real rotation must not be marked retained")
		}
		if got.AccessToken != "new-at" || got.ExpiresIn != 3600 {
			t.Errorf("result = %+v, want the minted token and its expiry", got)
		}
	})
}
