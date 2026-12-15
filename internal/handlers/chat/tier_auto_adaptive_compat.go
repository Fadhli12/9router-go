package chat

import (
	"context"
	"errors"
	"fmt"

	"9router/proxy/internal/log"
)

// Selective compatible fallback is an opt-in extension of the adaptive
// tool-boundary policy (tierContinuationPolicy="reclassify-portable" plus
// tierSelectiveFallback="compatible-only"). The strict policy refuses a whole
// destination child as soon as one of its seats cannot carry the transcript;
// the selective policy keeps the seats that can and drops the rest. It never
// adds a seat, a provider or a pool: the child's own configured members are the
// only candidates, each resolved canonically through the normal model resolver.
//
// Zero compatible seats is still a pin. The policy never forces a
// cross-protocol conversion to keep a switch alive, and it never recovers into
// another tier after the switch: the selected child's own pool and connection
// rotation are the whole scope.
//
// At dispatch the same policy restricts the concrete connections of that
// candidate before affinity, pool caps or rotation can pick one: a connection
// must prove the effective wire of the turn, and when canonical plaintext
// reasoning is being replayed it must be the exact approved connection/model
// pair. A pinned (non-switched) continuation never carries that restriction.

// tierAdaptiveConnectionFilter is installed only on a switched adaptive
// candidate. Family is the wire both the pinned emitter and the destination
// seats proved; Replay says the transcript carries canonical plaintext
// reasoning, so only an exactly approved connection/model pair may dial it.
type tierAdaptiveConnectionFilter struct {
	Family tierWireFamily
	Replay bool
	Policy tierPlaintextReasoningReplayPolicy
}

type tierAdaptiveConnectionFilterKey struct{}

func withTierAdaptiveConnectionFilter(ctx context.Context, filter tierAdaptiveConnectionFilter) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, tierAdaptiveConnectionFilterKey{}, filter)
}

func tierAdaptiveConnectionFilterFrom(ctx context.Context) (tierAdaptiveConnectionFilter, bool) {
	if ctx == nil {
		return tierAdaptiveConnectionFilter{}, false
	}
	filter, ok := ctx.Value(tierAdaptiveConnectionFilterKey{}).(tierAdaptiveConnectionFilter)
	return filter, ok
}

// tierSelectiveDestinationSeats filters one resolved child to the seats that
// can carry this continuation. Every seat is resolved canonically first (an
// alias in the combo entry is never compared as raw text), then must prove:
//
//   - the effective upstream wire family matches the pinned emitter's;
//   - every required hard capability is covered by the resolved seat;
//   - when canonical plaintext reasoning is replayed, at least one connection
//     the seat can attempt holds the exact approved model pair. The dispatch
//     connection filter is what narrows the attempt to that pair; approving the
//     seat here without it would let rotation dial an unapproved account.
//
// It returns the surviving seats in their original order and a diagnostic
// reason when none survive. It never widens the child.
func (h *ChatHandler) tierSelectiveDestinationSeats(ctx context.Context, family tierWireFamily, info *ModelInfo, body []byte, replay bool, policy tierPlaintextReasoningReplayPolicy) ([]string, string) {
	if info == nil {
		return nil, "destination-missing"
	}
	seats := info.ComboModels
	if len(seats) == 0 && info.Provider != "" {
		seats = []string{info.Provider + "/" + info.Model}
	}
	if len(seats) == 0 {
		return nil, "destination-empty"
	}
	hard := requiredHardCaps(DetectRequiredCapabilities(body))
	kept := make([]string, 0, len(seats))
	for _, seat := range seats {
		resolved := h.resolveModelEntry(ctx, seat)
		if resolved == nil || resolved.Provider == "" {
			continue
		}
		seatFamily, ok := h.tierResolvedWire(ctx, resolved)
		if !ok || seatFamily != family {
			continue
		}
		if len(hard) > 0 && !h.tierSeatSatisfies(ctx, seat, hard) {
			continue
		}
		if replay && !h.tierSeatHasApprovedAttempt(ctx, resolved, policy) {
			continue
		}
		kept = append(kept, seat)
	}
	if len(kept) == 0 {
		return nil, "destination-no-compatible-seat"
	}
	return kept, ""
}

// tierSeatHasApprovedAttempt reports whether at least one connection the seat
// can attempt holds the exact approved model pair. Requiring every candidate
// here would throw away a multi-account seat because of a standby account it
// never dials; the dispatch connection filter is what guarantees the standby is
// never dialled, and the final attempt guard refuses it if the filter is
// bypassed.
func (h *ChatHandler) tierSeatHasApprovedAttempt(ctx context.Context, resolved *ModelInfo, policy tierPlaintextReasoningReplayPolicy) bool {
	if !policy.Enabled {
		return false
	}
	ids, ok := h.tierSeatConnectionIDs(ctx, resolved)
	if !ok || len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		if policy.approvesPair(id, resolved.Model) {
			return true
		}
	}
	return false
}

// errTierAdaptiveNoSafeConnection is the terminal verdict of the dispatch
// connection filter. It is fail-closed on purpose: when the filtered pool is
// empty the turn must not fall back to an unproven account or to another tier.
var errTierAdaptiveNoSafeConnection = errors.New("tier-auto: no connection in the selected pool can carry this continuation")

// tierAdaptiveConnectionSafe reports whether one concrete connection may dial
// this model under the installed filter. Without a filter it is a no-op, so
// every ordinary request and every pinned continuation keeps its old
// semantics.
func (h *ChatHandler) tierAdaptiveConnectionSafe(ctx context.Context, provider, model, connectionID string, data *ConnectionData) bool {
	filter, ok := tierAdaptiveConnectionFilterFrom(ctx)
	if !ok {
		return true
	}
	if !tierConnectionWirePortable(data) {
		return false
	}
	family, proved := h.tierProviderWireFamilyConn(ctx, provider, model, data)
	if !proved || family != filter.Family {
		return false
	}
	if filter.Replay && (!filter.Policy.Enabled || !filter.Policy.approvesPair(connectionID, model)) {
		return false
	}
	return true
}

// restrictTierAdaptiveConnections applies the dispatch filter to the eligible
// pool before affinity, pool caps or rotation can choose from it. The kept
// slice preserves the caller's order, so the child's own strategy still
// decides among the safe candidates.
func (h *ChatHandler) restrictTierAdaptiveConnections(ctx context.Context, provider, model string, connections []*ProviderConnection) ([]*ProviderConnection, error) {
	if _, ok := tierAdaptiveConnectionFilterFrom(ctx); !ok {
		return connections, nil
	}
	kept := make([]*ProviderConnection, 0, len(connections))
	for _, conn := range connections {
		if conn == nil {
			continue
		}
		data, ok := parseConnectionData(conn.Data)
		if !ok {
			continue
		}
		if h.tierAdaptiveConnectionSafe(ctx, provider, model, conn.ID, &data) {
			kept = append(kept, conn)
		}
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("%w: provider %s model %s", errTierAdaptiveNoSafeConnection, provider, model)
	}
	log.Info("combo", "tier-auto adaptive connection pool restricted",
		"provider", provider, "model", model, "eligible", len(connections), "kept", len(kept))
	return kept, nil
}
