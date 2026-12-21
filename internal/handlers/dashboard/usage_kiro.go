package dashboard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"9router/proxy/internal/providers"
	"9router/proxy/internal/proxy/kiroidentity"
	"9router/proxy/internal/resilience"
)

func fetchCodeBuddyIntlUsage(ctx context.Context, accessToken, apiKey string) usageResult {
	token := firstNonEmptyStr(accessToken, apiKey)
	if token == "" {
		return usageResult{message: "CodeBuddy (codebuddy-intl) credential not available."}
	}
	headers := map[string]string{"Authorization": "Bearer " + token}
	for k, v := range codebuddyIntlHeaders {
		headers[k] = v
	}
	status, _, out, err := usageDo(ctx, http.MethodPost, "https://www.codebuddy.ai/v2/billing/meter/get-user-resource", headers, []byte("{}"))
	if err != nil {
		return usageResult{message: fmt.Sprintf("CodeBuddy (codebuddy-intl) error: %v", err)}
	}
	if status == 401 || status == 403 {
		return usageResult{message: "CodeBuddy CN credential invalid or expired."}
	}
	if status < 200 || status >= 300 {
		return usageResult{message: fmt.Sprintf("CodeBuddy CN quota API error (%d).", status)}
	}
	body := usageJSON(out)
	if body == nil {
		return usageResult{message: "CodeBuddy (codebuddy-intl) error: invalid JSON"}
	}
	if code := usageNum(body["code"], -1); code != 0 {
		msg, _ := body["msg"].(string)
		if msg == "" {
			msg = "unknown"
		}
		return usageResult{message: fmt.Sprintf("CodeBuddy CN quota error: %s", msg)}
	}
	var data map[string]any
	if d, ok := body["data"].(map[string]any); ok {
		if r, ok := d["Response"].(map[string]any); ok {
			data, _ = r["Data"].(map[string]any)
		}
	}
	var accounts []any
	if a, ok := data["Accounts"].([]any); ok {
		accounts = a
	}
	if len(accounts) == 0 {
		return usageResult{message: "CodeBuddy CN connected. No credit package found."}
	}
	var refills, bonuses []map[string]any
	for _, a := range accounts {
		if acc, ok := a.(map[string]any); ok {
			if codebuddyIsRefill(acc) {
				refills = append(refills, acc)
			} else {
				bonuses = append(bonuses, acc)
			}
		}
	}
	sort.SliceStable(refills, func(i, j int) bool { return codebuddyCycleEndMs(refills[i]) < codebuddyCycleEndMs(refills[j]) })
	sort.SliceStable(bonuses, func(i, j int) bool { return codebuddyCycleEndMs(bonuses[i]) < codebuddyCycleEndMs(bonuses[j]) })
	quotas := map[string]any{}
	seen := map[string]int{}
	for _, acc := range refills {
		base := codebuddyCadence(acc)
		seen[base]++
		name := base
		if seen[base] > 1 {
			name = fmt.Sprintf("%s %d", base, seen[base])
		}
		quotas[name] = map[string]any{
			"used":      codebuddyNum(acc["CycleCapacityUsedPrecise"], acc["CycleCapacityUsed"]),
			"total":     codebuddyNum(acc["CycleCapacitySizePrecise"], acc["CycleCapacitySize"]),
			"resetAt":   usageResetTimeToNil(acc["CycleEndTime"]),
			"unlimited": false, "recurring": true,
		}
	}
	for i, acc := range bonuses {
		quotas[fmt.Sprintf("Bonus Pack %d", i+1)] = map[string]any{
			"used":      codebuddyNum(acc["CapacityUsedPrecise"], acc["CapacityUsed"]),
			"total":     codebuddyNum(acc["CapacitySizePrecise"], acc["CapacitySize"]),
			"resetAt":   usageResetTimeToNil(acc["CycleEndTime"]),
			"unlimited": false, "recurring": false,
		}
	}
	plan := "CodeBuddy"
	base := map[string]any{}
	if len(refills) > 0 {
		base = refills[0]
	} else if len(accounts) > 0 {
		if m, ok := accounts[0].(map[string]any); ok {
			base = m
		}
	}
	if p, _ := base["PackageName"].(string); p != "" {
		plan = p
	} else if p, _ := base["SubProductName"].(string); p != "" {
		plan = p
	}
	return usageResult{plan: plan, quotas: quotas}
}

// ---------- kiro: codewhisperer getUsageLimits (3 attempts) ----------

const (
	kiroCwHost            = "https://codewhisperer.us-east-1.amazonaws.com"
	kiroQHost             = "https://q.us-east-1.amazonaws.com"
	kiroLimitsPath        = "/getUsageLimits"
	kiroProfileARNBuilder = "arn:aws:codewhisperer:us-east-1:638616132270:profile/AAAACCCCXXXX"
	kiroProfileARNSocial  = "arn:aws:codewhisperer:us-east-1:699475941385:profile/EHGA3GRVQMUK"
)

func resolveKiroDefaultProfileARN(authMethod string) string {
	if authMethod == "google" || authMethod == "github" {
		return kiroProfileARNSocial
	}
	return kiroProfileARNBuilder
}

