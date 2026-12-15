### Fixed — Kiro background refresh and quota-probe containment

- Park Kiro OAuth refresh failures with the existing persisted exponential backoff instead of retrying a failed token endpoint every background tick. Preserve terminal-grant handling for other providers and do not quarantine shutdown cancellations.
- Skip background refresh and dashboard quota calls while Kiro's suspension latch is set. Stop the quota surface walk when the provider reports an account suspension, and retain fallback for ordinary surface authentication errors.
- Recognize Kiro's explicit temporary-suspension verdicts without treating negated suspension messages as bans.
- Add offline regression tests using fake HTTP transports and temporary databases. These containment safeguards do not establish the cause of an account suspension or guarantee against future suspensions.
- This is a local safety hardening change, not a claim of merged decolua/9router parity. This local deployment branch also includes the release-watcher HTTP-status/client fix on top of its existing local prerequisite. Failed metadata responses cannot update the version cache.
