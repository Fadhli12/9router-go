import connectionsEndpoints from './endpoints/connections.ts'
import nodesEndpoints from './endpoints/nodes.ts'
import combosEndpoints from './endpoints/combos.ts'
import keysEndpoints from './endpoints/keys.ts'
import modelsEndpoints from './endpoints/models.ts'
import settingsEndpoints from './endpoints/settings.ts'
import oauthEndpoints from './endpoints/oauth.ts'
import usageEndpoints from './endpoints/usage.ts'
import tunnelEndpoints from './endpoints/tunnel.ts'
import headroomEndpoints from './endpoints/headroom.ts'
import poolsEndpoints from './endpoints/pools.ts'
import cliEndpoints from './endpoints/cli.ts'
import authEndpoints from './endpoints/auth.ts'
import jailbreakEndpoints from './endpoints/jailbreak.ts'
import skillsEndpoints from './endpoints/skills.ts'
import chaosEndpoints from './endpoints/chaos.ts'
import notificationsEndpoints from './endpoints/notifications.ts'

import type {
  APIKey as BaseAPIKey,
  Combo as BaseCombo,
  ProviderStrategyConfig as BaseProviderStrategyConfig,
} from './types'
import { request } from './runtime'

export type {
  ModelRouteCheck,
  ChaosConfig,
  ChaosModelResult,
  ChaosRunResult,
  GuardrailStats,
  LoginLockout,
  SpamPeriod,
  SpamRankingResponse,
  TotpSetupResponse,
  TotpStatus,
  TrustEvent,
  DatabaseStats,
  PruneUsageResult,
  ProviderConnection,
  SmartRule,
  SmartRulePreview,
  ComboRulesPreview,
  ModelCaps,
  ModelInventoryEntry,
  ModelInventoryProvider,
  ModelDeprecation,
  ModelDeprecationMap,
  APIKeyPolicy,
  ApiKeyBudget,
  Plan,
  PlanPeriod,
  PlanInput,
  GuardrailPolicy,
  GuardrailLog,
  SkillSearchHit,
  FeaturedSkill,
  VaultStatus,
  Settings,
  ProviderOverridesResponse,
  ModelCapsField,
  ModelCapsOverrideResponse,
  TunnelStatusResponse,
  HermesProfile,
  HermesProfilesResponse,
  HermesModelBlock,
  HermesDelegationBlock,
  HermesAuxRole,
  HermesSettings,
  HermesSettingsResponse,
  HermesSelection,
  HermesApplyPayload,
  HermesApplyResult,
  HermesApplyResponse,
  HermesResetResponse,
  CliToolSettingsResponse,
  CliToolSettingsApplyPayload,
  CliToolSettingsApplyResponse,
  HeadroomStatusResponse,
  HeadroomExtrasResponse,
  ProxyPool,
  CreateConnectionPayload,
  ValidateProviderResult,
  ProviderNode,
  ProviderNodeFieldAvailability,
  ProviderNodeAvailability,
  ProviderNodeLimits,
  ProviderNodeLimitsPatch,
  CustomModelBatchEntry,
  SystemVersionInfo,
  FreebuffInitiateResponse,
  FreebuffPollResponse,
  ConnectionQuotaInfo,
  ConnectionUsageResponse,
  UsageDailyPoint,
  UsageTopModel,
  UsageLifetime,
  UsageNodeHealth,
  UsageDashboardResponse,
  UsageByAPIKeyItem,
  UsageByAPIKeyTotals,
  UsageByAPIKeyResponse,
  CodexResetCredit,
  CodexResetCreditListResponse,
  CodexResetCreditConsumeResponse,
  GLMResetCard,
  GLMResetCardsResponse,
  GLMResetCardRedeemResponse,
  FreebuffSessionSwitchResponse,
  FreebuffSessionStatusResponse,
  RequireLoginResponse,
  LoginResponse,
  SemanticCacheStats,
  PromptCacheProviderStats,
  PromptCacheMetrics,
  CacheTrendPoint,
  CacheStatsResponse,
  CacheEntryMeta,
  CacheEntriesResponse,
  ModelBreakerStatus,
  ModelBreakerStatusResponse,
  CompressionModeStats,
  CompressionProviderStats,
  CompressionModelStats,
  CompressionHourBucket,
  CompressionRealUsage,
  CompressionTopSaver,
  CompressionAnalyticsSummary,
  JailbreakDoc,
  JailbreakSyncSource,
  JailbreakSyncResult,
  JailbreakSyncFile,
  JailbreakKeyword,
  JailbreakModelConfig,
  JailbreakExcludes,
  JailbreakImportEntry,
  JailbreakImportRefusal,
  JailbreakImportResult,
  JailbreakMatch,
  MiniMaxCheckinResult,
  ZcodeClaimablePlan,
  AutoClawCheckinResult,
} from './types'

