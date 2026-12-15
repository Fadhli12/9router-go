package chat

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"reflect"
	"strings"

	"9router/proxy/internal/customjson"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy/executor"
	"9router/proxy/internal/translator"
)

// tierWireFamily names the effective upstream wire of a provider. Adaptive
// routing compares provider wires, not the client endpoint alone: a lossy
// cross-protocol conversion must never carry a tool transcript.
type tierWireFamily string

const (
	tierWireChat     tierWireFamily = "openai-chat"
	tierWireMessages tierWireFamily = "claude-messages"
)

// tierPlaintextReasoningReplayPolicy is the request-local authorization for
// plaintext reasoning replay. It is built from the parent combo's typed policy
// and the server-side pin ledger, never from a field inside the client's
// transcript: a message that says "model": "..." proves nothing.
//
// Enabled requires the operator's opt-in, a Chat-family source and destination,
// and every concrete connection a seat can resolve to on the allowlist.
// Approved carries fingerprints of reasoning this gateway already admitted on
// the pinned turn; only those may appear on older assistant messages.
type tierPlaintextReasoningReplayPolicy struct {
	Enabled     bool
	Connections map[string]struct{}
	Models      map[string]map[string]struct{}
	Approved    map[string]struct{}
}

// approvesPair is the exact connection/model allowlist. A connection whose
// model list does not contain model is denied even when the connection itself
// is listed: one account can serve several models and their acceptance is not
// interchangeable.
func (p tierPlaintextReasoningReplayPolicy) approvesPair(connectionID, model string) bool {
	if connectionID == "" || model == "" {
		return false
	}
	if _, ok := p.Connections[connectionID]; !ok {
		return false
	}
	models, ok := p.Models[connectionID]
	if !ok {
		return false
	}
	_, ok = models[model]
	return ok
}

type tierPlaintextReasoningPolicyKey struct{}

func withTierPlaintextReasoningPolicy(ctx context.Context, policy tierPlaintextReasoningReplayPolicy) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, tierPlaintextReasoningPolicyKey{}, policy)
}

func tierPlaintextReasoningPolicyFrom(ctx context.Context) (tierPlaintextReasoningReplayPolicy, bool) {
	if ctx == nil {
		return tierPlaintextReasoningReplayPolicy{}, false
	}
	policy, ok := ctx.Value(tierPlaintextReasoningPolicyKey{}).(tierPlaintextReasoningReplayPolicy)
	return policy, ok && policy.Enabled
}

// tierReasoningReplayContinuation marks a request that continues an existing
// pinned tool turn. The dispatch-attempt guard applies only there: the opening
// turn has no recorded emitter yet, so it cannot be judged against the pin's
// source identity.
type tierReasoningReplayContinuationKey struct{}

func withTierReasoningReplayContinuation(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, tierReasoningReplayContinuationKey{}, true)
}

func tierReasoningReplayContinuation(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(tierReasoningReplayContinuationKey{}).(bool)
	return marked
}

// tierAdmittedReasoning carries the fingerprints the transcript proof admitted
// on the pinned path. They join the ledger only from the successful-dispatch
// hook, never at decision time.
type tierAdmittedReasoning struct {
	Source       tierPinEntry
	Fingerprints []string
}

type tierAdmittedReasoningKey struct{}

func withTierAdmittedReasoning(ctx context.Context, source tierPinEntry, fingerprints []string) context.Context {
	if ctx == nil || len(fingerprints) == 0 {
		return ctx
	}
	return context.WithValue(ctx, tierAdmittedReasoningKey{}, tierAdmittedReasoning{Source: source, Fingerprints: fingerprints})
}

func tierAdmittedReasoningFrom(ctx context.Context) (tierAdmittedReasoning, bool) {
	if ctx == nil {
		return tierAdmittedReasoning{}, false
	}
	admitted, ok := ctx.Value(tierAdmittedReasoningKey{}).(tierAdmittedReasoning)
	return admitted, ok && len(admitted.Fingerprints) > 0
}

// tierReasoningReplayScope is what one request will actually forward for
// canonical plaintext reasoning. Canonical is true only when the transcript
// carries assistant reasoning_content (or the standalone alias the outbound
// normalizer may canonicalize). Opaque reasoning - thinking blocks,
// signatures, encrypted payloads - is never replayed: on its own it keeps the
// pin, but beside canonical plaintext it makes the forward terminal. Approved
// is meaningful only when Canonical: every occurrence was admitted by the
// replay policy, so the attempt guard must authorize its destination.
type tierReasoningReplayScope struct {
	Canonical bool
	Approved  bool
	// Opaque marks signed, encrypted or structured reasoning in the same
	// transcript. It is never replayed, so a request that also carries
	// canonical plaintext must not forward: the mixed body would hand opaque
	// state to an emitter that never produced it. An opaque-only continuation
	// has Canonical=false and stays pinned.
	Opaque bool
	// SourceUnapproved marks a canonical replay whose recorded emitter is not
	// inside the operator's connection/model allowlist. The attempt guard reads
	// it so the pinned path cannot forward plaintext reasoning the source was
	// never authorized to emit.
	SourceUnapproved bool
}

type tierReasoningReplayScopeKey struct{}

func withTierReasoningReplayScope(ctx context.Context, scope tierReasoningReplayScope) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, tierReasoningReplayScopeKey{}, scope)
}

func tierReasoningReplayScopeFrom(ctx context.Context) (tierReasoningReplayScope, bool) {
	if ctx == nil {
		return tierReasoningReplayScope{}, false
	}
	scope, ok := ctx.Value(tierReasoningReplayScopeKey{}).(tierReasoningReplayScope)
	return scope, ok
}

