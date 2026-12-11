# Tier-aware auto routing (`tier-auto`)

Custom 9router-go feature, explicitly user-authorized. It is **not** upstream
9router parity: upstream has no task-complexity tier contract.

`tier-auto` is an opt-in per-combo strategy. One bounded classifier completion
chooses a tier from a closed allowlist, and exactly one configured child combo
is dispatched with its own strategy, weights, timeout, permissions and rotation
pool. The parent combo is only a selector.

## Configuration

Set the strategy and mapping in the existing combo settings JSON. No schema
change and no dashboard change are required.

```json
{
  "comboStrategies": {
    "tier-auto-main": {
      "strategy": "tier-auto",
      "tierClassifierModel": "token-run/deepseek-v4-1-flash",
      "tierClassifierTimeoutMs": 8000,
      "tierClassifierMaxChars": 2000,
      "tierFallback": "medium",
      "tierReasoning": {
        "low": "low",
        "medium": "medium",
        "high": "high",
        "research": "high"
      },
      "tierChildren": {
        "low": "tier-low",
        "medium": "tier-medium",
        "high": "tier-high",
        "research": "tier-research",
        "vision": "tier-vision"
      }
    },
    "tier-low": { "strategy": "round-robin" },
    "tier-medium": { "strategy": "round-robin" },
    "tier-high": { "strategy": "round-robin" },
    "tier-research": { "strategy": "round-robin" },
    "tier-vision": { "strategy": "fallback" }
  }
}
```

- `tierChildren` values are existing combo names. They are the only possible
  destinations; classifier text is never used as a provider or model id.
- `tierChildren.vision` is optional and deterministic, not a fifth difficulty
  label. When set, the CURRENT user turn's detected image/pdf/video input
  selects it before the classifier runs. The classifier still answers only
  `low`, `medium`, `high` or `research` and can never return `vision`.
  Audio-only input, text that merely mentions an image, image-generation
  prompts with no attached media, and media left in older turns do not select
  it. Without the key, media turns keep the previous classifier route.
- The vision child's seats are filtered to those whose resolved provider/model
  capabilities cover every required hard capability. If none can, the request
  is an explicit HTTP 400; no capacity-adapter or other tier pool is borrowed.
  A caller that may not use the vision child still gets its normal 403.
  A live catalog's explicit `vision` value wins over the static row in either
  direction; a value the feed does not publish leaves the static row alone.
  Live feeds do not publish pdf/videoInput, so those stay governed by the
  static capability catalog.
- `tierClassifierModel` is a direct model (not a combo) reached through the
  normal connection/auth/provider path. Use an inexpensive, fast model.
- `tierClassifierTimeoutMs` defaults to `8000` and is clamped to
  `100..30000`.
- `tierClassifierMaxChars` defaults to `2000` and is clamped to `128..16000`.
  Only the latest user intent plus at most three preceding USER turns are sent;
  tool output, assistant prose and system prompts are excluded.
- `tierFallback` defaults to `medium` and is used only for classifier failure,
  timeout or an out-of-vocabulary answer. A typed caller-budget refusal never
  falls back to another tier. Classifier model/provider authorization denials
  return HTTP 403, and unavailable policy storage returns HTTP 503; neither is
  converted into a fallback answer.

## Automatic answer reasoning

`tierReasoning` is opt-in. The map requests `low`, `medium`, or `high` effort
from the selected answer model without a second classifier call. A new user
turn can move low → high → low. Research defaults to high, not maximum. The
vision route defaults to medium when the map is enabled and has no explicit
`vision` entry; an operator entry for `vision` wins, and an explicit client
reasoning intent still wins over both.

Explicit client reasoning (body fields or model suffix) and explicit operator
thinking settings take precedence. Unsupported models receive no automatic
reasoning fields; supported levels are resolved through the model capability
catalog. Existing provider-specific thinking writers may raise an answer's
output-token allowance to accommodate the selected reasoning budget. This applies
to answer generation, never to the 32-token classifier. Operators should account
for that extra token allowance when choosing an automatic level.

Tool continuations retain the opening turn's requested automatic level,
even if the map changes mid-turn. Actual upstream reasoning remains provider
behavior, not a guarantee exposed by this feature.

The classifier does not inherit answer reasoning, prompt-saving style rules,
or provider thinking overrides. Its final supported OpenAI-compatible wire
retains an output ceiling of 32 tokens. Classifier executors that raise or remove
that bound are rejected explicitly; this restriction does not limit answer models.

## Observability

Response headers:

- `X-9Router-Tier`: `low`, `medium`, `high` or `research`
- `X-9Router-Tier-Reason`: `classifier`, `classifier-error`,
  `classifier-unconfigured`, `unknown-tier` or `named-fallback`
- `X-9Router-Tier-Combo`: the selected child combo

One log line names the parent combo, tier, child and reason. Prompt text and
credentials are never logged.

## Safety properties

- The child is selected before its custom prompt, timeout, budget and strategy
  state are loaded; the client's requested combo stays on the context for audit.
- The classifier runs through the shared forwarding path, not a direct HTTP
  bypass. It gets no second RPM/concurrency slot; its TPM is reserved
  independently against the caller's bucket and settled from its own usage.
- The caller's answer reservation is left untouched. A classifier run that
  errors, or whose child is later denied, is still charged.
- After classification, admission checks the quota/budget baseline captured at
  request admission plus the local classifier spend (tokens and the cost the
  canonical usage observer recorded); the async usage ledger is never re-read
  for this decision. A hard budget refuses at exact equality, and an
  unpriceable classifier under a hard dollar ceiling is refused rather than
  assigned an invented price.
- A tier selection disables capacity-adapter injection and cross-tier combo
  fallback; an unsupported hard capability is an explicit refusal. The child's
  own model-level fallback and round-robin stay intact.
- A tool continuation pins the selected child and the model that led the turn,
  keyed by API key + parent combo + session + first-user fingerprint, with a
  TTL and a hard entry cap. A removed, denied or no-longer-valid pin is a
  terminal error (`409 tool_continuity_lost`), never a silent reclassification.
  A history-free continuation with no pin gets the same 409; the client should
  resend full history or start a new user request.
- Client cancellation propagates. Research is a distinct tier and is never an
  implicit fallback for a coding failure.
- Tool continuations require the original scoped affinity pin and conversation
  history. Missing, expired, or evicted affinity returns HTTP 409 with
  `tool_continuity_lost`; the router never silently moves the continuation to
  another tier. Resend complete conversation history while the pin is valid,
  or start a new user turn.
- The classifier answer is trusted only as exact allowlist text from the
  assistant content (after trim and one quote pair). Prose, ambiguous answers,
  error envelopes and injected labels are rejected.
