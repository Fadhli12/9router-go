package chat

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"slices"
	"sort"
	"strings"

	"9router/proxy/internal/log"
	"9router/proxy/internal/providers"
)

func isRetryableComboError(ue *upstreamError) bool {
	if ue == nil {
		return false
	}
	if ue.StatusCode >= 400 && ue.StatusCode < 500 &&
		ue.StatusCode != http.StatusTooManyRequests &&
		!providers.FreePiIsConcurrentSessionCode(ue.Body) {
		return false
	}
	return true
}

// isRequestScopedComboError reports whether the failure is about the request
// rather than about the account. Advancing to the next member is still worth
// trying — another provider may accept what this one rejected — but when every
// member refuses, the first such refusal is the only failure that tells the
// client what to change, so it is the one to return.
//
// The carve-outs are the statuses whose verdict is about the credential or the
// quota, not the request: the combo's effective trigger set lists them (the
// global default is providers.RetryableStatusCodes), so the remaining
// connections of that account must still be tried, and a later member's 5xx
// must stay the answer when none of them can serve. Re-sending a true
// request-scoped 4xx to those connections cannot help: the request is what
// was rejected. triggers is the combo's resolved set (comboFallbackTriggerSet);
// a nil map reads every 4xx as request-scoped.
func isRequestScopedComboError(ue *upstreamError, triggers map[int]bool) bool {
	if ue == nil || ue.StatusCode < 400 || ue.StatusCode >= 500 {
		return false
	}
	// free-pi's `concurrent_session` is a 409 whose verdict is about the
	// ACCOUNT'S capacity, not about the request: the account already holds its
	// maximum number of live sessions, so another account can serve this exact
	// request unchanged. Treating it as request-scoped ended the pass and
	// returned the conflict to the client, which is why a second free-pi account
	// never picked up a mid-conversation switch. Keyed on the envelope `code`
	// rather than the status: 409 is a generic conflict and only this provider's
	// session code means "try another account".
	if ue.StatusCode == http.StatusConflict && providers.FreePiIsConcurrentSessionCode(ue.Body) {
		return false
	}
	return !triggers[ue.StatusCode]
}

// noteRequestScoped records the pass's first request-scoped refusal when ue is
// one and none was recorded yet. The first wins: later members are a different
// provider's opinion about the same request, and a 5xx from one of them says
// nothing a client could act on.
func noteRequestScoped(slot **upstreamError, ue *upstreamError, triggers map[int]bool) {
	if *slot == nil && isRequestScopedComboError(ue, triggers) {
		*slot = ue
	}
}

// comboFallbackTriggerSet resolves the effective fallback trigger set for the
// combo a request addresses by name: the combo's stored per-combo status
// codes when it carries one, else the global providers.RetryableStatusCodes
// map. A read failure fails open to the global map — the override is an
// operator steer, not a gate.
func (h *ChatHandler) comboFallbackTriggerSet(ctx context.Context, comboName string) map[int]bool {
	if h.Repo == nil || comboName == "" {
		return providers.RetryableStatusCodes
	}
	raw, err := h.Repo.ComboFallbackStatusCodesByName(ctx, comboName)
	if err != nil {
		return providers.RetryableStatusCodes
	}
	return providers.FallbackTriggerSet(raw)
}

func (h *ChatHandler) comboFallbackCombos(ctx context.Context, comboName string) []string {
	if h.Repo == nil || comboName == "" {
		return nil
	}
	settings := h.settingsForRequest(ctx)
	if settings == nil {
		log.Warn("combo", "comboFallbackCombos settings row unreadable for this request")
		return nil
	}
	cfg, ok := settings.ComboStrategies[comboName]
	log.Info("combo", "comboFallbackCombos check", "comboName", comboName, "ok", ok, "fallbackCombos", cfg.FallbackCombos)
	if !ok {
		return nil
	}
	return cfg.FallbackCombos
}

