/*
Copyright 2025 Red Hat Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package nudging

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	applicationapiv1alpha1 "github.com/konflux-ci/application-api/api/v1alpha1"
	tektonhelpers "github.com/konflux-ci/integration-service/tekton"
	tektonconsts "github.com/konflux-ci/integration-service/tekton/consts"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logger "sigs.k8s.io/controller-runtime/pkg/log"
)

// ConfigMap data keys for custom Renovate options, matching build-service constants.
const (
	renovateConfigMapAutomergeKey             = "automerge"
	renovateConfigMapCommitMessagePrefixKey   = "commitMessagePrefix"
	renovateConfigMapCommitMessageSuffixKey   = "commitMessageSuffix"
	renovateConfigMapFileMatchKey             = "fileMatch"
	renovateConfigMapAutomergeTypeKey         = "automergeType"
	renovateConfigMapPlatformAutomergeKey     = "platformAutomerge"
	renovateConfigMapIgnoreTestsKey           = "ignoreTests"
	renovateConfigMapGitLabIgnoreApprovalsKey = "gitLabIgnoreApprovals"
	renovateConfigMapAutomergeScheduleKey     = "automergeSchedule"
	renovateConfigMapLabelsKey                = "labels"
)

// unusedDependencyDashboardTitle is the title Renovate uses when it closes
// a disabled Dependency Dashboard. Renovate matches that title exactly and
// defaults it to "Dependency Dashboard", the issue MintMaker opens. This
// value matches no real issue, and dependencyDashboard stays false so
// Renovate does not create one either.
const unusedDependencyDashboardTitle = "konflux-nudge-unused-dependency-dashboard"

// renovateDebugEnv enables Renovate debug logging on the nudge step, matching
// build-service, which sets the same env var unconditionally on its nudge
// PipelineRun (CreateRenovaterPipeline in internal/controller/renovate_util.go).
// Without it, GitHub permission errors reach the pod log only as the opaque
// platform-unknown-error: the line naming the real GraphQL error is logged at
// debug level and never printed (STONEINTG-1905).
func renovateDebugEnv() []corev1.EnvVar {
	return []corev1.EnvVar{{Name: "LOG_LEVEL", Value: "debug"}}
}

// RenovateRepository represents a single git repository for Renovate to process.
type RenovateRepository struct {
	Repository   string   `json:"repository"`
	BaseBranches []string `json:"baseBranches,omitempty"`
}

// CustomRenovateOptions holds per-component Renovate configuration read from a ConfigMap.
type CustomRenovateOptions struct {
	Automerge             bool     `json:"automerge,omitempty"`
	AutomergeType         string   `json:"automergeType,omitempty"`
	PlatformAutomerge     bool     `json:"platformAutomerge,omitempty"`
	IgnoreTests           bool     `json:"ignoreTests,omitempty"`
	CommitMessagePrefix   string   `json:"commitMessagePrefix,omitempty"`
	CommitMessageSuffix   string   `json:"commitMessageSuffix,omitempty"`
	FileMatch             []string `json:"fileMatch,omitempty"`
	GitLabIgnoreApprovals bool     `json:"gitLabIgnoreApprovals,omitempty"`
	AutomergeSchedule     []string `json:"automergeSchedule,omitempty"`
	Labels                []string `json:"labels,omitempty"`
}

// NudgeTarget represents a target source code repository to be updated by
// Renovate with the necessary credentials and repository information.
type NudgeTarget struct {
	ComponentName                  string
	ComponentCustomRenovateOptions *CustomRenovateOptions
	GitProvider                    string
	Username                       string
	GitAuthor                      string
	Token                          string
	Endpoint                       string
	Repositories                   []RenovateRepository
	ImageRepositoryHost            string
	ImageRepositoryUsername        string
	ImageRepositoryPassword        string
	RegistryCredentials            []RegistryCredential
}

// RegistryCredential authenticates Renovate to pull images from a registry host.
type RegistryCredential struct {
	Host     string
	Username string
	Password string
}

// NudgeBuildResult holds the data extracted from a build PipelineRun that is
// needed to generate Renovate nudge configurations.
type NudgeBuildResult struct {
	BuiltImageRepository     string
	BuiltImageTag            string
	Digest                   string
	FileMatches              string
	SourceComponentName      string
	GitRepoAtShaLink         string
	DistributionRepositories []string
}

// CustomManager configures a Renovate custom regex manager for matching image
// digest references in downstream repository files.
type CustomManager struct {
	FileMatch            []string `json:"fileMatch,omitempty"`
	CustomType           string   `json:"customType"`
	DatasourceTemplate   string   `json:"datasourceTemplate"`
	MatchStrings         []string `json:"matchStrings"`
	CurrentValueTemplate string   `json:"currentValueTemplate"`
	DepNameTemplate      string   `json:"depNameTemplate"`
}

// PackageRule configures Renovate's per-package behavior: branch naming,
// commit messages, PR content, and merge strategy.
type PackageRule struct {
	MatchPackagePatterns   []string `json:"matchPackagePatterns,omitempty"`
	MatchPackageNames      []string `json:"matchPackageNames,omitempty"`
	GroupName              string   `json:"groupName,omitempty"`
	BranchPrefix           string   `json:"branchPrefix,omitempty"`
	BranchTopic            string   `json:"branchTopic,omitempty"`
	AdditionalBranchPrefix string   `json:"additionalBranchPrefix,omitempty"`
	CommitMessageTopic     string   `json:"commitMessageTopic,omitempty"`
	CommitMessagePrefix    string   `json:"commitMessagePrefix,omitempty"`
	CommitMessageSuffix    string   `json:"commitMessageSuffix,omitempty"`
	CommitBody             string   `json:"commitBody,omitempty"`
	PRFooter               string   `json:"prFooter,omitempty"`
	PRHeader               string   `json:"prHeader,omitempty"`
	RecreateWhen           string   `json:"recreateWhen,omitempty"`
	RebaseWhen             string   `json:"rebaseWhen,omitempty"`
	Enabled                bool     `json:"enabled"`
}

// RenovateConfig is the top-level Renovate JSON configuration written to the
// ConfigMap that drives a nudge PipelineRun.
type RenovateConfig struct {
	GitProvider              string               `json:"platform"`
	Username                 string               `json:"username"`
	GitAuthor                string               `json:"gitAuthor"`
	Onboarding               bool                 `json:"onboarding"`
	RequireConfig            string               `json:"requireConfig"`
	Repositories             []RenovateRepository `json:"repositories"`
	EnabledManagers          []string             `json:"enabledManagers"`
	Endpoint                 string               `json:"endpoint"`
	CustomManagers           []CustomManager      `json:"customManagers,omitempty"`
	RegistryAliases          map[string]string    `json:"registryAliases,omitempty"`
	PackageRules             []PackageRule        `json:"packageRules,omitempty"`
	ForkProcessing           string               `json:"forkProcessing"`
	Extends                  []string             `json:"extends"`
	DependencyDashboard      bool                 `json:"dependencyDashboard"`
	DependencyDashboardTitle string               `json:"dependencyDashboardTitle"`
	Labels                   []string             `json:"labels"`
	Automerge                bool                 `json:"automerge"`
	AutomergeType            string               `json:"automergeType,omitempty"`
	PlatformAutomerge        bool                 `json:"platformAutomerge"`
	IgnoreTests              bool                 `json:"ignoreTests"`
	GitLabIgnoreApprovals    bool                 `json:"gitLabIgnoreApprovals"`
	AutomergeSchedule        []string             `json:"automergeSchedule,omitempty"`
}

// DisableAllPackageRules is the catch-all rule that disables all packages; the
// subsequent enable rule overrides it for the specific built image only.
var DisableAllPackageRules = PackageRule{MatchPackagePatterns: []string{"*"}, Enabled: false}

// ExtractBuildResultForNudging reads the build pipeline results and annotations to
// produce the data needed for nudge Renovate config generation.
func ExtractBuildResultForNudging(plr *tektonv1.PipelineRun, component *applicationapiv1alpha1.Component) (*NudgeBuildResult, error) {
	outputImage, err := tektonhelpers.GetOutputImage(plr)
	if err != nil {
		return nil, fmt.Errorf("extracting IMAGE_URL from build PLR %s: %w", plr.Name, err)
	}

	digest, err := tektonhelpers.GetOutputImageDigest(plr)
	if err != nil {
		return nil, fmt.Errorf("extracting IMAGE_DIGEST from build PLR %s: %w", plr.Name, err)
	}

	repo := outputImage
	tag := ""
	if index := strings.LastIndex(outputImage, ":"); index != -1 {
		repo = outputImage[:index]
		tag = outputImage[index+1:]
	}

	nudgeFiles := ""
	if plr.Annotations != nil {
		nudgeFiles = plr.Annotations[tektonconsts.NudgeFilesAnnotation]
	}
	if nudgeFiles == "" {
		nudgeFiles = tektonconsts.DefaultNudgeFiles
	}

	gitRepoAtShaLink := ""
	if plr.Annotations != nil {
		gitRepoAtShaLink = plr.Annotations[tektonconsts.GitRepoAtShaAnnotation]
	}

	return &NudgeBuildResult{
		BuiltImageRepository: repo,
		BuiltImageTag:        tag,
		Digest:               digest,
		FileMatches:          nudgeFiles,
		SourceComponentName:  component.Name,
		GitRepoAtShaLink:     gitRepoAtShaLink,
	}, nil
}

// GenerateRenovateConfig produces the Renovate JSON config for a single nudge
// target, replicating the build-service generateRenovateConfigForNudge shape.
func GenerateRenovateConfig(target NudgeTarget, buildResult *NudgeBuildResult, simpleBranchName bool) RenovateConfig {
	fileMatchParts := strings.Split(buildResult.FileMatches, ",")
	for i := range fileMatchParts {
		fileMatchParts[i] = strings.TrimSpace(fileMatchParts[i])
	}

	var matchStrings []string
	var registryAliases map[string]string
	var matchPackageNames []string

	matchStrings = append(matchStrings, regexp.QuoteMeta(buildResult.BuiltImageRepository)+"(:.*)?@(?<currentDigest>sha256:[a-f0-9]+)")
	matchPackageNames = append(matchPackageNames, buildResult.BuiltImageRepository)

	for _, drepo := range buildResult.DistributionRepositories {
		if registryAliases == nil {
			registryAliases = make(map[string]string)
		}
		matchStrings = append(matchStrings, regexp.QuoteMeta(drepo)+"(:.*)?@(?<currentDigest>sha256:[a-f0-9]+)")
		matchPackageNames = append(matchPackageNames, drepo)
		registryAliases[drepo] = buildResult.BuiltImageRepository
	}

	customOpts := target.ComponentCustomRenovateOptions
	if customOpts == nil {
		customOpts = &CustomRenovateOptions{}
	}

	if customOpts.FileMatch != nil {
		fileMatchParts = customOpts.FileMatch
	}

	labels := []string{tektonconsts.DefaultRenovateLabel}
	if customOpts.Labels != nil {
		labels = append(labels, customOpts.Labels...)
	}

	customManagers := []CustomManager{{
		FileMatch:            fileMatchParts,
		CustomType:           "regex",
		DatasourceTemplate:   "docker",
		MatchStrings:         matchStrings,
		CurrentValueTemplate: buildResult.BuiltImageTag,
		DepNameTemplate:      buildResult.BuiltImageRepository,
	}}

	nudgingBranchName := fmt.Sprintf("%s-", target.ComponentName)
	if simpleBranchName {
		nudgingBranchName = ""
	}

	packageRules := []PackageRule{
		DisableAllPackageRules,
		{
			MatchPackageNames:      matchPackageNames,
			GroupName:              fmt.Sprintf("Component Update %s", buildResult.SourceComponentName),
			BranchPrefix:           tektonconsts.BranchPrefix,
			BranchTopic:            buildResult.SourceComponentName,
			AdditionalBranchPrefix: nudgingBranchName,
			CommitMessageTopic:     buildResult.SourceComponentName,
			PRFooter:               "To execute skipped test pipelines write comment `/ok-to-test`",
			PRHeader:               fmt.Sprintf("Image created from '%s'", buildResult.GitRepoAtShaLink),
			RecreateWhen:           "always",
			RebaseWhen:             "behind-base-branch",
			Enabled:                true,
			CommitBody:             fmt.Sprintf("Image created from '%s'\n\nSigned-off-by: %s", buildResult.GitRepoAtShaLink, target.GitAuthor),
			CommitMessagePrefix:    customOpts.CommitMessagePrefix,
			CommitMessageSuffix:    customOpts.CommitMessageSuffix,
		},
	}

	return RenovateConfig{
		GitProvider:              target.GitProvider,
		Username:                 target.Username,
		GitAuthor:                target.GitAuthor,
		Onboarding:               false,
		RequireConfig:            "ignored",
		Repositories:             target.Repositories,
		EnabledManagers:          []string{"custom.regex"},
		Endpoint:                 target.Endpoint,
		CustomManagers:           customManagers,
		RegistryAliases:          registryAliases,
		PackageRules:             packageRules,
		ForkProcessing:           "enabled",
		Extends:                  []string{},
		DependencyDashboard:      false,
		DependencyDashboardTitle: unusedDependencyDashboardTitle,
		Labels:                   labels,
		Automerge:                customOpts.Automerge,
		PlatformAutomerge:        customOpts.PlatformAutomerge,
		IgnoreTests:              customOpts.IgnoreTests,
		AutomergeType:            customOpts.AutomergeType,
		GitLabIgnoreApprovals:    customOpts.GitLabIgnoreApprovals,
		AutomergeSchedule:        customOpts.AutomergeSchedule,
	}
}

// GenerateRenovateConfigForBatchedSources merges Renovate configuration for every
// source build in a fired batch so each accumulated source image is nudged into
// the target repository in a single PipelineRun.
func GenerateRenovateConfigForBatchedSources(target NudgeTarget, buildResults []*NudgeBuildResult, simpleBranchName bool) RenovateConfig {
	if len(buildResults) == 0 {
		return RenovateConfig{}
	}
	if len(buildResults) == 1 {
		return GenerateRenovateConfig(target, buildResults[0], simpleBranchName)
	}

	merged := GenerateRenovateConfig(target, buildResults[0], simpleBranchName)
	for i := 1; i < len(buildResults); i++ {
		next := GenerateRenovateConfig(target, buildResults[i], simpleBranchName)
		merged.CustomManagers = append(merged.CustomManagers, next.CustomManagers...)
		if merged.RegistryAliases == nil {
			merged.RegistryAliases = make(map[string]string)
		}
		for alias, canonical := range next.RegistryAliases {
			merged.RegistryAliases[alias] = canonical
		}
		merged.PackageRules = append(merged.PackageRules, enablePackageRulesOnly(next.PackageRules)...)
	}
	return merged
}

func enablePackageRulesOnly(rules []PackageRule) []PackageRule {
	enabled := make([]PackageRule, 0, len(rules))
	for _, rule := range rules {
		if isGlobalDisablePackageRule(rule) {
			continue
		}
		enabled = append(enabled, rule)
	}
	return enabled
}

// isGlobalDisablePackageRule reports Renovate's global disable-all sentinel
// (enabled: false with matchPackagePatterns ["*"]). enablePackageRulesOnly skips
// it when merging per-source package rules into a batched config.
func isGlobalDisablePackageRule(rule PackageRule) bool {
	return !rule.Enabled && len(rule.MatchPackagePatterns) == 1 && rule.MatchPackagePatterns[0] == "*"
}

// BatchedRenovateEntry pairs a source build result with the component that produced it.
type BatchedRenovateEntry struct {
	BuildResult *NudgeBuildResult
}

// GenerateBatchedRenovateConfig produces one Renovate config that updates every source
// image digest in a batched nudge (ADR 0072 aggregated PipelineRun).
func GenerateBatchedRenovateConfig(target NudgeTarget, batchTargetName string, entries []BatchedRenovateEntry) RenovateConfig {
	if len(entries) == 0 {
		return RenovateConfig{}
	}

	customOpts := target.ComponentCustomRenovateOptions
	if customOpts == nil {
		customOpts = &CustomRenovateOptions{}
	}

	fileMatchParts := make([]string, 0)
	seenFileMatches := make(map[string]struct{})
	for _, entry := range entries {
		for _, fileMatch := range strings.Split(entry.BuildResult.FileMatches, ",") {
			fileMatch = strings.TrimSpace(fileMatch)
			if fileMatch == "" {
				continue
			}
			if _, seen := seenFileMatches[fileMatch]; !seen {
				fileMatchParts = append(fileMatchParts, fileMatch)
				seenFileMatches[fileMatch] = struct{}{}
			}
		}
	}
	if customOpts.FileMatch != nil {
		fileMatchParts = customOpts.FileMatch
	}

	var customManagers []CustomManager
	var packageRules []PackageRule
	registryAliases := make(map[string]string)

	for _, entry := range entries {
		buildResult := entry.BuildResult
		var matchStrings []string
		var matchPackageNames []string

		matchStrings = append(matchStrings, regexp.QuoteMeta(buildResult.BuiltImageRepository)+"(:.*)?@(?<currentDigest>sha256:[a-f0-9]+)")
		matchPackageNames = append(matchPackageNames, buildResult.BuiltImageRepository)

		for _, drepo := range buildResult.DistributionRepositories {
			matchStrings = append(matchStrings, regexp.QuoteMeta(drepo)+"(:.*)?@(?<currentDigest>sha256:[a-f0-9]+)")
			matchPackageNames = append(matchPackageNames, drepo)
			registryAliases[drepo] = buildResult.BuiltImageRepository
		}

		customManagers = append(customManagers, CustomManager{
			FileMatch:            fileMatchParts,
			CustomType:           "regex",
			DatasourceTemplate:   "docker",
			MatchStrings:         matchStrings,
			CurrentValueTemplate: buildResult.BuiltImageTag,
			DepNameTemplate:      buildResult.BuiltImageRepository,
		})

		packageRules = append(packageRules, PackageRule{
			MatchPackageNames:   matchPackageNames,
			GroupName:           fmt.Sprintf("Component Update %s", batchTargetName),
			BranchPrefix:        fmt.Sprintf("%s%s/", tektonconsts.NudgeBatchBranchPrefix, batchTargetName),
			BranchTopic:         batchTargetName,
			CommitMessageTopic:  buildResult.SourceComponentName,
			PRFooter:            "To execute skipped test pipelines write comment `/ok-to-test`",
			PRHeader:            fmt.Sprintf("Image created from '%s'", buildResult.GitRepoAtShaLink),
			RecreateWhen:        "always",
			RebaseWhen:          "behind-base-branch",
			Enabled:             true,
			CommitBody:          fmt.Sprintf("Image created from '%s'\n\nSigned-off-by: %s", buildResult.GitRepoAtShaLink, target.GitAuthor),
			CommitMessagePrefix: customOpts.CommitMessagePrefix,
			CommitMessageSuffix: customOpts.CommitMessageSuffix,
		})
	}

	labels := []string{tektonconsts.DefaultRenovateLabel}
	if customOpts.Labels != nil {
		labels = append(labels, customOpts.Labels...)
	}

	packageRules = append([]PackageRule{DisableAllPackageRules}, packageRules...)

	return RenovateConfig{
		GitProvider:              target.GitProvider,
		Username:                 target.Username,
		GitAuthor:                target.GitAuthor,
		Onboarding:               false,
		RequireConfig:            "ignored",
		Repositories:             target.Repositories,
		EnabledManagers:          []string{"custom.regex"},
		Endpoint:                 target.Endpoint,
		CustomManagers:           customManagers,
		RegistryAliases:          registryAliases,
		PackageRules:             packageRules,
		ForkProcessing:           "enabled",
		Extends:                  []string{},
		DependencyDashboard:      false,
		DependencyDashboardTitle: unusedDependencyDashboardTitle,
		Labels:                   labels,
		Automerge:                customOpts.Automerge,
		PlatformAutomerge:        customOpts.PlatformAutomerge,
		IgnoreTests:              customOpts.IgnoreTests,
		AutomergeType:            customOpts.AutomergeType,
		GitLabIgnoreApprovals:    customOpts.GitLabIgnoreApprovals,
		AutomergeSchedule:        customOpts.AutomergeSchedule,
	}
}

// CreateBatchedNudgePipelineRun creates a single aggregated Renovate PipelineRun for a batch.
// It returns the created PipelineRun name.
func CreateBatchedNudgePipelineRun(
	ctx context.Context,
	c client.Client,
	referencePLR *tektonv1.PipelineRun,
	target NudgeTarget,
	entries []BatchedRenovateEntry,
	batchID string,
	retryAttempt int32,
) (string, error) {
	return CreateBatchedNudgePipelineRunForDelivery(ctx, c, referencePLR, target, entries, batchID, retryAttempt, 0)
}

// CreateBatchedNudgePipelineRunForDelivery creates or adopts one deterministic
// PipelineRun for a batch delivery generation. Manual recovery generations are
// distinct from normal retries so reopening an exhausted batch cannot adopt its
// terminal PipelineRun.
func CreateBatchedNudgePipelineRunForDelivery(
	ctx context.Context,
	c client.Client,
	referencePLR *tektonv1.PipelineRun,
	target NudgeTarget,
	entries []BatchedRenovateEntry,
	batchID string,
	retryAttempt int32,
	manualRecoveryGeneration int32,
) (string, error) {
	log := logger.FromContext(ctx)

	if len(entries) == 0 {
		return "", fmt.Errorf("batched nudge requires at least one build entry")
	}

	name := batchPipelineRunName(batchID, retryAttempt, manualRecoveryGeneration)
	namespace := referencePLR.Namespace
	// One CA ConfigMap per attempt: the CA ConfigMap carries an owner reference to this
	// PipelineRun, so a name shared with the retry attempts would let the pruning of one
	// attempt delete the bundle another attempt is still mounting (STONEINTG-1907).
	caConfigMapName := fmt.Sprintf("renovate-ca-%s", deterministicSuffix(name))

	renovateConfig := GenerateBatchedRenovateConfig(target, target.ComponentName, entries)
	config, err := json.Marshal(renovateConfig)
	if err != nil {
		return "", fmt.Errorf("marshalling batched renovate config: %w", err)
	}

	configKey := fmt.Sprintf("%s-batch.json", target.ComponentName)
	tokenKey := "token_0"
	secretTokens := map[string]string{tokenKey: target.Token}
	configmaps := map[string]string{configKey: string(config)}

	credentials := target.RegistryCredentials
	if len(credentials) == 0 {
		credentials = []RegistryCredential{{
			Host: target.ImageRepositoryHost, Username: target.ImageRepositoryUsername, Password: target.ImageRepositoryPassword,
		}}
	}
	hostRules := make([]map[string]string, 0, len(credentials))
	seenHosts := make(map[string]struct{})
	for i, credential := range credentials {
		if credential.Host == "" {
			continue
		}
		if _, seen := seenHosts[credential.Host]; seen {
			continue
		}
		seenHosts[credential.Host] = struct{}{}
		credentialKey := fmt.Sprintf("image_%d", i)
		secretTokens[credentialKey] = credential.Password
		hostRules = append(hostRules, map[string]string{
			"matchHost": credential.Host, "username": credential.Username, "password": "${TOKEN_" + credentialKey + "}",
		})
	}
	hostRulesJSON, err := json.Marshal(hostRules)
	if err != nil {
		return "", fmt.Errorf("marshalling registry host rules: %w", err)
	}
	renovateCmd := fmt.Sprintf(
		"RENOVATE_X_GITLAB_MERGE_REQUEST_DELAY=5000 RENOVATE_X_GITLAB_AUTO_MERGEABLE_CHECK_ATTEMPS=11 RENOVATE_PR_HOURLY_LIMIT=0 RENOVATE_PR_CONCURRENT_LIMIT=0 RENOVATE_TOKEN=$TOKEN_%s RENOVATE_CONFIG_FILE=/configs/%s RENOVATE_HOST_RULES=%s renovate",
		tokenKey, configKey, strconv.Quote(string(hostRulesJSON)),
	)

	operatorNamespace := os.Getenv("INTEGRATION_NS")
	if operatorNamespace == "" {
		operatorNamespace = "integration-service"
	}

	allCaConfigMaps := &corev1.ConfigMapList{}
	if err := c.List(ctx, allCaConfigMaps,
		client.InNamespace(operatorNamespace),
		client.MatchingLabels{tektonconsts.CaConfigMapLabel: "true"},
	); err != nil {
		return "", fmt.Errorf("listing CA config maps in %s namespace: %w", operatorNamespace, err)
	}
	caConfigData := ""
	if len(allCaConfigMaps.Items) > 0 {
		log.Info("using CA config map", "name", allCaConfigMaps.Items[0].Name)
		caConfigData = allCaConfigMaps.Items[0].Data[tektonconsts.CaConfigMapKey]
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		StringData: secretTokens,
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       configmaps,
	}

	var caConfigMap *corev1.ConfigMap
	if caConfigData != "" {
		caConfigMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: caConfigMapName, Namespace: namespace},
			Data:       map[string]string{tektonconsts.CaConfigMapKey: caConfigData},
		}
	}

	saName := referencePLR.Spec.TaskRunTemplate.ServiceAccountName
	if saName == "" {
		saName = tektonconsts.DefaultPipelineServiceAccount
	}
	if err := c.Get(ctx, types.NamespacedName{Name: saName, Namespace: namespace}, &corev1.ServiceAccount{}); err != nil {
		return "", fmt.Errorf("service account %s not found in namespace %s: %w", saName, namespace, err)
	}

	componentNames := make([]string, 0, len(entries))
	digestMap := make(map[string]string, len(entries))
	for _, entry := range entries {
		componentNames = append(componentNames, entry.BuildResult.SourceComponentName)
		digestMap[entry.BuildResult.SourceComponentName] = entry.BuildResult.Digest
	}
	componentsJSON, err := json.Marshal(componentNames)
	if err != nil {
		return "", err
	}
	digestsJSON, err := json.Marshal(digestMap)
	if err != nil {
		return "", err
	}

	trueBool := true
	falseBool := false
	renovateImageUrl := os.Getenv(tektonconsts.RenovateImageEnvName)
	if renovateImageUrl == "" {
		renovateImageUrl = tektonconsts.DefaultRenovateImageUrl
	}

	pipelineRun := &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue,
			},
			Annotations: map[string]string{
				tektonconsts.NudgedComponentsAnnotation:  target.ComponentName,
				tektonconsts.NudgingComponentsAnnotation: string(componentsJSON),
				tektonconsts.NudgingDigestsAnnotation:    string(digestsJSON),
				tektonconsts.NudgeBatchIDAnnotation:      batchID,
			},
		},
		Spec: tektonv1.PipelineRunSpec{
			PipelineSpec: &tektonv1.PipelineSpec{
				Tasks: []tektonv1.PipelineTask{{
					Name: "renovate",
					TaskSpec: &tektonv1.EmbeddedTask{
						TaskSpec: tektonv1.TaskSpec{
							Steps: []tektonv1.Step{{
								Name:    "renovate",
								Image:   renovateImageUrl,
								Command: []string{"bash", "-c", nudgeShellCommand([]string{renovateCmd})},
								Env:     renovateDebugEnv(),
								VolumeMounts: []corev1.VolumeMount{{
									Name:      name,
									MountPath: "/configs",
								}},
								SecurityContext: &corev1.SecurityContext{
									Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
									RunAsNonRoot:             &trueBool,
									AllowPrivilegeEscalation: &falseBool,
									SeccompProfile: &corev1.SeccompProfile{
										Type: corev1.SeccompProfileTypeRuntimeDefault,
									},
								},
							}},
							Volumes: []corev1.Volume{{
								Name: name,
								VolumeSource: corev1.VolumeSource{
									ConfigMap: &corev1.ConfigMapVolumeSource{
										LocalObjectReference: corev1.LocalObjectReference{Name: name},
									},
								},
							}},
						},
					},
				}},
			},
			TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{
				ServiceAccountName: saName,
			},
		},
	}

	if caConfigData != "" {
		caVolume := corev1.Volume{
			Name: tektonconsts.CaVolumeMountName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: caConfigMapName},
					Items: []corev1.KeyToPath{{
						Key:  tektonconsts.CaConfigMapKey,
						Path: tektonconsts.CaFilePath,
					}},
				},
			},
		}
		caVolumeMount := corev1.VolumeMount{
			Name:      tektonconsts.CaVolumeMountName,
			MountPath: tektonconsts.CaMountPath,
			ReadOnly:  true,
		}
		pipelineRun.Spec.PipelineSpec.Tasks[0].TaskSpec.Volumes = append(
			pipelineRun.Spec.PipelineSpec.Tasks[0].TaskSpec.Volumes, caVolume)
		pipelineRun.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0].VolumeMounts = append(
			pipelineRun.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0].VolumeMounts, caVolumeMount)
	}

	addNudgeSecretVolume(pipelineRun, name)

	// IS never touches spec.status: tekton-kueue suspends the PipelineRun on creation and starts it
	// when its Workload is admitted. The pod waits for the support objects it mounts if admission
	// comes before they exist.
	persisted, created, err := ensureNudgePipelineRun(ctx, c, pipelineRun)
	if err != nil {
		return "", fmt.Errorf("creating or loading batched nudge PipelineRun %s: %w", name, err)
	}
	if !created {
		if err := validateBatchedNudgePipelineRun(persisted, batchID); err != nil {
			return "", fmt.Errorf("refusing to adopt batched nudge PipelineRun %s: %w", name, err)
		}
	}
	if err := createNudgeSupportObjectsOrCancel(ctx, c, persisted, secret, configMap, caConfigMap); err != nil {
		return "", err
	}

	log.Info("batched nudge PipelineRun created", "name", persisted.Name, "sources", len(entries), "batchId", batchID, "adopted", !created)
	return name, nil
}

// validateBatchedNudgePipelineRun confirms that a deterministically named
// PipelineRun belongs to the batch that is trying to adopt it. A name collision
// must never cause an unrelated PipelineRun to be started or observed as a
// nudge delivery attempt.
func validateBatchedNudgePipelineRun(pipelineRun *tektonv1.PipelineRun, batchID string) error {
	if pipelineRun.Labels[tektonconsts.NudgeTypeLabel] != tektonconsts.NudgePipelineRunTypeValue {
		return fmt.Errorf("expected label %q=%q", tektonconsts.NudgeTypeLabel, tektonconsts.NudgePipelineRunTypeValue)
	}
	if pipelineRun.Annotations[tektonconsts.NudgeBatchIDAnnotation] != batchID {
		return fmt.Errorf("expected annotation %q=%q", tektonconsts.NudgeBatchIDAnnotation, batchID)
	}
	return nil
}

// BatchedNudgePipelineRunName returns the Tekton PipelineRun name for a fired nudge batch.
func BatchedNudgePipelineRunName(batchID string, retryAttempt int32) string {
	return batchPipelineRunName(batchID, retryAttempt, 0)
}

// BatchedNudgePipelineRunNameForDelivery returns the deterministic PipelineRun
// name for a batch delivery generation and its retry attempt.
func BatchedNudgePipelineRunNameForDelivery(batchID string, retryAttempt, manualRecoveryGeneration int32) string {
	return batchPipelineRunName(batchID, retryAttempt, manualRecoveryGeneration)
}

func batchPipelineRunName(batchID string, retryAttempt, manualRecoveryGeneration int32) string {
	safe := strings.ToLower(batchID)
	safe = strings.ReplaceAll(safe, "_", "-")
	base := fmt.Sprintf("nudge-batch-%s", safe)
	suffix := ""
	if manualRecoveryGeneration > 0 {
		suffix += fmt.Sprintf("-manual%d", manualRecoveryGeneration)
	}
	if retryAttempt > 0 {
		suffix += fmt.Sprintf("-retry%d", retryAttempt)
	}
	const maxNameLength = 63
	if len(base)+len(suffix) > maxNameLength {
		const hashSuffixLength = 13 // '-' plus deterministicSuffix's 12 characters
		base = base[:maxNameLength-len(suffix)-hashSuffixLength] + "-" + deterministicSuffix(base)
	}
	return base + suffix
}

// CreateNudgePipelineRun creates the Renovate PipelineRun plus its supporting Secret and
// ConfigMap in the build PLR namespace. The PipelineRun is created first so the support objects can
// carry an owner reference to it and are garbage-collected with it (STONEINTG-1907). IS does not
// set or clear spec.status: that field belongs to tekton-kueue, which queues and starts the
// PipelineRun. The pod waits for the objects it mounts if it starts before they exist.
func CreateNudgePipelineRun(ctx context.Context, c client.Client, nudgingPLR *tektonv1.PipelineRun, targets []NudgeTarget, buildResult *NudgeBuildResult, simpleBranchName bool) error {
	log := logger.FromContext(ctx)

	if len(targets) == 0 {
		return nil
	}

	// After a failed attempt the name changes: the cancelled PipelineRun keeps its name until it
	// is deleted, and its support objects are owned by it.
	nameSuffix := nudgeAttemptSuffix(string(nudgingPLR.UID), nudgeCreateFailures(nudgingPLR))
	name := fmt.Sprintf("renovate-pipeline-%s", nameSuffix)
	namespace := nudgingPLR.Namespace
	caConfigMapName := fmt.Sprintf("renovate-ca-%s", nameSuffix)

	secretTokens := map[string]string{}
	configmaps := map[string]string{}
	var renovateCmds []string

	for i, target := range targets {
		configKey := fmt.Sprintf("%s-%d.json", target.ComponentName, i)
		tokenKey := fmt.Sprintf("token_%d", i)
		imageKey := fmt.Sprintf("image_%d", i)
		secretTokens[tokenKey] = target.Token
		secretTokens[imageKey] = target.ImageRepositoryPassword

		renovateConfig := GenerateRenovateConfig(target, buildResult, simpleBranchName)
		config, err := json.Marshal(renovateConfig)
		if err != nil {
			return fmt.Errorf("marshalling renovate config for component %s: %w", target.ComponentName, err)
		}

		configmaps[configKey] = string(config)
		log.Info("created renovate config entry", "component", target.ComponentName, "configLength", len(config))

		hostRules := fmt.Sprintf("\"[{'matchHost':'%s','username':'%s','password':'${TOKEN_%s}'}]\"",
			target.ImageRepositoryHost, target.ImageRepositoryUsername, imageKey)

		renovateCmds = append(renovateCmds,
			fmt.Sprintf("RENOVATE_X_GITLAB_MERGE_REQUEST_DELAY=5000 RENOVATE_X_GITLAB_AUTO_MERGEABLE_CHECK_ATTEMPS=11 RENOVATE_PR_HOURLY_LIMIT=0 RENOVATE_PR_CONCURRENT_LIMIT=0 RENOVATE_TOKEN=$TOKEN_%s RENOVATE_CONFIG_FILE=/configs/%s RENOVATE_HOST_RULES=%s renovate",
				tokenKey, configKey, hostRules),
		)
	}
	if len(renovateCmds) == 0 {
		return nil
	}

	operatorNamespace := os.Getenv("INTEGRATION_NS")
	if operatorNamespace == "" {
		operatorNamespace = "integration-service"
	}

	allCaConfigMaps := &corev1.ConfigMapList{}
	if err := c.List(ctx, allCaConfigMaps,
		client.InNamespace(operatorNamespace),
		client.MatchingLabels{tektonconsts.CaConfigMapLabel: "true"},
	); err != nil {
		return fmt.Errorf("listing CA config maps in %s namespace: %w", operatorNamespace, err)
	}
	caConfigData := ""
	if len(allCaConfigMaps.Items) > 0 {
		log.Info("using CA config map", "name", allCaConfigMaps.Items[0].Name)
		caConfigData = allCaConfigMaps.Items[0].Data[tektonconsts.CaConfigMapKey]
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		StringData: secretTokens,
	}

	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: configmaps,
	}

	var caConfigMap *corev1.ConfigMap
	if caConfigData != "" {
		caConfigMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      caConfigMapName,
				Namespace: namespace,
			},
			Data: map[string]string{tektonconsts.CaConfigMapKey: caConfigData},
		}
	}

	// Determine the service account from the source build PLR.
	saName := nudgingPLR.Spec.TaskRunTemplate.ServiceAccountName
	if saName == "" {
		saName = tektonconsts.DefaultPipelineServiceAccount
	}
	if err := c.Get(ctx, types.NamespacedName{Name: saName, Namespace: namespace}, &corev1.ServiceAccount{}); err != nil {
		return fmt.Errorf("service account %s not found in namespace %s: %w", saName, namespace, err)
	}

	trueBool := true
	falseBool := false
	renovateImageUrl := os.Getenv(tektonconsts.RenovateImageEnvName)
	if renovateImageUrl == "" {
		renovateImageUrl = tektonconsts.DefaultRenovateImageUrl
	}

	pipelineRun := &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				tektonconsts.NudgeTypeLabel: tektonconsts.NudgePipelineRunTypeValue,
			},
			Annotations: map[string]string{
				tektonconsts.NudgedComponentsAnnotation: joinNudgedComponentNames(targets),
				tektonconsts.NudgingCommitAnnotation:    extractCommitHash(buildResult.GitRepoAtShaLink),
				tektonconsts.NudgingComponentAnnotation: buildResult.SourceComponentName,
				tektonconsts.NudgingImageAnnotation:     fmt.Sprintf("%s:%s", buildResult.BuiltImageRepository, buildResult.BuiltImageTag),
				tektonconsts.NudgingPipelineAnnotation:  nudgingPLR.Name,
			},
		},
		Spec: tektonv1.PipelineRunSpec{
			PipelineSpec: &tektonv1.PipelineSpec{
				Tasks: []tektonv1.PipelineTask{{
					Name: "renovate",
					TaskSpec: &tektonv1.EmbeddedTask{
						TaskSpec: tektonv1.TaskSpec{
							Steps: []tektonv1.Step{{
								Name:  "renovate",
								Image: renovateImageUrl,
								Env:   renovateDebugEnv(),
								// The Secret is mounted as a volume (addNudgeSecretVolume) rather than injected with
								// envFrom: a missing envFrom Secret fails the TaskRun permanently, while a missing
								// volume source only makes the pod wait for it, like the ConfigMap volumes.
								Command: []string{"bash", "-c", nudgeShellCommand(renovateCmds)},
								VolumeMounts: []corev1.VolumeMount{
									{
										Name:      name,
										MountPath: "/configs",
									},
								},
								SecurityContext: &corev1.SecurityContext{
									Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
									RunAsNonRoot:             &trueBool,
									AllowPrivilegeEscalation: &falseBool,
									SeccompProfile: &corev1.SeccompProfile{
										Type: corev1.SeccompProfileTypeRuntimeDefault,
									},
								},
							}},
							Volumes: []corev1.Volume{
								{
									Name: name,
									VolumeSource: corev1.VolumeSource{
										ConfigMap: &corev1.ConfigMapVolumeSource{
											LocalObjectReference: corev1.LocalObjectReference{Name: name},
										},
									},
								},
							},
						},
					},
				}},
			},
			TaskRunTemplate: tektonv1.PipelineTaskRunTemplate{
				ServiceAccountName: saName,
			},
		},
	}

	if caConfigData != "" {
		caVolume := corev1.Volume{
			Name: tektonconsts.CaVolumeMountName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: caConfigMapName},
					Items: []corev1.KeyToPath{
						{
							Key:  tektonconsts.CaConfigMapKey,
							Path: tektonconsts.CaFilePath,
						},
					},
				},
			},
		}
		caVolumeMount := corev1.VolumeMount{
			Name:      tektonconsts.CaVolumeMountName,
			MountPath: tektonconsts.CaMountPath,
			ReadOnly:  true,
		}
		pipelineRun.Spec.PipelineSpec.Tasks[0].TaskSpec.Volumes = append(
			pipelineRun.Spec.PipelineSpec.Tasks[0].TaskSpec.Volumes, caVolume)
		pipelineRun.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0].VolumeMounts = append(
			pipelineRun.Spec.PipelineSpec.Tasks[0].TaskSpec.Steps[0].VolumeMounts, caVolumeMount)
	}

	addNudgeSecretVolume(pipelineRun, name)

	// IS never touches spec.status: tekton-kueue suspends the PipelineRun on creation and starts it
	// when its Workload is admitted. The pod waits for the support objects it mounts if admission
	// comes before they exist.
	persisted, created, err := ensureNudgePipelineRun(ctx, c, pipelineRun)
	if err != nil {
		return fmt.Errorf("creating or loading nudge PipelineRun %s: %w", name, err)
	}
	if err := createNudgeSupportObjectsOrCancel(ctx, c, persisted, secret, configMap, caConfigMap); err != nil {
		return err
	}

	log.Info("nudge PipelineRun created", "name", persisted.Name, "targets", len(targets), "adopted", !created)
	return nil
}

// NudgePipelineRunNameForBuild returns the name of the immediate-nudge Renovate PipelineRun for the
// build PipelineRun's current attempt (see NudgeCreateFailuresAnnotation).
func NudgePipelineRunNameForBuild(buildPLR *tektonv1.PipelineRun) string {
	return fmt.Sprintf("renovate-pipeline-%s", nudgeAttemptSuffix(string(buildPLR.UID), nudgeCreateFailures(buildPLR)))
}

// NudgePipelineRunNameForBatchedTarget returns a deterministic Renovate PipelineRun name for a batched
// nudge to a single target, distinct from the immediate per-build name and from other batched targets.
func NudgePipelineRunNameForBatchedTarget(buildPLR *tektonv1.PipelineRun, targetComponent string) string {
	return NudgePipelineRunNameForBatchedTargetUID(buildPLR.UID, targetComponent)
}

// NudgePipelineRunNameForBatchedTargetUID is like NudgePipelineRunNameForBatchedTarget but uses a
// captured build PipelineRun UID when the build object has already been pruned.
func NudgePipelineRunNameForBatchedTargetUID(pipelineRunUID types.UID, targetComponent string) string {
	return fmt.Sprintf("renovate-pipeline-%s", deterministicSuffix(string(pipelineRunUID)+":"+targetComponent))
}

// deterministicSuffix returns a short hex string derived from the input,
// suitable for generating stable resource names from a build PLR UID.
func deterministicSuffix(input string) string {
	h := sha256.Sum256([]byte(input))
	return hex.EncodeToString(h[:])[:12]
}

// addNudgeSecretVolume mounts the nudge Secret into the Renovate step as read-only files.
//
// The Secret is a volume and not an envFrom source on purpose. tekton-kueue owns spec.status and
// starts the PipelineRun when its Workload is admitted, which can happen before IS has created the
// Secret. A missing envFrom Secret makes Tekton fail the TaskRun permanently, while a missing volume
// source only makes the pod wait until the Secret exists, like the ConfigMap volumes do.
func addNudgeSecretVolume(plr *tektonv1.PipelineRun, secretName string) {
	task := plr.Spec.PipelineSpec.Tasks[0].TaskSpec
	task.Volumes = append(task.Volumes, corev1.Volume{
		Name: tektonconsts.NudgeSecretVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: secretName},
		},
	})
	task.Steps[0].VolumeMounts = append(task.Steps[0].VolumeMounts, corev1.VolumeMount{
		Name:      tektonconsts.NudgeSecretVolumeName,
		MountPath: tektonconsts.NudgeSecretMountPath,
		ReadOnly:  true,
	})
}

// nudgeShellCommand joins the Renovate commands and prefixes them with the export of every file in
// the mounted nudge Secret as a TOKEN_<key> environment variable, which is the name envFrom with the
// TOKEN_ prefix used to give each key. The glob skips the hidden entries the kubelet adds to a
// Secret volume.
func nudgeShellCommand(renovateCmds []string) string {
	exportTokens := fmt.Sprintf(`for f in %s/*; do export "TOKEN_$(basename "$f")=$(cat "$f")"; done`,
		tektonconsts.NudgeSecretMountPath)
	return exportTokens + "; " + strings.Join(renovateCmds, "; ")
}

// ReadCustomRenovateConfigMap reads custom Renovate options from a ConfigMap
// referenced by the component annotation, falling back to the namespace-wide
// ConfigMap.  Returns a zero-value struct (not nil) when no ConfigMap exists.
func ReadCustomRenovateConfigMap(ctx context.Context, c client.Client, component *applicationapiv1alpha1.Component) (*CustomRenovateOptions, error) {
	log := logger.FromContext(ctx)
	opts := &CustomRenovateOptions{}

	cmName := tektonconsts.NamespaceWideRenovateConfigMapName
	if component.Annotations != nil {
		if perComponent := component.Annotations[tektonconsts.CustomRenovateConfigMapAnnotation]; perComponent != "" {
			cmName = perComponent
		}
	}

	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: cmName, Namespace: component.Namespace}, cm); err != nil {
		if errors.IsNotFound(err) {
			if cmName != tektonconsts.NamespaceWideRenovateConfigMapName {
				log.Info("custom renovate config map in component annotation doesn't exist", "configMapName", cmName)
			}
			return opts, nil
		}
		return opts, err
	}
	log.Info("using custom renovate config map", "configMapName", cmName)

	if v, ok := cm.Data[renovateConfigMapAutomergeKey]; ok {
		if parsed, err := strconv.ParseBool(v); err == nil {
			opts.Automerge = parsed
		}
	}

	if v, ok := cm.Data[renovateConfigMapPlatformAutomergeKey]; ok {
		if parsed, err := strconv.ParseBool(v); err == nil {
			opts.PlatformAutomerge = parsed
		}
	} else {
		// Renovate default is true
		opts.PlatformAutomerge = true
	}

	if v, ok := cm.Data[renovateConfigMapIgnoreTestsKey]; ok {
		if parsed, err := strconv.ParseBool(v); err == nil {
			opts.IgnoreTests = parsed
		}
	}

	if v, ok := cm.Data[renovateConfigMapGitLabIgnoreApprovalsKey]; ok {
		if parsed, err := strconv.ParseBool(v); err == nil {
			opts.GitLabIgnoreApprovals = parsed
		}
	}

	if v, ok := cm.Data[renovateConfigMapAutomergeTypeKey]; ok {
		opts.AutomergeType = v
	}

	if v, ok := cm.Data[renovateConfigMapCommitMessagePrefixKey]; ok {
		opts.CommitMessagePrefix = v
	}

	if v, ok := cm.Data[renovateConfigMapCommitMessageSuffixKey]; ok {
		opts.CommitMessageSuffix = v
	}

	if v, ok := cm.Data[renovateConfigMapFileMatchKey]; ok {
		parts := strings.Split(v, ",")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		opts.FileMatch = parts
	}

	if v, ok := cm.Data[renovateConfigMapAutomergeScheduleKey]; ok {
		parts := strings.Split(v, ";")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		opts.AutomergeSchedule = parts
	}

	if v, ok := cm.Data[renovateConfigMapLabelsKey]; ok {
		parts := strings.Split(v, ",")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		opts.Labels = parts
	}

	return opts, nil
}

// RandomString returns a cryptographically random hex string of the given length.
func RandomString(length int) string {
	bytes := make([]byte, length/2+1)
	if _, err := rand.Read(bytes); err != nil {
		panic("failed to read from random generator")
	}
	return hex.EncodeToString(bytes)[:length]
}

func joinNudgedComponentNames(targets []NudgeTarget) string {
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.ComponentName)
	}
	return strings.Join(names, " ")
}

var commitHashRegex = regexp.MustCompile(`[a-f0-9]{40}`)

func extractCommitHash(commitUrl string) string {
	parts := strings.Split(commitUrl, "/")
	if len(parts) < 2 {
		return ""
	}
	candidate := parts[len(parts)-1]
	if !commitHashRegex.MatchString(candidate) {
		return ""
	}
	return candidate
}