// tierReasoningReplayScopeForBody classifies the canonical plaintext reasoning
// in one transcript under the replay policy. It mirrors the transcript
// validator's admission rules (latest assistant turn or an already-approved
// fingerprint) without accepting anything the validator would not: a
// reasoning_content it would refuse makes the scope unapproved, never approved.
func tierReasoningReplayScopeForBody(body []byte, policy tierPlaintextReasoningReplayPolicy) tierReasoningReplayScope {
	if !policy.Enabled {
		return tierReasoningReplayScope{}
	}
	var env tierAdaptiveEnvelope
	if json.Unmarshal(body, &env) != nil {
		return tierReasoningReplayScope{}
	}
	latest := tierLatestAssistantIndex(env.Messages)
	scope := tierReasoningReplayScope{Approved: true}
	transcript := tierPortableReasoningPolicy{AllowPlaintext: true, Approved: policy.Approved}
	for i, message := range env.Messages {
		if tierAdaptiveMessageOpaque(message) {
			scope.Opaque = true
		}
		switch {
		case message.Reasoning != "":
			// The standalone alias is never replayed in v1 because the
			// outbound normalizer may canonicalize it into reasoning_content.
			// If it is forwarded, it is unapproved plaintext.
			scope.Canonical = true
			scope.Approved = false
		case message.ReasoningContent != "":
			scope.Canonical = true
			if ok, _, fingerprint := tierAdaptivePortableReasoning(message, i == latest, transcript); !ok || fingerprint == "" {
				scope.Approved = false
			}
		}
	}
	if len(env.Input) > 0 && string(env.Input) != "null" {
		var items []tierAdaptiveResponsesItem
		if json.Unmarshal(env.Input, &items) == nil {
			for _, item := range items {
				if tierAdaptiveOpaqueItemType(item.Type) ||
					item.EncryptedContent != "" || item.Signature != "" ||
					tierAdaptiveContentOpaque(item.Content) {
					scope.Opaque = true
				}
			}
		}
	}
	if !scope.Canonical {
		return tierReasoningReplayScope{}
	}
	return scope
}

// tierAdaptiveMessageOpaque reports reasoning state that is never replayed:
// signatures, encrypted payloads and structured reasoning details. It mirrors
// the fields the portable transcript validator refuses, so the scope and the
// validator cannot disagree about what counts as opaque.
func tierAdaptiveMessageOpaque(message tierAdaptiveMessage) bool {
	if message.Signature != "" || message.EncryptedContent != "" ||
		tierAdaptiveJSONPresent(message.ReasoningDetails) || tierAdaptiveJSONPresent(message.ExtraContent) {
		return true
	}
	for _, call := range message.ToolCalls {
		if call.Signature != "" || call.EncryptedContent != "" || tierAdaptiveJSONPresent(call.ExtraContent) {
			return true
		}
	}
	return tierAdaptiveContentOpaque(message.Content)
}

// tierAdaptiveOpaqueContentType mirrors the transcript validator's
// reasoning-replay branch. These block types are opaque from their type alone:
// redacted_thinking carries its payload in data (not thinking), and an empty
// thinking block is still provider reasoning state.
func tierAdaptiveOpaqueContentType(partType string) bool {
	switch partType {
	case "thinking", "redacted_thinking":
		return true
	default:
		return false
	}
}

// tierAdaptiveOpaqueItemType reports Responses item types that carry reasoning
// state this policy never replays.
func tierAdaptiveOpaqueItemType(itemType string) bool {
	switch itemType {
	case "reasoning", "thinking", "redacted_thinking":
		return true
	default:
		return false
	}
}

// tierAdaptiveContentOpaque reports thinking/signature/encrypted blocks inside
// one content value, in either the array or the single-object shape.
func tierAdaptiveContentOpaque(content jsontext.Value) bool {
	if len(content) == 0 || string(content) == "null" {
		return false
	}
	var parts []tierAdaptiveContentPart
	if json.Unmarshal(content, &parts) != nil {
		var object tierAdaptiveContentPart
		if json.Unmarshal(content, &object) != nil {
			return false
		}
		parts = []tierAdaptiveContentPart{object}
	}
	for _, part := range parts {
		if tierAdaptiveOpaqueContentType(part.Type) {
			return true
		}
		if part.Thinking != "" || part.Signature != "" || part.ThoughtSignature != "" || part.EncryptedContent != "" {
			return true
		}
		// A tool_result carries nested content; the transcript validator
		// recurses into it, so the scope has to see the same nested blocks.
		if tierAdaptiveJSONPresent(part.Content) && tierAdaptiveContentOpaque(part.Content) {
			return true
		}
	}
	return false
}

// tierReasoningReplayPolicy builds the policy from the validated tier plan and
// the current pin. Nothing is inferred from model names or message fields.
func tierReasoningReplayPolicyFrom(cfg tierPlanConfig, pin tierPinEntry) tierPlaintextReasoningReplayPolicy {
	return tierPlaintextReasoningReplayPolicy{
		Enabled:     cfg.PlaintextReasoningReplay,
		Connections: cfg.PlaintextReasoningConnections,
		Models:      cfg.PlaintextReasoningModels,
		Approved:    tierReasoningLedgerSet(pin.ApprovedReasoning),
	}
}

// tierSourceProof is the source half of portability, kept separate from the
// switch's transcript and destination checks. Portable only says the pinned
// emitter's wire can be compared with the client wire. Authorized is the
// positive proof a canonical plaintext replay needs: a Chat client wire, a
// resolved source, a proven Chat source wire, and an approved source
// connection/model pair. A missing destination or an incomplete tool batch
// cannot turn an unproven source into an authorized one, because neither is an
// input to this proof.
type tierSourceProof struct {
	ClientFamily tierWireFamily
	Family       tierWireFamily
	Portable     bool
	Authorized   bool
	Reason       string
}

