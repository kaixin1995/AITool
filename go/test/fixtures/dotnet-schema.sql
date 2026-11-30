-- table AccountNetworkPolicies.AccountNetworkPolicies
CREATE TABLE "AccountNetworkPolicies"(
"ProviderKey" varchar(100) NOT NULL  ,
"AccountId" uniqueidentifier NOT NULL  ,
"Mode" integer NOT NULL  ,
"ProxyProfileId" uniqueidentifier NULL  ,
"Revision" varchar(36) NOT NULL  ,
"CreatedAtUtcTicks" bigint NOT NULL  ,
"UpdatedAtUtcTicks" bigint NOT NULL   ,
 Primary key("ProviderKey","AccountId") );
-- table AccountPoolMembers.AccountPoolMembers
CREATE TABLE "AccountPoolMembers"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"PoolId" uniqueidentifier NOT NULL  ,
"AccountRefId" uniqueidentifier NOT NULL  ,
"LinkedSiteId" uniqueidentifier NOT NULL  ,
"Priority" integer NOT NULL  ,
"Excluded" bit NOT NULL  ,
"AddedAt" datetime NOT NULL    );
-- table AccountPools.AccountPools
CREATE TABLE "AccountPools"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"Name" varchar(200) NOT NULL  ,
"VendorKey" varchar(100) NOT NULL  ,
"PlanType" varchar(100) NULL  ,
"AutoIncludeMembers" bit NOT NULL  ,
"ExposedModelsJson" text NULL  ,
"CreatedAt" datetime NOT NULL  ,
"UpdatedAt" datetime NOT NULL    );
-- table CodexAccounts.CodexAccounts
CREATE TABLE "CodexAccounts"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"DisplayName" varchar(200) NOT NULL  ,
"IsDisplayNameCustom" bit NOT NULL  ,
"Email" varchar(200) NULL  ,
"AccountId" varchar(100) NULL  ,
"PlanType" varchar(50) NULL  ,
"AccessToken" varchar(2000) NULL  ,
"RefreshToken" varchar(2000) NULL  ,
"IdToken" varchar(4000) NULL  ,
"TokenExpiresAt" datetime NULL  ,
"LastRefreshAt" datetime NULL  ,
"LinkedSiteId" uniqueidentifier NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"RequiresReauth" bit NOT NULL  ,
"DisabledByFeatureToggle" bit NOT NULL  ,
"ManuallyDisabled" bit NOT NULL  ,
"AutoDisableThreshold" decimal NULL  ,
"IsQuotaCooling" bit NOT NULL  ,
"QuotaCoolingUntil" datetime NULL  ,
"LastQuotaRawJson" varchar(4000) NULL  ,
"LastQuotaCheckedAt" datetime NULL  ,
"CreatedAt" datetime NOT NULL    );
-- table CodexQuotaPeriods.CodexQuotaPeriods
CREATE TABLE "CodexQuotaPeriods"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"AccountId" uniqueidentifier NOT NULL  ,
"SiteId" uniqueidentifier NOT NULL  ,
"WindowId" varchar(80) NOT NULL  ,
"Label" varchar(100) NOT NULL  ,
"DurationSeconds" real NOT NULL  ,
"StartAt" datetime NOT NULL  ,
"ResetAt" datetime NOT NULL  ,
"EndAt" datetime NULL  ,
"BoundaryUncertain" bit NOT NULL  ,
"FirstObservedAt" datetime NOT NULL  ,
"LastObservedAt" datetime NOT NULL  ,
"UsedPercent" real NULL  ,
"InputTokens" bigint NOT NULL  ,
"CachedTokens" bigint NOT NULL  ,
"OutputTokens" bigint NOT NULL  ,
"RequestCount" integer NOT NULL  ,
"SuccessCount" integer NULL  ,
"LastUsageAt" datetime NULL  ,
"UnknownCount" integer NOT NULL  ,
"EstimatedCostUsd" decimal NULL  ,
"UnpricedCount" integer NULL  ,
"ModelsJson" TEXT NULL  ,
"AggregatedAt" datetime NOT NULL    );
-- table CompatibilityProfiles.CompatibilityProfiles
CREATE TABLE "CompatibilityProfiles"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"Name" varchar(100) NOT NULL  ,
"Description" varchar(500) NOT NULL  ,
"RulesJson" Text NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"CreatedAt" datetime NOT NULL  ,
"UpdatedAt" datetime NOT NULL    );
-- table DetectionTaskExecutions.DetectionTaskExecutions
CREATE TABLE "DetectionTaskExecutions"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"DetectionTaskId" uniqueidentifier NOT NULL  ,
"Status" varchar(50) NOT NULL  ,
"Summary" varchar(2000) NOT NULL  ,
"StartedAt" datetime NOT NULL  ,
"FinishedAt" datetime NULL    );
-- table DetectionTasks.DetectionTasks
CREATE TABLE "DetectionTasks"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"Name" varchar(200) NOT NULL  ,
"CronExpression" varchar(100) NOT NULL  ,
"IntervalSeconds" integer NOT NULL  ,
"SiteModelMappingId" uniqueidentifier NULL  ,
"IsEnabled" bit NOT NULL  ,
"ModelLibraryItemId" uniqueidentifier NULL  ,
"CreatedAt" datetime NOT NULL    );
-- table DeviceOAuthAccounts.DeviceOAuthAccounts
CREATE TABLE "DeviceOAuthAccounts"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"VendorKey" varchar(50) NOT NULL  ,
"DisplayName" varchar(200) NOT NULL  ,
"IsDisplayNameCustom" bit NOT NULL  ,
"Email" varchar(200) NULL  ,
"ExternalUserId" varchar(200) NULL  ,
"AccessToken" varchar(4000) NULL  ,
"RefreshToken" varchar(4000) NULL  ,
"TokenExpiresAt" datetime NULL  ,
"LastRefreshAt" datetime NULL  ,
"RequiresReauth" bit NOT NULL  ,
"ExtraJson" text NULL  ,
"LinkedSiteId" uniqueidentifier NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"ManuallyDisabled" bit NOT NULL  ,
"DisabledByFeatureToggle" bit NOT NULL  ,
"LastQuotaRawJson" text NULL  ,
"LastQuotaCheckedAt" datetime NULL  ,
"IsDeleted" bit NOT NULL  ,
"CreatedAt" datetime NOT NULL  ,
"UpdatedAt" datetime NOT NULL    );
-- table GatewayRequestMetrics.GatewayRequestMetrics
CREATE TABLE "GatewayRequestMetrics"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"AccessKeyId" uniqueidentifier NOT NULL  ,
"SessionDigest" varchar(64) NOT NULL  ,
"ParentSessionDigest" varchar(64) NOT NULL  ,
"StartedUtcTicks" bigint NOT NULL  ,
"RequestBytes" bigint NOT NULL  ,
"ResponseBytes" bigint NOT NULL  ,
"DurationMs" bigint NOT NULL  ,
"StatusCode" integer NOT NULL  ,
"Tokens" bigint NOT NULL  ,
"CostUsd" decimal NOT NULL  ,
"Unpriced" bit NOT NULL  ,
"Outcome" varchar(64) NOT NULL    );
-- table GoogleAccounts.GoogleAccounts
CREATE TABLE "GoogleAccounts"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"DisplayName" varchar(200) NOT NULL  ,
"Email" varchar(200) NULL  ,
"AccountKind" varchar(50) NOT NULL  ,
"ProjectId" varchar(100) NULL  ,
"SubscriptionTier" varchar(50) NULL  ,
"CreditAmount" integer NULL  ,
"AccessToken" varchar(2000) NULL  ,
"RefreshToken" varchar(2000) NULL  ,
"TokenExpiresAt" datetime NULL  ,
"LastRefreshAt" datetime NULL  ,
"LinkedSiteId" uniqueidentifier NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"RequiresReauth" bit NOT NULL  ,
"DisabledByFeatureToggle" bit NOT NULL  ,
"ManuallyDisabled" bit NOT NULL  ,
"DisabledByUpstream" bit NOT NULL  ,
"IsQuotaCooling" bit NOT NULL  ,
"QuotaCoolingUntil" datetime NULL  ,
"LastQuotaRawJson" varchar(20000) NULL  ,
"LastQuotaCheckedAt" datetime NULL  ,
"CreatedAt" datetime NOT NULL    );
-- table KimiAccounts.KimiAccounts
CREATE TABLE "KimiAccounts"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"DisplayName" varchar(200) NOT NULL  ,
"Email" varchar(200) NULL  ,
"UserId" varchar(100) NULL  ,
"DeviceId" varchar(100) NULL  ,
"AccessToken" varchar(4000) NULL  ,
"RefreshToken" varchar(4000) NULL  ,
"TokenType" varchar(100) NULL  ,
"Scope" varchar(200) NULL  ,
"TokenExpiresAt" datetime NULL  ,
"LastRefreshAt" datetime NULL  ,
"LinkedSiteId" uniqueidentifier NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"RequiresReauth" bit NOT NULL  ,
"ManuallyDisabled" bit NOT NULL  ,
"DisabledByFeatureToggle" bit NOT NULL  ,
"LastQuotaRawJson" varchar(4000) NULL  ,
"LastQuotaCheckedAt" datetime NULL  ,
"IsDeleted" bit NOT NULL  ,
"CreatedAt" datetime NOT NULL  ,
"UpdatedAt" datetime NOT NULL    );
-- table ModelHealthMonitors.ModelHealthMonitors
CREATE TABLE "ModelHealthMonitors"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"ModelLibraryItemId" uniqueidentifier NOT NULL  ,
"CreatedAt" datetime NOT NULL    );
-- table ModelLibraryItems.ModelLibraryItems
CREATE TABLE "ModelLibraryItems"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"ModelName" varchar(200) NOT NULL  ,
"DisplayName" varchar(200) NOT NULL  ,
"ModelType" varchar(50) NOT NULL  ,
"OverrideReasoningEffort" varchar(50) NOT NULL  ,
"CompatibilityProfileId" uniqueidentifier NULL  ,
"ClientEmulation" varchar(50) NOT NULL  ,
"ExtraHeadersJson" text NULL  ,
"IsEnabled" bit NOT NULL  ,
"CreatedAt" datetime NOT NULL    );
-- table ProxyAccessKeys.ProxyAccessKeys
CREATE TABLE "ProxyAccessKeys"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"KeyName" varchar(200) NOT NULL  ,
"PlainKey" varchar(500) NOT NULL  ,
"AccessKeyHash" varchar(500) NOT NULL  ,
"MaskedValue" varchar(100) NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"AllowedRouteNames" varchar NOT NULL    );
-- table ProxyProfiles.ProxyProfiles
CREATE TABLE "ProxyProfiles"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"Key" varchar(64) NOT NULL  ,
"Name" varchar(128) NOT NULL  ,
"ProxyUrl" varchar(512) NOT NULL  ,
"Revision" bigint NOT NULL  ,
"ProtectedUsername" text NULL  ,
"ProtectedPassword" text NULL  ,
"ConfigurationError" varchar(64) NULL  ,
"ProtectedLegacyConfiguration" text NULL  ,
"Description" varchar(512) NULL  ,
"IsEnabled" bit NOT NULL  ,
"SortOrder" integer NOT NULL  ,
"CreatedAt" datetime NOT NULL  ,
"UpdatedAt" datetime NULL    );
-- table ProxyRouteEntries.ProxyRouteEntries
CREATE TABLE "ProxyRouteEntries"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"EntryName" varchar(200) NOT NULL  ,
"IsDisabled" bit NOT NULL  ,
"ManagedByPoolId" uniqueidentifier NULL  ,
"CreatedAt" datetime NOT NULL    );
-- table ProxyRouteRules.ProxyRouteRules
CREATE TABLE "ProxyRouteRules"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"ExternalModelName" varchar(200) NOT NULL  ,
"UpstreamModelName" varchar(200) NOT NULL  ,
"TargetKind" varchar(50) NOT NULL  ,
"TargetRouteEntryId" uniqueidentifier NULL  ,
"TargetRouteEntryName" varchar(200) NULL  ,
"ManagedByPoolId" uniqueidentifier NULL  ,
"ManagedPoolMemberSiteId" uniqueidentifier NULL  ,
"SiteId" uniqueidentifier NOT NULL  ,
"SiteModelName" varchar(200) NOT NULL  ,
"Priority" integer NOT NULL  ,
"ModelPriority" integer NOT NULL  ,
"InstancePriority" integer NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"AvailabilityMode" varchar(50) NOT NULL  ,
"TimeRangesJson" varchar(2000) NOT NULL    );
-- table ProxyUsageLogs.ProxyUsageLogs
CREATE TABLE "ProxyUsageLogs"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"SessionDigest" varchar(64) NULL  ,
"ParentSessionDigest" varchar(64) NULL  ,
"RequestId" uniqueidentifier NOT NULL  ,
"AccessKeyId" uniqueidentifier NOT NULL  ,
"ProtocolType" varchar(50) NOT NULL  ,
"ForwardingMode" varchar(50) NULL  ,
"RequestModel" varchar(200) NOT NULL  ,
"AttemptedModel" varchar(200) NOT NULL  ,
"TargetSiteId" uniqueidentifier NOT NULL  ,
"Status" varchar(50) NOT NULL  ,
"Source" varchar(255) NOT NULL  ,
"RetryCount" integer NOT NULL  ,
"RateLimitRetries" integer NOT NULL  ,
"AttemptIndex" integer NOT NULL  ,
"IsFinalResult" bit NOT NULL  ,
"FallbackTriggered" bit NOT NULL  ,
"ErrorMessage" varchar(2000) NOT NULL  ,
"HttpStatusCode" integer NULL  ,
"ErrorCategory" varchar(50) NULL  ,
"InputTokens" integer NOT NULL  ,
"CachedTokens" integer NOT NULL  ,
"OutputTokens" integer NOT NULL  ,
"TotalTokens" integer NOT NULL  ,
"IsStreaming" bit NOT NULL  ,
"IsStreamInterrupted" bit NOT NULL  ,
"FirstTokenLatencyMs" integer NOT NULL  ,
"StreamDurationMs" integer NOT NULL  ,
"TotalDurationMs" integer NOT NULL  ,
"ReasoningEffort" varchar(50) NOT NULL  ,
"RequestedAt" datetime NOT NULL    );
-- table QuotaRecheckSchedules.QuotaRecheckSchedules
CREATE TABLE "QuotaRecheckSchedules"(
"ProviderKey" varchar(100) NOT NULL  ,
"AccountId" uniqueidentifier NOT NULL  ,
"Generation" varchar(36) NOT NULL  ,
"NextCheckAtUtcTicks" bigint NOT NULL  ,
"CreatedAtUtcTicks" bigint NOT NULL  ,
"UpdatedAtUtcTicks" bigint NOT NULL  ,
"LastResetCheckAtUtcTicks" bigint NULL  ,
"LeaseToken" varchar(36) NULL  ,
"LeaseExpiresAtUtcTicks" bigint NULL   ,
 Primary key("ProviderKey","AccountId") );