export * from './runtime'

export interface Combo extends Omit<BaseCombo, 'models'> {
  /** Array on the wire (upstream parity); older gateways sent a JSON array string. */
  models: string | string[]
}

export interface APIKey extends BaseAPIKey {
  maxConcurrent?: number | null
  activeCount?: number
  /** Comma-separated provider ids this key may use; empty = all providers. */
  allowedProviders?: string
}

export interface ProviderStrategyConfig extends BaseProviderStrategyConfig {
  fallbackStrategy?: string
  stickyRoundRobinLimit?: number
  /**
   * Caps how many of the provider's accounts may be dialled at all; the rest
   * stay standby and are promoted only as active slots become unusable.
   * Absent or 0 means unlimited (internal/db/settings.go MaxActiveAccounts).
   */
  maxActiveAccounts?: number
}

export const api = {
  ...connectionsEndpoints,
  ...nodesEndpoints,
  ...combosEndpoints,
  ...keysEndpoints,
  ...modelsEndpoints,
  ...settingsEndpoints,
  ...oauthEndpoints,
  ...usageEndpoints,
  ...tunnelEndpoints,
  ...headroomEndpoints,
  ...poolsEndpoints,
  ...cliEndpoints,
  ...authEndpoints,
  ...jailbreakEndpoints,
  ...skillsEndpoints,
  ...chaosEndpoints,
  ...notificationsEndpoints,

  syncFromOmniRoute: () =>
    request<{
      success: boolean
      message: string
      customModels: number
      modelAliases: number
      modelCompatOverrides: number
    }>('/api/sync/omniroute', {
      method: 'POST',
    }),

  getApiKeysConcurrency: () => request<{ active: Record<string, number> }>('/api/keys/concurrency'),
  createApiKey: (payload: {
    name?: string
    machineId?: string
    key?: string
    maxConcurrent?: number
    allowedProviders?: string
    /** Lifetime token budget. 0 means unlimited. */
    tokenQuota?: number
    /** Context window one request from this key may use, in tokens. 0 means the model's own window. */
    contextLimit?: number
  }) =>
    request<{ success: boolean; id: string; key: string }>('/api/keys', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  updateApiKeyLimit: (id: string, maxConcurrent: number) =>
    request<{ status: string; id: string; maxConcurrent: number }>(`/api/keys/${encodeURIComponent(id)}/limit`, {
      method: 'PUT',
      body: JSON.stringify({ maxConcurrent }),
    }),
  updateApiKeyAllowedProviders: (id: string, allowedProviders: string) =>
    request<{ status: string; id: string; allowedProviders: string }>(
      `/api/keys/${encodeURIComponent(id)}/allowed-providers`,
      {
        method: 'PUT',
        body: JSON.stringify({ allowedProviders }),
      },
    ),
  toggleApiKey: (id: string, isActive?: boolean) =>
    request<{ success: boolean; isActive: boolean }>(`/api/keys/${encodeURIComponent(id)}/toggle`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: isActive === undefined ? undefined : JSON.stringify({ isActive }),
    }),

  /**
   * Ask one named account whether its ban is still in force.
   *
   * A real request on that one credential, because a token-only probe cannot
   * answer it: a suspended Google account still refreshes its OAuth token, so
   * "Test connection" reports success on an account that cannot serve anything.
   *
   * Answers 409 with state "refused" while the gateway's pinned client identity
   * is stale — the check would then be a real request on the same fingerprint
   * that earns the ban.
   */
  banCheckConnection: (connectionId: string, model: string) =>
    request<{
      state: 'banned' | 'lifted' | 'error' | 'refused'
      status?: number
      message?: string
      model?: string
      drift?: { released: string; pinned: string }
    }>(`/api/connections/${encodeURIComponent(connectionId)}/ban-check`, {
      method: 'POST',
      body: JSON.stringify({ model }),
    }),
}
