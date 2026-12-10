package app

import (
	"context"

	"9router/proxy/internal/log"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy/kiroidentity"
)

// startKiroReleaseWatch polls Kiro IDE's official desktop auto-updater feed on
// boot and hourly, automatically advancing kiroidentity.ActiveIDEVersion()
// whenever Kiro publishes a newer stable release so outbound KiroIDE-<version>
// headers never drift behind the official client release.
func startKiroReleaseWatch(ctx context.Context) {
	providers.StartKiroReleaseWatch(ctx, nil, func(rel providers.KiroRelease) {
		syncKiroIDEVersion(rel)
	})
}

func syncKiroIDEVersion(rel providers.KiroRelease) {
	if rel.Version == "" {
		return
	}
	prev := kiroidentity.ActiveIDEVersion()
	if kiroidentity.SetActiveIDEVersion(rel.Version) {
		log.Info("kiro_watch", "auto-updated active Kiro IDE identity to latest upstream release",
			"previous", prev, "current", kiroidentity.ActiveIDEVersion(), "pub_date", rel.PubDate)
	}
}
