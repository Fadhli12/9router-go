package dashboard

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"9router/proxy/internal/resilience"
)

// A Kiro connection stores its credential in apiKey, not accessToken. The quota
// path used to read only accessToken, so it sent an empty bearer and reported
// "quota API rejected the current token" while chat worked with the very
// credential the quota read never looked at (issue #78 item 4).
func TestKiroUsageToken(t *testing.T) {
	tests := []struct {
		name        string
		accessToken string
		apiKey      string
		psd         map[string]any
		want        string
	}{
		{
			name:   "api_key auth sends the api key",
			apiKey: "ak-123",
			psd:    map[string]any{"authMethod": "api_key"},
			want:   "ak-123",
		},
		{
			name:        "api_key auth with both fields still sends the api key",
			accessToken: "oauth-token",
			apiKey:      "ak-123",
			psd:         map[string]any{"authMethod": "api_key"},
			want:        "ak-123",
		},
		{
			name:        "oauth sends the access token",
			accessToken: "oauth-token",
			apiKey:      "ak-123",
			psd:         map[string]any{"authMethod": "builder-id"},
			want:        "oauth-token",
		},
		{
			name:   "a connection with only an api key is usable",
			apiKey: "ak-123",
			psd:    map[string]any{},
			want:   "ak-123",
		},
		{
			name:        "a connection with no credential yields nothing to send",
			accessToken: "",
			apiKey:      "",
			psd:         map[string]any{},
			want:        "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := kiroUsageToken(tt.accessToken, tt.apiKey, tt.psd); got != tt.want {
				t.Errorf("kiroUsageToken(%q, %q, %v) = %q, want %q",
					tt.accessToken, tt.apiKey, tt.psd, got, tt.want)
			}
		})
	}
}

// An empty bearer always comes back as an auth rejection, which reads as "your
// token expired" and sends the user chasing a token problem that does not exist.
func TestFetchKiroUsage_NoCredentialIsNotAnAuthRejection(t *testing.T) {
	for _, token := range []string{"", "   "} {
		got := fetchKiroUsage(t.Context(), token, map[string]any{"authMethod": "builder-id"})
		if got.quotas == nil {
			t.Errorf("expected an empty quota map for token %q, got nil", token)
		}
		if got.message == "Kiro quota API rejected the current token. Chat may still work." {
			t.Errorf("token %q reported a rejected token, but nothing was sent", token)
		}
	}
}

const kiroSuspensionBody = "Your User ID is temporarily suspended. We detected unusual user activity and locked it as a security precaution. kiro:temporarily_suspended"

type kiroScriptedResponse struct {
	status int
	body   string
}

type kiroRoundTripFunc func(*http.Request) (*http.Response, error)

func (f kiroRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// useKiroHTTP scripts the quota surfaces through the package client, so the
// tests stay offline and exercise the same fetchKiroUsage path production uses.
func useKiroHTTP(t *testing.T, responses []kiroScriptedResponse) *int {
	t.Helper()
	old := usageHTTPClient
	calls := 0
	usageHTTPClient = &http.Client{Transport: kiroRoundTripFunc(func(*http.Request) (*http.Response, error) {
		if calls >= len(responses) {
			t.Fatalf("surface call %d has no scripted response", calls+1)
			return nil, nil
		}
		resp := responses[calls]
		calls++
		return &http.Response{
			StatusCode: resp.status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(resp.body)),
		}, nil
	})}
	t.Cleanup(func() { usageHTTPClient = old })
	return &calls
}

func TestFetchKiroUsage_SuspendedProviderSkipsSurfaces(t *testing.T) {
	resilience.ResetSuspensions()
	t.Cleanup(resilience.ResetSuspensions)
	resilience.RecordAccountSuspension("kiro", "key:seed", http.StatusForbidden, "account suspended")

	calls := useKiroHTTP(t, []kiroScriptedResponse{{http.StatusOK, `{}`}})
	got := fetchKiroUsage(t.Context(), "secret-token", map[string]any{"authMethod": "builder-id"})
	if *calls != 0 {
		t.Fatalf("fetchKiroUsage made %d surface calls while the provider was suspended, want 0", *calls)
	}
	if !strings.Contains(got.message, "halted") {
		t.Errorf("message = %q, want the halt notice", got.message)
	}
	if got.quotas == nil {
		t.Error("quotas = nil, want an empty map")
	}
}

