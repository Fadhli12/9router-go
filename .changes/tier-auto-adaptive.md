### Added

- `tierContinuationPolicy` on tier-auto combo strategy settings. `pin`
  (default) keeps the existing strict tool-continuation affinity; a new
  `reclassify-portable` mode re-evaluates the tier before the next model
  response after a complete, portable batch of ordinary function-tool results.
- The adaptive gate requires a valid scoped pin, fully replayable stateless
  history, bijective ordered tool call/result IDs, every parallel result,
  ordinary function tools only, and a dispatch-aligned wire proof for the pinned
  emitter and every destination seat. v1 proves only an explicit Claude lane or
  the plain OpenAI forwarder; registered custom executors and Responses-native
  upstreams are refused even when model metadata names a lane, and dual-wire
  providers with a `ClaudeMessagesURL` are refused outright. Anything
  unproven keeps the pin. Fusion children are rejected because they have no
  single emitter pin.
- The pending switch is request-local: the pin is committed only at the
  successful dispatch hook, with a generation check, so a failed/partial stream
  or a stale concurrent branch cannot corrupt affinity. A changed tier
  recomputes automatic reasoning unless the caller or operator set it
  explicitly.

### Notes

- `docs/tier-auto-routing.md` documents the portable pair matrix and the
  unsupported cases. Stateful checkpoint handoff is deliberately out of scope.
- Rename this fragment to `.changes/<pr-number>-<slug>.md` when the PR opens.
