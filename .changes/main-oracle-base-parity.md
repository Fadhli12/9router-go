### Synchronized the main branch with the deployed Oracle base

- Reconcile the previously deployed `8675b1da` base with the merged tier-auto feature, preserving Kiro identity/version safeguards and existing routing, classifier, vision, and streaming fixes.
- Restore the deployed `1.9.19-exp.1` base version instead of rebuilding production from the older `1.9.18` main tree. This is an integration of the existing production base, not a sync to the latest upstream release.
- Preserve existing changelog fragments and leave `CHANGELOG.md` unchanged. No credentials, production settings, or usage data are included.
- Refresh browser test selectors for the existing type-specific provider buttons, replace an expired plan fixture with a future date, and give browser strategy tests explicit timeouts without changing their assertions or dashboard behavior.
- Verification: frontend build, 1,206 frontend tests, the Svelte type-check ratchet, backend/integration tests, and isolated PostgreSQL 16 smoke checks passed; full browser verification is recorded in the pull request.
