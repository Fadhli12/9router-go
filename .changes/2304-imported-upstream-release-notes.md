### Imported upstream release notes through PR #2304

## [v1.9.19-exp.7] - 2026-12-13

### feat(minimax): MiniMax-M4 on the API-key lane + live model discovery

Port of upstream decolua/9router `7bf4dac6` and `bf0ad380a`.

- **MiniMax-M4 joins the direct API-key catalogues** (`minimax`, `minimax-cn`) with its published 1M context window, 262144 output cap and API pricing, and keeps `output_config.effort` on both the translated and passthrough Claude lanes while older MiniMax models still drop it.
- **Live discovery merges both authenticated feeds** (OpenAI + Anthropic shapes) over the static registry, caches per credential (10 minutes when both answer, 30 seconds otherwise, keeping the surviving feed's list on a partial refresh), and falls back to the static list with a warning when both fail.
- **A discovered model's limits come from MiniMax itself**: feed-stated windows register ahead of the synced catalog and the substring floor, and the synced catalog lookup for an unregistered MiniMax id never borrows another provider's numbers.
- **`MiniMax-M3.1-Flash` joins the static catalogue** and the `minimax` registry declares `passthroughModels`, so any other id the account actually has is accepted.

Verified: `go test ./internal/providers/ ./internal/pricing/ ./internal/proxy/executor/ ./internal/handlers/chat/ ./internal/handlers/dashboard/ -run 'MiniMax|M4|LiveCatalog|WithModelCapabilities|StripMinimax|ProviderTokenLimits' -count=1` green. New coverage mirrors upstream's `minimax-m4-api-key.test.js` and `minimax-live-models.test.js`: M4 limits/levels/pricing, dual-feed merge + cache + partial-refresh, dashboard fallback with warning, and the catalog-limits guard.

### feat(autoclaw): claim daily sign-in credits with one button

- Opening the AutoClaw desktop app grants the daily sign-in credits by itself: the renderer resolves the check-in card's experiment group to `on_login` (group C) and claims with no click (`zwork.checkin.card_visible` → `group_resolved C` → `claim_requested popup` → `claim_claimed success` in `zwork-main-2026-12-13.log` 03:15:34Z, +200 for the backupheva@gmail.com account). The gateway never did this, so an AutoClaw connection that was not also opened in the desktop app silently missed its daily grant.
- New manual claim in the dashboard handler (`CheckAutoClaw`, `internal/handlers/dashboard/autoclaw_checkin.go`): fire the login trigger `POST /userapi/v1/user-info {source_id, device_id}` best-effort, `GET /asset-operation/api/v1/checkin/card`, claim via `POST /asset-operation/api/v1/checkin/claim {client_request_id}` when the card is unclaimed (codes 650301/650303 ineligible, 650302 processing, 650304 already claimed, mapped as the client's `y5r` maps them), then re-read the card for the settled amount. Contract traced in the installed app v2.7.1 (`dist/main.cjs` jEt/Dlo + renderer `Xoe`/`Sun`, REA `ev_2fff9d14…`) and confirmed against the live startup log; this is a shipped-client contract, not upstream decolua/9router parity.
- Deliberately **no background loop for AutoClaw**: unlike Qoder/MiniMax, the operator's click is the only traffic this makes, so no periodic polling pattern accumulates against the vendor. The Quota Tracker shows a per-account **Claim** button (the MiniMax shape) on each OAuth AutoClaw card; `GET /api/autoclaw/checkins` reports the last manual outcome per connection and `POST /api/autoclaw/checkins/{connectionId}` claims one account. Outcomes are recorded in the `autoclaw-checkin.json` ledger under DATA_DIR by the manual handlers only. Only OAuth AutoClaw connections qualify; accounts never share credentials.
- The signed call and its refresh reuse the wallet-read envelope. A 401/403 spends one guarded refresh persisted the chat executor's way — `refresh_token|device_id|app_key` triple, `refreshToken` and `accessToken` in one write — so the next chat turn spends the rotated pair instead of the revoked refresh token the loose-field persist would leave behind. A dead grant (parked by `ConnectionRequiresReauth`) is not re-refreshed on every click.
- Verified against a fake identity gateway: unclaimed card claims and re-reads (+200), claimed card skips the claim, hidden card is inactive, the 6503xx codes map, and a 401 refreshes once and persists the rotated triple. The e2e (`web/e2e/autoclawCheckin.test.ts`) drives the real dashboard: the Claim button renders on the AutoClaw quota card and its click posts to the check-in endpoint for that connection. New-connection note: an account signed into only the desktop app has no gateway connection yet — connect it here (OAuth login or exported credential), then press Claim once a day.

### OpenCode ACP confinement

- The ACP worker's confined agent now denies `read` universally instead of
  by path, removing the tool from dispatch entirely. A universal deny is a
  stronger guarantee than filtering individual resources by name.
- The gateway's configuration now also reaches the CLI through
  `OPENCODE_CONFIG_CONTENT`, which loads above global and project
  configuration, so a project-level `opencode.json` cannot restore a tool
  the gateway denied.
- The turn now also disables CLI features that reach state outside the
  turn, in the highest-priority configuration document, so a project
  config cannot turn them back on.
- Only the gateway's own keys travel through the environment variable, so
  a large operator configuration cannot exceed the process environment's
  per-variable limit. Project configuration discovery is disabled for the
  turn, because the CLI merges MCP servers across documents instead of
  letting a higher-priority document remove one.

### fix(media): stop Gemini media lanes answering 404

- **Gemini native base is normalised, not suffix-trimmed.** Image/TTS/STT dialled `…/models/<model>:generateContent` off whatever spelling the connection stored (bare host, `/v1`, `/embeddings`, the chat-completed `/v1/chat/completions`), producing routes Google never served. All spellings now resolve to the `…/v1beta` root (`internal/handlers/media/gemini_native.go`); the Google host's version is forced to `v1beta` because `/v1/openai/*` probes answered 404 live.
- **Native lanes authenticate with `x-goog-api-key`.** The image lane sent the registry Bearer credential, which the native surface reads as an OAuth token (401) where the same key on `x-goog-api-key` is verified (400 invalid-key). Image lane fixed; the new TTS/STT lanes send it from the start.
- **Gemini embeddings resolve from the normalised root.** Host-only/`/v1`/already-suffixed bases dialled `/embeddings`, `/v1/embeddings` or `…/embeddings/embeddings` (404). The lane now uses its own builder to `…/v1beta/openai/embeddings`, like the Ollama builder.
- **Dedicated Gemini TTS lane.** TTS models fell through to the generic OpenAI forward (`…/openai/v1/audio/speech`, 404 under every credential). Gemini TTS now synthesises via native `generateContent` with `responseModalities: [AUDIO]` and `speech_config.voice_config.prebuilt_voice_config.voice_name`, rotating accounts like the Nvidia lane.
- **Dedicated Gemini STT lane (non-Live models).** Whole-file transcription now uses native `generateContent` with the audio as an inlineData part, dispatched in both the direct and combo lanes alongside the existing Live-socket lane.

Verified: `go vet ./internal/handlers/media/` clean; `go test ./internal/handlers/media/ -count=1` green except two pre-existing Windows file-mode failures (`TestPiSettingsPost_KeepsFileModeAndLeavesNoTemp`, `TestWriteHermesConfig_KeepsFileMode`, also failing on `main`). New regression coverage in `gemini_native_test.go` asserts the upstream path and auth header for image/TTS/STT/embeddings across stored base spellings.

### fix(providers): drop hydrogen tier ids from the native Gemini catalog

- The `gemini` provider catalog no longer offers `gemini-4-hydrogen-high/-medium/-low/-xhigh`. Those are Antigravity backend ids (one per effort, mapped in `internal/translator/antigravity_models.go`); the native Gemini API behind the `gemini` provider serves only the bare `gemini-4-hydrogen` — verified live: `ListModels` lists the bare id, `GET /v1beta/models/gemini-4-hydrogen-high` and the OpenAI-compat endpoint answer 404 "not found for API version v1main". Publishing tier ids on this provider advertised models no request could ever satisfy (dashboard Test probes one connection with the bare-id probe shape, so the button stayed green while chat on a tier id failed permanently).
- Antigravity, gemini-cli (`gc`), vertex, github and agy-acp keep their tier entries unchanged. Frontend `gemini` block trimmed to match; pricing/caps for tier ids remain for the alias forms those providers resolve.

### Guardrails: reversible masking

- Masking is now two-way: when a provider echoes back a value the agent itself sent (and the inbound tap masked), the reply reaches the agent with the original value restored instead of a second `[REDACTED]`.
- Values the provider produced on its own stay masked — the restore set only holds what the agent already held, so nothing new leaks.
- `Decision.Masked` records the original values the mask replaced; the inbound middleware carries the restore set on the request context and the outbound tap (`ScanResponseBody`, `ScanJSONAllow`, streaming window scan) substitutes the span's own text for its redaction.

# 2159 — feat(azure): route requests to configured deployment pools

Upstream parity: decolua/9router `0641ab75` (v0.5.128).

- `internal/providers/azure_deployment.go`: ParseAzureDeploymentNames and
  GetAzureDeploymentPool — a connection with `deploymentMode: "pool"` owns the
  deployments named in `providerSpecificData.enabledModels`.
- Connection routing (`filterAzureDeploymentPools`): a pooled model selects the
  connection whose pool contains it; a legacy fixed-deployment connection stays
  eligible unless some pool owns the model; a model no pool declares keeps
  every connection (upstream getProviderCredentials filter).
- Executor (`ForwardAzure`): a pool-mode connection routes the request to the
  deployment the model names; the connection's azureEndpoint overrides the env
  endpoint so each pool reaches its own resource.
- `/v1/models`: pool deployment names are published as the connection's model
  ids (`azure/<deployment>`).
- Dashboard: AddConnectionModal gains Deployment Routing (Single deployment /
  Deployment pool) and a comma-separated Deployment Names field; pool mode
  saves `deploymentMode` + `enabledModels` instead of `deployment`.

# 2151 — feat(search): Desearch web search provider

Upstream parity: decolua/9router `99cbcc8a` (v0.5.131) — add Desearch web
search provider.

- Provider registered: `desearch` (category apikey, serviceKinds webSearch,
  color #1E4094, icon search, website desearch.ai, key console.desearch.ai).
- Known-provider lane: `https://api.desearch.ai/web`, GET search, raw
  `authorization` header.
- Search funnel: both lanes (`media_forward.go`, `media_forward_conn.go`) map
  the JSON body onto `?query=...&start=...` like the Brave/SpecStream lanes;
  offset is validated to 0-100 exactly as upstream's buildDesearchRequest.
- Key probe: GET `https://api.desearch.ai/desearch/balance` with the raw key,
  401/403 → "Invalid API key" (upstream probeDesearchApiKey).
- Wiki mention added (`wiki/providers.md`), apikey count 94 → 95.

### Go version single-sourced from go.mod

- The `toolchain` directive in `go.mod` is now the only place the Go version is written; bumping Go is a one-line edit there.
- All ten hardcoded `go-version` pins in the workflows now resolve through a composite action that reads that line exactly — including `pg-smoke.yml`, whose `go-version-file: go.mod` previously floated to the newest 1.27.x patch because `actions/setup-go` parses only the `go 1.27` language directive.
- The Dockerfile builder takes the version as a build-arg with no default, supplied by CI, release, and the Makefile from the same source; a bare `docker build` now fails loudly instead of silently floating.
- Fixes drift where the Docker builder was still on `golang:1.27.4-alpine` while everything else pinned 1.27.5.

### fix(free-pi): stop ownership 403s on the Claude Code lane

- **The client-owned `prompt_cache_key` is now rebound on recovery.** `freePiRebindPromptCacheKey` only replaced the value when it exactly equalled the refused gateway session, but Claude Code sends its own conversation id there. The replay therefore carried the refused identity and upstream answered the streamed ownership notice a second time. Any non-empty string value is now rebound to the fresh session; absent or non-string values stay untouched.
- **Per-account headers win over static overrides.** `freePiDoChatBody` applied `StaticHeaders` after `x-session-id`/`x-client-version`, so a stale override resurrected the locked session on every recovery replay. The derived identity is now applied last.
- **Conversation fingerprint is stable across Claude Code turns.** It hashes the `metadata.user_id` session when present, otherwise only the client's typed text (`tool_result` and `<system-reminder>` blocks no longer re-key the conversation every turn). The old raw-content hash minted a new key per turn, so the per-conversation seat pin never engaged and turn 2 landed on another account.
- **Conversation-bound providers always pin the account affinity.** `BindsConversations` providers now participate in session affinity regardless of the rotation strategy (picker and account-fallback paths), and both handlers lift a body-carried Claude session id (`claudeSessionIDFromBody`) into ctx when no session header is present.

Verified: `go vet` and `gofmt -l` clean on touched packages; `go test ./internal/proxy/executor/ ./internal/handlers/chat/ -count=1` green, including new `TestConversationFingerprintStableForClaudeCodeTurns` and `TestFreePiStreamOwnershipRecoveryRebindsClientCacheKey`. AGENTS.md §3.E point 7 now requires verifying both client lanes (OpenAI and Claude) for provider ports.

### Codex / image models

- Codex image models (`cx/gpt-image-*`) are now discoverable: `GET /v1/models/image` lists them (resolvable as `codex/{model}`), the Text to Image dashboard shows them instead of "No models registered for this kind.", and `GET /v1/models/info` advertises `/v1/images/generations` for them instead of `/v1/chat/completions`. The image listing no longer requires a provider `ImageURL`, so Responses-API image lanes (Codex) are admitted from their catalog alone; `gpt-image-2.6-flare`/`sunburst` also gained `kind: image` and `ImageOutput` caps in the backend registries.

### Dashboard — TTS picker

- The TTS example card's model selector now merges the provider's custom models registered for kind 'tts' — the kind filter runs before dedupe, so a same-ID chat registration can no longer hide the typed model — and the list reloads when the provider's custom models change.

### Claude signed thinking

- `IsValidClaudeSignature` accepts the 'C' CAIS/CAQS envelope (protobuf magic + CAQS inner) the newest Anthropic models emit, so signed thinking from those models is no longer silently dropped.
- A new in-memory store keeps the signed thinking blocks Anthropic issued in the last hour per provider + model + connection, and splices them back in front of the tool_use they preceded on the next turn for clients that replay only reasoning text; on an Anthropic thinking-signature 400 the gateway resends once with the restored blocks dropped.
- The restore only applies to requests whose body enables thinking; a body without a thinking object passes through unchanged and no longer panics the forward path.

### TokenSaver / RTK

- Test-failure output is now kept verbatim: `CompressTextDetailedWithCommand` detects pytest (`=+ FAILURES/ERRORS =+`) and Go test (`--- FAIL:`) payloads and returns them untrimmed, before any line-capped filter can drop failure diff lines (`expected/got/actual/diff:` etc., now also matched by the `test-go.json`/`test-pytest.json` include patterns).
- Lossy catch-all filters are skipped for content-only autodetect (empty command), matching upstream `DISABLED_FILTERS` (smart-truncate / generic-output): unrecognized tool output is no longer silently truncated by the generic filter; `git status`/`git diff` lines no longer match `git` filters merely from the word "status" (guard requires `On branch `/`Changes not staged`/`Untracked files`, so padded status lines like ` 123 file changed` stay untouched).
- Line deduplication and error preservation are unchanged; `git status` JSON gains no rewrite.

### Fixes

- **An assistant turn that carries `tool_calls` no longer forwards a Claude thinking block to the upstream.** The OpenAI filter's shortcut for that turn (`open-sse/translator/formats/openai.js:25` in upstream, `filterMessages` here) returned the message untouched, so a `{"type":"thinking"}` block riding next to the tool calls reached a provider that serves text parts only, which answers `400 litellm.BadRequestError: Custom_openaiException - only text content parts are supported` and drops the whole turn — tool calls included. The turn now runs through the same block filter as every other OpenAI-bound message: the thinking block is dropped, `tool_calls` and the turn's text survive, and a turn that only carried thinking gets the empty text part so it stays valid.
- Reproduced against the gateway that recorded the failure (`opencode` / `seaglass-alpha-free` through `combo-wombo`, 4577 ms, ttft 0, 0 tokens): an assistant content array holding a `thinking` or `reasoning` part answers exactly that 400, while text parts, tool results as strings or text-part arrays, tool results with an image part, an old-turn image plus a text tail, `file`/`document` parts, and Responses items (`reasoning`, `function_call_output`) all answer 200. It is the only shape that reproduces the message.
- Reasoning that a provider expects is untouched: `reasoning_content` is a separate field and the filter does not rewrite it, and Claude-native targets skip this filter entirely.
- Pinned by `assistant tool_calls keeps the calls and drops the thinking block` and `assistant tool_calls with only thinking gets an empty text block` in `internal/translator/openai_filter_test.go`; `go vet ./internal/translator/`, `go test ./internal/translator/` and the diff-scoped `golangci-lint` are clean.

## [v1.9.19-exp.6] - 2026-12-12

---
type: fix
surface: proxy
---

Hold the Codex/Responses SSE handshake before committing the client stream, so a startup overload (`server_is_overloaded`, `service_unavailable_error`, `model_at_capacity`, "at capacity") arriving inside the HTTP 200 stream now fails over to the next account as a clean 503 instead of a committed stream that dies on its first error frame. Mirrors upstream decolua/9router `6677f5ab` (`CODEX_SSE_BOOTSTRAP_MAX_EVENTS`): handshake events (`response.created`, `response.in_progress`, `codex.rate_limits`, `codex.response.metadata`) are held up to 16 frames / 64 KiB, released at the first output-carrying event; non-overload in-band errors are still forwarded in-stream. Unlike upstream there is no account-count signal in the request context, so the hold applies regardless of eligible-account count — with a single account the 503 simply exhausts fallback instead of being relayed in-band.

### fix(quota): classify unreported Ollama Cloud limits as unknown and exclude from bulk enable

- Ollama Cloud responses with no `quotas` now parse to one `unknown`-status row instead of an empty provider block.
- Quota rows get an explicit `quotaStatus` classification: available, depleted, or unknown for missing/infinite totals.
- Bulk “Enable available” skips unknown-limit connections, and expiring-first sorting places unknown-limit connections after known ones.

### feat(codex): live model discovery from the Codex backend

Codex connections now resolve their model list from the account's own
`GET https://chatgpt.com/backend-api/codex/models?client_version=<cli>` feed
(`internal/handlers/chat/live_catalog_codex.go`), so a model the backend adds
after a gateway build appears in `/v1/models` and the dashboard picker without
waiting for a release that ships a static registry entry (#2255).

| Fact | Source |
|---|---|
| Model ids | `slug` of each feed entry |
| Context window | `context_window`, marked authoritative |
| Extended context | `<id>[1m]` with `max_context_window` when it exceeds `context_window` |
| Review lane | `<id>-review` synthesized per chat model, like upstream's catalog |
| Reasoning levels | `supported_reasoning_levels[].effort`, default `default_reasoning_level` |
| Vision | `input_modalities` contains `image` |

The resolver follows the same rules as every other live catalog: it is skipped
when the operator pinned `enabledModels`, it replaces the static registry for
that connection, and any failure (non-200, timeout, bad JSON) falls back to the
static registry. Entries the backend marks `visibility: hide` (gpt-reserve,
codex-auto-review) stay in the catalog because they are routable and the
registry has always served them. The cold path's existing one-shot OAuth
refresh-and-retry covers an expired access token.

This is a deliberate divergence from upstream `decolua/9router`, whose
`LIVE_MODEL_RESOLVERS` in `src/app/api/v1/models/route.js` has no codex entry
(it discovers Codex models only in the dashboard provider-models route).

Verification:
```
go vet ./internal/handlers/chat/
go test -count=1 -run 'CodexLive|ParseCodex' ./internal/handlers/chat/   # ok
go test -count=1 ./internal/handlers/chat/                               # ok (155s)
```

### fix(tokensaver): stop reporting REA no-op passes as changes

- `ApplyReaAllow` now tracks whether the safety-rule strip or the object-level REA injection changed the parsed request.
- A no-op pass returns the original bytes and `did=false`, instead of re-marshalling a body that already carries `REAAllowText`.
- Existing byte-level injectors still decide first-pass injection, and a strip-only change still returns the changed body.
- Regression coverage pins no-op `did=false` and byte-for-byte preservation across Claude, OpenAI chat/responses, and Gemini; the second-pass idempotence test now pins the no-op contract.

### fix(dashboard): health reset clears the account rate-limit cooldown

- **`POST /admin/health/reset` now clears `rateLimitedUntil` and `backoffLevel`**, the fields `LockConnectionRateLimit` writes and the selector skips an account on. It used to clear only `modelLock_*`, so the dashboard reported success while every later request still answered "all in cooldown" until the original window expired. This is what made a switched-to account look unusable after a free-pi `hourly_ceiling`.
- **A ban park (`accountLockedUntil`) is kept.** It climbs the escalating lockout ladder and is released by a successful request or a repaired account, not by an operator's rate-limit reset, so the reset cannot hand a banned account back to rotation.
- Verified: `go test ./internal/db/ -run TestResetProviderHealth`, `go test ./internal/db/`, and `go vet ./internal/db/`.

### CI

- Pipeline PR jauh lebih cepat (terukur 16½ menit → ~9–10 menit): race detector sekarang hanya menjalankan package yang berubah di PR (full sweep tetap di push ke `main` dan nightly), coverage melebur ke job `test` alih-alih menjalankan suite dua kali, dashboard E2E di-shard 4 job paralel, `make cross` dan sweep portabilitas berjalan sebagai dua job paralel, `integration` hanya memakai `-race` bila PR menyentuh package concurrency-critical, dan dua job tidak lagi membayar build SPA penuh atau kompilasi ulang `govulncheck`/`actionlint` setiap run.

### fix(guardrails): report every outbound finding, not only rewrites and blocks

- Buffered `ApplyBuffered` now reports any decision with findings, so `log_only` and `warn` leave an audit trail while still changing nothing.
- Streamed `Outbound.writeFrames` reports every window that found something, not only frames it rewrote.
- `ApplyOutbound` now reports through `Policy.AuditDecision`, so outbound audit rows carry the resolved key and model target.
- Tests pin buffered and streamed reporting for every action, no reporting for clean traffic, unchanged stream bytes for `log_only`, and the policy target on `ApplyOutbound`.

### fix(chat): convert Responses combo bodies per non-Responses attempt

- A combo whose first member is Responses-native can now reach a later Chat/Claude member with a proper Chat Completions body instead of leaking `input[]`.
- `tryForwardWithConnection` calls the new `ensureResponsesChatBody` for every member, marking the Responses bridge and custom-tool names for that attempt.
- The conversion stays a no-op for Responses-native upstreams, non-Responses clients, and already-converted Chat bodies.
- Regression coverage pins a Responses-native first member failing to a Chat member, plus unit coverage for the conversion gates.

### fix(semanticcache): include message tool calls and reasoning in the cache key

- The message loop in `BuildCacheKey` now hashes `ReasoningContent`, `ToolCallID`, and `ToolCalls` alongside role and content.
- Tool calls are folded as canonical JSON, matching how tools and `tool_choice` are already keyed.
- Regression coverage pins that differing reasoning, tool calls, or tool-result ids produce different semantic-cache keys.

### fix(free-pi): recover an owned conversation after account failover

- **Ownership recovery now frees a session slot before replaying.** When free-pi refuses a continued conversation on another account, the executor calls the existing gated `/session/reset` path once, derives a fresh session for the serving account, and replays once. This covers the non-200 conversation-lock refusal, the 200-body ownership refusal, and the streamed refusal. If the fresh session itself returns `concurrent_session`, recovery makes one more reset-and-replay; no path loops.
- **An exact forwarded `prompt_cache_key` is rebound to the replacement session.** A client or upstream translator can carry the refused session value in the body while the header has already rotated. Recovery replaces only a top-level string field whose value is exactly the old session; prompts, nested fields, and unrelated body bytes remain untouched. Ordinary first attempts still forward `req.Body` unchanged.
- **Existing safety gates remain authoritative.** Auto-reset opt-out, lease ownership, and the reset cooldown still suppress recovery and surface the original verdict. Double ownership refusals still surface as a real 403 for fallback handling, never as a relayed answer.

Verified: `go test ./internal/proxy/executor/ -run TestFreePi -count=1` (59 passed), targeted recovery/rotation tests pass, `go vet ./internal/proxy/executor/` is clean, and `gofmt -l` is clean on touched files.

### perf(headroom): hash every stored prefix length in one pass

- `MemoryStore.Lookup` now asks `prefixHashes` for the request-prefix hashes once instead of calling `PrefixHash` per stored entry.
- The helper walks the messages once, snapshots only the requested prefix lengths, and produces the same SHA-256 values as `PrefixHash(prefix[:n])`.
- A benchmark pins the long-request miss path that previously re-serialized the whole conversation for every stored prefix.

### fix(updater): stop offering foreign-platform release assets

- `matchReleaseAsset` now returns `""` when the release has no asset naming the running GOOS/GOARCH.
- The tray-companion and checksum/manifest exclusions stay, and the OS/arch match loop is unchanged.
- Regression coverage pins that a release carrying only windows/linux server assets returns no installable URL for freebsd/amd64.

### fix(headroom): verify the pid image before stop signals it

- The headroom pid file now records `<pid> <exe>`, and a bare number is parsed as an unverifiable claim instead of a live proxy.
- `GetManagedPid` clears the pid file when the claim does not name a live process running the recorded executable, so stop and restart refuse recycled or foreign PIDs.
- `StartHeadroomProxy` records the spawned child's live executable image; an unreadable image leaves the claim bare and fail-closed.
- Regression coverage pins bare PID claims, foreign executable claims, verified claims, paths with spaces, and atomic replacement of the pid file.

### fix(web): make the Console Log use the full content width

- The main canvas capped every page at `max-w-7xl`, so on a wide monitor the Console Log panel floated in a narrow centered column with large empty space on both sides.
- The Console Log (and its legacy `terminal` route) now opts out of that cap and stretches to the full content width; every other page keeps the centered reading width.
- Verified with `svelte-check` (0 errors) and a full web build served locally.

### fix(zcode): stream SSE without buffering the whole turn, list glm-5.4

- The ZCode envelope check read the entire upstream body before streaming, so an SSE reply was buffered until EOF: first-token latency collapsed into total latency (8.5s TTFT, `total − ttft` of 1–2 ms in every request record). Event-stream responses now skip the pre-read and flow frame by frame; the JSON error envelope (quota, bare ACK, identity gate) keeps the check because it is not SSE.
- `zcode/glm-5.4` added to the static model registry and the dashboard catalog. ZCode has no live model discovery, so a new plan-lane model never appears on its own. Caps already resolve to a 1M window / 131072 max output.
- Verified with `go vet`, the executor and providers test suites, and live `requestDetails` rows showing TTFT of 0.9–2.0s against totals of 3.1–9.0s.

### Added
- Background refresher resolves the latest `@openai/codex` (and `@anthropic-ai/claude-code`) from the npm registry every 6h (retry 10m after a failure) and stamps it into the `codex_cli_rs/x.y.z` User-Agent and `version` header. Versions below the bundled constant or not plain x.y.z are ignored. Upstream parity: none, 9router-go addition (#2263).

### Fixed
- Dashboard "Edit model" dialog: the Model ID is now editable. A rename saves the row under the new key, deletes the old one and prunes it from the disabled list; a duplicate id is refused. e2e `web/e2e/customModelRename.test.ts` covers it (#2262).

### fix(semanticcache): escape invalidation prefixes for LIKE

- Semantic-cache invalidation now treats an operator-supplied key prefix literally instead of as a SQL `LIKE` wildcard pattern.
- Added a real-SQLite regression test proving `ab_` no longer deletes `abc1`.
- Verified with the semanticcache suite.

### perf(chat): parse Anthropic count_tokens bodies once

- `estimateAnthropicTokens` now unmarshals the request once instead of three times.
- Added output-pin tests for system string/array, tool-result history, tools, empty, and invalid bodies.
- Added a count_tokens benchmark over a realistic 13 KB fixture.
- Measured on this host: 197563 ns/op and 977 allocs/op before, 114632 ns/op and 549 allocs/op after.

### fix(chat): subtract node spend from combo pace/smart windows

- Combo windows now report the quota left after the node's recorded token spend, not the raw configured quota.
- A failed usage read fails open to the configured quota, and remaining spend is clamped at zero.
- Added a real-repository regression test for a fully spent node.

### fix(tunnel): preserve valid r-prefixed short IDs

- `ResolveShortID` no longer trims `router`, `redfox`, and `r2d2` into unrelated ids.
- A valid id is returned verbatim; only an invalid `r`-prefixed value has one leading `r` removed and is re-validated.
- Updated the pinned doubled-prefix test to the stated trade-off.

### fix(proxy): hold split fault banners at every recognizable opening

- Added the missing `bannerLeadIns` openings for patterns a split stream can reach as its first fragment.
- Added regression tests for the opening list and a split `Request refused` banner.
- Verified with the proxy suite apart from the host-specific OpenCode project-id case, reproduced on pristine base.

### fix(chat): repair orphaned Anthropic tool_result blocks, not only whole tool messages

- Tool-pairing repair now rewrites whenever any orphaned tool result was dropped, including a `tool_result` block inside a surviving user message.
- Added a regression test that removes the orphan and keeps the sibling text block.
- Verified with the full chat suite.

### perf(translator): return early from FitToolNames on tool-free bodies

- `FitToolNames` now returns immediately when a request carries none of the tool-related markers.
- Added a benchmark over a realistic tool-free 12-message body.
- Measured on this host: 38212 ns/op and 97 allocs/op before, 12515 ns/op and 0 allocs/op after.

### fix(semanticcache): make persistent invalidation case-insensitive

- SQLite invalidation now matches the in-memory cache's case-insensitive model predicate, so an invalidated entry cannot survive on disk and rehydrate later.
- Added a real-SQLite regression test for a case-mismatched invalidate call.
- Verified with the semanticcache suite, vet, gofmt, and diff checks.

### fix(semanticcache): include top_p and stop in the cache key

- The semantic cache key now folds `top_p` and `stop`, so requests that differ only in sampling parameters no longer share a cached body.
- Added a regression test for scalar, zero, string, and stop-list spellings.
- Verified with the semanticcache suite, vet, gofmt, and diff checks.

### fix(providers): keep default tool support when a capability row omits Tools

- Capability merging now keeps `DefaultCapabilities.Tools` for table rows that omit `Tools` instead of collapsing the value to false, matching the upstream spread `{...DEFAULT, ...caps}`.
- Added a regression test for omitted tools on exact-model, free-model, vision-only, and provider-scoped rows.
- Kept fail-closed `require_parameters` coverage honest: the embedding service kind (upstream `SERVICE_KIND_CAPABILITIES.embedding`) and the explicit `gpt-image-1` row declare `Tools:false`, so the gate still has models whose caps deny tools.

### fix(dbmigrate): import omitted JSONL keys as column defaults

- A later JSONL row omitting a key was imported as an explicit NULL.
- It now emits PostgreSQL's `DEFAULT`, matching the contract documented on ReadJSONL.
- Verified with the dbmigrate suite; PostgreSQL end-to-end coverage is integration-gated and flagged, not faked locally.

### fix(db): read /v1/me model access on the request context

- Added `GetAllowedModelsContext` for the model-access read.
- `/v1/me` uses it with `r.Context()`, matching its usage-window read.
- Verified with a cancellation regression test plus the full db and chat suites.

### fix(dbmigrate): reset imported sequences once, not twice

- `importTable` no longer re-runs sequence realignment after `insertChunks` already did it.
- The migrate path now issues one `setval` per imported table instead of two, matching the transaction-scoped call that remains.
- Verified with the non-PG dbmigrate suite; PG behavior is covered by the existing integration sequence test.

### fix(db): run auth and blocked-IP reads on the request context

- API-key lookup and postcard reads accept a request context again, and the auth middleware passes `r.Context()` through.
- The blocked-IP middleware now reads its blacklist with `r.Context()`, so an abandoned connection stops holding that read.
- Verified with a cancellation regression test for each context variant plus the middleware suite.

### fix(db): add PostgreSQL plan and audit history indexes

- PostgreSQL gains the `plans(tenant_id)` index and the audit `tenant/action/time` plus `chain_id/chain_seq` indexes SQLite already had.
- Existing audit timestamp indexes are kept so retention and dashboard reads are unaffected.
- Verified with a plan/audit index-parity regression test and the full database suite.

### fix(db): add PostgreSQL usageHistory ledger indexes

- PostgreSQL now declares the same covering `usageHistory` composites SQLite uses for per-key, per-provider, and analytics reads.
- Superseded bare provider/apiKey/clientKey indexes are dropped before creation, mirroring SQLite.
- Verified with a usageHistory index-parity regression test plus the existing schema and database tests.

### fix(db): bound the audit retention delete into chunks

- The hourly audit sweep used one unbounded DELETE and held the write lock for every expired row.
- It now deletes in bounded `retentionChunkSize` chunks with context checks, matching the usage and request-details retention passes.
- Verified with a multi-chunk regression test that removes every expired row and preserves the deleted count.

### fix(db): match sql.ErrNoRows through wrapping

- All repository no-row comparisons now use one helper that calls `errors.Is`, so a wrapped no-row sentinel still reports "not found".
- Added a regression test for the helper and a request-path combo lookup.
- Verified with the full db suite plus handler, batches, and OAuth suites.

### fix(oauth): wrap decode and decrypt error causes

- OAuth decode, decrypt, and ECDH failures now wrap the underlying error instead of formatting it with `%v`.
- Muse mint failures wrap both the transient marker and the transport error.
- Verified with a regression test that inspects the wrapped `base64.CorruptInputError`.

### fix(batches): use a cancel sentinel and validate input_file_id

- `CancelBatch` now wraps an exported `db.ErrBatchNotFound`, and the handler answers 404 with `errors.Is` instead of comparing error strings.
- Creating a batch validates that `input_file_id` names an existing file and answers 400 for a missing file.
- Verified with a sentinel test and a handler test; the full batches suite is green.

### fix(dashboard): key daily usage chart buckets and family range in UTC

- Daily chart buckets are now anchored on the UTC day, matching the UTC-keyed usageDaily rollup.
- The per-family history range starts at UTC midnight of the first bucket, so the first day's families are no longer dropped.
- Verified with a non-UTC regression test plus the existing usage chart and dashboard suites.

### fix(db): do not count canceled requests as usage errors

- The usage group reader now excludes `canceled` from its error sum, matching the daily rollup writer and the sub-day window reader.
- Requests still counts a client abort, so the request total does not move.
- Verified with a four-status regression test plus the existing fold and query parity tests.

### fix(media): dispatch the combo lane dedicated media providers

- The combo lane now reaches uc-web image/video, veoaifree-web image/video, grok-web image/video, and Codex transcription instead of falling through to the generic forwarder.
- Codex transcription keeps the model guard, so a combo member is not sent to the fixed Codex endpoint with an unsupported model id.
- Verified with a combo regression test that reaches the uc-web lane; the full media suite passes except the host's pre-existing DNS case.

### fix(media): build combo media URLs with the direct lane rules

- The combo generic forwarder appended the gateway route onto a registry `BaseURL` that already ends in `/v1`, producing `/v1/v1/audio/speech`.
- The combo and direct lanes now share one URL builder that also honours a provider's dedicated lane URL unless the connection overrode its base URL.
- Verified with a combo fake-upstream test for the normalized path and a table test for image/TTS/STT lane URLs.

### fix(acp): report a busy MCP tool bridge instead of silently dropping calls

- A `tools/call` that could not be enqueued used to be discarded while the agent was told it had been accepted.
- The bridge now answers a JSON-RPC `-32603` error so the caller retries instead of waiting for a result that never arrives.
- Verified with a full-queue bridge regresion and the existing ACP suite.

### fix(nvidia-tts): stop rotating accounts on non-retryable failures

- `tryNvidiaTTSConn` now reports whether a failure is retryable and whether it already wrote the response.
- The NVIDIA TTS loop now matches the sibling TTS lanes: it stops when the request is pinned, the failure is non-retryable, the caller cancelled, or the connection was already tried.
- Verified with a two-connection fake upstream that answers 400: exactly one upstream call, and the caller sees that upstream error.

### fix(media): stop forwarding gateway credentials to media providers

- The direct and combo media paths cloned client headers and left `Authorization`, `Cookie`, and `Proxy-Authorization` on the upstream request.
- Provider authentication now supplies the only outbound credential, matching the chat lane's header construction.
- Verified with a fake-upstream test for a provider whose auth header is not `Authorization`.

### fix(tokensaver): preserve the freshest tool result during compaction

- The protected-turn cutoff ignored tool results, so the tool output feeding the protected assistant answer could be compacted away while the answer stayed intact.
- The cutoff now covers a contiguous tool-result run when the preceding assistant turn requested those tools.
- Older tool results still compact; plain conversations and the existing multibyte regression are unchanged.
- Verified with a table-free regression test over a two-turn tool-call conversation plus unit coverage for the cutoff rule.

### fix(guardrails): release the masked response's held tail

- `Masking` wrapped the response in a `RestoreWriter` whose `Close` was never called, so bytes held as a partial placeholder disappeared when the handler returned.
- The middleware now closes the writer it owns, releasing the tail after normal completion and after a handler error.
- Verified with a middleware regression test: a response ending in `data: value {{not-a-placeholder` now reaches the client whole.

### Added
- Registered `gpt-6.3-astra` and `gpt-6.3-astra[1m]` for `codex`/`cx`, and bumped `CodexCLIVersion` to `0.180.0` so the ChatGPT Codex backend accepts the new model (`minimal_client_version: 0.177.0`).

### Fixed
- The static model list now reports Codex reasoning levels and context windows under the public `cx/` prefix.

### Removed
- Dropped retired `gpt-daybreak-blue-latest` from the `codex`/`cx` catalog (now rejected with HTTP 400 by the ChatGPT Codex backend).

### fix(guardrails): keep a streamed redaction in one delta

- `remap` treated a frame boundary as a change start and emitted the replacement for both adjacent frames, so the joined stream carried the placeholder twice.
- A replacement now belongs to the first frame that crosses the change start, with the last frame owning an insertion at the stream end.
- Verified with a table-driven test covering boundary-aligned frames, an empty first frame, a zero-length middle span, and insertion after the last frame.

### fix(free-pi): continue a conversation on a fresh session after a 200-body ownership refusal

- **The refusal inside a 200 body now gets the same remedy as the non-200 conversation-lock refusal.** When free-pi answers a continued conversation with HTTP 200 and the notice `This conversation belongs to another free-pi account...` as ordinary `message.content` with zero completion tokens, `ForwardFreePi` discards that body, replays the request once on the same account with a fresh derived `x-session-id`, and relays the real answer. Previously the refusal was converted straight to a 403, so a conversation opened on account 1 could not continue after failover/rotation even though a fresh session on the same account could serve it.
- **Exactly one replay.** If the fresh session is refused the same way, the gateway still surfaces the verbatim notice as a real 403 for the fallback layer; it never loops and never relays the notice as a successful turn. A genuine answer that merely quotes the notice (non-zero completion tokens) is untouched, as before.
- **Headers from a discarded refusal are not forwarded.** Upstream response headers are now applied only after a non-streaming body is known to be a real completion, so a `Retry-After` carried by the discarded refusal does not describe the successful retry.
- **The streamed shape is covered too.** A streaming request receives the same notice folded into SSE deltas (one `delta.content`, a stop chunk with zero usage, then `[DONE]`) and it was previously relayed to the client as a `success` turn. The streaming executor now peeks at whole events before writing anything to the client — bounded by buffered bytes, event count, and early release on generation evidence or on long marker-free content — applies the same marker + zero-usage rule to the accumulated delta text, and on a refusal discards the prefix and replays once on a fresh session. A stream released by the peek replays its buffered prefix byte-identically into the relay, so ordinary answers are unchanged apart from the bounded hold.

Verified: `go test ./internal/proxy/executor/ -run TestFreePi -race`, `go vet` on the touched packages, and `gofmt -l` clean on every touched file.

### Preserve strict OpenAI tool schemas

- Run Gemini schema cleanup only for upstreams whose resolved wire format is Gemini OpenAI-compatible; preserve `additionalProperties: false` for OpenAI Chat Completions and Responses schemas regardless of provider ID.
- Cover wire classification and the fallback request sent upstream with regression tests.
- Verified with `go test ./internal/handlers/chat -run 'Test(ShouldSanitizeOpenAITools|FallbackForwardPreservesStrictAdditionalProperties)$' -count=1`.

### fix(translator): report cached prompt reads to Gemini SDK clients
`ChatChunkToGemini` dropped `usage.prompt_tokens_details.cached_tokens` from the
Chat upstream payload's final chunk, so the Gemini-compatible `usageMetadata`
carried no `cachedContentTokenCount` and a Gemini SDK client could not observe a
cache read the gateway had already been told about. The non-stream
`ChatResponseToGemini` path is intentionally left unchanged — it is not part of
this PR's scope (upstream merged #2020 covers that lane separately).

| Function | Change |
|---|---|
| `ChatChunkToGemini` | read nested `prompt_tokens_details.cached_tokens` on the final chunk that carries `finish_reason` and `usage`, emit `cachedContentTokenCount` |

Presence follows the details object: when `prompt_tokens_details` is present
and non-null, emit `cachedContentTokenCount` from its integer `cached_tokens`
field. Missing, null, or explicit-zero `cached_tokens` therefore emits `0`; an
absent or null details object omits the key. The flat
`usage.cached_tokens` shape is the Responses form and is deliberately not read:
no Go Chat producer emits it. `promptTokenCount`, `candidatesTokenCount` and
`totalTokenCount` are unchanged — the cache read is a subset of the prompt, and
pricing/accounting is untouched. The chunk path reuses the shared
`PromptTokensDetails` type from `internal/translator/types.go`.

Verification:
```
go vet ./internal/translator/...
go test -race -count=1 ./internal/translator/...              # ok
go test -count=1 -run TestChatChunkToGeminiCachedContentTokenPresence ./internal/translator/
# base (gemini_client.go @ upstream/main): FAIL — cachedContentTokenCount absent, want 800 / want 0
# head: PASS — 5 subtests (nested positive, inner missing, explicit zero, null details, absent details)
```
Upstream reference: new-api `main@c53dcf3356` (#8333).
Refs #2007

## [v1.9.19-exp.4] - 2026-12-12

### feat(usage): read quota from upstream response headers

The quota tracker can now learn a provider's quota from the response headers of
the normal chat call instead of a bespoke usage endpoint. A provider opts in by
declaring `QuotaHeaders` on its registry entry (`megaseek` ships the
`x-quota-*` preset), or an operator overrides the names per connection with
`providerSpecificData.quotaHeaders`.

- Capture rides `proxy.ForwardOpenAI`, so it covers success, error and retry
  responses on every OpenAI-compatible lane, including the daily-quota `429`.
- A partial header set never synthesizes a zero: fields merge into the last
  known reading, and a window rollover drops the old counters instead of
  pairing them with the new reset.
- Malformed values are ignored and capture can never fail or delay a request.
- `GET /api/usage/{connectionId}` serves a fresh reading from the cache with
  `"source": "response-headers"` and falls back to the existing fetchers when
  none is available. Connections of providers with a header preset appear in
  the tracker even without a usage fetcher.

### feat(providers): add the OpenCode CLI (ACP) provider

`opencode-acp` serves OpenAI Chat Completions through the official OpenCode CLI
over the Agent Client Protocol, alongside the existing `opencode`,
`opencode-go` and `opencode-zen` HTTP lanes. It is a separate provider with
its own id, alias (`ocacp`), catalogue and credentials — no cross-provider
aliasing and no shared transport.

- The CLI is spawned per turn in an isolated home (`opencodeHome` on the
  connection's `providerSpecificData`), so the gateway's state never mixes
  with the operator's own OpenCode state. `opencodePath` overrides the binary;
  `OPENCODE_PATH` and `PATH` are the fallbacks.
- The gateway's configuration is merged into the operator's own
  `opencode.json`, never over it: their providers, default model, agents and
  MCP servers survive a turn.
- The agent runs confined except for the tools the request declared, which
  are published to it over a loopback MCP server. A coding agent with shell
  and filesystem access cannot reach the host behind the gateway. The
  confinement is agent-scoped (`agents.9router-gateway`, selected via
  `default_agent` in the turn home) with every host-reaching tool denied by
  name: a blanket `*` deny also blocks the reads opencode 2.5.1 performs
  while resolving the signed-in connection, and the turn then falls back to
  the shared anonymous key whose free-tier bucket exhausts first. So the
  free tier works with no API key configured, exactly like running the CLI
  directly; an exhausted per-egress bucket is classified and walked to the
  connection's next proxy-pool egress instead. The operator's own MCP
  servers likewise do not travel into a turn copy (they stay in the
  operator's file): the confined agent's deny-by-name list cannot cover
  MCP tool actions, and live testing showed the model running a shell
  command through an operator MCP process tool despite the deny. Only the
  gateway's own tool bridge is published into a turn.
- The model catalogue is the CLI's own: it publishes the models the signed-in
  account may run in `session/new`, and a model outside it fails loudly
  instead of being silently served as the session's default.
- The ACP transport (the JSON-RPC client, the session/update parsing, the
  prompt folding and the loopback MCP server) is now shared with the
  `agy-acp` provider in `internal/acp`, so there is one implementation of the
  protocol rather than two.
- Context windows come from models.dev's per-gateway `opencode` entry and the
  zen feed, which agree; they are pinned per model so the free tier's smaller
  windows are published rather than the pattern table's guess.

### perf(combo): read the settings row once per request on the combo path

- One combo request now pays a single `settings` row read instead of nine: combo budget, routing, timeout, fallback, weights, smart router, capacity adapter and combo lookups (`GetComboByNameForRequest`/`GetComboByIdForRequest`) all share the per-request settings holder.
- Regression: `TestRequestReadsComboSettingsRowOncePerRequest` fails on base (9 reads), passes after (1 read).

### 🐛 A truncated Responses turn now reaches Chat clients with its real finish reason

- The Responses→Chat converter (`ProcessCodexEvent`) only understood `response.completed`, so a `response.incomplete` terminal was dropped and `writeSSEFinish` closed the turn with a fabricated `finish_reason: "stop"`. A client read an answer cut at the output limit as whole and stopped mid-task.
- `response.incomplete` (and the `response.done` alias) are now terminal: `max_output_tokens` maps to `finish_reason: "length"`, `content_filter` to `"content_filter"`, and a cut tool call keeps `"tool_calls"` so the client still runs the arguments that arrived.
- An incomplete terminal with no reason (or one with no Chat spelling) is reported as `"length"`, never `"stop"`: a truncated turn can no longer be mistaken for a complete one, across consecutive turns of an agent session.
- This closes the Responses→Chat direction of the same truncation contract the Chat→Responses translator already honours (`response.incomplete` for `length`/`content_filter`/truncated tool arguments, #747).

### fix(opencode): re-capture the free-tier harness from CLI v2.3.2

The free-lane prompt was a v2.1.4 capture, and it had drifted from what the
shipped CLI sends. Measured against the installed `opencode.exe` (v2.3.2,
`sha256 5d52d86e…b2a3a3`): the harness preamble is 9,157 characters and
declares 13 built-in tools, not the 8,247 characters and 12 tools captured on
v2.1.4.

The capture is now the CLI's own request, recorded against a local mock endpoint
rather than transcribed, and committed as a fixture
(`internal/translator/testdata/opencode-v232/capture.json`). What changed:

- **`read`, `shell`, `subagent`, `execute`** definitions drifted; the gate
  validates tool declarations byte-exact. `read` no longer says "Images and PDFs
  are presented directly to the model", and `shell` gained the timeout/background
  and `OPENCODE_SESSION_ID` sentences.
- **`experimental_image_generate`** is a new built-in and is now declared.
- **The date and the model block are rendered per request.** The old prompt
  carried `Today's date: Sun Oct 25 2026` and `# Your Model: GLM-5.3-Flash Free`
  for every free-tier id, on every lane, forever. A real CLI sends its own local
  date (the capture says `Sun Nov 29 2026` while UTC was still 2026-11-28), so
  the renderer uses the gateway host's local date and the requested model.
- **The harness bullets are no longer stripped.** `stripOpencodeCodeMode` deleted
  four bullets that are part of every genuine CLI prompt while leaving a fifth
  shell bullet behind, so the prefix diverged from a real request at the third
  bullet. Only the Code Mode section and the trailing worktree sentence are
  removed now; the prefix stays byte-exact up to `# Code Mode`.
- The `# Your Model (this session)` correction note is gone with the frozen block
  it corrected.

Verification: `TestOpenCodeHarnessMatchesCLICapture` renders the template with the
capture's own values and asserts byte equality with the recorded system prompt;
`TestOpenCodeGenuineToolsMatchCLICapture` compares all 13 definitions and
parameters, allowing only the documented Linux-persona swap in `shell`.
`TestOpenCodeHarnessRendersCurrentDateAndModel` and
`TestStripOpencodeCodeModeKeepsHarnessBullets` pin the two regressions.

Live, through the real gateway with `omp` as the client: two-turn tool calling on
the shaped lane (`read` emitted by the model, executed by the client, result sent
back and answered) and the dashboard's connection test both completed. The
upstream gate still answers `429 FreeUsageLimitError` for every free model on this
egress with a `Retry-After` that counts down to midnight UTC — that is the daily
free budget, not the prompt, and it is why the prompt change cannot be confirmed
against the gate until the window resets.

### feat(zcode): claim campaign plans from the quota tracker

ZCode hands out campaign grants (e.g. "Weekend Build", 100M GLM-5.4 tokens)
through a banner in its own app. The gateway already reads this account's
quota, but there was no way to see or claim those plans from the dashboard.

- The ZCode usage read now also queries the claim preview
  (`/api/v1/zcode-plan/billing/preview`) and attaches the claimable plans to
  the connection's usage response. A preview failure never hides the quota
  rows.
- Two new connection routes, `GET`/`POST /api/usage/{connectionId}/zcode-claim`,
  list the claimable plans and post one claim
  (`/api/v1/zcode-plan/billing/claim`). Claims are serialized per connection
  so a double submit cannot spend the same grant twice, and the upstream
  failure codes (1001-1005: not found, unavailable, already claimed,
  ineligible, daily quota exhausted) are surfaced with the server's own
  message.
- The quota tracker rows get a ZCode claim button that opens a chooser with a
  confirmation step; a successful claim refreshes the connection's quota.

Known limit: when the account's request verification is enabled, upstream
requires an Aliyun captcha header that only the ZCode app can mint, so the
claim is answered with the server's refusal message instead.

## [v1.9.19-exp.3] - 2026-12-11

### fix(combo): a custom provider seat is no longer demoted behind registry providers by the capability reorder

- **Symptom:** in a combo with strategy `fallback` whose first seat is a custom provider node (`bn/<model>`), every image/tool request was served by a later registry provider seat and the custom upstream was never dialed — even though the same custom model answers fine when requested directly.
- **Root cause:** after the strategy ordered the chain, `ReorderByCapabilities` re-tiered every seat by declared capability. The registry tables hold no row for a custom node, so a missing flag (vision, tools) read as a declared incapability (tier 2) and sank the custom seat behind any registry member that declares the capability. The lookup also used the node's display prefix, so capabilities an operator declared for that model (stored under the node id) were invisible to the tiering, the capacity-pool gate, the legacy-media strip, and the `provider.require_parameters` filter.
- **Fix:** capability resolution for combo seats now resolves the entry's provider to the id it dispatches through (node id for a custom prefix, canonical id for a registry alias) via the existing `entryProviderID` helper, so declared custom-node capabilities count everywhere. A seat that dispatches through a custom provider node is never demoted for a capability flag the tables do not declare — absence of a registry row is not evidence the upstream cannot serve it, and only the custom upstream's own error may advance the chain. Registry seats keep the full tiering (a known text-only built-in still sinks behind a known-capable one), so the pinned vision-float behaviour for built-in combos is unchanged. No model is dropped; fallback advancement on a real upstream failure is untouched.
- **Verified:** new unit tests (`TestReorderByCapabilities_CustomSeatKeepsItsPosition`, `TestModelSatisfiesHardMapped_CustomCapsUnderNodeID`) and integration tests (`TestComboFallbackCustomSeatFirstServesImageRequest`, `TestComboFallbackCustomSeatFailureAdvancesToRegistrySeat`) driving the real router with a custom node seat first and a registry vision seat second. On the base code the integration test fails with the custom upstream receiving 0 requests (`[combo] auto-switch caps=tools,vision model=openai/gpt-4o`); after the fix the custom seat serves and a failing custom seat still advances to the registry seat. Full `internal/handlers/chat` suite and the combo/vision integration subset pass (the legacy-media node-map load is lazy, so a text-only request still scans `providerNodes` exactly once — `TestRequestReadsResolvesModelOncePerRequest`).

### fix(chat): record readable error message on 499 client cancellations

When a client disconnected mid-stream (`context.Canceled` or
`http2: response body closed`), `extractErrorText([]byte(err.Error()))` returned
`""` because Go's error string is not JSON, so `LogFailure` fell back to
`"request failed"` in `requestDetails.response.error`.

`LogFailure` now sets `"client canceled request"` when `message == ""` and
`isClientCanceled(ctx, err)` is true, while keeping `requestDetails.status = "error"`
unchanged so diagnostic queries and existing tests keep matching.

| File | What changed |
|---|---|
| `internal/handlers/chat/usage_detail.go` | Set `"client canceled request"` fallback when `isClientCanceled(ctx, err)` is true |
| `internal/handlers/chat/logfailure_abort_test.go` | Added `TestLogFailureClientCancelUsesReadableMessage` |

Verification:

```
go vet ./internal/handlers/chat
go test -count=1 ./internal/handlers/chat -run "TestLogFailure" -v
```

### fix(dashboard): preserve Antigravity weekly quota when 5h window is exhausted

`fetchAntigravityDashboardUsage` called `antigravityReconcileFamily` unconditionally
for every `*_weekly` key whenever all models in that family reported
`remainingFraction: 0`. That reconcile was intended only for tiers without a
separate 5h session bucket (Free Starter reporting `remainingFraction: 1` on
weekly when the whole family is exhausted), so on Pro/Ultra accounts that have
both `5h` and `weekly` buckets, exhausting the 5h window forced the weekly row
to `0%` even while weekly quota remained.

`quotas[key] = wq` now lands first, and `antigravityReconcileFamily` runs only
for families that have no corresponding `*_session` bucket in `weekly`.

| File | What changed |
|---|---|
| `internal/handlers/dashboard/usage_antigravity.go` | Guard `antigravityReconcileFamily` on `!hasBucket("*_session")` per family |
| `internal/handlers/dashboard/usage_antigravity_test.go` | Added `TestFetchAntigravityDashboardUsage_Exhausted5hPreservesWeekly` and `TestFetchAntigravityDashboardUsage_WeeklyOnlyStillReconcilesExhaustedFamily` |

Verification:

```
go vet ./internal/handlers/dashboard
go test -count=1 ./internal/handlers/dashboard -run "TestFetchAntigravityDashboard" -v
```

### fix(minimax): retry transient 500s on the daily check-in and say what MiniMax answered

- The international site's minimax-cloud signin endpoints (`signin/status`, `signin/claim`) answer HTTP 500 intermittently: on 2026-12-11 most international accounts hit it while the same request succeeded moments later (magpie-community/plugins#2326, merged `d77ea1b7`; reproduced live against a real `minimax-code-global` login — the status read needed 10 attempts and the claim 3). The check-in made one attempt per call, so a flaky 500 surfaced in the quota tracker as a bare `failed: check-in: HTTP 500` with the reply body dropped.
- `retryMiniMaxCheckinCall` re-asks the status read and the claim while they answer 5xx (bounded at 10 attempts, 500ms doubling to a 3s cap). A 401 is never retried there — it still falls through to the single sign-in renewal. Re-asking the claim after an ambiguous 500 is safe: an already-claimed day answers `claim_result 2`. The identity lookup is deliberately not retried (different endpoint, observed reliable while signin 500'd, and the 401-renewal path needs its refusal at once).
- `miniMaxCodeHTTPError` carries a bounded, token-masked excerpt of the reply (magpie #2326's `saidIn`: JSON error/message fields, else stripped text, ~200 runes) instead of the dropped-body `HTTP %d`, and both check-in calls name themselves (`check-in status:` / `check-in claim:`) in every error, panel errors included. Both MiniMax Code sites keep their own hosts and credentials; nothing is shared between them.
- Regression tests written first and red on the base commit with the exact single-attempt `check-in: HTTP 500`: `TestCheckMiniMaxCode_RetriesTransient500` (status 500×2 then panel, claim 500×1 then claimed) and `TestCheckMiniMaxCode_Persistent500SaysReply` (bounded retries; message `check-in status: HTTP 500: Something went wrong. Please try again later.; code 1406011050`), plus table-driven excerpt tests. The dropped-body message is the contract that changed, per magpie plugins#2326.
- Verified: `go test ./internal/handlers/dashboard/ ./internal/minimaxcheckin/` (1675 passed), vet/gofmt clean on touched files, `make build` green; full suite 11085 passed with 2 failures proven pre-existing on the base commit in this environment (SPA-assets 404 from a stub `web/dist` in the fresh worktree — green with a full dist; a doctor port test that also fails on base while a real gateway holds the port). Live: a replay of the same signed calls claimed day 5 (+400) after retries and the 2026-12-11 `credit_type:2` batch shows in `credit/details`; the patched button itself was not re-clicked live because today was already claimed.

### chore(agents): a compile-free portability pre-flight for dependency changes

Changing a dependency no longer requires a cross-compile locally. The
portability gate now has two levels, and the cheap one is the local step.

**`make dep-check` — the local step.** It resolves every package of the module
against every `CROSS_TARGETS` pair with `CGO_ENABLED=0`, using `go list`, so
nothing is compiled. A package with no files for that target fails the check
with "build constraints exclude all Go files". That covers both breakages a
dependency can introduce:

- a package that ships files for only some platforms (`x_linux.go` only);
- a package that needs cgo and has no `!cgo` stub — with cgo off, a cgo-only
  package has no files for the target at all.

A cgo package that *does* have a `!cgo` stub is portable by design and is
correctly not reported. The package list is built with `CGO_ENABLED=1` on
purpose: with cgo disabled, `go list` itself drops a cgo-only package from the
list, and the check would never look at it.

**Measured on the reference dev box (4 vCPU, 11 GB RAM, go1.27.5), cold build
cache:** `make dep-check` took **8.9s**; `make cross-check` took **20m34s**
(1234s). The difference is that `cross-check` recompiles the 692-package
dependency closure once per target, because Go's build cache is keyed per
target.

**What `dep-check` cannot see:** a type error, or an API that no longer
matches. Those need a real compile, so `make cross-check` stays where it is —
CI's `cross` job, on every PR. The two levels together give the same
guarantee as the old single local loop; only the location of the minutes
changed.

Verified by injecting each failure shape into the tree: a linux-only package
and a cgo-only package are both caught by `make dep-check` (exit 1), and a
cgo package with a `!cgo` stub correctly passes.

AGENTS.md §4.F now names the two levels, §4.I's dependency exception points
at `dep-check`, §7's verify block and §9.E's dependency checklist use it, and
the `docs/` playbooks were updated to match.

### chore(agents): cross-platform compilation moves to CI

Local development compiled for the host OS only from now on; the
cross-platform compile is CI's job, and CI already does it on every PR.

The cost that decided it, measured on the reference dev box (4 vCPU, 11 GB
RAM, go1.27.4, `CGO_ENABLED=0`, `GOAMD64=v1`):

- `make cross` — 8 binaries over 6 targets — took **18m06s** from a cold
  build cache and 42s warm.
- One target (`GOOS=windows GOARCH=amd64 go build ./cmd/9router-go/`) took
  98s cold, 0.5s warm. `go build ./...` for one foreign target: 186s cold.
- The cause is the dependency closure, not the binary: `cmd/9router-go` pulls
  **692 packages** and Go's build cache is keyed per target, so every distinct
  `GOOS/GOARCH` recompiles all of them. PGO makes it worse — a cold build
  took 233s with `default.pgo` and 89s with `-pgo=off`, and the
  PGO-instrumented artifacts are not reusable by a non-PGO build.
- Unbounded `make -j` was the worst of the three: seven `go build`
  invocations, each spawning up to four compiler processes, thrashed 4 cores
  and 11 GB and took 18m06s, while `-j4` took 14m20s.

**What changed:**

- **AGENTS.md §4.I (new)** states the policy: `make build` + `go test ./...` +
  `make vet-svelte` locally; cross-platform compilation is CI's job. §4.F's
  portability condition now compiles the **whole module**
  (`go build -o /dev/null ./...`) rather than only `./cmd/9router-go/`,
  because the guarantee is per package — `cmd/9router-tray`, `internal/tray`,
  `internal/dbtest` and `tools/sitegen` are not reachable from the release
  binary, so the old loop never compiled them for a foreign target.
- **`make cross-check`** is the copy-runnable form of that loop, and the
  `cross` CI job now runs it on every PR, right after `make cross`.
- **`make cross` is bounded to `-j4`** (`CROSS_JOBS`, overridable), which is
  21% faster than the unbounded form on a 4-core box.

Nothing was lost by moving the work: the `cross` job runs the same
`make cross` the release runs, asserts each artifact's architecture with
`file`, verifies `SHA256SUMS.txt`, and now additionally compiles every package
for every target. That is a strictly larger gate than the old local loop —
only the location of the minutes changed.

### fix(deps): patch the Go 1.27.5, x/net and etree advisories govulncheck reports

CI's `govulncheck` step failed on every pull request after the December 2026 advisories were published — `main` fails the same scan on the same code, so the gate was red for the whole repository, not for one change. The scan reports 7 reachable vulnerabilities:

- `GO-2026-7052` / `GO-2026-7051` (golang.org/x/net, `net/http` and `net/http/internal/http2`): excessive CPU usage when forwarding many trailers, and the matching `net/http` advisory. Fixed in `golang.org/x/net` v0.64.0 and Go 1.27.5.
- `GO-2026-7049`, `GO-2026-7037` (`net/http`), `GO-2026-7039` (`mime/multipart`), `GO-2026-7038` (`encoding/json/v2`): fixed in Go 1.27.5.
- `GO-2026-6817` (github.com/beevik/etree): fixed in v1.7.1.

The Go toolchain moves from 1.27.4 to 1.27.5 (`go.mod` toolchain directive plus every `go-version` pin in `.github/workflows/`), `golang.org/x/net` moves to v0.64.0 (pulling `golang.org/x/crypto` to v0.60.0), and `github.com/beevik/etree` to v1.7.1. `go mod tidy` leaves `go.mod` unchanged afterwards and the patched modules stay direct requirements.

Verified: `govulncheck@v1.9.0 ./...` reports "No vulnerabilities found" on the patched tree (the same scan on `origin/main` reports 7 reachable vulnerabilities); `go build ./...` and the translator, providers, proxy, executor, chat and sso test packages pass; the opencode integration suite passes; every `CROSS_TARGETS` pair still builds with `CGO_ENABLED=0`.

### handlers

- A custom catalog gateway now publishes its declared token limits in /v1/models and /v1/models/info (upstream decolua/9router#a0cf3dd6). The catalog is keyed by the gateway's public prefix, while the capability chain is addressed with the provider node's storage id, which has no catalog entry of its own — so the substring table's floor was published instead. The new fill runs before the floor can claim the gap, on both endpoints, and only ever fills a zero.

### media

- HuggingFace router image models are served by fal-ai behind the Inference Providers router (upstream decolua/9router#3155c4da): the Hub model id resolves to its provider-resolved router path, the request carries fal's own JSON (`prompt`, `sync_mode`, `image_size`, `num_images`, and the source image as `image_url` / `image_urls`), and the reply's `images[].url` is answered as `b64_json` in the OpenAI images shape (a provider URL the gateway downloads itself, a data URI decoded). A self-hosted endpoint (the connection's own base URL) keeps the legacy `{ inputs }` payload and raw-bytes reply. The generic funnel previously POSTed the OpenAI body to the bare router URL with no model segment and relayed fal's JSON verbatim, so every mapped model failed with 422 "body.prompt: Field required".

### media

- Fish Audio TTS now works through its own lane (upstream decolua/9router#ca0a1345): the model id rides the HTTP `model` header, an explicit voice arrives as `reference_id` (the model's `/voice` segment first, then the body voice), and synthesis POSTs the configured base URL itself instead of the generic funnel's `/v1/audio/speech` appended to it. The four ttsConfig models (`s2.1-pro-free`, `s2.1-pro`, `s2-pro`, `s1`) are registered with kind `tts` so they stay off the LLM list.

### media

- A successful TTS/media request now clears the stale unavailable state a connection carries (upstream decolua/9router#688441c9): the per-model lock, the account-scoped cooldown (`rateLimitedUntil`, `lastError`, `status=error`) and the ban-failure streak, mirroring the chat lane's success bookkeeping through the shared `clearMediaAccountStateOnSuccess`. Probe traffic is excluded — one click of Test must not erase the backoff the operator relies on, while `UpdateConnectionLastUsed` still runs.

### media

- Codex image answers now return the usage the upstream reported (upstream decolua/9router#c430752d): the JSON body carries an `usage` member mirroring the upstream object (member names and `*_tokens_details` included), and the response carries `X-Usage-Prompt-Tokens` / `X-Usage-Completion-Tokens` / `X-Usage-Total-Tokens` with `Access-Control-Expose-Headers`. Both call sites — the Responses stream path and the native Images edits path — are covered. A turn the upstream never billed keeps the previous response shape byte-for-byte: no `usage` member and no usage headers.

### providers

- opencode-go now serves the Jev System One lane (upstream decolua/9router#78b84935): `jev-1.14` is registered with kind `systemone` (so it lands on the System One list and off the LLM list in /v1/models), and the provider carries `SystemoneURL` — the chat base URL swap would hit `/inference/go/openai/v1/systemone`, a path upstream does not serve.

### fix(commandcode-goat): stop sending reasoning_effort "none" to the Provider API chat lane

A client that turns thinking off (Claude `thinking: {type: "disabled"}`, or OpenAI `reasoning_effort: "none"`) reached `/provider/v1/chat/completions` with `reasoning_effort: "none"`, and the lane answered `400 Invalid option: expected one of "off"|"low"|"medium"|"high"|"xhigh"|"max"`. On a combo the request failed over; called directly it hard-failed.

Respelling it `"off"` is not enough: a model that cannot turn thinking off refuses that too (`Model "meta/muse-ember-1.1:free" does not support reasoning_effort "off"`), and the live `/provider/v1/models` catalog does not say which models can. `sanitizeCommandcodeGoatChatBody` now drops a `"none"` effort, so the model runs at its default. Every other level passes unchanged, and a body without the field keeps its exact bytes.

### proxy

- Kiro token refresh fails soft on network and parse errors (upstream decolua/9router#df51ed77): a dropped packet or a 200 whose body does not parse no longer surfaces as a hard refresh failure. The current access token rides on and the next request refreshes again. HTTP verdicts on the grant (401/403, a 400 carrying invalid_grant) stay hard errors, so the park/re-auth path is unchanged.

### fix(opencode): recapture the CLI v2.5.1 free-tier fingerprint and derive the project id

`oc/muse-ember-1.1-free` answered 429 `FreeUsageLimitError` through this gateway while the same model from the shipped OpenCode CLI (v2.5.1) worked from the same machine, exit and key (no `OPENCODE_API_KEY`, no stored credential). REA extraction of the installed CLI binary plus live gate probes isolated three drifts, each measured to fail on its own:

- **Stale harness capture.** The free-lane template and built-in tool definitions were captured from CLI v2.3.2. Rebuilt from the v2.5.1 binary (sha256 68a16c6e…, prompt recorded through its `http.request` hook in a clean-HOME empty project): `<system-update>` bullets, new Behavior/Tool Use sections, 12 built-in tools (`experimental_image_generate` dropped, descriptions refreshed). The v2.3.2 bytes still answer 429 with the new prompt, and vice versa.
- **Wrong carrier on the Responses lane.** The harness now travels as a developer message in `input[]` (the CLI's shape) instead of `instructions`; the same bytes under `instructions` or role `system` answer 429. `include: ["reasoning.encrypted_content"]` is sent like the CLI's stateless Responses options.
- **`x-opencode-project: global`.** The gate accounts free quota per project; `global` is only the id a CLI session gets with no directory, so every gateway drawing from it shares one exhausted bucket. The gateway now derives its project id the way `Project.resolve` does — sha1 of `git-remote:<host>/<path>` inside a checkout, else sha1 of `directory:<data dir>` — via `proxy.OpenCodeProjectID`.
- **Egress family and wire serialization.** The gate also buckets by egress IP, and the stacks split families on a dual-stack machine: measured live, Bun fetch egresses IPv4 while Go's RFC 6724 dialer prefers IPv6, so the identical body+session answered 200 over IPv4 and 429 over IPv6. The stealth dialer now refuses tcp6. The same measurement pass aligned the wire with Bun fetch — known headers Title-Case, `x-opencode-*` lower-case, user headers in fetch's sorted order, runtime headers (`Connection`/`Host`/`Accept-Encoding`/`Content-Length`) in Bun's order on the reference HTTP/1.1 layout, and the reference ClientHello signature list completed to Bun's 11 schemes (Ed25519 and ECDSA-P521-SHA512 were missing). Gzip, `prompt_cache_key`, `max_output_tokens` and trace headers were each replayed over Bun and are not gate-checked.

Also registers `muse-ember-1.1-free` (and paid `muse-ember-1.0` on zen) in the static catalogs with the feed's 1M/270k window, Responses-only formats on the oc/ocz/ocg lanes, the free-model catalogue and the dashboard model lists, so routing no longer depends on the live feed having loaded. (The catalogue rows themselves landed on `main` first, in 7d6b5440; this PR carries the free-tier mapping and the sweeper entries on top.)

Verified: `TestOpenCodeHarnessMatchesCLICapture` byte-identical against the v2.5.1 capture; new flat-lane developer-placement, project-derivation, catalog-window and routing tests (the placement and muse-ember format/windows fail on the base); `go test ./internal/translator/ ./internal/providers/ ./internal/proxy/... ./internal/handlers/chat/` and the opencode integration suite pass. Tool-count assertions moved 13 → 12 to the recapture (the contract the old assertions pinned was the v2.3.2 capture), and the reference-layout signature count moved 9 → 11 to the measured Bun hello. Live proof after the transport fix: the fixed gateway binary answered 200 for `muse-ember-1.1-free` through `/v1/chat/completions`, and exact gateway-body replays over Bun answered 200 across the gzip/`max_output_tokens`/`prompt_cache_key`/trace-header variants. Residual, measured the same night: a brand-new session+prompt pair still answers 429 until the gate's daily uncached-token window resets (retry-after ≈ 07:25 WIB) — in that window fresh CLI sessions are refused too while cache-warm established sessions pass, so the first free-lane request after a reset is the one that warms the gateway's stable session.

### translator

- Codex dispatch no longer sends `uniqueItems` in tool schemas (upstream decolua/9router#9e44d6cc). The Responses-shaped `tools[].parameters` never passed through the chat-shaped normalizers, so the keyword reached the upstream and 400'd the request; the strip runs in the shared `NormalizeToolSchemasForProvider`, which the fallback pipe and the chat forward both call. Neighbouring keywords (`default`, `enum`, `required`, `items`, `description`) are untouched, and a schema without the keyword leaves the body byte-identical so the prompt cache key holds. The chat shape (`tools[].function.parameters`) is deliberately out of scope.

### fix(opencode): route Muse Ember and Muse Wonder on the Responses lane

- `oc/muse-ember-1.1-free` completed exactly one agent turn and never continued: the first tool call came back, the tool result never did. The model's OpenCode roster entry lists Responses as its only API (`api={responses}`, `recommended_api=responses`, probed live 2026-12-10), but no static table knew the family, so a cold gateway sent it to the chat adapter — which mints a `function_call_output` with no valid `output` for a tool result and answers 400 `validation_error` (`input/N/output`) on the second turn. The feed-declared lane that would have saved it only populates after a live-catalog fetch for an `opencode` connection, which a keyless free-lane install may never trigger.
- Declare `muse-ember-*` and `muse-wonder-*` Responses-only in the static fallbacks (`isOpencodeResponsesModel`, the OpenCode family formats, the zen/go format tables), mirroring the subq-savant fix (#2075): a Chat client's tool history now becomes `function_call` + `function_call_output` items with string output on `/responses`.
- Capability gate (§3.E): the ids resolved to the 128000/4096 floor and `Reasoning=false`. Pin the feeds' own windows (Ember 1048576/270000, Wonder 1048576/131072) with reasoning/tools/vision caps and family patterns, register the ids on the `oc`/`ocz`/`ocg` lanes, badge `muse-ember-1.1-free` as a keyless free model, and price the paid siblings from the feed (Ember 0.1/0.5, Wonder 4/20 per 1M).
- Regression tests: `TestForwardOpencode_MuseEmberToolHistoryUsesResponses`, `TestForwardOpencodeGoFree_MuseEmberUsesResponses`, `TestGetModelFormats_MuseEmberWonderAreResponsesOnly`, `TestMuseEmberWonderPaidWindows` — all fail on the base commit (chat lane picked, floor caps) and pass with the fix. Not an upstream parity port: upstream `decolua/9router` has no Muse Ember entry yet; the live OpenCode roster is the source.

### providers

- Generic error rules now cover quota wording the table missed (upstream decolua/9router#89cc5698): `tokens per minute` / `requests per minute` earn a backoff and rotation instead of failing through with no verdict, and `exceeded your current quota` earns the quota cooldown instead of the transient default.
- `rate_limit_exceeded` is deliberately left provider-scoped: it is free-pi's own spelling and the vendor-code scope invariant keeps it in `ProviderErrorRules`.

### refactor(proxy): split the zero-content probe out of empty_success.go

`internal/proxy/empty_success.go` was 588 LOC and held two concerns: classifying an unusable 200 body (HTML error page, `{"error": …}` envelope, empty event stream) and the zero-content probe that turns a 2xx JSON body with no usable content into `ZeroContentError`.

| File | LOC | Domain |
|---|---:|---|
| `empty_success.go` | 308 | upstream-failure classification: status/message extraction, body kind |
| `empty_success_zerocontent.go` | 279 | one-shot zero-content detection (`ZeroContentError`), context arming, probe helpers |

The probe block moved verbatim (byte-identical to the original lines) within the same `proxy` package, so no caller changed and the proxy tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/proxy/
go vet ./internal/proxy/
go test ./internal/proxy/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/proxy/   # 0 issues
go test ./... -count=1               # full suite
```

Refs #1516

### proxy

- The Kiro live catalog refresh now sends the `TokenType` header for API-key and external-IdP credentials (upstream decolua/9router#ba2bbd68): those connections previously read as Builder ID sessions, drew `400 Invalid profileArn`, and silently fell back to the static catalog. The token-type rule moved to `providers.KiroTokenType`, shared with the request path so the two cannot drift.
- The catalog refresh also drops a stored `profileArn` for account-bound credentials (API key, IdP, external IdP) — it belongs to another account. OAuth/social connections keep sending it.

### proxy

- Mistral Vibe requests now carry `metadata.call_source="vibe_code"` so Vibe-scoped keys draw their own allowance instead of the generic api_budget (upstream decolua/9router#e1dbbd82). Only a missing or empty label is filled; an explicit client value and a non-object `metadata` member are preserved untouched. Applied ahead of the Responses early return so both wire shapes carry it.

### proxy

- OpenDesign chat lane now lifts vendor reasoning aliases (`reasoning` / `reasoning_details[]`) into `reasoning_content` for OpenAI-shaped clients (upstream decolua/9router#9fe7ccb0). The lane writes the upstream body itself, so the generic passthrough's lift never ran; the lift is applied at the lane's SSE writer, chat lane only.
- Fixed a latent bug in the shared SSE payload patch reader: when the final read carried its bytes together with io.EOF, the tail was patched as one blob, so every payload in a multi-line tail passed through unpatched.

### translator

- Gemini 4 Hydrogen long-decode output cap raised from 256,000 to 1,048,576 (upstream decolua/9router#109e4816, GEMINI_LONG_DECODE_MAX_OUTPUT). Requests between 256k and 1M are no longer truncated before dispatch; the cap still clamps above 1,048,576, and non-Hydrogen models keep the 65,536 Antigravity ceiling.

### capabilities

- glm-5.4 now declares image, video and document input on every lane that serves
  it (upstream decolua/9router#1c6051a9 parity). The zcode exact entry gains the
  flags and a new `*glm-5.4*` pattern row carries them (with the 1M window) to
  lanes without an exact entry, which previously fell to the 200k `*glm-5*`
  floor and had their modalities stripped.

### refactor(providers): split the capability detail surface out of capabilities.go

`internal/providers/capabilities.go` was 593 LOC and held two surfaces: the plain `GetCapabilitiesForModel` resolution, and the richer detail surface (`CapabilitiesDetail`, combo aggregation, and the dashboard-facing detail lookup with its custom-model overlay).

| File | LOC | Domain |
|---|---:|---|
| `capabilities.go` | 347 | `Capabilities` shape, static resolution, merge |
| `caps_detail.go` | 246 | detail/combo types, aggregation, detail lookup, custom overlay |

The detail block moved verbatim (byte-identical to the original lines) within the same `providers` package, so no caller changed and the provider tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/providers/
go vet ./internal/providers/
go test ./internal/providers/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/providers/   # 0 issues
go test ./... -count=1                   # full suite
```

Refs #1516

### feat(pricing): sync list prices from models.dev daily catalog

- Extend the daily models.dev catalog sync to parse and persist per-provider
  list prices (schema v3 `prices`), keyed `<provider>:<model>` like limits.
- Add `providers.GetCatalogPricing` with provider-alias and model-spelling
  resolution, distinguishing absent price from explicit zero.
- Wire synced price into `pricing.GetPricingForModel` between the explicit
  provider override and the static tables; keep last-known-good data on
  malformed/network failure.
- Add offline tests for sync without limits, explicit zero, missing entry,
  failed-refresh retention, precedence, and fallback.

### feat(web): let the operator order the provider sections on Quota Tracker

The Quota Tracker drew every provider in whatever order the connection list
arrived in, so the provider an operator watches all day could sit below six
others they never open. Each section header now carries a drag handle and a
pair of arrow buttons, and the arrangement survives a reload.

| File | What changed |
|---|---|
| `web/src/components/quota/connections.ts` | `orderProviderGroups()` applies a saved order, drops ids this build no longer renders, and appends providers the order does not name |
| `web/src/components/quota/types.ts` | `PROVIDER_ORDER_STORAGE_KEY` beside the other per-browser quota keys |
| `web/src/components/quota/connections.test.ts` | 5 cases: arrange, empty order, removed provider, new provider, inner order preserved |
| `web/src/components/QuotaTrackerView.svelte` | order state, drag handlers, arrow buttons |

The order is a per-browser reading preference, not gateway policy, so it lives
in `localStorage` beside `quotaAutoRefresh` rather than in `settings` — a second
machine keeps its own arrangement and nothing has to be validated server-side.

Two properties the render depends on, both covered by the tests above:

- **A saved id that no longer exists is ignored**, not rendered as an empty
  section. A provider removed from the catalog leaves a stale entry behind.
- **A provider missing from the saved order lands after the arranged ones.** A
  provider added after the operator arranged the list must not be frozen out of
  view or jump to the top.

The header is now the drag target and a separate button is the collapse toggle;
the old single button could not be both. Arrow buttons carry
`aria-label="Move <provider> up|down"`, disable at the ends, and are the keyboard
path, since a drag is mouse-only. They reveal on hover or `:focus-within`.

Verification:
```
cd web && bun run ratchet:svelte   # 0 unresolved identifiers, 0 errors
cd web && bun test src/components/quota   # 45 pass
cd web && bunx oxlint --deny-warnings     # clean
cd web && bun run build                   # ok, 1943 KB → 402 KB brotli
```

Checked in a real browser against a running gateway: a move-down click stores
`["codex","antigravity",…]` and the sections swap; a drag of the last section
onto the first stores `["ollama","codex",…]`; a reload keeps both; a saved
order naming a deleted provider renders the rest and skips the dead id; no
console errors.

### fix(oauth): server-issue single-use state binding for OAuth reconnect

On top of the merged reconnect-in-place feature (#2027), bind every reconnect
flow to a server-issued, single-use state so a client-supplied `?state=` can no
longer select which connection row a reconnect targets.

- `internal/handlers/oauth/callback.go`: add `reconnect map[string]reconnectFlowEntry`
  to `callbackRelay` with `bindReconnect` (TTL-pruned, bounded) and single-use
  `takeReconnect`.
- `internal/handlers/oauth/authcode.go`: `HandleAuthCodeAuthorize` reads
  `reconnectConnectionId`, validates the target row, always server-issues
  `state` and binds it; ordinary login unchanged. `HandleAuthCodeExchange`
  consumes the binding before any upstream call; missing/blank/forged/mismatched
  or replayed state fails closed with 400.
- `web/src/api/endpoints/oauth.ts`: `authcodeAuthorize` accepts optional
  `reconnectConnectionId`.
- `web/src/components/connections/ProviderOAuthModal.svelte`: pass
  `reconnectConnectionId` into `authcodeAuthorize`.

Regression tests cover missing/blank state, forged state, cross-row binding,
replay, client-supplied state ignored, and unusable authorize targets. Existing
reconnect tests updated to drive the authorize-then-exchange flow via
`beginReconnectFlow`.

Verified: `go test -count=1 -race ./internal/handlers/oauth ./internal/db`,
`go vet ./internal/handlers/oauth ./internal/db`, `make vet-svelte`,
`cd web && bun run build`, reconnect E2E, `git diff --check`.

### NVIDIA NIM: string-typed tool schema numbers and minimax `thinking`

Ports upstream `decolua@4bdec1c8` (merged).

- **A tool schema whose numeric constraint arrives as a string** (`"maxItems": "12"`) made NIM answer HTTP 200 with a completely empty completion — no content, no tool_calls, no error. `sanitizeNIMBody` now restores those constraints in `body.tools`. `exclusiveMinimum`/`exclusiveMaximum` stay untouched: booleans in draft-04, numbers in draft-06+, and coercing the boolean would make it 0/1.
- **The `thinking` object on a minimax model** is answered with `422 input rejected by content safety screening`; the message blames the content, the cause is the param. It is now dropped for minimax models, scoped to the NVIDIA executor and never used to change routing.

Both properties are pinned by tests that fail on the parent, and a body that needs no coercion is still forwarded byte for byte.

### Claude tool calls with no input, Zed PKCS#1 guard, Firecrawl v2, and new catalogue entries

Ports four merged upstream `decolua/9router` fixes (verified on upstream `master`):

- **Claude→OpenAI stream closes no-input tool calls with `{}`** (upstream `f597cd2d`). A tool that takes no input streams no `input_json_delta`, so the OpenAI stream carried `arguments: ""` and clients that parse the accumulated arguments as JSON rejected it. `content_block_stop` now emits `"{}"` once for such a block. The regression test fails on the pre-fix tree with `arguments = ""`.
- **Zed PKCS#1 v1.5 fallback rejects random bytes** (upstream `25e67940`). A wrong-key decrypt can return empty or short-ASCII garbage instead of throwing; the guard is now "printable ASCII, 16+ characters" instead of only checking for U+FFFD.
- **Firecrawl scrape moved to v2** (upstream `e3b0ec5f`): `https://api.firecrawl.dev/v2/scrape`. The per-provider `formats` gate and the `d[fmt]` response pick have no Go counterpart — the Go web-fetch path is a passthrough.
- **Catalogue**: `glm`/`glm-cn` gain `glm-5.4` (1M context / 128K output, thinking cannot be disabled), `commandcode` gains `zai-org/GLM-5.4` for `/api/models` and the Combo selector, and `nvidia` gains `minimaxai/minimax-m3.1-flash` pinned to the `openai` thinkingFormat (upstream `25ec5b68`, `5cfa866f`, `a7cbf256`). `web/src/lib/models.ts` carries all four.

Verified with `go vet ./...`, `go test ./internal/translator/ ./internal/providers/ ./internal/handlers/oauth/ -count=1`, and `go build ./cmd/9router-go/`.

## [v1.9.19-exp.2] - 2026-12-10

### refactor(handlers): split the dashboard routes out of router_routes.go

`internal/handlers/router_routes.go` was 593 LOC and mounted both route surfaces: the public `/v1` API (`SetupRoutes`) and the dashboard `/api` surface (`SetupDashboardRoutes`). The file's own header already names them as different decisions reviewed by different people.

| File | LOC | Domain |
|---|---:|---|
| `router_routes.go` | 237 | `SetupRoutes` — public `/v1` surface |
| `router_dashboard_routes.go` | 355 | `SetupDashboardRoutes` — dashboard `/api` surface |

The dashboard block moved verbatim (byte-identical to the original lines) within the same `handlers` package, so no caller changed and the handler tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/handlers/
go vet ./internal/handlers/
go test ./internal/handlers/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/handlers/   # 0 issues
go test ./... -count=1                  # full suite
```

Refs #1516

### refactor(sitegen): split the wiki page helpers out of wiki.go

`tools/sitegen/wiki.go` was 595 LOC and held the generation driver next to the per-page helpers: wiki-page detection, image sizing, table wrapping, output paths, frontmatter splitting, version comparison, and first-heading extraction. The helpers are pure functions of a path or a document string.

| File | LOC | Domain |
|---|---:|---|
| `wiki.go` | 368 | generation driver, page rendering, search index |
| `wiki_page.go` | 227 | per-page helpers: detection, image size, tables, paths, frontmatter, versions, headings |

The block moved verbatim (byte-identical to the original lines) within the same `main` package, so no caller changed and the sitegen tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./tools/sitegen/
go vet ./tools/sitegen/
go test ./tools/sitegen/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./tools/sitegen/   # 0 issues
go test ./... -count=1              # full suite
```

Refs #1516

### refactor(audit): split the OTLP encoding out of otlp.go

`internal/audit/otlp.go` was 590 LOC and held the exporter next to its OTLP/JSON encoding: the wire structs it emits and the builders that shape entries into them. Encoding is a pure function of an entry and a timestamp; the exporter runtime (queue, retry, post) never feeds back into it.

| File | LOC | Domain |
|---|---:|---|
| `otlp.go` | 421 | config resolution, exporter queue/retry/post |
| `otlp_encode.go` | 168 | OTLP/JSON wire types and entry encoders |

The block moved verbatim (byte-identical to the original lines) within the same `audit` package, so no caller changed and the existing audit tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/audit/
go vet ./internal/audit/
go test ./internal/audit/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/audit/   # 0 issues
go test ./... -count=1               # full suite
```

Refs #1516

### refactor(dashboard): split the disabled-model and alias handlers out of models.go

`internal/handlers/dashboard/models.go` was 594 LOC and served three resources: custom models, disabled models, and model aliases. The disabled/alias group owns its row helper and its store helpers; only the custom-model delete path calls into it.

| File | LOC | Domain |
|---|---:|---|
| `models.go` | 284 | custom models: list, save, delete, provider bulk delete |
| `models_disabled.go` | 309 | custom-row helper, disabled-model endpoints, alias endpoints |

The block moved verbatim (byte-identical to the original lines) within the same `dashboard` package, so routes and tests kept the same method names with no edit. Two `defer r.Body.Close()` lines that the lint ratchet flags only once their lines move use the repo's explicit `_ =` idiom, as in #1977; behavior is unchanged.

Verification:

```
go build ./internal/handlers/dashboard/
go vet ./internal/handlers/dashboard/
go test ./internal/handlers/dashboard/ -run 'Model' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/handlers/dashboard/   # 0 issues
go test ./... -count=1                                        # full suite
```

Refs #1516

### refactor(translator): split the Kiro content helpers out of kiro.go

`internal/translator/kiro.go` was 648 LOC and held the request envelope builder next to the per-message content helpers: flattening user content into text, images and tool results, assistant text and tool uses, tool input parsing, image blocks, model-id stamping, consecutive-user merging, and id generation.

| File | LOC | Domain |
|---|---:|---|
| `kiro.go` | 343 | envelope entry points: `OpenAIToKiro`, message conversion, tool pairing repair, synthetic turn |
| `kiro_content.go` | 305 | content helpers: user/assistant flattening, tool input, images, stamping, merge, ids |

The block moved verbatim (byte-identical to the original lines) within the same `translator` package, so no caller changed and the existing Kiro tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/translator/
go vet ./internal/translator/
go test ./internal/translator/ -run 'Kiro' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/translator/   # 0 issues
go test ./... -count=1                                # full suite
```

Refs #1516

### refactor(executor): split the Qoder chat normalisation out of qoder_request.go

`internal/proxy/executor/qoder_request.go` was 599 LOC and held the pure normalisation of a chat request next to the request builder: text extraction, last-user text, the stable hash and record id, truncation, content/block normalisation, image and file helpers, model naming, and the message list. The builder consumes them and they never call it.

| File | LOC | Domain |
|---|---:|---|
| `qoder_request.go` | 169 | request builder and attachment upload |
| `qoder_request_normalize.go` | 430 | text, hash, content/block, image/file and model-name normalisation |

The block moved verbatim (byte-identical to the original lines) within the same `executor` package, so no caller changed and the existing Qoder tests run unedited. One `Write([]byte(fmt.Sprintf(...)))` that the lint ratchet flags only once its line moves is written as `_, _ = fmt.Fprintf(...)`, the same bytes to the same writer, as in #1977.

Verification:

```
go build ./internal/proxy/executor/
go vet ./internal/proxy/executor/
go test ./internal/proxy/executor/ -run 'Qoder' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/proxy/executor/   # 0 issues
go test ./... -count=1                                    # full suite
```

Refs #1516

### Fixed

- A custom model registered under an id the static catalog already owns — the
  natural way for an operator to declare caps for their own endpoint — silently
  lost every declared capability. Two separate drops: the caps endpoint skipped
  colliding custom rows outright, and the capability resolver's layers only fill
  what is still unset, so a catalog row that positively says
  `reasoning: false` swallowed the operator's `reasoning: true` anyway. Declared
  caps are now merged additively — a catalog true stays true, the declaration
  flips a false it positively claims — while the existing precedence for
  limits (the catalog's context window and output ceiling win) is unchanged.

Refs #2116 family (upstream parity: "honor the caps a user declares for a custom model")

### refactor(executor): split the Claude message normalisation out of provider_claude_messages.go

`internal/proxy/executor/provider_claude_messages.go` was 603 LOC and held the entry points that adapt a request to the Messages API next to the normalisation helpers they call: thinking/sampling enforcement, tool and tool-choice conversion, parallel-tool suppression, and tool-id sanitising.

| File | LOC | Domain |
|---|---:|---|
| `provider_claude_messages.go` | 370 | entry points: `EnsureClaudeMessages*`, message conversion, max-tokens, cleanup |
| `claude_messages_normalize.go` | 233 | thinking sampling, tool/tool-choice conversion, strict flags, id sanitising |

The block moved verbatim (byte-identical to the original lines) within the same `executor` package, so no caller changed and the existing Claude tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/proxy/executor/
go vet ./internal/proxy/executor/
go test ./internal/proxy/executor/ -run 'Claude' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/proxy/executor/   # 0 issues
go test ./... -count=1                                      # full suite
```

Refs #1516

### refactor(executor): split the Qoder queue status path out of qoder_queue.go

`internal/proxy/executor/qoder_queue.go` was 611 LOC and mixed the pure parsing helpers for Qoder's queue envelopes with the network path that peeks a frame, queries the queue status and finishes the turn. The status path is downstream of the parsers and never feeds back into them.

| File | LOC | Domain |
|---|---:|---|
| `qoder_queue.go` | 362 | machine-id derivation, JSON walking, envelope/queue-info parsing, delay and wait bounds |
| `qoder_queue_status.go` | 249 | first-frame peek, status query/fetch, turn finish, ready/says formatting |

The block moved verbatim (byte-identical to the original lines) within the same `executor` package, so no caller changed and the existing Qoder tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/proxy/executor/
go vet ./internal/proxy/executor/
go test ./internal/proxy/executor/ -run 'Qoder' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/proxy/executor/   # 0 issues
go test ./... -count=1                                    # full suite
```

Refs #1516

### refactor(tunnel): split the Cloudflare HTTP transport out of cloudflare_api.go

`internal/tunnel/cloudflare_api.go` was 614 LOC and held the Cloudflare REST transport next to the tunnel operations built on it: account/zone resolution, tunnel provisioning, ingress configuration and DNS routing. The transport is a closed set of helpers with no knowledge of tunnels.

| File | LOC | Domain |
|---|---:|---|
| `cloudflare_api.go` | 419 | tunnel operations: resolve ids, provision, find, mint token, ingress, DNS |
| `cloudflare_transport.go` | 195 | REST transport: envelope request, raw request, limited read, page append and listing |

The block moved verbatim (byte-identical to the original lines) within the same `tunnel` package, so no caller changed and the existing tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/tunnel/
go vet ./internal/tunnel/
go test ./internal/tunnel/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/tunnel/   # 0 issues
go test ./... -count=1               # full suite
```

Refs #1516

### Fixed

- A replaying client (Hermes and friends) echoes a reasoning field on the
  assistant turn of its history, and that echo reached AMD's Radeon Cloud
  chat-completions endpoint untouched — which answers 400 and names the
  rejected parameter, so a multi-turn conversation to an AMD node hard-failed
  while the same conversation's first turn worked. AMD now joins groq,
  mistral and cerebras in the strict-reasoning-removal set, and the echo is
  stripped from assistant history on the way upstream. The node is matched by
  its `openai-compatible-chat-amd` id family rather than one exact id, because
  custom-node suffixes are operator-chosen.

Closes #2116

### refactor(executor): split the Responses handoff out of provider_opencode.go

`internal/proxy/executor/provider_opencode.go` was 617 LOC and held the main forward plus the Responses-API handoff: the one-shot and looping forwarders, the web-tool loop, body building, sending, buffered handling, and appending web results.

| File | LOC | Domain |
|---|---:|---|
| `provider_opencode.go` | 259 | main forward, inference/chat URL helpers, free-model check |
| `opencode_responses.go` | 358 | Responses handoff: forward once/loop, web loop, body, send, buffered, web calls and results |

The block moved verbatim (byte-identical to the original lines) within the same `executor` package, so `opencode_zen_forward.go`, `provider_opencode_go.go` and the tests kept the same symbols with no edit. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/proxy/executor/
go vet ./internal/proxy/executor/
go test ./internal/proxy/executor/ -run 'Opencode' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/proxy/executor/   # 0 issues
go test ./... -count=1                                        # full suite
```

Refs #1516

### refactor(executor): split the Freebuff session request out of freebuff_session.go

`internal/proxy/executor/freebuff_session.go` was 625 LOC and held the lease and session cache next to the code that actually requests a session from the upstream: the advisory-locked request, the POST, and the refusal-to-error mapping (model locked, country blocked, third-party limit).

| File | LOC | Domain |
|---|---:|---|
| `freebuff_session.go` | 345 | lease key/TTL, session cache, proxy refusal, release, model switch |
| `freebuff_request.go` | 279 | session request (advisory lock, POST) and refusal-to-error mapping |

The block moved verbatim (byte-identical to the original lines) within the same `executor` package, so no caller changed and the existing Freebuff tests run unedited. One `defer resp.Body.Close()` that the lint ratchet flags only once its line moves uses the repo's explicit `_ =` idiom, as in #1977; behavior is unchanged. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/proxy/executor/
go vet ./internal/proxy/executor/
go test ./internal/proxy/executor/ -run 'Freebuff' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/proxy/executor/   # 0 issues
go test ./... -count=1                                      # full suite
```

Refs #1516

### Added

- A live-Chromium regression test for the Combo model picker: it boots an
  isolated gateway, registers a custom model whose display name differs from
  its id on a provider with a built-in catalog (Kenari `qwen-free` → `Qwen
  Free`), and asserts the picker offers the model beside the catalog with the
  routable value `ki/qwen-free`. #2104 fixed the unit-level filter; this pins
  the same behaviour through the real dashboard — seeds, fetch, modal, search
  and pill rendering — so a refactor of the picker, the modal or the seed
  wiring cannot silently re-break the row.

Refs #2104 (regression test for the merged fix)

### refactor(dashboard): split the Tailscale handlers out of tunnel.go

`internal/handlers/dashboard/tunnel.go` was 627 LOC and served two tunnel backends in one file: Cloudflare (status, enable, disable, origin repair) and Tailscale (binary discovery, status probe, login, check, enable, disable). The Tailscale group only shares one symbol with the Cloudflare side: the status endpoint probes both.

| File | LOC | Domain |
|---|---:|---|
| `tunnel.go` | 353 | Cloudflare tunnel status/enable/disable, mode and safety gate, origin repair |
| `tailscale.go` | 280 | Tailscale binary/brew discovery, status probe, login, check, enable, disable |

The handlers moved verbatim (byte-identical to the original lines) within the same `dashboard` package, so routes and tests kept the same method names with no edit.

Verification:

```
go build ./internal/handlers/dashboard/
go vet ./internal/handlers/dashboard/
go test ./internal/handlers/dashboard/ -run 'Tunnel|Tailscale' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/handlers/dashboard/   # 0 issues
go test ./... -count=1                                    # full suite
```

Refs #1516

### refactor(db): split the schema declarations out of schema_tables.go

`internal/db/schema_tables.go` was 639 LOC and held the `coreSchema()` builder next to every static declaration it and its siblings use: the go-only columns, the KeiRouter port tables, the usage-ledger tables and superseded indexes.

| File | LOC | Domain |
|---|---:|---|
| `schema_tables.go` | 348 | `coreSchema()` builder |
| `schema_declarations.go` | 293 | static declarations: go-only columns, KeiRouter and usage-ledger tables, superseded indexes |

The declarations moved verbatim (byte-identical to the original lines, including their doc comments) within the same `db` package, so no caller changed and the schema tests run unedited.

Verification:

```
go build ./internal/db/
go vet ./internal/db/
go test ./internal/db/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/db/   # 0 issues
go test ./... -count=1            # full suite
```

Refs #1516

### refactor(clientconfig): split the dashboard API calls out of connect.go

`internal/clientconfig/connect.go` was 629 LOC and held the CLI orchestration next to the HTTP calls it makes to the dashboard: login, key creation, server model and tier lookups, and the shared request helper. The API layer depends on the parent's option and report types, never the other way.

| File | LOC | Domain |
|---|---:|---|
| `connect.go` | 411 | CLI parse, run/reset/plan, login orchestration |
| `connect_api.go` | 218 | dashboard API: login, key, models, tool model, Claude tiers, request |

The block moved verbatim (byte-identical to the original lines) within the same `clientconfig` package, so no caller changed and the existing tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/clientconfig/
go vet ./internal/clientconfig/
go test ./internal/clientconfig/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/clientconfig/   # 0 issues
go test ./... -count=1                     # full suite
```

Refs #1516

### refactor(mcodelease): split the lease wire framing out of mcodelease.go

`internal/proxy/executor/mcodelease/mcodelease.go` was 625 LOC and held the lease API next to the wire codec: the request/response shapes, the length-prefixed frame encode, the exchange over an established connection, the context-aware full read, and the broker error assertion. The codec is exercised against `net.Pipe` and has no platform dependence.

| File | LOC | Domain |
|---|---:|---|
| `mcodelease.go` | 481 | endpoint resolution, dial, status/lease API, manager and cache |
| `wire.go` | 147 | frame types, encode, exchange, full read, broker response assertion |

The blocks moved verbatim (byte-identical to the original lines) within the same `mcodelease` package, so no caller changed and the existing tests run unedited. `sendRequest` (dial + exchange) stays with the API because it selects the platform transport. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/proxy/executor/mcodelease/
go vet ./internal/proxy/executor/mcodelease/
go test ./internal/proxy/executor/mcodelease/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/proxy/executor/mcodelease/   # 0 issues
go test ./... -count=1                                  # full suite
```

Refs #1516

### refactor(db): split the vault sealing layer out of vault.go

`internal/db/vault.go` was 657 LOC and held two layers: the vault bookkeeping the repo exposes (counts, rewrap, migration list, sealed-column accessors) and the sealing engine behind it (seal a payload, merge an existing slot, open a payload, hydrate a row, prepare a seal). The engine is one closed set of helpers with its own crypto/JSON concerns.

| File | LOC | Domain |
|---|---:|---|
| `vault.go` | 280 | vault handle, counts, rewrap, migration list, sealed-column accessors |
| `vault_sealing.go` | 377 | sealing engine: seal/merge/open payload, row hydrate, prepare seal |

The block moved verbatim (byte-identical to the original lines) within the same `db` package, so no caller changed and the existing vault tests run unedited. One `QueryRow` that the lint ratchet flags only once its line moves now uses `QueryRowContext(context.Background(), …)`, matching the package idiom for background reads; behavior is unchanged.

Verification:

```
go build ./internal/db/
go vet ./internal/db/
go test ./internal/db/ -run 'Vault|Seal' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/db/   # 0 issues
go test ./... -count=1                            # full suite
```

Refs #1516

### refactor(translator): split the fingerprint concealment out of fingerprint.go

`internal/translator/fingerprint.go` was 672 LOC and held two opposite directions of the same feature: concealing tool names on the way out, and restoring them on the way back. Concealment is the outbound half: the gated-tool check, the key/hash, renaming and reference retargeting.

| File | LOC | Domain |
|---|---:|---|
| `fingerprint.go` | 354 | tool-name restore: JSON, SSE and payload paths, context map, `jsonSliceAt` |
| `fingerprint_conceal.go` | 318 | concealment: gated-tool check, key, rename, reference retargeting, `ConcealFingerprintTools` |

The block moved verbatim (byte-identical to the original lines) within the same `translator` package, so no caller changed and the existing fingerprint tests run unedited. `jsonSliceAt` stays with the restore half because both use it. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/translator/
go vet ./internal/translator/
go test ./internal/translator/ -run 'Fingerprint|Conceal|Restore' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/translator/   # 0 issues
go test ./... -count=1                    # full suite
```

Refs #1516

### refactor(db): split the PostgreSQL table declarations out of schema_postgres.go

`internal/db/schema_postgres.go` was 845 LOC and mixed one large block of DDL declarations with the runtime schema application. The `postgresTables` slice is pure data: every table, column and key of the PostgreSQL mirror of the SQLite schema, in one place.

| File | LOC | Domain |
|---|---:|---|
| `schema_postgres.go` | 432 | schema bootstrap, additive columns, superseded indexes, helpers |
| `schema_postgres_tables.go` | 413 | `postgresTables` DDL declarations |

The block moved verbatim (byte-identical to the original lines) within the same `db` package, so the dual-engine parity checks and schema tests run unedited.

Verification:

```
go build ./internal/db/
go vet ./internal/db/
go test ./internal/db/ -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/db/   # 0 issues
go test ./... -count=1            # full suite
```

Refs #1516

### refactor(db): split the model-binding CRUD out of jailbreak.go

`internal/db/jailbreak.go` was 701 LOC and mixed preset CRUD with the per-model binding CRUD: reading and writing a model's preset and enabled flag, the key-scoped variant, and listing every binding. The binding group is one domain with its own kv keys and its own invalidation path.

| File | LOC | Domain |
|---|---:|---|
| `jailbreak.go` | 524 | preset/doc CRUD, usage counters, reorder, model and key deletes |
| `jailbreak_model_bindings.go` | 177 | per-model and per-key binding read/write/list |

The block moved verbatim (byte-identical to the original lines) within the same `db` package, so no caller changed and the existing jailbreak tests run unedited. Only the imports each side needs were adjusted.

Verification:

```
go build ./internal/db/
go vet ./internal/db/
go test ./internal/db/ -run 'Jailbreak' -count=1   # ok
golangci-lint run --new-from-rev=origin/main ./internal/db/   # 0 issues
go test ./... -count=1                            # full suite
```

Refs #1516

### Fixed — Check All probe status no longer stays green after a real request fails

- **What changed:** `ProviderDetailView` stamps each probe verdict with its time (`modelTestAt`) and polls the newest real-request rows (`/api/usage/request-details`, already persisted per provider/model). When the latest real outcome for that exact provider+model is an error newer than the probe, the row border turns amber and a `Last failed · probe stale` chip appears. Matching is exact on canonical provider + model (`resolveModel` output), so one provider's failure can never paint another's row, and a failed probe (including a probe's own 429) keeps its existing red verdict unchanged.
- **Why:** a short probe (`hi`, max_tokens=1024) can pass while a subsequent long `/v1/chat/completions` request is refused (verified live: `oc/seaglass-alpha-free` probe 200, then 429 `free_tier_quota_exhausted`). The verdict was correct, then stale — the row kept showing green.
- **Limitations:** only the newest 100 request rows are consulted, so a failure buried under heavier traffic does not paint; `canceled` rows are ignored; media-kind probes (which log no chat requestDetails) are unaffected. The special 499/504 first-token probe exception does not apply here — it concerns mid-stream timeouts of the probe itself, not later real requests.
- **Verification:** `modelCheckAll.test.ts` (18 pass), `web/e2e/probeStaleStatus.test.ts` (fails on base binary by timeout, passes after fix), `go test ./internal/handlers/media/ -run TestReadProbeResult` (pass), `make vet-svelte` ratchet clean.

### Fixed

- A custom model registered with a display name different from its id was
  dropped from the Combo model picker whenever its provider had a built-in
  catalog: the catalog-provider branch filtered customs with
  `(name || id) === id`, so Kenari's `qwen-free` → `Qwen Free` vanished beside
  its provider's built-ins and could not be selected into a combo. Custom
  models are now always listed for catalog providers; only the alias
  enumeration stays name-gated, because an operator-defined alias is one row
  by definition. Deduplication and non-LLM filtering are unchanged, and the
  picker value stays routable (`ki/qwen-free`).

Closes #2104
