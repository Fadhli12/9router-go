package oauth

import (
	"context"
	"testing"
)

func TestCopyTokenResultPreservesRetainedMarker(t *testing.T) {
	got := CopyTokenResult(&TokenResult{AccessToken: "at", ExpiresIn: 0, RetainedToken: true})
	if got == nil {
		t.Fatal("CopyTokenResult returned nil")
	}
	if !got.RetainedToken {
		t.Error("RetainedToken was dropped by CopyTokenResult")
	}

	plain := CopyTokenResult(&TokenResult{AccessToken: "at", ExpiresIn: 3600})
	if plain.RetainedToken {
		t.Error("a real rotation was marked retained")
	}
}

// Both the single-flight return and the ten-second cache hand back a copy, so
// the marker must survive that path too: a caller that only sees the copy
// would otherwise persist the old token as a fresh rotation.
func TestRefreshSurfacesRetainedMarkerThroughDedup(t *testing.T) {
	const prov = "retained-dedup-test"
	ResetRefreshCache()
	ResetRefreshSlots()
	Register(prov, func(context.Context, *Params) (*TokenResult, error) {
		return &TokenResult{AccessToken: "at", RetainedToken: true}, nil
	})
	t.Cleanup(func() {
		Unregister(prov)
		ResetRefreshCache()
		ResetRefreshSlots()
	})

	for i := 0; i < 2; i++ {
		got, err := Refresh(context.Background(), &Params{Provider: prov, RefreshToken: "rt"})
		if err != nil {
			t.Fatalf("call %d: Refresh error: %v", i, err)
		}
		if got == nil || !got.RetainedToken {
			t.Fatalf("call %d: RetainedToken lost (result %+v)", i, got)
		}
	}
}

func TestBuildConnectionUpdateRefusesRetainedToken(t *testing.T) {
	if got := BuildConnectionUpdate(nil); got != nil {
		t.Fatalf("BuildConnectionUpdate(nil) = %v, want nil", got)
	}
	if got := BuildConnectionUpdate(&TokenResult{AccessToken: "old", RetainedToken: true}); got != nil {
		t.Fatalf("BuildConnectionUpdate(retained) = %v, want nil (no fake expiry)", got)
	}

	got := BuildConnectionUpdate(&TokenResult{AccessToken: "at", ExpiresIn: 3600})
	if got == nil {
		t.Fatal("BuildConnectionUpdate(rotation) = nil, want an update")
	}
	if got["accessToken"] != "at" {
		t.Errorf("accessToken = %v, want at", got["accessToken"])
	}
	if _, ok := got["expiresAt"]; !ok {
		t.Error("a real rotation must still carry expiresAt")
	}
}