// tierSourceProof resolves the source half exactly once. Every failure leaves
// Authorized false with a diagnostic Reason; no caller may infer authorization
// from the absence of a particular reason string.
func (h *ChatHandler) tierSourceProof(ctx context.Context, pin tierPinEntry, body []byte, policy tierPlaintextReasoningReplayPolicy) tierSourceProof {
	proof := tierSourceProof{}
	clientFamily, ok := tierClientWireFamily(ctx, body)
	if !ok {
		proof.Reason = "client-wire-unsupported"
		return proof
	}
	proof.ClientFamily = clientFamily
	source := h.resolveModelEntry(ctx, pin.Model)
	if source == nil {
		proof.Reason = "source-model-unresolved"
		return proof
	}
	family, ok := h.tierResolvedWire(ctx, source)
	if !ok {
		proof.Reason = "source-wire-unproven"
		return proof
	}
	proof.Family = family
	if family != clientFamily {
		proof.Reason = "source-wire-unproven"
		return proof
	}
	proof.Portable = true
	if !policy.Enabled {
		proof.Reason = "reasoning-policy-disabled"
		return proof
	}
	// A plaintext replay is only provable on the Chat wire at both ends. A
	// Messages source or client keeps the pin for a switch but can never
	// authorize replaying reasoning_content.
	if clientFamily != tierWireChat || family != tierWireChat {
		proof.Reason = "reasoning-wire-unsupported"
		return proof
	}
	if !h.tierReasoningSourceApproved(ctx, pin, source, policy) {
		proof.Reason = "source-reasoning-unapproved"
		return proof
	}
	proof.Authorized = true
	return proof
}

// tierSourceProofScope records a failed positive source authorization on a
// canonical replay scope. It is the only place that turns a source-proof
// failure into a terminal guard state, so the reason string stays diagnostic.
func tierSourceProofScope(scope tierReasoningReplayScope, proof tierSourceProof) tierReasoningReplayScope {
	if scope.Canonical && !proof.Authorized {
		scope.SourceUnapproved = true
	}
	return scope
}

// tierPortableSource validates the transcript and returns the source proof
// alongside switch portability. The reasoning fingerprints admitted under the
// replay policy let the caller extend the pin ledger after the turn. A
// transcript that is not portable keeps the pin, but the source proof is
// returned either way so a canonical replay cannot be authorized by a later
// destination check.
func (h *ChatHandler) tierPortableSource(ctx context.Context, pin tierPinEntry, body []byte, policy tierPlaintextReasoningReplayPolicy) (tierSourceProof, []string, bool, string) {
	proof := h.tierSourceProof(ctx, pin, body, policy)
	if !proof.Portable {
		return proof, nil, false, proof.Reason
	}
	ok, reason, admitted := tierPortableTranscriptPolicy(body, tierPortableReasoningPolicy{
		AllowPlaintext: policy.Enabled,
		Approved:       policy.Approved,
	})
	if !ok {
		return proof, nil, false, reason
	}
	return proof, admitted, true, ""
}

// tierReasoningSourceApproved proves the source side of a plaintext replay.
// The pin's recorded connection is the actual emitter, so it is approved
// explicitly with the resolved source model and its stored merged wire is
// loaded - even when that connection is no longer active and therefore absent
// from the current rotation. The seat's own attempt set is approved too: for a
// concrete resolution that is exactly the recorded connection, while a
// rotation seat requires every eligible candidate. Post-failure rotation is
// covered by the dispatch-attempt guard, not by widening this preflight. A pin
// without a recorded connection keeps the continuation pinned.
func (h *ChatHandler) tierReasoningSourceApproved(ctx context.Context, pin tierPinEntry, source *ModelInfo, policy tierPlaintextReasoningReplayPolicy) bool {
	if !policy.Enabled || source == nil || pin.ConnectionID == "" {
		return false
	}
	if providers.StrictReasoningRemoving(source.Provider) {
		return false
	}
	connData, ok := h.tierRecordedSourceConnection(pin.ConnectionID)
	if !ok || !tierConnectionWirePortable(connData) {
		return false
	}
	family, ok := h.tierProviderWireFamilyConn(ctx, source.Provider, source.Model, connData)
	if !ok || family != tierWireChat {
		return false
	}
	ids, ok := h.tierSeatConnectionIDs(ctx, source)
	if !ok {
		return false
	}
	// The recorded emitter may have gone inactive; approval is about what
	// emitted the history, not about what is eligible now.
	ids = append(ids, pin.ConnectionID)
	return tierReasoningAttemptsApproved(ids, source.Model, policy)
}

// tierRecordedSourceConnection loads the concrete connection the pin recorded,
// active or not. A row that no longer exists cannot be approved.
func (h *ChatHandler) tierRecordedSourceConnection(connectionID string) (*ConnectionData, bool) {
	if h == nil || h.Repo == nil || connectionID == "" {
		return nil, false
	}
	conn, err := h.Repo.GetProviderConnectionByID(connectionID)
	if err != nil || conn == nil {
		return nil, false
	}
	var data ConnectionData
	if json.Unmarshal([]byte(conn.Data), &data) != nil {
		return nil, false
	}
	return &data, true
}

// tierReasoningSeatApproved proves one resolved seat is inside the operator's
// explicit allowlist. A seat without a concrete connection (rotation) is
// approved only when EVERY eligible connection is listed: the next attempt
// could otherwise land on an unapproved account.
func (h *ChatHandler) tierReasoningSeatApproved(ctx context.Context, resolved *ModelInfo, policy tierPlaintextReasoningReplayPolicy) bool {
	if !policy.Enabled || resolved == nil || resolved.Provider == "" {
		return false
	}
	// A nested combo expands to several providers; its first resolved seat is
	// not the whole attempt set, so the narrow policy refuses it rather than
	// approving one member of an unproven pool.
	if len(resolved.ComboModels) > 0 {
		return false
	}
	if providers.StrictReasoningRemoving(resolved.Provider) {
		return false
	}
	ids, ok := h.tierSeatConnectionIDs(ctx, resolved)
	if !ok || len(ids) == 0 {
		return false
	}
	return tierReasoningAttemptsApproved(ids, resolved.Model, policy)
}

// tierReasoningAttemptsApproved requires every connection a seat can attempt to
// approve the same resolved model. The pair is what the operator accepted, not
// the account alone.
func tierReasoningAttemptsApproved(ids []string, model string, policy tierPlaintextReasoningReplayPolicy) bool {
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		if !policy.approvesPair(id, model) {
			return false
		}
	}
	return true
}

