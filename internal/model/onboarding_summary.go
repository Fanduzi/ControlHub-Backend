package model

const (
	EnvironmentModeProduction    = "production"
	EnvironmentModeNonProduction = "nonproduction"
)

// OnboardingRuntimeFlags reports non-secret boolean runtime feature flags
// active on this ControlHub control-plane instance.
type OnboardingRuntimeFlags struct {
	PGHTTPEntries              bool `json:"pgHttpEntries"`
	MetricsEnabled             bool `json:"metricsEnabled"`
	DeploymentInvestigation    bool `json:"deploymentInvestigation"`
	BuiltinScheduler           bool `json:"builtinScheduler"`
	PersonalQueryTokens        bool `json:"personalQueryTokens"`
	CatalogCollectorConfigured bool `json:"catalogCollectorConfigured"`
	OIDCConfigured             bool `json:"oidcConfigured"`
}

// OnboardingAssetOriginCounts partitions active (non-archived) CMDB resources
// deterministically by their discovery or registration origin.
type OnboardingAssetOriginCounts struct {
	Manual int `json:"manual"`
	K8s    int `json:"k8s"`
	Cloud  int `json:"cloud"`
	Host   int `json:"host"`
	Git    int `json:"git"`
	Other  int `json:"other"`
}

// OnboardingAssetSummary reports non-secret aggregate counts of active CMDB
// assets and connected database governance targets.
type OnboardingAssetSummary struct {
	TotalActiveResources     int                         `json:"totalActiveResources"`
	ByOrigin                 OnboardingAssetOriginCounts `json:"byOrigin"`
	ActiveDatabaseInstances  int                         `json:"activeDatabaseInstances"`
	ReadySQLQueryTargets     int                         `json:"readySqlQueryTargets"`
	ManagedWorkbookEngines   int                         `json:"managedWorkbookEngines"`
	EnabledDiagnosticTargets int                         `json:"enabledDiagnosticTargets"`
}

// OnboardingIntegrationSummary reports non-secret aggregate counts of enabled
// operational integrations, runners, machine principals, and schedules.
type OnboardingIntegrationSummary struct {
	ActiveAlertIntegrations int `json:"activeAlertIntegrations"`
	ActiveIMCallbacks       int `json:"activeImCallbacks"`
	ActiveWebhooks          int `json:"activeWebhooks"`
	ActiveDDLRunners        int `json:"activeDdlRunners"`
	ActiveMachinePrincipals int `json:"activeMachinePrincipals"`
	ActiveSchedules         int `json:"activeSchedules"`
}

// OnboardingSummaryResponse is the read-only non-secret workspace onboarding
// status payload returned by GET /admin/onboarding/summary.
type OnboardingSummaryResponse struct {
	ServerVersion   string                       `json:"serverVersion"`
	EnvironmentMode string                       `json:"environmentMode"`
	RuntimeFlags    OnboardingRuntimeFlags       `json:"runtimeFlags"`
	Assets          OnboardingAssetSummary       `json:"assets"`
	Integrations    OnboardingIntegrationSummary `json:"integrations"`
}

// OnboardingSQLTargetBinding pairs an active SQL database_instance target's
// non-secret connection context with one enabled credential metadata row so
// OnboardingSummaryService can evaluate workbench readiness without exposing
// DSNs or secret material.
type OnboardingSQLTargetBinding struct {
	Target     QueryTarget
	Credential QueryCredentialMetadata
}