-- table RefreshToken.RefreshToken
CREATE TABLE "RefreshToken"(
"Token" varchar(255) NOT NULL PRIMARY KEY ,
"SubjectId" varchar(255) NOT NULL  ,
"ExpiresAt" datetime NOT NULL  ,
"CreatedAt" datetime NOT NULL    );
-- table SessionIsolationKeyMetadata.SessionIsolationKeyMetadata
CREATE TABLE "SessionIsolationKeyMetadata"(
"Id" integer NOT NULL PRIMARY KEY ,
"Version" integer NOT NULL  ,
"ProtectedKeyFingerprint" varchar(64) NOT NULL    );
-- table SessionIsolationKeys.SessionIsolationKeys
CREATE TABLE "SessionIsolationKeys"(
"Id" integer NOT NULL PRIMARY KEY ,
"Version" integer NOT NULL  ,
"ProtectedKey" TEXT NOT NULL    );
-- table SiteKeys.SiteKeys
CREATE TABLE "SiteKeys"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"SiteId" uniqueidentifier NOT NULL  ,
"KeyValue" varchar(500) NOT NULL  ,
"Remark" varchar(200) NULL  ,
"Priority" integer NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"CreatedAt" datetime NOT NULL  ,
"LastQuotaRawJson" text NULL  ,
"LastQuotaCheckedAt" datetime NULL  ,
"LastQuotaStatus" varchar(32) NULL  ,
"EgressProxyUrl" varchar(300) NULL  ,
"LastQuotaError" varchar(500) NULL    );
-- table SiteModelMappings.SiteModelMappings
CREATE TABLE "SiteModelMappings"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"SiteId" uniqueidentifier NOT NULL  ,
"ModelLibraryItemId" uniqueidentifier NOT NULL  ,
"RemoteModelName" varchar(200) NOT NULL  ,
"LastStatus" varchar(50) NOT NULL  ,
"MaxConcurrency" integer NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"ClientEmulation" varchar(50) NOT NULL  ,
"ExtraHeadersJson" text NULL  ,
"EgressProxyUrl" varchar(500) NULL  ,
"OverrideReasoningEffort" varchar(20) NULL  ,
"LastCheckedAt" datetime NULL    );
-- table Sites.Sites
CREATE TABLE "Sites"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"Name" varchar(200) NOT NULL  ,
"BaseUrl" varchar(500) NOT NULL  ,
"EndpointPathMode" varchar(50) NOT NULL  ,
"ApiKey" varchar(500) NOT NULL  ,
"ProtocolType" varchar(50) NOT NULL  ,
"SupportsOpenAi" bit NOT NULL  ,
"SupportsAnthropic" bit NOT NULL  ,
"SupportsResponses" bit NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"CreatedAt" datetime NOT NULL  ,
"ManagedSource" varchar(50) NULL  ,
"ExtraHeadersJson" varchar(2000) NULL  ,
"ClientEmulation" varchar(50) NOT NULL  ,
"EgressProxyUrl" varchar(300) NULL  ,
"QuotaBalanceJson" text NULL    );
-- table SqlMigrationExecutions.SqlMigrationExecutions
CREATE TABLE "SqlMigrationExecutions"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"FileName" varchar(255) NOT NULL  ,
"FileHash" varchar(64) NOT NULL  ,
"DryRun" bit NOT NULL  ,
"Success" bit NOT NULL  ,
"RowsAffected" integer NOT NULL  ,
"StatementCount" integer NOT NULL  ,
"DurationMs" integer NOT NULL  ,
"ErrorMessage" varchar(2000) NULL  ,
"OperatorIp" varchar(64) NULL  ,
"ExecutedAt" datetime NOT NULL    );
-- table SystemRuntimeSettings.SystemRuntimeSettings
CREATE TABLE "SystemRuntimeSettings"(
"Id" integer NOT NULL PRIMARY KEY ,
"ProxyRequestTimeoutSeconds" integer NOT NULL  ,
"ProxyStreamIdleTimeoutSeconds" integer NOT NULL  ,
"ProxyRetryCount" integer NOT NULL  ,
"RateLimitRetryCount" integer NOT NULL  ,
"DetectionRequestTimeoutSeconds" integer NOT NULL  ,
"DetectionRetryCount" integer NOT NULL  ,
"DetectionConcurrency" integer NOT NULL  ,
"CircuitBreakerFailureThreshold" integer NOT NULL  ,
"CircuitBreakerRecoveryMinutes" integer NOT NULL  ,
"UsageLogRetentionDays" integer NOT NULL  ,
"UsageLogAutoCleanupEnabled" bit NOT NULL  ,
"DeveloperFeaturesEnabled" bit NOT NULL  ,
"DeveloperTraceEnabled" bit NOT NULL  ,
"DeveloperFailureDumpEnabled" bit NOT NULL  ,
"DeveloperSimulatorEnabled" bit NOT NULL  ,
"DeveloperProtocolDiagnosticsEnabled" bit NOT NULL  ,
"DeveloperSqlMigrationsEnabled" bit NOT NULL  ,
"DeveloperProxyProfilesEnabled" bit NOT NULL  ,
"ConcurrencyMode" integer NOT NULL  ,
"ConcurrencyQueueTimeoutSeconds" integer NOT NULL  ,
"RouteQuotaOrderingEnabled" bit NOT NULL  ,
"SessionAffinityEnabled" bit NOT NULL  ,
"TieredRouteCooldownEnabled" bit NOT NULL  ,
"StrictClientErrorFallbackEnabled" bit NOT NULL  ,
"StreamHeadBufferEnabled" bit NOT NULL  ,
"LastUsageLogPrunedAt" datetime NULL  ,
"LastUsageLogPrunedCount" integer NOT NULL  ,
"CodexFeaturesEnabled" bit NOT NULL  ,
"CodexInspectionEnabled" bit NOT NULL  ,
"CodexInspectionIntervalSeconds" integer NOT NULL  ,
"CodexQuotaMaxCacheHours" integer NOT NULL  ,
"CodexAutoDisableThresholdPercent" integer NOT NULL  ,
"CodexInspectionCacheEnabled" bit NOT NULL  ,
"DefaultAiTargetMappingId" uniqueidentifier NULL    );
-- table UpstreamReferenceOwners.UpstreamReferenceOwners
CREATE TABLE "UpstreamReferenceOwners"(
"ClientScope" varchar(256) NOT NULL  ,
"Kind" integer NOT NULL  ,
"LookupDigest" varchar(64) NOT NULL  ,
"OwnerProviderKey" varchar(100) NOT NULL  ,
"OwnerAccountId" uniqueidentifier NOT NULL  ,
"UpstreamNamespace" varchar(2048) NOT NULL  ,
"IsNative" bit NOT NULL  ,
"ExposureStatus" integer NOT NULL  ,
"CreatedAtUtcTicks" bigint NOT NULL  ,
"ExpiresAtUtcTicks" bigint NOT NULL  ,
"IsConflict" bit NOT NULL   ,
 Primary key("ClientScope","Kind","LookupDigest") );