// tierReasoningReplayAttemptError is the last gate before a forward. Preflight
// proved the resolved seat set, but dispatch selects one concrete connection
// (and may rotate) later; this checks the actual connection, resolved model and
// merged wire immediately before the request leaves. A non-nil error is
// terminal: the attempt is never forwarded.
func (h *ChatHandler) tierReasoningReplayAttemptError(ctx context.Context, provider, model, connectionID string, connData *ConnectionData) error {
	policy, ok := tierPlaintextReasoningPolicyFrom(ctx)
	if !ok || !tierReasoningReplayContinuation(ctx) {
		return nil
	}
	// This guard authorizes an actual plaintext replay, not a continuation in
	// general. Only canonical reasoning_content is ever replayed; a request
	// that forwards none needs no attempt approval, and an opaque-only
	// continuation (thinking/signature/encrypted without plaintext) stays on
	// the pin. A missing scope cannot prove the absence of reasoning, so it
	// fails closed instead of silently skipping the authorization.
	scope, ok := tierReasoningReplayScopeFrom(ctx)
	if !ok {
		return errors.New("tier-auto: reasoning replay scope is unknown for this request")
	}
	if !scope.Canonical {
		return nil
	}
	// Mixed signed/encrypted reasoning is never replayable, even when the
	// canonical plaintext beside it was admitted: forwarding the body would
	// carry opaque state the destination never produced.
	if scope.Opaque {
		return errors.New("tier-auto: opaque reasoning cannot ride a plaintext reasoning replay")
	}
	// The preflight source check failed, so the emitter this history came from
	// is not authorized. The destination pair below could still be approved by
	// coincidence; it does not make the source legitimate.
	if scope.SourceUnapproved {
		return errors.New("tier-auto: reasoning replay source emitter is not approved")
	}
	if !scope.Approved {
		return errors.New("tier-auto: unapproved reasoning_content cannot be replayed")
	}
	if h.tierReasoningAttemptApproved(ctx, provider, model, connectionID, connData, policy) {
		return nil
	}
	return errors.New("tier-auto: reasoning replay attempt is not approved for this connection/model")
}

// tierReasoningAttemptApproved proves one concrete attempt: the exact
// connection/model pair is allowlisted, the provider does not strip reasoning
// fields, and the merged connection config speaks the portable Chat wire.
func (h *ChatHandler) tierReasoningAttemptApproved(ctx context.Context, provider, model, connectionID string, connData *ConnectionData, policy tierPlaintextReasoningReplayPolicy) bool {
	if !policy.Enabled || connectionID == "" {
		return false
	}
	if providers.StrictReasoningRemoving(provider) {
		return false
	}
	if !policy.approvesPair(connectionID, model) {
		return false
	}
	if connData != nil && !tierConnectionWirePortable(connData) {
		return false
	}
	family, ok := h.tierProviderWireFamilyConn(ctx, provider, model, connData)
	return ok && family == tierWireChat
}

// tierSeatConnectionIDs returns the attempt set the preflight must approve. A
// concrete resolution is exactly that connection: dispatch tries it first and
// can only rotate to a sibling after it fails, which the dispatch-attempt guard
// then refuses before forward. Requiring the whole rotation here would block an
// approved canary because of an unused account it never dials. A seat with no
// concrete resolution can land on any eligible candidate, so all are returned.
func (h *ChatHandler) tierSeatConnectionIDs(ctx context.Context, resolved *ModelInfo) ([]string, bool) {
	if resolved == nil {
		return nil, false
	}
	if resolved.ConnectionID != "" {
		return []string{resolved.ConnectionID}, true
	}
	if h == nil || h.Repo == nil {
		return nil, false
	}
	conns, err := h.Repo.ProviderConnectionsForRequest(ctx, resolved.Provider, true)
	if err != nil {
		return nil, false
	}
	ids := make([]string, 0, len(conns))
	for _, conn := range conns {
		if conn == nil || conn.ID == "" {
			return nil, false
		}
		ids = append(ids, conn.ID)
	}
	return ids, len(ids) > 0
}

// tierResolvedWire proves the wire of an already-resolved seat. When the seat
// carries a concrete connection, the connection's stored lane hints are
// inspected too: a custom JSON endpoint, a Responses apiType or a /responses
// base URL is not a replayable Chat/Messages wire.
func (h *ChatHandler) tierResolvedWire(ctx context.Context, resolved *ModelInfo) (tierWireFamily, bool) {
	if resolved == nil || resolved.Provider == "" {
		return "", false
	}
	var connData *ConnectionData
	switch {
	case resolved.ConnectionID != "":
		// A concrete connection was selected: its row must load and decode.
		// Failing open here would prove the registry wire while the request is
		// about to dial a connection that may speak another one.
		if h == nil || h.Repo == nil {
			return "", false
		}
		conn, err := h.Repo.GetProviderConnectionByID(resolved.ConnectionID)
		if err != nil || conn == nil {
			return "", false
		}
		var data ConnectionData
		if json.Unmarshal([]byte(conn.Data), &data) != nil || !tierConnectionWirePortable(&data) {
			return "", false
		}
		connData = &data
	case h != nil && h.Repo != nil:
		// Rotation may pick any eligible connection later, so every eligible
		// connection has to prove the same wire through its own merged config.
		conns, err := h.Repo.ProviderConnectionsForRequest(ctx, resolved.Provider, true)
		if err != nil {
			return "", false
		}
		var proved tierWireFamily
		for i, conn := range conns {
			if conn == nil {
				return "", false
			}
			var data ConnectionData
			if json.Unmarshal([]byte(conn.Data), &data) != nil || !tierConnectionWirePortable(&data) {
				return "", false
			}
			family, ok := h.tierProviderWireFamilyConn(ctx, resolved.Provider, resolved.Model, &data)
			if !ok {
				return "", false
			}
			if i == 0 {
				proved = family
			} else if family != proved {
				return "", false
			}
		}
		if len(conns) > 0 {
			return proved, true
		}
	}
	return h.tierProviderWireFamilyConn(ctx, resolved.Provider, resolved.Model, connData)
}

