package chat

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	json "encoding/json/v2"

	"9router/proxy/internal/log"
	"9router/proxy/internal/providers"
	"9router/proxy/internal/thinking"
)

// The optional vision route is deterministic, not a fifth difficulty. When
// tierChildren["vision"] is configured and the CURRENT user turn carries
// image/pdf/video input, that child is selected before the classifier runs.
// DetectRequiredCapabilities scans only the trailing user run, so historical
// media cannot pin a later text turn here; that history is stripped or
// placeholdered downstream when no candidate can serve it.
//
// Audio is deliberately not a trigger: audioInput is a separate lane, and a
// text request that merely mentions an image is still text. The classifier
// keeps its four difficulty labels and can never answer "vision".

// errTierVisionUnavailable is the explicit request-side refusal: the operator
// mapped a vision child, but it is missing, unusable, or has no seat that can
// serve the required media. It is answered as HTTP 400, never by borrowing an
// external capacity pool.
var errTierVisionUnavailable = errors.New("tier-auto: vision tier cannot serve this request")

// tierVisualCapabilityKeys are the input modalities the vision child serves.
var tierVisualCapabilityKeys = []string{"vision", "pdf", "videoInput"}

// tierNeedsVision reports whether the turn carries visual input the optional
// vision child is responsible for. Audio alone does not qualify.
func tierNeedsVision(required map[string]bool) bool {
	for _, capability := range tierVisualCapabilityKeys {
		if required[capability] {
			return true
		}
	}
	return false
}

// applyTierVisionRouting resolves the configured vision child, keeps only the
// seats that can actually serve the request's hard capabilities, and records
// the decision. The child's own strategy and rotation pool survive; the
// caller's model access is checked by resolveTierChild.
func (h *ChatHandler) applyTierVisionRouting(ctx context.Context, prefs providerPreferences, requested, child string, required map[string]bool, pinKey string) (context.Context, tierOutcome, error) {
	out := tierOutcome{}
	childInfo, err := h.resolveTierChild(ctx, prefs, requested, child)
	if err != nil {
		// Access and policy denials keep their typed 403/503 contract. A
		// missing or unusable child is the request's explicit 400 instead of
		// the generic 502 a routing error used to produce.
		var denied *ErrModelNotAllowed
		if errors.As(err, &denied) || IsPolicyUnavailable(err) {
			return ctx, out, err
		}
		return ctx, out, fmt.Errorf("%w: %w", errTierVisionUnavailable, err)
	}
	if err := h.filterTierChildCapabilities(ctx, childInfo, required); err != nil {
		return ctx, out, err
	}
	ctx = withTierRouteSelection(ctx, requested, child)
	if !tierExplicitReasoningFrom(ctx) {
		ctx = h.withTierAutoReasoningForCombo(ctx, requested, tierVision)
	}
	decision := tierDecision{Tier: tierVision, ChildCombo: child, Reason: tierReasonVisionCapability}
	out.Info, out.Decision = childInfo, decision
	if pinKey != "" && len(childInfo.ComboModels) > 0 {
		reasoning, _ := tierAutoReasoningFrom(ctx)
		// Carry the exact entry tierPinSet stored. Reading the pin back would
		// capture whatever a concurrent turn wrote in between, and the
		// successful-dispatch hook would then CAS against the wrong opening.
		opened := h.tierPinSet(pinKey, tierPinEntry{Tier: tierVision, Child: child, Reasoning: reasoning.Level})
		ctx = withTierPinSource(ctx, opened)
	}
	log.Info("combo", "tier-auto vision selected",
		"combo", requested, "child", child, "caps", keysString(required))
	return ctx, out, nil
}

// filterTierChildCapabilities narrows a selected child to seats that satisfy
// every required hard capability. An all-incompatible child is refused here,
// before dispatch, so no unsupported seat can be reached through the child's
// own fallback or rotation.
func (h *ChatHandler) filterTierChildCapabilities(ctx context.Context, info *ModelInfo, required map[string]bool) error {
	if info == nil {
		return fmt.Errorf("%w: no child resolved", errTierVisionUnavailable)
	}
	hard := requiredHardCaps(required)
	if len(hard) == 0 {
		return nil
	}
	kept := h.tierCapableSeats(ctx, info.ComboModels, hard)
	if len(kept) == 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: no seat in %q can serve %s", errTierVisionUnavailable, info.RoutingCombo, keysString(required))
	}
	if len(kept) != len(info.ComboModels) {
		info.ComboModels = kept
		h.setTierChildPrimary(ctx, info, kept)
	}
	return nil
}