// detectNewTurn reports whether the request body starts a new conversation
// turn. A turn boundary is the most recent plain-text user message; a request
// whose last user-type message is a tool result continues the current turn,
// and the combo must not switch providers mid-turn (Gemini thinking models
// require a thought_signature on every current-turn functionCall, which only
// the model that made the call can provide).
func detectNewTurn(body []byte) bool {
	var req struct {
		Messages []struct {
			Role    string         `json:"role"`
			Content jsontext.Value `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return true
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		msg := req.Messages[i]
		if msg.Role == "tool" {
			return false
		}
		if msg.Role != "user" {
			continue
		}
		return contentHasText(msg.Content)
	}
	return true
}

// contentHasText reports whether OpenAI message content contains plain text.
func contentHasText(content jsontext.Value) bool {
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return s != ""
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(content, &parts); err == nil {
		for _, p := range parts {
			if p.Text != "" {
				return true
			}
		}
	}
	return false
}

// DetectRequiredCapabilities extracts the capabilities a request needs.
//
// Modalities (vision/pdf/audioInput/videoInput) are scanned only on the current
// user turn — the trailing run after the last assistant/model message, which
// may span several messages. Media in older turns must not pin the combo to a
// vision model; that history is stripped or placeholdered downstream.
// "tools" is request-wide because it lives in the top-level tools array.
//
// An incomplete bounded scan is reported by detectRequiredCapabilities and
// validateCapabilityScan; this legacy entry point keeps the partial map for
// callers that do not route. Routing callers must validate first.
//
// Port of upstream detectRequiredCapabilities (open-sse/services/combo.js).
func DetectRequiredCapabilities(body []byte) map[string]bool {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return map[string]bool{}
	}
	return DetectRequiredCapabilitiesMap(m)
}

// DetectRequiredCapabilitiesMap is DetectRequiredCapabilities over an
// already-decoded body. It only reads the map, so the request path can share
// its single decode instead of paying a second one here (body_decode.go).
func DetectRequiredCapabilitiesMap(m map[string]any) map[string]bool {
	required, _ := detectRequiredCapabilitiesMap(m)
	return required
}

// validateCapabilityScan reports whether the bounded structural scan proved
// the request complete. It returns a *CapabilityScanIncompleteError when the
// depth cap or node budget was exhausted; callers that select a model or
// dispatch MUST call it first and answer HTTP 400 on error. A malformed body
// is not this check's concern (it returns nil) because the request parser
// rejects it later.
func validateCapabilityScan(body []byte) error {
	_, err := detectRequiredCapabilities(body)
	return err
}

// detectRequiredCapabilities is DetectRequiredCapabilities plus the bounded
// walk's verdict. State is local to the call: no global scan state.
func detectRequiredCapabilities(body []byte) (map[string]bool, error) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return map[string]bool{}, nil
	}
	return detectRequiredCapabilitiesMap(m)
}

// detectRequiredCapabilitiesMap is the bounded structural scan over an
// already-decoded body. Routing callers must inspect its error (see
// validateCapabilityScan); DetectRequiredCapabilitiesMap discards it for the
// legacy entry point.
func detectRequiredCapabilitiesMap(m map[string]any) (map[string]bool, error) {
	required := make(map[string]bool)
	if m == nil {
		return required, nil
	}

	// OpenAI / Claude / Hermes / Ollama.
	for _, msg := range trailingUserItems(m["messages"]) {
		if err := scanMessageChecked(msg, required); err != nil {
			return required, err
		}
	}
	// Responses API: message items carry content, while function_call_output
	// items carry their payload under output. scanMessage walks both.
	for _, item := range trailingUserItems(m["input"]) {
		if err := scanMessageChecked(item, required); err != nil {
			return required, err
		}
	}
	// Gemini / Antigravity.
	contents, _ := m["contents"].([]any)
	if len(contents) == 0 {
		if req, ok := m["request"].(map[string]any); ok {
			contents, _ = req["contents"].([]any)
		}
	}
	for _, c := range trailingUserItems(contents) {
		if err := scanContentBlocksChecked(itemParts(c), required); err != nil {
			return required, err
		}
	}

	if tools, ok := m["tools"].([]any); ok {
		for _, t := range tools {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			// Three spellings of one tool declaration, because three
			// surfaces reach this loop: the OpenAI wrapper
			// ({"type":"function","function":{...}}), Gemini's
			// functionDeclarations, and the native Anthropic Messages
			// shape ({"name":...,"input_schema":{...}}) Claude Code
			// sends on /v1/messages. A detector that only knew the first
			// left the whole requirement unarmed on that surface, so a
			// steered request passed every candidate there.
			if tm["type"] == "function" || tm["function"] != nil ||
				tm["functionDeclarations"] != nil || tm["name"] != nil ||
				tm["input_schema"] != nil {
				required["tools"] = true
				break
			}
		}
	}

	return required, nil
}

// isAssistantRole reports whether a message is a model turn, which ends the
// current user run.
func isAssistantRole(role string) bool {
	return role == "assistant" || role == "model"
}

// trailingUserItems returns the trailing run of items after the last
// assistant/model entry — the current user turn. It may span several messages
// (text + image split across blocks).
func trailingUserItems(arr any) []any {
	list, ok := arr.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	i := len(list) - 1
	for i >= 0 {
		role := ""
		if m, ok := list[i].(map[string]any); ok {
			role, _ = m["role"].(string)
		}
		if isAssistantRole(role) {
			break
		}
		i--
	}
	return list[i+1:]
}

// itemParts reads a Gemini content entry's parts field.
func itemParts(item any) any {
	if m, ok := item.(map[string]any); ok {
		return m["parts"]
	}
	return nil
}

// Bounds for the structural media walk. A request body is client-supplied, so
// recursion through nested tool-output containers must be bounded: a
// pathological payload can nest content arrays arbitrarily deep or fan out
// into thousands of blocks. The depth cap is generous for the protocol's real
// nesting (block -> tool_result -> block -> ...) and the node budget caps total
// work per top-level scan. Exhausting either is reported, never silently
// treated as "no media": an incomplete scan cannot prove the request is text.
const (
	mediaScanMaxDepth = 8
	mediaScanMaxNodes = 1024
)

// Reasons a bounded scan stopped before proving the payload complete.
const (
	scanIncompleteDepth = "depth"
	scanIncompleteNodes = "nodes"
)

// CapabilityScanIncompleteError is the typed refusal for a payload the bounded
// structural walk could not finish. Callers that route or dispatch must refuse
// the request (HTTP 400) instead of treating the partial result as complete.
type CapabilityScanIncompleteError struct {
	Reason string
}

func (e *CapabilityScanIncompleteError) Error() string {
	switch e.Reason {
	case scanIncompleteDepth:
		return "capability scan incomplete: maximum structural depth exceeded"
	case scanIncompleteNodes:
		return "capability scan incomplete: structural node budget exhausted"
	default:
		return "capability scan incomplete"
	}
}

// mediaScan is one bounded walk over a message's structural media carriers.
// It recurses only through recognized container fields (content, output,
// parts) and never parses a plain string as JSON, so tool text that merely
// quotes a data URI stays text.
type mediaScan struct {
	required         map[string]bool
	nodes            int
	incomplete       bool
	incompleteReason string
}

// markIncomplete records the first reason the walk could not finish.
func (s *mediaScan) markIncomplete(reason string) {
	if s.incomplete {
		return
	}
	s.incomplete = true
	s.incompleteReason = reason
}

// scanError reports the typed refusal when the walk was incomplete.
func (s *mediaScan) scanError() error {
	if s == nil || !s.incomplete {
		return nil
	}
	return &CapabilityScanIncompleteError{Reason: s.incompleteReason}
}

// visit charges one node against the budget and enforces the depth cap.
func (s *mediaScan) visit(depth int) bool {
	if s == nil || s.incomplete {
		return false
	}
	if depth > mediaScanMaxDepth {
		s.markIncomplete(scanIncompleteDepth)
		return false
	}
	if s.nodes >= mediaScanMaxNodes {
		s.markIncomplete(scanIncompleteNodes)
		return false
	}
	s.nodes++
	return true
}

// scanMessage checks one message for capability requirements, covering the
// shapes that carry media outside the standard content array. It discards an
// incomplete-scan error; routing callers use scanMessageChecked or
// validateCapabilityScan instead.
func scanMessage(msg any, required map[string]bool) {
	_ = scanMessageChecked(msg, required)
}

// scanMessageChecked is scanMessage with the bounded-walk verdict.
func scanMessageChecked(msg any, required map[string]bool) error {
	m, ok := msg.(map[string]any)
	if !ok {
		return nil
	}
	s := &mediaScan{required: required}

	// Ollama / Hermes images array.
	if images, ok := m["images"].([]any); ok && len(images) > 0 {
		required["vision"] = true
	}

	// Vercel AI SDK / Hermes attachments / experimental_attachments.
	attachments, _ := m["experimental_attachments"].([]any)
	if len(attachments) == 0 {
		attachments, _ = m["attachments"].([]any)
	}
	for _, raw := range attachments {
		att, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		mime := firstString(att, "contentType", "mediaType")
		if mime == "" {
			if url, ok := att["url"].(string); ok {
				mime = dataURIMime(url)
			}
		}
		if mime != "" {
			addByMime(required, mime)
		} else if att["url"] != nil || att["data"] != nil {
			required["vision"] = true
		}
	}

	// Direct message-level modality properties.
	if m["image_url"] != nil || m["image"] != nil {
		required["vision"] = true
	}
	if m["audio_url"] != nil || m["audio"] != nil {
		required["audioInput"] = true
	}

	// Walk the structural carriers. Plain string content is text on every
	// role and is never searched for a data URI: a message that quotes one is
	// prose, not media. Media counts only when a protocol-defined block or
	// attachment declares it.
	s.block(m, 0)
	return s.scanError()
}

// block checks one structural node and recurses into the containers the
// protocols define for nested content.
func (s *mediaScan) block(raw any, depth int) {
	b, ok := raw.(map[string]any)
	if !ok || !s.visit(depth) {
		return
	}
	typ, _ := b["type"].(string)
	switch typ {
	case "image_url", "image", "input_image":
		s.required["vision"] = true
	case "input_audio", "audio_url", "audio":
		s.required["audioInput"] = true
	case "input_video", "video_url", "video":
		s.required["videoInput"] = true
	case "file", "document", "input_file":
		// Infer the modality from every embedded mime; fall back to pdf only
		// when no carrier states one.
		mimes := fileBlockMimes(b)
		if len(mimes) == 0 {
			s.required["pdf"] = true
		}
		for _, mime := range mimes {
			addByMime(s.required, mime)
		}
	}

	// Gemini parts carry a mime on inlineData / fileData.
	if inner, ok := b["inlineData"].(map[string]any); ok {
		addByMime(s.required, stringOf(inner, "mimeType"))
	}
	if inner, ok := b["fileData"].(map[string]any); ok {
		addByMime(s.required, stringOf(inner, "mimeType"))
	}

	// Recognized containers only: Anthropic tool_result.content, Responses
	// function_call_output.output, and message/part arrays. A string payload
	// is text and is never parsed as JSON here.
	s.blocks(b["content"], depth+1)
	s.blocks(b["output"], depth+1)
	s.blocks(b["parts"], depth+1)
}

// blocks walks a content array (or one block object) within the same budget.
func (s *mediaScan) blocks(content any, depth int) {
	if s == nil || s.incomplete {
		return
	}
	if depth > mediaScanMaxDepth {
		switch v := content.(type) {
		case []any:
			if len(v) > 0 {
				s.markIncomplete(scanIncompleteDepth)
			}
		case map[string]any:
			s.markIncomplete(scanIncompleteDepth)
		}
		return
	}
	switch v := content.(type) {
	case []any:
		for _, item := range v {
			if s.incomplete {
				return
			}
			if s.nodes >= mediaScanMaxNodes {
				s.markIncomplete(scanIncompleteNodes)
				return
			}
			s.block(item, depth)
		}
	case map[string]any:
		s.block(v, depth)
	}
}

// scanContentBlocks walks a content array with a fresh bounded scan. It
// discards an incomplete-scan error; routing callers use
// scanContentBlocksChecked or validateCapabilityScan instead.
func scanContentBlocks(content any, required map[string]bool) {
	_ = scanContentBlocksChecked(content, required)
}

// scanContentBlocksChecked is scanContentBlocks with the bounded-walk verdict.
func scanContentBlocksChecked(content any, required map[string]bool) error {
	s := &mediaScan{required: required}
	s.blocks(content, 0)
	return s.scanError()
}

// fileBlockMimes returns every mime a file block states across its payload
// carriers. One block can carry several (a top-level file_data plus a nested
// file.file_data), and different translators read different ones, so no single
// carrier is globally authoritative: the union keeps every modality any reader
// could serve. Each carrier is decided on its own, so one carrier's URI cannot
// suppress another carrier's metadata.
func fileBlockMimes(b map[string]any) []string {
	var mimes []string
	add := func(carrier map[string]any) {
		for _, mime := range carrierMimes(carrier) {
			mimes = appendMime(mimes, mime)
		}
	}
	add(b)
	add(nestedMap(b, "file"))
	add(nestedMap(b, "source"))
	if ia := nestedMap(b, "input_audio"); ia != nil {
		if own := carrierMimes(ia); len(own) > 0 {
			for _, mime := range own {
				mimes = appendMime(mimes, mime)
			}
		} else if format := stringOf(ia, "format"); format != "" {
			mimes = appendMime(mimes, "audio/"+format)
		}
	}
	return mimes
}

// carrierMimes returns every mime one payload carrier states. A carrier
// carrying data URIs reports all of them (file_data and data can disagree).
// Declared metadata is used only when the carrier owns a raw payload or a
// reference: a container that merely declares a mime about a nested object must
// not arm that modality for itself.
func carrierMimes(m map[string]any) []string {
	if m == nil {
		return nil
	}
	var mimes []string
	for _, key := range []string{"file_data", "file_url", "data"} {
		if data := stringOf(m, key); data != "" {
			mimes = appendMime(mimes, dataURIMime(data))
		}
	}
	if len(mimes) > 0 {
		return mimes
	}
	if !carrierOwnsPayload(m) {
		return nil
	}
	for _, key := range []string{"mime_type", "media_type", "contentType"} {
		if mime := stringOf(m, key); mime != "" {
			return []string{mime}
		}
	}
	return nil
}

// carrierOwnsPayload reports whether m carries its own payload bytes or a
// reference, rather than only declaring metadata about a nested object.
func carrierOwnsPayload(m map[string]any) bool {
	for _, key := range []string{"file_data", "file_url", "data", "file_id", "url"} {
		if stringOf(m, key) != "" {
			return true
		}
	}
	return false
}

// nestedMap returns m[key] when it is a JSON object, else nil.
func nestedMap(m map[string]any, key string) map[string]any {
	nested, _ := m[key].(map[string]any)
	return nested
}

// appendMime adds a non-empty mime once, preserving discovery order.
func appendMime(mimes []string, mime string) []string {
	if mime == "" || slices.Contains(mimes, mime) {
		return mimes
	}
	return append(mimes, mime)
}

// addByMime maps a mime type to its capability. An empty or unknown mime is
// ignored so an unrelated content type does not pin the combo.
func addByMime(required map[string]bool, mime string) {
	mime = strings.ToLower(strings.TrimSpace(mime))
	if base, _, ok := strings.Cut(mime, ";"); ok {
		mime = strings.TrimSpace(base)
	}
	switch {
	case mime == "":
		return
	case strings.HasPrefix(mime, "image/"):
		required["vision"] = true
	case mime == "application/pdf":
		required["pdf"] = true
	case strings.HasPrefix(mime, "audio/"):
		required["audioInput"] = true
	case strings.HasPrefix(mime, "video/"):
		required["videoInput"] = true
	}
}

// dataURIMime extracts the mime from a "data:<mime>;base64,..." URL.
func dataURIMime(url string) string {
	rest, ok := strings.CutPrefix(url, "data:")
	if !ok {
		return ""
	}
	mime, _, ok := strings.Cut(rest, ",")
	if !ok {
		return ""
	}
	mime, _, _ = strings.Cut(mime, ";")
	return strings.ToLower(strings.TrimSpace(mime))
}

// firstString returns the first key that holds a string value.
func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := stringOf(m, k); v != "" {
			return v
		}
	}
	return ""
}

// stringOf reads a string field, returning "" when absent or another type.
func stringOf(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// ReorderByCapabilities stably floats models satisfying constraints to the
// front. Never drops a model, so the fallback chain stays intact.
//
// Tier 0: satisfies all hard AND all soft capabilities.
// Tier 1: satisfies every hard capability.
// Tier 2: the rest.
//
// Port of upstream reorderByCapabilities (open-sse/services/combo.js).
func ReorderByCapabilities(comboModels []string, required map[string]bool) []string {
	return reorderByCapabilities(comboModels, required, nil)
}

// reorderComboByCapabilities is ReorderByCapabilities with the request's
// provider-node map, so a custom node's seat resolves to that node's id —
// the spelling its declared capabilities (caps overrides, custom-model caps)
// are stored under — instead of its display prefix, which no table knows.
// prefixToNode maps a display prefix to the node id; nil keeps the alias-only
// resolution of ReorderByCapabilities.
func (h *ChatHandler) reorderComboByCapabilities(comboModels []string, required map[string]bool) []string {
	prefixToNode, err := h.nodePrefixToIDMap()
	if err != nil {
		// The node namespace is a nice-to-have for ordering: failing the
		// reorder over an unreadable node table would break routing, and
		// the alias-only resolution still answers every registry entry.
		log.Warn("combo", "provider node prefixes unavailable for capability reorder", "error", err)
		prefixToNode = nil
	}
	return reorderByCapabilities(comboModels, required, prefixToNode)
}

func reorderByCapabilities(comboModels []string, required map[string]bool, prefixToNode map[string]string) []string {
	if len(required) == 0 || len(comboModels) <= 1 {
		return comboModels
	}

	hard := requiredHardCaps(required)
	soft := make([]string, 0, len(required))
	for cap := range required {
		if !slices.Contains(adapterCapabilityKeys, cap) {
			soft = append(soft, cap)
		}
	}

	tier := make(map[string]int, len(comboModels))
	order := make([]string, len(comboModels))
	for i, m := range comboModels {
		tier[m] = capabilityTier(m, hard, soft, prefixToNode)
		order[i] = m
	}

	sort.SliceStable(order, func(i, j int) bool { return tier[order[i]] < tier[order[j]] })
	return order
}

// capabilityTier scores one model entry: 0 covers hard+soft, 1 covers hard
// only, 2 covers neither.
//
// A seat that dispatches through a custom provider node always scores 0.
// The capability tables are keyed by registry provider and model name, so
// for a custom node a missing flag (vision, tools, …) is absence of
// knowledge, not a declaration of incapability — the node's upstream may
// serve the capability today and the tables would still read false. Tiering
// that absence as 2 silently demoted every custom seat behind any registry
// member that declares the capability, overriding the operator's fallback
// order on every image/tool request even though the custom upstream answers
// fine when reached. The seat keeps its operator-arranged position in both
// directions: a custom seat declaring the capability is not promoted either,
// it is already where the fallback chain puts it. Registry seats keep the
// full 0/1/2 scoring, so a known text-only built-in still sinks behind a
// known-capable one.
func capabilityTier(modelEntry string, hard, soft []string, prefixToNode map[string]string) int {
	if isCustomNodeEntry(modelEntry, prefixToNode) {
		return 0
	}
	caps := modelEntryCapsMapped(modelEntry, prefixToNode)
	for _, c := range hard {
		if !capabilityFlag(caps, c) {
			return 2
		}
	}
	for _, c := range soft {
		if !capabilityFlag(caps, c) {
			return 1
		}
	}
	return 0
}

// isCustomNodeEntry reports whether a "provider/model" entry dispatches
// through a custom provider node: spelled with the node's display prefix
// (prefixToNode hit), with the node's id (an openai-/anthropic-compatible
// or custom-embedding id, or a registered node id), so both combo seat
// spellings are covered.
func isCustomNodeEntry(modelEntry string, prefixToNode map[string]string) bool {
	prefix, _ := splitProviderModel(modelEntry)
	key := strings.ToLower(strings.TrimSpace(prefix))
	if _, ok := prefixToNode[key]; ok {
		return true
	}
	id := entryProviderID(modelEntry, prefixToNode)
	if isCompatibleProviderID(id) || isCompatibleProviderID(prefix) {
		return true
	}
	for _, nodeID := range prefixToNode {
		if nodeID == id {
			return true
		}
	}
	return false
}

// modelEntryCaps resolves the capability block for a "provider/model" entry.
func modelEntryCaps(modelEntry string) providers.Capabilities {
	return modelEntryCapsMapped(modelEntry, nil)
}

// modelEntryCapsMapped is modelEntryCaps with the provider-node map: the
// entry's provider is resolved to the id it dispatches through (node id for
// a custom prefix, canonical id for a registry alias) before the lookup, so
// declarations stored under that id are visible. A nil map keeps alias-only
// resolution.
func modelEntryCapsMapped(modelEntry string, prefixToNode map[string]string) providers.Capabilities {
	_, model := splitProviderModel(modelEntry)
	return providers.GetCapabilitiesForModel(entryProviderID(modelEntry, prefixToNode), model)
}

// comboRespectsStoredOrder reports whether this combo asked to skip the
// rotation strategy and walk its stored model list in order. The flag lives in
// the combo's own strategy row (settings.comboStrategies[name]) so it can
// differ per combo, the same place smartPolicy and sessionSticky live.
//
// A settings read that fails is treated as "not set" rather than as an error:
// the caller is mid-request with a combo to route, and the rotation strategy
// is the behaviour every combo had before the flag existed.
func (h *ChatHandler) comboRespectsStoredOrder(ctx context.Context, comboName string) bool {
	if h.Repo == nil || comboName == "" {
		return false
	}
	settings := h.settingsForRequest(ctx)
	if settings == nil {
		return false
	}
	cfg, ok := settings.ComboStrategies[comboName]
	if !ok {
		return false
	}
	return cfg.RespectStoredOrder
}