// tierConnectionWirePortable rejects a connection whose stored lane hints name
// a wire this policy cannot replay.
func tierConnectionWirePortable(data *ConnectionData) bool {
	if data == nil {
		return true
	}
	if customjson.IsConnection(data.ProviderSpecificData) {
		return false
	}
	if apiType, _ := data.ProviderSpecificData["apiType"].(string); apiType == compatibleAPITypeResponses {
		return false
	}
	return !strings.HasSuffix(strings.TrimRight(data.BaseURL, "/"), "/responses")
}

// tierPortableDestination proves every seat of the destination child speaks the
// same effective wire family as the source. Each seat is resolved through the
// normal model resolver first, so aliases ("ds", "cc") and connection-scoped ids
// become a concrete provider/model instead of being split on "/" raw.
func (h *ChatHandler) tierPortableDestination(ctx context.Context, family tierWireFamily, info *ModelInfo) (bool, string) {
	return h.tierPortableDestinationPolicy(ctx, family, info, tierPlaintextReasoningReplayPolicy{})
}

// tierPortableDestinationPolicy is tierPortableDestination plus the reasoning
// replay authorization. When the policy is enabled every destination seat,
// including every rotation candidate, must resolve inside the connection
// allowlist; an alias in the combo entry does not bypass the check because the
// seat is resolved first.
func (h *ChatHandler) tierPortableDestinationPolicy(ctx context.Context, family tierWireFamily, info *ModelInfo, policy tierPlaintextReasoningReplayPolicy) (bool, string) {
	if info == nil {
		return false, "destination-missing"
	}
	seats := info.ComboModels
	if len(seats) == 0 && info.Provider != "" {
		seats = []string{info.Provider + "/" + info.Model}
	}
	if len(seats) == 0 {
		return false, "destination-empty"
	}
	for _, seat := range seats {
		resolved := h.resolveModelEntry(ctx, seat)
		if resolved == nil || resolved.Provider == "" {
			return false, "destination-seat-unresolved"
		}
		seatFamily, ok := h.tierResolvedWire(ctx, resolved)
		if !ok || seatFamily != family {
			return false, "destination-wire-unproven"
		}
		if policy.Enabled && !h.tierReasoningSeatApproved(ctx, resolved, policy) {
			return false, "destination-reasoning-unapproved"
		}
	}
	return true, ""
}

// tierProviderWireFamily resolves the effective upstream wire of one provider,
// aligned with what dispatch actually does:
//
//   - the executor comes first: a Responses-native upstream or a registered
//     custom executor is refused, because its real branch decisions are not
//     reproducible from model metadata;
//   - an explicit Claude lane is Messages; the plain OpenAI forwarder (or no
//     registered executor) is the only Chat proof;
//   - a dual-wire provider with a ClaudeMessagesURL is refused: the same
//     request can fall onto the Messages lane and have its Chat body converted;
//   - an empty Format proves nothing by itself, and model format metadata is
//     consulted only to reject a Responses target.
//
// A provider with an unknown/custom executor keeps the pin, and a dual-wire
// provider is refused rather than guessed.
//
// tierProviderWireFamily is the provider-only form used by tests and callers
// without a concrete connection.
func (h *ChatHandler) tierProviderWireFamily(ctx context.Context, provider, model string) (tierWireFamily, bool) {
	return h.tierProviderWireFamilyConn(ctx, provider, model, nil)
}

// tierProviderWireFamilyConn is tierProviderWireFamily with the selected
// connection's decoded data, so the resolved config is the merged effective one.
func (h *ChatHandler) tierProviderWireFamilyConn(ctx context.Context, provider, model string, connData *ConnectionData) (tierWireFamily, bool) {
	if provider == "" {
		return "", false
	}
	var cfg *providers.ProviderConfig
	cfgOK := false
	if h != nil {
		if c, err := h.getProviderConfigCtx(ctx, provider, connData); err == nil && c != nil {
			cfg, cfgOK = c, true
		}
	}

	// Metadata is never accepted over the executor. Only two transports are
	// provable in v1: the plain OpenAI forwarder, and an explicit Claude lane.
	if cfgOK && executor.UpstreamSpeaksResponses(provider, model, cfg) {
		return "", false
	}
	if formats, declared := providers.GetModelFormats(provider, model); declared &&
		formats.TargetFormat == providers.FormatOpenAIResponses {
		return "", false
	}
	if cfgOK && cfg.ClaudeMessagesURL != "" {
		// A dual-wire provider may serve this request on the Messages endpoint
		// (fallback_forward picks it from ClaudeMessagesURL and converts a Chat
		// body to Messages). Without an executor-level proof of which lane the
		// client will take, v1 refuses both lanes outright.
		return "", false
	}
	if provider == "claude" || provider == "anthropic" ||
		(cfgOK && (cfg.Format == providers.FormatClaude || cfg.UpstreamIsAnthropic)) {
		return tierWireMessages, true
	}
	if !h.tierExecutorIsPlainOpenAI(provider) {
		// A registered custom executor owns the request shape. Its real branch
		// decisions (e.g. opencode-go's Messages-only model set) cannot be
		// reproduced from model metadata, so v1 refuses instead of guessing.
		return "", false
	}
	if !cfgOK {
		return "", false
	}
	if h.tierProviderIsCustomJSON(provider) {
		return "", false
	}
	switch cfg.Format {
	case providers.FormatOpenAI, "":
		return tierWireChat, true
	default:
		return "", false
	}
}

// tierProviderIsCustomJSON reports a provider node whose connection is a
// custom JSON business API, which has no replayable LLM wire at all. It reads
// the node row only for ids outside the static provider registry.
func (h *ChatHandler) tierProviderIsCustomJSON(provider string) bool {
	if h == nil || h.Repo == nil {
		return false
	}
	if _, known := providers.KnownProviders[provider]; known {
		return false
	}
	_, data, err := h.Repo.GetProviderNodeByID(provider)
	if err != nil || data == nil {
		return false
	}
	return data.APIType == customjson.APIType || tierCustomJSONConfigured(data.CustomJSON)
}

