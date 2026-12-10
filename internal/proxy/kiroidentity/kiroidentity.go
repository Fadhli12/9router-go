// Package kiroidentity builds the Kiro IDE identity headers shared by every
// Kiro / Amazon Q call. Kiro's client-version gate rejects older identities,
// so inference, refresh and CreateResponse must all present the same floor.
//
// The machine id is a sha256 of a stable account identifier: a rotating access
// token keeps the same id, and no raw credential reaches the wire.
package kiroidentity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

const (
	IDEVersion     = "1.7.2"
	SDKVersion     = "1.0.0"
	AgentOS        = "windows"
	AgentOSVersion = "10.0.26200"
	NodeVersion    = "22.21.1"
)

var (
	versionMu         sync.RWMutex
	activeIDEVersion  = IDEVersion
)

// ActiveIDEVersion returns the currently active Kiro IDE version presented on
// outbound requests. It starts at IDEVersion and advances automatically when
// the Kiro release watcher observes a newer stable release from Kiro's desktop
// auto-updater feed.
func ActiveIDEVersion() string {
	versionMu.RLock()
	defer versionMu.RUnlock()
	if activeIDEVersion == "" {
		return IDEVersion
	}
	return activeIDEVersion
}

// SetActiveIDEVersion advances the active Kiro IDE version if candidate is a
// valid dotted numeric version strictly newer than the current active version.
// Returns true when the active version was updated.
func SetActiveIDEVersion(candidate string) bool {
	v := strings.TrimPrefix(strings.TrimSpace(candidate), "v")
	if !isValidDottedVersion(v) {
		return false
	}
	versionMu.Lock()
	defer versionMu.Unlock()
	cur := activeIDEVersion
	if cur == "" {
		cur = IDEVersion
	}
	if compareDottedVersions(v, cur) <= 0 {
		return false
	}
	activeIDEVersion = v
	return true
}

// ResetActiveIDEVersion restores the compiled-in IDEVersion baseline.
func ResetActiveIDEVersion() {
	versionMu.Lock()
	activeIDEVersion = IDEVersion
	versionMu.Unlock()
}

// ACPUserAgent returns the Kiro CreateResponse (/v1/responses) User-Agent
// carrying the currently active Kiro IDE version.
func ACPUserAgent() string {
	return "KiroIDE-" + ActiveIDEVersion() + "-KiroIDE/acp-client"
}

func isValidDottedVersion(v string) bool {
	if v == "" {
		return false
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		if _, err := strconv.Atoi(p); err != nil {
			return false
		}
	}
	return true
}

func compareDottedVersions(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := max(len(as), len(bs))
	for i := 0; i < n; i++ {
		av, bv := 0, 0
		if i < len(as) {
			v, err := strconv.Atoi(strings.TrimSpace(as[i]))
			if err != nil {
				return 0
			}
			av = v
		}
		if i < len(bs) {
			v, err := strconv.Atoi(strings.TrimSpace(bs[i]))
			if err != nil {
				return 0
			}
			bv = v
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

// Headers returns the User-Agent and x-amz-user-agent pair for client, which
// must be either "streaming" (GenerateAssistantResponse) or "runtime" (the
// other Kiro / Amazon Q APIs). Unknown clients use the runtime identity,
// matching upstream's KIRO_SDK_CLIENTS lookup default.
func Headers(seed, client string) (userAgent, amzUserAgent string) {
	api, metrics := "codewhispererruntime", "N,E"
	if client == "streaming" {
		api, metrics = "codewhispererstreaming", "E"
	}
	ver := ActiveIDEVersion()
	identity := "KiroIDE-" + ver + "-" + MachineID(seed)
	userAgent = fmt.Sprintf(
		"aws-sdk-js/%s ua/2.1 os/%s#%s lang/js md/nodejs#%s api/%s#%s m/%s %s",
		SDKVersion, AgentOS, AgentOSVersion, NodeVersion, api, SDKVersion, metrics, identity,
	)
	amzUserAgent = fmt.Sprintf("aws-sdk-js/%s %s", SDKVersion, identity)
	return userAgent, amzUserAgent
}

// MachineID hashes a seed to the 64-hex machine id used in the identity.
func MachineID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// Seed applies upstream's precedence for the stable identity seed:
// clientId > refreshToken > profileArn > apiKey > accessToken > anonymous.
// Callers pass the raw values so the choice stays in one place. When psd is a
// full connection data map (with top-level refreshToken/apiKey or nested
// providerSpecificData), Seed also inspects those fields so callers that only
// pass req.ConnData still resolve the per-account refreshToken instead of
// falling through to a shared default profileArn or rotating accessToken.
func Seed(psd map[string]any, refreshToken, accessToken string) string {
	if v := seedField(psd, "clientId"); v != "" {
		return v
	}
	if strings.TrimSpace(refreshToken) != "" {
		return strings.TrimSpace(refreshToken)
	}
	if v := seedField(psd, "refreshToken"); v != "" {
		return v
	}
	if v := seedField(psd, "profileArn"); v != "" {
		return v
	}
	if v := seedField(psd, "apiKey"); v != "" {
		return v
	}
	if strings.TrimSpace(accessToken) != "" {
		return strings.TrimSpace(accessToken)
	}
	return "kiro-anonymous"
}

func seedField(psd map[string]any, key string) string {
	if psd == nil {
		return ""
	}
	if v, ok := psd[key].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if nested, ok := psd["providerSpecificData"].(map[string]any); ok {
		if v, ok := nested[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
