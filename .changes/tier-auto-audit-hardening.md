### Tier-auto routing and continuation hardening

- Add opt-in portable tool-boundary routing with compatible destination and connection filtering. Preserve selected-child budgets, prompts, timeouts, and provider isolation; retain the pin when no safe destination exists.
- Require exact connection/model approval for optional plaintext reasoning replay. Reject unauthorized canonical replay and opaque-state conflicts before forwarding. Pin fingerprints record admission, not emitter attestation.
- Protect opening and adaptive affinity commits with generation/source CAS; keep generations monotonic across eviction and avoid evicting live entries on reads or replacements at capacity.
- Detect structured media inside tool results, resolve MIME requirements per payload carrier, and reject incomplete bounded scans. Plain text quoting data URIs does not declare media.
- Isolate Responses sessions before tier selection; apply atomic selected-child admission across Chat, Messages, and Responses, including reasoning-suffixed names. Reject tier-selected fusion children rather than bypass their contract.
- Synchronize request-local guardrail memoization during fusion fan-out, join backup workers before database shutdown, and isolate integration fixture authentication caches.
- Verified with the full Go suite, `go vet`, targeted race regressions, and the full integration race suite. Mixed production pools may have no compatible handoff candidate; this does not promise universal bidirectional switching.
- Restart-safe affinity persistence is not included. Affinity remains process-local and a restart can invalidate active tool continuations.