// tierCustomJSONConfigured reports whether a node stores an actual custom JSON
// configuration. The column is a jsontext.Value, so an explicit JSON null
// arrives as the four bytes "null" and a length check alone would read it as a
// configured business API. Only a non-empty, non-null value selects one.
func tierCustomJSONConfigured(raw jsontext.Value) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

// tierExecutorIsPlainOpenAI reports whether dispatch for this provider uses the
// generic OpenAI forwarder. The executor registry stores functions, so the
// identity check is on the function code pointer; a provider with no registered
// executor dispatches the same generic forwarder.
func (h *ChatHandler) tierExecutorIsPlainOpenAI(provider string) bool {
	got := executor.Get(provider)
	plain := executor.Get("openai")
	if plain == nil {
		// No OpenAI executor registered in this process: dispatch is the
		// generic forwarder only when nothing else claimed the provider.
		return got == nil
	}
	if got == nil {
		return true
	}
	return reflect.ValueOf(got).Pointer() == reflect.ValueOf(plain).Pointer()
}

// tierClientWireFamily names the transcript the client sent. Responses stays
// unsupported in this narrow policy: its bridge and server-side references are
// exactly the stateful surface the gate refuses.
func tierClientWireFamily(ctx context.Context, body []byte) (tierWireFamily, bool) {
	switch translator.ClientFormatFrom(ctx) {
	case translator.ClientFormatClaude:
		return tierWireMessages, true
	case translator.ClientFormatResponses:
		return "", false
	}
	if tierLooksResponsesBody(body) {
		return "", false
	}
	return tierWireChat, true
}

