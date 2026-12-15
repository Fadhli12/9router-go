package providers

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"9router/proxy/internal/log"
)

// KiroUpdaterURL is Kiro IDE's official desktop auto-updater metadata endpoint.
// It answers an unauthenticated GET with a ~320-byte JSON document naming
// currentRelease (e.g. {"currentRelease":"1.7.2","releases":[{"version":"1.7.2",...}]}).
const KiroUpdaterURL = "https://prod.download.desktop.kiro.dev/stable/metadata-win32-x64-user-stable.json"

// KiroReleasePollInterval is how often Kiro's desktop release metadata is checked.
const KiroReleasePollInterval = time.Hour

// KiroRelease holds the latest Kiro IDE version reported by the official updater feed.
type KiroRelease struct {
	Version string
	PubDate string
}

// ParseKiroRelease extracts the stable version from Kiro's desktop metadata JSON.
func ParseKiroRelease(body string) KiroRelease {
	var payload struct {
		CurrentRelease string `json:"currentRelease"`
		Releases       []struct {
			Version  string `json:"version"`
			UpdateTo struct {
				Version string `json:"version"`
				PubDate string `json:"pub_date"`
			} `json:"updateTo"`
		} `json:"releases"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return KiroRelease{}
	}
	ver := strings.TrimPrefix(strings.TrimSpace(payload.CurrentRelease), "v")
	pubDate := ""
	if len(payload.Releases) > 0 {
		if ver == "" {
			ver = strings.TrimPrefix(strings.TrimSpace(payload.Releases[0].Version), "v")
		}
		if ver == "" {
			ver = strings.TrimPrefix(strings.TrimSpace(payload.Releases[0].UpdateTo.Version), "v")
		}
		pubDate = strings.TrimSpace(payload.Releases[0].UpdateTo.PubDate)
	}
	if ver == "" || CompareVersions(ver, "0.0.1") <= 0 {
		return KiroRelease{}
	}
	return KiroRelease{Version: ver, PubDate: pubDate}
}

var (
	kiroReleaseClient = &http.Client{Timeout: 15 * time.Second}
	kiroReleaseMu     sync.RWMutex
	kiroLastRelease   KiroRelease
	kiroLastSeenAt    time.Time
)

// LastKiroRelease returns the most recent Kiro release poll result and timestamp.
func LastKiroRelease() (KiroRelease, time.Time) {
	kiroReleaseMu.RLock()
	defer kiroReleaseMu.RUnlock()
	return kiroLastRelease, kiroLastSeenAt
}

// ResetKiroRelease clears the cached Kiro release poll result.
func ResetKiroRelease() {
	kiroReleaseMu.Lock()
	kiroLastRelease = KiroRelease{}
	kiroLastSeenAt = time.Time{}
	kiroReleaseMu.Unlock()
}

// FetchKiroRelease polls Kiro's official desktop updater metadata once.
func FetchKiroRelease(ctx context.Context, client *http.Client) (KiroRelease, error) {
	return fetchKiroReleaseFrom(ctx, client, KiroUpdaterURL)
}

func fetchKiroReleaseFrom(ctx context.Context, client *http.Client, url string) (KiroRelease, error) {
	if client == nil {
		client = kiroReleaseClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return KiroRelease{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return KiroRelease{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return KiroRelease{}, fmt.Errorf("fetch Kiro release: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return KiroRelease{}, err
	}
	rel := ParseKiroRelease(string(body))
	if rel.Version != "" {
		kiroReleaseMu.Lock()
		kiroLastRelease = rel
		kiroLastSeenAt = time.Now().UTC()
		kiroReleaseMu.Unlock()
	}
	return rel, nil
}

// StartKiroReleaseWatch polls Kiro's desktop updater feed on boot and hourly,
// invoking onRelease whenever a valid version is observed so the active
// KiroIDE identity stays synced without version drift.
func StartKiroReleaseWatch(ctx context.Context, client *http.Client, onRelease func(KiroRelease)) {
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}

		poll := func() {
			rel, err := FetchKiroRelease(ctx, client)
			if err != nil {
				log.Warn("kiro_watch", "release poll failed", "error", err)
				return
			}
			if rel.Version == "" {
				log.Warn("kiro_watch", "updater metadata carried no version", "url", KiroUpdaterURL)
				return
			}
			if onRelease != nil {
				onRelease(rel)
			}
		}

		poll()
		ticker := time.NewTicker(KiroReleasePollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				poll()
			}
		}
	}()
}