func parseKiroQuotaData(data map[string]any) usageResult {
	var list []any
	if l, ok := data["usageBreakdownList"].([]any); ok {
		list = l
	}
	resetAt := usageResetTime(firstNonEmptyAny(data["nextDateReset"], data["resetDate"]))
	quotas := map[string]any{}
	for _, item := range list {
		b, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rt, _ := b["resourceType"].(string)
		rt = strings.ToLower(strings.TrimSpace(rt))
		if rt == "" {
			rt = "unknown"
		}
		// A pooling seat answers two CREDIT rows: the NON_POOLED one carries
		// usage but no limit, the POOLED one carries the shared pool. Keying
		// both by resourceType made the later row overwrite the earlier, so the
		// dashboard showed whichever came last — and when AWS sent the
		// limit-less row last it read as "0 total, -0.59 remaining". The
		// dimension is what tells them apart, so it always joins the key rather
		// than only on collision: which row lands first must not decide the
		// name a quota is shown under.
		if dim, _ := b["dimensionType"].(string); strings.TrimSpace(dim) != "" {
			rt += "_" + strings.ToLower(strings.TrimSpace(dim))
		}
		used := usageNum(b["currentUsageWithPrecision"], 0)
		limit, hasLimit := b["usageLimitWithPrecision"]
		unlimited := !hasLimit || limit == nil
		total, remaining := 0.0, 0.0
		if !unlimited {
			total = usageNum(limit, 0)
			remaining = total - used
		}
		quotas[rt] = map[string]any{
			"used": used, "total": total, "remaining": remaining,
			"resetAt":   usageResetTimeToNil(resetAtStr(resetAt)),
			"unlimited": unlimited,
		}
		if ft, ok := b["freeTrialInfo"].(map[string]any); ok {
			fu := usageNum(ft["currentUsageWithPrecision"], 0)
			ftot := usageNum(ft["usageLimitWithPrecision"], 0)
			fr := usageResetTime(ft["freeTrialExpiry"])
			if fr == "" {
				fr = resetAt
			}
			quotas[rt+"_freetrial"] = map[string]any{
				"used": fu, "total": ftot, "remaining": ftot - fu,
				"resetAt": usageResetTimeToNil(fr), "unlimited": false,
			}
		}
	}
	plan := "Kiro"
	if sub, ok := data["subscriptionInfo"].(map[string]any); ok {
		if title, _ := sub["subscriptionTitle"].(string); title != "" {
			plan = title
		}
	}
	return usageResult{plan: plan, quotas: quotas}
}

func resetAtStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type kiroSurface struct {
	name    string
	method  string
	url     string
	headers map[string]string
	body    []byte
}

type kiroSurfaceDo func(ctx context.Context, method, rawURL string, headers map[string]string, body []byte) (int, http.Header, []byte, error)

func fetchKiroUsage(ctx context.Context, accessToken string, psd map[string]any) usageResult {
	return fetchKiroUsageWith(ctx, accessToken, psd, usageDo)
}

func fetchKiroUsageWith(ctx context.Context, accessToken string, psd map[string]any, do kiroSurfaceDo) usageResult {
	// A halted provider must not be probed: the latch exists because another
	// account would be spent on the same upstream verdict.
	if res, halted := kiroSuspensionResult(); halted {
		return res
	}
	// Without a credential every attempt sends an empty bearer and comes back as
	// an auth rejection, which reads as "your token expired" when the real
	// problem is that the connection was saved without one.
	if strings.TrimSpace(accessToken) == "" {
		return usageResult{message: "No Kiro credential is stored for this connection.", quotas: map[string]any{}}
	}
	authMethod, _ := psd["authMethod"].(string)
	if authMethod == "" {
		authMethod = "builder-id"
	}
	extra := map[string]string{}
	switch authMethod {
	case "api_key":
		extra["tokentype"] = "API_KEY"
	case "external_idp":
		extra["TokenType"] = "EXTERNAL_IDP"
	}
	profileARN, _ := psd["profileArn"].(string)
	if authMethod != "api_key" && profileARN == "" {
		profileARN = resolveKiroDefaultProfileARN(authMethod)
	}
	params := url.Values{"isEmailRequired": {"true"}, "origin": {"AI_EDITOR"}, "resourceType": {"AGENTIC_REQUEST"}}
	postBody := map[string]any{"origin": "AI_EDITOR", "resourceType": "AGENTIC_REQUEST"}
	if profileARN != "" {
		postBody["profileArn"] = profileARN
	}
	postBytes, _ := json.Marshal(postBody)
	qParams := url.Values{"origin": {"AI_EDITOR"}, "resourceType": {"AGENTIC_REQUEST"}}
	if profileARN != "" {
		qParams.Set("profileArn", profileARN)
	}
	// Share the client identity with inference and refresh. The seed is hashed
	// by the identity helper, so no raw credential enters the identity headers.
	seed := kiroidentity.Seed(psd, "", accessToken)
	kiroUA, kiroAmzUA := kiroidentity.Headers(seed, "runtime")
	base := map[string]string{
		"Authorization":    "Bearer " + accessToken,
		"Accept":           "application/json",
		"User-Agent":       kiroUA,
		"x-amz-user-agent": kiroAmzUA,
	}
	cwGetHeaders := withKiroHeaders(base, extra)
	cwPostHeaders := withKiroHeaders(base, extra)
	cwPostHeaders["Content-Type"] = "application/x-amz-json-1.0"
	cwPostHeaders["x-amz-target"] = "AmazonCodeWhispererService.GetUsageLimits"
	qGetHeaders := withKiroHeaders(base, extra)
	attempts := []kiroSurface{
		{"codewhisperer-get", http.MethodGet, kiroCwHost + kiroLimitsPath + "?" + params.Encode(), cwGetHeaders, nil},
		{"codewhisperer-post", http.MethodPost, kiroCwHost, cwPostHeaders, postBytes},
		{"q-get", http.MethodGet, kiroQHost + kiroLimitsPath + "?" + qParams.Encode(), qGetHeaders, nil},
	}
	return kiroWalkSurfaces(ctx, attempts, kiroAccountKey(accessToken), authMethod, do)
}