func tierLooksResponsesBody(body []byte) bool {
	var raw struct {
		Messages jsontext.Value `json:"messages"`
		Input    jsontext.Value `json:"input"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return false
	}
	return len(raw.Input) > 0 && string(raw.Input) != "null" &&
		(len(raw.Messages) == 0 || string(raw.Messages) == "null")
}

// ---- Portable transcript validation ----

type tierAdaptiveEnvelope struct {
	Messages           []tierAdaptiveMessage `json:"messages"`
	Input              jsontext.Value        `json:"input"`
	PreviousResponseID string                `json:"previous_response_id"`
	Store              *bool                 `json:"store"`
	Conversation       jsontext.Value        `json:"conversation"`
	Prompt             jsontext.Value        `json:"prompt"`
	Tools              []jsontext.Value      `json:"tools"`
	System             jsontext.Value        `json:"system"`
}

type tierAdaptiveMessage struct {
	Role             string         `json:"role"`
	Content          jsontext.Value `json:"content"`
	ToolCallID       string         `json:"tool_call_id"`
	ReasoningContent string         `json:"reasoning_content"`
	Reasoning        string         `json:"reasoning"`
	Signature        string         `json:"signature"`
	EncryptedContent string         `json:"encrypted_content"`
	ExtraContent     jsontext.Value `json:"extra_content"`
	ReasoningDetails jsontext.Value `json:"reasoning_details"`
	FunctionCall     jsontext.Value `json:"function_call"`
	ToolCalls        []struct {
		ID               string         `json:"id"`
		Type             string         `json:"type"`
		Signature        string         `json:"signature"`
		EncryptedContent string         `json:"encrypted_content"`
		ExtraContent     jsontext.Value `json:"extra_content"`
	} `json:"tool_calls"`
}

type tierAdaptiveContentPart struct {
	Type             string         `json:"type"`
	ID               string         `json:"id"`
	ToolUseID        string         `json:"tool_use_id"`
	Text             string         `json:"text"`
	Thinking         string         `json:"thinking"`
	Signature        string         `json:"signature"`
	ThoughtSignature string         `json:"thought_signature"`
	EncryptedContent string         `json:"encrypted_content"`
	Content          jsontext.Value `json:"content"`
}

type tierAdaptiveResponsesItem struct {
	Type             string         `json:"type"`
	Role             string         `json:"role"`
	Content          jsontext.Value `json:"content"`
	CallID           string         `json:"call_id"`
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	Arguments        string         `json:"arguments"`
	Output           jsontext.Value `json:"output"`
	EncryptedContent string         `json:"encrypted_content"`
	Signature        string         `json:"signature"`
}

// tierAdaptivePairState is the ordered call/result ledger. A result must name
// an already-seen call (never the reverse), ids are unique, and every call must
// be resolved before the next assistant call batch.
type tierAdaptivePairState struct {
	calls   map[string]bool
	results map[string]bool
	open    map[string]bool
}

func newTierAdaptivePairState() *tierAdaptivePairState {
	return &tierAdaptivePairState{
		calls:   map[string]bool{},
		results: map[string]bool{},
		open:    map[string]bool{},
	}
}

func (s *tierAdaptivePairState) addCall(id string) (bool, string) {
	if id == "" {
		return false, "missing-tool-call-id"
	}
	if s.calls[id] {
		return false, "duplicate-tool-call-id"
	}
	s.calls[id] = true
	s.open[id] = true
	return true, ""
}

func (s *tierAdaptivePairState) addResult(id string) (bool, string) {
	if id == "" {
		return false, "missing-tool-result-id"
	}
	if s.results[id] {
		return false, "duplicate-tool-result"
	}
	if !s.calls[id] {
		return false, "result-before-call"
	}
	s.results[id] = true
	delete(s.open, id)
	return true, ""
}

func (s *tierAdaptivePairState) complete() (bool, string) {
	if len(s.calls) == 0 && len(s.results) == 0 {
		return false, "no-tool-pair"
	}
	if len(s.open) > 0 {
		return false, "incomplete-tool-batch"
	}
	for id := range s.calls {
		if !s.results[id] {
			return false, "missing-tool-result"
		}
	}
	return true, ""
}

// tierPortableTranscript decides whether the complete history can be replayed
// to another provider without dropping state. It is deliberately strict:
// an unsupported shape is a pin, never a best-effort conversion.
func tierPortableTranscript(body []byte) (bool, string) {
	ok, reason, _ := tierPortableTranscriptPolicy(body, tierPortableReasoningPolicy{})
	return ok, reason
}

// tierPortableReasoningPolicy is the transcript half of plaintext replay:
// AllowPlaintext says the operator opted in and every involved seat is
// approved; Approved is the server-side ledger of reasoning fingerprints the
// gateway already admitted on this pinned turn.
type tierPortableReasoningPolicy struct {
	AllowPlaintext bool
	Approved       map[string]struct{}
}

// tierPortableTranscriptPolicy is tierPortableTranscript plus plaintext
// reasoning replay. It returns the fingerprints it admitted so the caller can
// extend the bounded pin ledger.
//
// Trust boundary: this is operator-authorized plaintext replay, not verified
// provenance. The gateway never claims that client-supplied reasoning was
// produced by a named model; a fingerprint proves only that this gateway
// already admitted the same text on this pin, never that an emitter generated
// it. It admits exactly two classes of plaintext reasoning_content, both on
// assistant messages:
//
//  1. the latest assistant turn of the active pin - operator-authorized client
//     history that the policy treats as belonging to the emitter the pin names
//     without proving it - and
//  2. strings whose fingerprint is already in the server-side pin ledger,
//     meaning this gateway admitted the same text earlier, not that it is
//     authentic or model-generated.
//
// Older, unknown history keeps the pin. The standalone "reasoning" alias is
// never replayed in v1: the outbound normalizer may canonicalize it into
// reasoning_content, so a byte-for-byte round trip is not proven. Structured,
// encrypted, signed or conflicting reasoning is always refused.
func tierPortableTranscriptPolicy(body []byte, reasoning tierPortableReasoningPolicy) (bool, string, []string) {
	var env tierAdaptiveEnvelope
	if json.Unmarshal(body, &env) != nil {
		return false, "unparseable-transcript", nil
	}
	if strings.TrimSpace(env.PreviousResponseID) != "" {
		return false, "previous-response-id", nil
	}
	if env.Store != nil && *env.Store {
		return false, "server-stored-turn", nil
	}
	if tierAdaptiveJSONPresent(env.Conversation) || tierAdaptiveJSONPresent(env.Prompt) {
		return false, "server-side-reference", nil
	}
	for _, tool := range env.Tools {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(tool, &head) != nil {
			return false, "unknown-tool-declaration", nil
		}
		// Claude tools omit type; OpenAI function tools say "function".
		// Anything else (custom, web_search, computer_use, ...) is special.
		if head.Type != "" && head.Type != "function" {
			return false, "special-tool-declaration", nil
		}
	}

	latestAssistant := tierLatestAssistantIndex(env.Messages)
	var admitted []string
	pairs := newTierAdaptivePairState()
	for i, message := range env.Messages {
		if ok, reason, fingerprint := tierAdaptivePortableReasoning(message, i == latestAssistant, reasoning); !ok {
			return false, reason, nil
		} else if fingerprint != "" {
			admitted = append(admitted, fingerprint)
		}
		if tierAdaptiveJSONPresent(message.ExtraContent) || tierAdaptiveJSONPresent(message.ReasoningDetails) ||
			tierAdaptiveJSONPresent(message.FunctionCall) || message.Role == "function" ||
			message.Signature != "" || message.EncryptedContent != "" {
			return false, "reasoning-replay", nil
		}
		if len(message.ToolCalls) > 0 && message.Role != "assistant" {
			return false, "tool-call-wrong-role", nil
		}
		switch message.Role {
		case "assistant":
			if (len(message.ToolCalls) > 0 || tierContentHasToolUse(message.Content)) && len(pairs.open) > 0 {
				return false, "interleaved-tool-batch", nil
			}
			for _, call := range message.ToolCalls {
				if call.Type != "" && call.Type != "function" {
					return false, "special-tool-call", nil
				}
				if tierAdaptiveJSONPresent(call.ExtraContent) || call.Signature != "" || call.EncryptedContent != "" {
					return false, "opaque-tool-metadata", nil
				}
				if ok, reason := pairs.addCall(call.ID); !ok {
					return false, reason, nil
				}
			}
		case "tool":
			if ok, reason := pairs.addResult(message.ToolCallID); !ok {
				return false, reason, nil
			}
		}
		if ok, reason := tierAdaptivePortableContent(message.Content, message.Role, pairs); !ok {
			return false, reason, nil
		}
	}

	if len(env.Input) > 0 && string(env.Input) != "null" {
		var items []tierAdaptiveResponsesItem
		if json.Unmarshal(env.Input, &items) != nil {
			var text string
			if json.Unmarshal(env.Input, &text) != nil {
				return false, "unknown-input-shape", nil
			}
		} else {
			for _, item := range items {
				if item.EncryptedContent != "" || item.Signature != "" {
					return false, "reasoning-replay", nil
				}
				switch item.Type {
				case "message":
					switch item.Role {
					case "user", "assistant", "system", "developer":
					default:
						return false, "unsupported-message-role", nil
					}
					if item.Role == "assistant" && tierContentHasToolUse(item.Content) && len(pairs.open) > 0 {
						return false, "interleaved-tool-batch", nil
					}
					if ok, reason := tierAdaptivePortableContent(item.Content, item.Role, pairs); !ok {
						return false, reason, nil
					}
				case "function_call":
					if ok, reason := pairs.addCall(item.CallID); !ok {
						return false, reason, nil
					}
				case "function_call_output":
					if ok, reason := pairs.addResult(item.CallID); !ok {
						return false, reason, nil
					}
				default:
					// reasoning, custom_tool_call(_output), item_reference,
					// web_search_call, computer_call, ... all carry state or a
					// special tool this policy does not replay.
					return false, "unsupported-item:" + item.Type, nil
				}
			}
		}
	}
	if ok, reason := pairs.complete(); !ok {
		return false, reason, nil
	}
	return true, "", admitted
}

// tierLatestAssistantIndex is the position of the last assistant message, the
// only turn whose plaintext reasoning may be admitted without a prior ledger
// entry. -1 means the transcript has no assistant turn.
func tierLatestAssistantIndex(messages []tierAdaptiveMessage) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			return i
		}
	}
	return -1
}

// tierAdaptivePortableReasoning classifies one message's reasoning fields. It
// returns the admitted fingerprint, if any.
func tierAdaptivePortableReasoning(message tierAdaptiveMessage, latest bool, policy tierPortableReasoningPolicy) (bool, string, string) {
	if message.Reasoning != "" {
		if !policy.AllowPlaintext {
			return false, "reasoning-replay", ""
		}
		if message.ReasoningContent != "" {
			return false, "reasoning-conflicting-aliases", ""
		}
		return false, "reasoning-alias-replay", ""
	}
	if message.ReasoningContent == "" {
		return true, "", ""
	}
	if !policy.AllowPlaintext {
		return false, "reasoning-replay", ""
	}
	if message.Role != "assistant" {
		return false, "reasoning-wrong-role", ""
	}
	// The outbound OpenAI filter prunes an assistant turn that carries neither
	// content nor tool calls. Admitting reasoning there would authorize a
	// string the normalizer then silently drops, so it is refused instead.
	if len(message.ToolCalls) == 0 && !tierContentHasToolUse(message.Content) &&
		strings.TrimSpace(tierContentText(message.Content)) == "" {
		return false, "reasoning-without-content", ""
	}
	fingerprint := tierReasoningFingerprint(message.ReasoningContent)
	if _, approved := policy.Approved[fingerprint]; approved || latest {
		return true, "", fingerprint
	}
	return false, "reasoning-unapproved-history", ""
}

func tierAdaptiveJSONPresent(raw jsontext.Value) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// tierContentHasToolUse reports whether a content value carries a tool_use
// block. It is the message-boundary pre-scan: adding calls inside one assistant
// message is one batch, but starting another assistant tool_use batch while a
// prior one is unresolved is an interleaved transcript.
func tierContentHasToolUse(content jsontext.Value) bool {
	if len(content) == 0 || string(content) == "null" {
		return false
	}
	var text string
	if json.Unmarshal(content, &text) == nil {
		return false
	}
	var parts []tierAdaptiveContentPart
	if json.Unmarshal(content, &parts) != nil {
		var object tierAdaptiveContentPart
		if json.Unmarshal(content, &object) != nil {
			return false
		}
		return object.Type == "tool_use"
	}
	for _, part := range parts {
		if part.Type == "tool_use" {
			return true
		}
	}
	return false
}

// tierAdaptivePortableContent validates one content value, records tool blocks
// in the ordered pair ledger, and enforces the role each block belongs to.
func tierAdaptivePortableContent(content jsontext.Value, role string, pairs *tierAdaptivePairState) (bool, string) {
	if len(content) == 0 || string(content) == "null" {
		return true, ""
	}
	var text string
	if json.Unmarshal(content, &text) == nil {
		return true, ""
	}
	var parts []tierAdaptiveContentPart
	if json.Unmarshal(content, &parts) != nil {
		var object tierAdaptiveContentPart
		if json.Unmarshal(content, &object) != nil {
			return false, "unknown-content-shape"
		}
		parts = []tierAdaptiveContentPart{object}
	}
	for _, part := range parts {
		if part.Thinking != "" || part.Signature != "" || part.ThoughtSignature != "" || part.EncryptedContent != "" {
			return false, "reasoning-replay"
		}
		switch part.Type {
		case "", "text", "input_text", "output_text":
		case "tool_use":
			if role != "assistant" {
				return false, "tool-use-wrong-role"
			}
			if ok, reason := pairs.addCall(part.ID); !ok {
				return false, reason
			}
		case "tool_result":
			if role != "user" && role != "tool" {
				return false, "tool-result-wrong-role"
			}
			if ok, reason := tierAdaptivePortableToolResultContent(part.Content); !ok {
				return false, reason
			}
			if ok, reason := pairs.addResult(part.ToolUseID); !ok {
				return false, reason
			}
		case "thinking", "redacted_thinking":
			return false, "reasoning-replay"
		case "image", "image_url", "file", "document", "audio", "video", "input_audio":
			return false, "media-history"
		default:
			return false, "unsupported-content:" + part.Type
		}
	}
	return true, ""
}

// tierAdaptivePortableToolResultContent validates the nested content of a
// tool_result: text only. Media, provider-local file references and opaque
// blocks are refused because the next provider cannot replay them.
func tierAdaptivePortableToolResultContent(content jsontext.Value) (bool, string) {
	if len(content) == 0 || string(content) == "null" {
		return true, ""
	}
	var text string
	if json.Unmarshal(content, &text) == nil {
		return true, ""
	}
	var parts []tierAdaptiveContentPart
	if json.Unmarshal(content, &parts) != nil {
		var object tierAdaptiveContentPart
		if json.Unmarshal(content, &object) != nil {
			return false, "unknown-tool-result-content"
		}
		parts = []tierAdaptiveContentPart{object}
	}
	for _, part := range parts {
		if part.Thinking != "" || part.Signature != "" || part.ThoughtSignature != "" || part.EncryptedContent != "" {
			return false, "reasoning-replay"
		}
		switch part.Type {
		case "", "text", "input_text", "output_text":
		case "image", "image_url", "file", "document", "audio", "video", "input_audio":
			return false, "tool-result-media"
		default:
			return false, "unsupported-tool-result-content:" + part.Type
		}
		// Recurse: a nested block must satisfy the same text-only rule.
		if tierAdaptiveJSONPresent(part.Content) {
			if ok, reason := tierAdaptivePortableToolResultContent(part.Content); !ok {
				return false, reason
			}
		}
	}
	return true, ""
}