// tierCapableSeats keeps the seats whose RESOLVED provider/model capabilities
// cover every hard requirement. It stops as soon as the request is cancelled,
// so a dead client never triggers more catalog work.
func (h *ChatHandler) tierCapableSeats(ctx context.Context, seats []string, hard []string) []string {
	if len(hard) == 0 {
		return seats
	}
	kept := make([]string, 0, len(seats))
	for _, seat := range seats {
		if ctx != nil && ctx.Err() != nil {
			return nil
		}
		if h.tierSeatSatisfies(ctx, seat, hard) {
			kept = append(kept, seat)
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	return kept
}

// tierSeatSatisfies checks one seat through the resolved provider and the live
// catalog of the connection that will actually serve it.
func (h *ChatHandler) tierSeatSatisfies(ctx context.Context, seat string, hard []string) bool {
	info := h.tierSeatInfo(ctx, seat)
	providerID, modelID := "", thinking.StripSuffix(seat)
	if info != nil {
		providerID, modelID = info.Provider, thinking.StripSuffix(info.Model)
		if liveCatalogProviderSuspended(providerID) {
			return false
		}
	}
	caps := providers.GetCapabilitiesForModel(providerID, modelID)
	// Live feeds publish vision among the input modalities. A stated value is
	// authoritative in both directions: VisionKnown distinguishes an explicit
	// false from a field the feed never published, so only the former may deny
	// the static catalog. Feeds do not publish pdf/videoInput, so those stay
	// static; this override never invents another modality.
	if slices.Contains(hard, "vision") {
		if live := h.tierLiveCapabilities(ctx, info, modelID); live != nil && (live.VisionKnown || live.Vision) {
			caps.Vision = live.Vision
		}
		if liveCatalogProviderSuspended(providerID) {
			return false
		}
	}
	for _, capability := range hard {
		if !capabilityFlag(caps, capability) {
			return false
		}
	}
	return true
}

// tierSeatInfo resolves a "provider/model" seat to the provider and connection
// that will serve it, through the request's own memoized resolvers.
func (h *ChatHandler) tierSeatInfo(ctx context.Context, seat string) *ModelInfo {
	if info := h.resolveModelEntry(ctx, seat); info != nil {
		return info
	}
	if slash := strings.IndexByte(seat, '/'); slash > 0 {
		return &ModelInfo{Provider: resolveProviderAlias(seat[:slash]), Model: seat[slash+1:]}
	}
	return nil
}

// tierVisionFeedKey types the request-scoped live-catalog memo.
type tierVisionFeedKey struct{}

type tierVisionFeedMemo struct {
	mu      sync.Mutex
	entries map[string]*tierVisionFeedEntry
}

type tierVisionFeedEntry struct {
	once sync.Once
	caps map[string]*LiveCapabilities
}

// withTierVisionFeedMemo installs one memo per request. It is idempotent, like
// the other request holders, so a nested install keeps the filled map.
func withTierVisionFeedMemo(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(tierVisionFeedKey{}).(*tierVisionFeedMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, tierVisionFeedKey{}, &tierVisionFeedMemo{entries: map[string]*tierVisionFeedEntry{}})
}

func (m *tierVisionFeedMemo) entry(connectionID string) *tierVisionFeedEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[string]*tierVisionFeedEntry{}
	}
	entry := m.entries[connectionID]
	if entry == nil {
		entry = &tierVisionFeedEntry{}
		m.entries[connectionID] = entry
	}
	return entry
}

// tierLiveCapabilities returns the live capability block for one resolved
// seat. The connection is read at most once per provider through the existing
// request memo, and its catalog at most once per connection through the memo
// above; a seat with no pinned connection is only trusted when the provider has
// exactly one, because guessing conns[0] is how a conflicting feed answers for
// the wrong account.
func (h *ChatHandler) tierLiveCapabilities(ctx context.Context, info *ModelInfo, model string) *LiveCapabilities {
	if h == nil || h.Repo == nil || info == nil || info.Provider == "" {
		return nil
	}
	conns, err := h.Repo.ProviderConnectionsForRequest(ctx, info.Provider, true)
	if err != nil || len(conns) == 0 {
		return nil
	}
	conn := pickTierConnection(conns, info.ConnectionID)
	if conn == nil {
		return nil
	}
	return h.tierLiveFeed(ctx, conn)[model]
}

// pickTierConnection uses the resolved connection id exactly. With no pinned
// id it refuses to choose between several accounts, and accepts the single one.
func pickTierConnection(conns []*ProviderConnection, connectionID string) *ProviderConnection {
	if connectionID != "" {
		for _, conn := range conns {
			if conn != nil && conn.ID == connectionID {
				return conn
			}
		}
		return nil
	}
	if len(conns) == 1 {
		return conns[0]
	}
	return nil
}

// tierLiveFeed resolves one connection's live vision capabilities. A cold
// catalog is fetched only for routing proof, not for the /v1/models listing.
func (h *ChatHandler) tierLiveFeed(ctx context.Context, conn *ProviderConnection) map[string]*LiveCapabilities {
	if ctx == nil || ctx.Err() != nil || conn == nil || liveCatalogProviderSuspended(conn.Provider) {
		return nil
	}
	resolve := func() map[string]*LiveCapabilities {
		var connData ConnectionData
		if conn.Data != "" && json.Unmarshal([]byte(conn.Data), &connData) != nil {
			return nil
		}
		if pinnedEnabledModels(&connData) || !hasLiveCatalogResolver(conn.Provider) {
			return nil
		}
		models := h.resolveLiveCatalog(ctx, conn, &connData, conn.Provider)
		if len(models) == 0 {
			models = h.refreshTierLiveCatalog(ctx, conn, &connData)
		}
		if len(models) == 0 || ctx.Err() != nil {
			return nil
		}
		out := make(map[string]*LiveCapabilities, len(models))
		for _, live := range models {
			if live.Capabilities != nil {
				out[live.ID] = live.Capabilities
			}
		}
		return out
	}
	memo, _ := ctx.Value(tierVisionFeedKey{}).(*tierVisionFeedMemo)
	if memo == nil {
		return resolve()
	}
	entry := memo.entry(conn.ID)
	entry.once.Do(func() { entry.caps = resolve() })
	return entry.caps
}

// setTierChildPrimary keeps ModelInfo's primary fields describing the seat
// that will lead dispatch after filtering. A removed first member must not
// leave a stale provider/model behind for context limits or headers.
func (h *ChatHandler) setTierChildPrimary(ctx context.Context, info *ModelInfo, seats []string) {
	if info == nil || len(seats) == 0 {
		return
	}
	if first := h.resolveModelEntry(ctx, seats[0]); first != nil {
		info.Provider, info.Model, info.ConnectionID = first.Provider, first.Model, first.ConnectionID
	}
}