func withKiroHeaders(base, extra map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func kiroWalkSurfaces(ctx context.Context, attempts []kiroSurface, accountKey, authMethod string, do kiroSurfaceDo) usageResult {
	sawAuthError := false
	var lastErr string
	for _, a := range attempts {
		status, _, out, err := do(ctx, a.method, a.url, a.headers, a.body)
		if err != nil {
			lastErr = a.name + ":" + err.Error()
			continue
		}
		if status < 200 || status >= 300 {
			t := strings.TrimSpace(string(out))
			// A suspension is terminal: the other surfaces reach the same
			// upstream account, so walking them only triples the refusals.
			if status == http.StatusForbidden && providers.LooksLikeAccountSuspension(status, t) {
				resilience.RecordAccountSuspension("kiro", accountKey, status, t)
				return kiroSuspensionOrRefusalResult()
			}
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				sawAuthError = true
			}
			lastErr = fmt.Sprintf("%s:%d", a.name, status)
			if t != "" {
				if len(t) > 120 {
					t = t[:120]
				}
				lastErr += ":" + t
			}
			continue
		}
		if data := usageJSON(out); data != nil {
			return parseKiroQuotaData(data)
		}
		lastErr = a.name + ":invalid JSON"
	}
	if sawAuthError && authMethod == "idc" {
		return usageResult{message: "Kiro quota API is unavailable for the current AWS IAM Identity Center session. Chat may still work. If this persists after renewing your session, reconnect Kiro.", quotas: map[string]any{}}
	}
	if sawAuthError && (authMethod == "google" || authMethod == "github") {
		return usageResult{message: "Kiro quota API authentication expired. Chat may still work.", quotas: map[string]any{}}
	}
	if sawAuthError {
		return usageResult{message: "Kiro quota API rejected the current token. Chat may still work.", quotas: map[string]any{}}
	}
	if lastErr != "" {
		return usageResult{message: fmt.Sprintf("Unable to fetch Kiro usage right now. (%s)", lastErr), quotas: map[string]any{}}
	}
	return usageResult{message: "Unable to fetch Kiro usage right now.", quotas: map[string]any{}}
}

func kiroSuspensionOrRefusalResult() usageResult {
	if res, halted := kiroSuspensionResult(); halted {
		return res
	}
	return usageResult{
		message: "Kiro quota API reported a suspended account. No further endpoints were tried; the remaining accounts are not being spent.",
		quotas:  map[string]any{},
	}
}

func kiroSuspensionResult() (usageResult, bool) {
	rec, halted := resilience.SuspensionFor("kiro")
	if !halted {
		return usageResult{}, false
	}
	return usageResult{
		message: fmt.Sprintf(
			"Kiro is halted: upstream suspended account(s) %v (%q). No quota request was sent; clear the halt after appealing.",
			rec.Accounts, rec.Reason),
		quotas: map[string]any{},
	}, true
}

// kiroAccountKey is the stable, non-secret identity of a Kiro account for the
// suspension latch. It mirrors resilienceAccountKey in internal/handlers/chat:
// the credential is hashed, never stored or shown, and repeated refusals from
// one account do not advance the latch's distinct-account count.
func kiroAccountKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "key:" + hex.EncodeToString(sum[:8])
}

// kiroUsageToken mirrors resolveProviderAuthToken in internal/handlers/chat, which
// picks the credential the chat path sends. Keeping the same precedence here is
// what stops the quota tracker from sending an empty bearer for a connection whose
// chat traffic works: a Kiro connection stores its credential in apiKey, and
// passing only accessToken produced "Kiro quota API rejected the current token"
// while chat succeeded with the very credential the quota read never looked at.
func kiroUsageToken(accessToken, apiKey string, psd map[string]any) string {
	authMethod, _ := psd["authMethod"].(string)
	if authMethod == "api_key" && apiKey != "" {
		return apiKey
	}
	if accessToken != "" {
		return accessToken
	}
	return apiKey
}