-- table XaiAccounts.XaiAccounts
CREATE TABLE "XaiAccounts"(
"Id" uniqueidentifier NOT NULL PRIMARY KEY ,
"DisplayName" varchar(200) NOT NULL  ,
"Email" varchar(200) NULL  ,
"ExternalUserId" varchar(100) NULL  ,
"AccessToken" varchar(4000) NULL  ,
"RefreshToken" varchar(4000) NULL  ,
"Scope" varchar(200) NULL  ,
"TokenExpiresAt" datetime NULL  ,
"LastRefreshAt" datetime NULL  ,
"RequiresReauth" bit NOT NULL  ,
"LinkedSiteId" uniqueidentifier NOT NULL  ,
"IsEnabled" bit NOT NULL  ,
"ManuallyDisabled" bit NOT NULL  ,
"DisabledByFeatureToggle" bit NOT NULL  ,
"LastQuotaRawJson" text NULL  ,
"LastQuotaCheckedAt" datetime NULL  ,
"IsDeleted" bit NOT NULL  ,
"CreatedAt" datetime NOT NULL  ,
"UpdatedAt" datetime NOT NULL    );
-- index AccountNetworkPolicies.IX_AccountNetworkPolicies_ProxyProfileId
CREATE INDEX IX_AccountNetworkPolicies_ProxyProfileId ON `AccountNetworkPolicies`(`ProxyProfileId` Asc);
-- index AccountPoolMembers.IX_AccountPoolMembers_Pool_Priority
CREATE INDEX IX_AccountPoolMembers_Pool_Priority ON `AccountPoolMembers`(`PoolId` Asc,`Priority` Asc);
-- index AccountPools.IX_AccountPools_Vendor
CREATE INDEX IX_AccountPools_Vendor ON `AccountPools`(`VendorKey` Asc);
-- index CodexAccounts.IX_CodexAccounts_LinkedSiteId
CREATE INDEX IX_CodexAccounts_LinkedSiteId ON `CodexAccounts`(`LinkedSiteId` Asc);
-- index CodexAccounts.IX_CodexAccounts_TokenExpiresAt
CREATE INDEX IX_CodexAccounts_TokenExpiresAt ON `CodexAccounts`(`TokenExpiresAt` Asc);
-- index CodexQuotaPeriods.IX_CodexQuotaPeriods_Account
CREATE INDEX IX_CodexQuotaPeriods_Account ON `CodexQuotaPeriods`(`AccountId` Asc);
-- index DetectionTaskExecutions.IX_DetectionTaskExecutions_StartedAt
CREATE INDEX IX_DetectionTaskExecutions_StartedAt ON `DetectionTaskExecutions`(`StartedAt` Asc);
-- index DeviceOAuthAccounts.IX_DeviceOAuthAccounts_LinkedSiteId
CREATE INDEX IX_DeviceOAuthAccounts_LinkedSiteId ON `DeviceOAuthAccounts`(`LinkedSiteId` Asc);
-- index DeviceOAuthAccounts.IX_DeviceOAuthAccounts_TokenExpiresAt
CREATE INDEX IX_DeviceOAuthAccounts_TokenExpiresAt ON `DeviceOAuthAccounts`(`TokenExpiresAt` Asc);
-- index DeviceOAuthAccounts.IX_DeviceOAuthAccounts_Vendor
CREATE INDEX IX_DeviceOAuthAccounts_Vendor ON `DeviceOAuthAccounts`(`VendorKey` Asc);
-- index GatewayRequestMetrics.IX_GatewayRequestMetrics_KeyTime
CREATE INDEX IX_GatewayRequestMetrics_KeyTime ON `GatewayRequestMetrics`(`AccessKeyId` Asc,`StartedUtcTicks` Asc);
-- index GatewayRequestMetrics.IX_GatewayRequestMetrics_Time
CREATE INDEX IX_GatewayRequestMetrics_Time ON `GatewayRequestMetrics`(`StartedUtcTicks` Asc);
-- index GoogleAccounts.IX_GoogleAccounts_LinkedSiteId
CREATE INDEX IX_GoogleAccounts_LinkedSiteId ON `GoogleAccounts`(`LinkedSiteId` Asc);
-- index GoogleAccounts.IX_GoogleAccounts_TokenExpiresAt
CREATE INDEX IX_GoogleAccounts_TokenExpiresAt ON `GoogleAccounts`(`TokenExpiresAt` Asc);
-- index KimiAccounts.IX_KimiAccounts_LinkedSiteId
CREATE INDEX IX_KimiAccounts_LinkedSiteId ON `KimiAccounts`(`LinkedSiteId` Asc);
-- index KimiAccounts.IX_KimiAccounts_TokenExpiresAt
CREATE INDEX IX_KimiAccounts_TokenExpiresAt ON `KimiAccounts`(`TokenExpiresAt` Asc);
-- index ProxyAccessKeys.IX_ProxyAccessKeys_AccessKeyHash_IsEnabled
CREATE INDEX IX_ProxyAccessKeys_AccessKeyHash_IsEnabled ON `ProxyAccessKeys`(`AccessKeyHash` Asc,`IsEnabled` Asc);
-- index ProxyRouteEntries.IX_ProxyRouteEntries_ManagedByPoolId
CREATE INDEX IX_ProxyRouteEntries_ManagedByPoolId ON `ProxyRouteEntries`(`ManagedByPoolId` Asc);
-- index ProxyRouteRules.IX_ProxyRouteRules_ExternalModelName_IsEnabled_Priorities
CREATE INDEX IX_ProxyRouteRules_ExternalModelName_IsEnabled_Priorities ON `ProxyRouteRules`(`ExternalModelName` Asc,`IsEnabled` Asc,`ModelPriority` Asc,`InstancePriority` Asc,`Priority` Asc);
-- index ProxyRouteRules.IX_ProxyRouteRules_ExternalModelName_Priority
CREATE INDEX IX_ProxyRouteRules_ExternalModelName_Priority ON `ProxyRouteRules`(`ExternalModelName` Asc,`Priority` Asc);
-- index ProxyRouteRules.IX_ProxyRouteRules_ManagedByPoolId
CREATE INDEX IX_ProxyRouteRules_ManagedByPoolId ON `ProxyRouteRules`(`ManagedByPoolId` Asc);
-- index ProxyUsageLogs.IX_ProxyUsageLogs_AccessKeyId
CREATE INDEX IX_ProxyUsageLogs_AccessKeyId ON `ProxyUsageLogs`(`AccessKeyId` Asc);
-- index ProxyUsageLogs.IX_ProxyUsageLogs_AttemptedModel
CREATE INDEX IX_ProxyUsageLogs_AttemptedModel ON `ProxyUsageLogs`(`AttemptedModel` Asc);
-- index ProxyUsageLogs.IX_ProxyUsageLogs_RequestId
CREATE INDEX IX_ProxyUsageLogs_RequestId ON `ProxyUsageLogs`(`RequestId` Asc);
-- index ProxyUsageLogs.IX_ProxyUsageLogs_RequestedAt
CREATE INDEX IX_ProxyUsageLogs_RequestedAt ON `ProxyUsageLogs`(`RequestedAt` Asc);
-- index ProxyUsageLogs.IX_ProxyUsageLogs_RequestedAt_Status
CREATE INDEX IX_ProxyUsageLogs_RequestedAt_Status ON `ProxyUsageLogs`(`RequestedAt` Asc,`Status` Asc);
-- index ProxyUsageLogs.IX_ProxyUsageLogs_TargetSiteId
CREATE INDEX IX_ProxyUsageLogs_TargetSiteId ON `ProxyUsageLogs`(`TargetSiteId` Asc);
-- index QuotaRecheckSchedules.IX_QuotaRecheckSchedules_NextCheckAtUtcTicks
CREATE INDEX IX_QuotaRecheckSchedules_NextCheckAtUtcTicks ON `QuotaRecheckSchedules`(`NextCheckAtUtcTicks` Asc);
-- index SiteKeys.IX_SiteKeys_SiteId
CREATE INDEX IX_SiteKeys_SiteId ON `SiteKeys`(`SiteId` Asc);
-- index SqlMigrationExecutions.IX_SqlMigrationExecutions_FileName_ExecutedAt
CREATE INDEX IX_SqlMigrationExecutions_FileName_ExecutedAt ON `SqlMigrationExecutions`(`FileName` Asc,`ExecutedAt` Desc);
-- index UpstreamReferenceOwners.IX_UpstreamReferenceOwners_Expires
CREATE INDEX IX_UpstreamReferenceOwners_Expires ON `UpstreamReferenceOwners`(`ExpiresAtUtcTicks` Asc);
-- index XaiAccounts.IX_XaiAccounts_LinkedSiteId
CREATE INDEX IX_XaiAccounts_LinkedSiteId ON `XaiAccounts`(`LinkedSiteId` Asc);
-- index XaiAccounts.IX_XaiAccounts_TokenExpiresAt
CREATE INDEX IX_XaiAccounts_TokenExpiresAt ON `XaiAccounts`(`TokenExpiresAt` Asc);
-- index AccountPoolMembers.UX_AccountPoolMembers_Pool_Account
CREATE UNIQUE INDEX UX_AccountPoolMembers_Pool_Account ON `AccountPoolMembers`(`PoolId` Asc,`AccountRefId` Asc);
-- index AccountPools.UX_AccountPools_Name
CREATE UNIQUE INDEX UX_AccountPools_Name ON `AccountPools`(`Name` Asc);
-- index ModelHealthMonitors.UX_ModelHealthMonitors_ModelLibraryItemId
CREATE UNIQUE INDEX UX_ModelHealthMonitors_ModelLibraryItemId ON `ModelHealthMonitors`(`ModelLibraryItemId` Asc);
-- index ModelLibraryItems.UX_ModelLibraryItems_ModelName
CREATE UNIQUE INDEX UX_ModelLibraryItems_ModelName ON `ModelLibraryItems`(`ModelName` Asc);
-- index ProxyProfiles.UX_ProxyProfiles_Key
CREATE UNIQUE INDEX UX_ProxyProfiles_Key ON `ProxyProfiles`(`Key` Asc);
-- index ProxyRouteEntries.UX_ProxyRouteEntries_EntryName
CREATE UNIQUE INDEX UX_ProxyRouteEntries_EntryName ON `ProxyRouteEntries`(`EntryName` Asc);
-- index SiteModelMappings.UX_SiteModelMappings_SiteId_RemoteModelName
CREATE UNIQUE INDEX UX_SiteModelMappings_SiteId_RemoteModelName ON `SiteModelMappings`(`SiteId` Asc,`RemoteModelName` Asc);