func TestFetchKiroUsage_SurfaceContainment(t *testing.T) {
	const token = "secret-kiro-token"
	const success = `{"usageBreakdownList":[],"subscriptionInfo":{"subscriptionTitle":"Kiro Pro"}}`

	tests := []struct {
		name               string
		authMethod         string
		responses          []kiroScriptedResponse
		wantCalls          int
		wantLatched        bool
		wantPlan           string
		wantMessageContain string
	}{
		{
			name:               "classified 403 suspension is terminal and latches the provider",
			authMethod:         "builder-id",
			responses:          []kiroScriptedResponse{{http.StatusForbidden, kiroSuspensionBody}, {http.StatusOK, success}},
			wantCalls:          1,
			wantLatched:        true,
			wantMessageContain: "halted",
		},
		{
			name:       "generic 403 keeps walking surfaces",
			authMethod: "builder-id",
			responses: []kiroScriptedResponse{
				{http.StatusForbidden, `{"message":"Permission denied on resource project."}`},
				{http.StatusOK, success},
			},
			wantCalls: 2,
			wantPlan:  "Kiro Pro",
		},
		{
			name:       "suspension on a later surface stops the remaining ones",
			authMethod: "builder-id",
			responses: []kiroScriptedResponse{
				{http.StatusForbidden, `{"message":"Permission denied on resource project."}`},
				{http.StatusForbidden, kiroSuspensionBody},
				{http.StatusOK, success},
			},
			wantCalls:          2,
			wantLatched:        true,
			wantMessageContain: "halted",
		},
		{
			name:               "non-suspension 401 fallback stays",
			authMethod:         "builder-id",
			responses:          []kiroScriptedResponse{{http.StatusUnauthorized, "Unauthorized"}, {http.StatusUnauthorized, "Unauthorized"}, {http.StatusUnauthorized, "Unauthorized"}},
			wantCalls:          3,
			wantMessageContain: "rejected the current token",
		},
		{
			name:               "non-suspension idc 403 fallback stays",
			authMethod:         "idc",
			responses:          []kiroScriptedResponse{{http.StatusForbidden, "forbidden"}, {http.StatusForbidden, "forbidden"}, {http.StatusForbidden, "forbidden"}},
			wantCalls:          3,
			wantMessageContain: "IAM Identity Center",
		},
		{
			name:       "negated suspension stays generic",
			authMethod: "builder-id",
			responses: []kiroScriptedResponse{
				{http.StatusForbidden, "your account is not suspended, retry the request"},
				{http.StatusOK, success},
			},
			wantCalls: 2,
			wantPlan:  "Kiro Pro",
		},
		{
			name:       "temporary maintenance is not an account suspension",
			authMethod: "builder-id",
			responses: []kiroScriptedResponse{
				{http.StatusForbidden, "Service temporarily suspended for maintenance. Please retry."},
				{http.StatusOK, success},
			},
			wantCalls: 2,
			wantPlan:  "Kiro Pro",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resilience.ResetSuspensions()
			t.Cleanup(resilience.ResetSuspensions)

			calls := useKiroHTTP(t, tt.responses)
			got := fetchKiroUsage(t.Context(), token, map[string]any{"authMethod": tt.authMethod})

			if *calls != tt.wantCalls {
				t.Errorf("surface calls = %d, want %d", *calls, tt.wantCalls)
			}
			if latched := resilience.IsProviderSuspended("kiro"); latched != tt.wantLatched {
				t.Errorf("IsProviderSuspended(kiro) = %v, want %v", latched, tt.wantLatched)
			}
			if tt.wantLatched {
				rec, ok := resilience.SuspensionFor("kiro")
				if !ok {
					t.Fatal("SuspensionFor(kiro) = false after a suspension verdict")
				}
				wantKey := kiroAccountKey(token)
				if len(rec.Accounts) != 1 || rec.Accounts[0] != wantKey {
					t.Errorf("accounts = %v, want [%s]", rec.Accounts, wantKey)
				}
				if strings.Contains(rec.Accounts[0], token) {
					t.Errorf("account key %q contains the raw credential", rec.Accounts[0])
				}
			}
			if tt.wantPlan != "" && got.plan != tt.wantPlan {
				t.Errorf("plan = %q, want %q", got.plan, tt.wantPlan)
			}
			if tt.wantMessageContain != "" && !strings.Contains(got.message, tt.wantMessageContain) {
				t.Errorf("message = %q, want it to contain %q", got.message, tt.wantMessageContain)
			}
		})
	}
}
