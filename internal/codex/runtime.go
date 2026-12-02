package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/marketbroker"
	"github.com/google/uuid"
)

const (
	StateNotConfigured = "not_configured"
	StateVerifying     = "verifying"
	StateStarting      = "starting"
	StateInitializing  = "initializing"
	StateReady         = "ready"
	StateStopping      = "stopping"
	StateStopped       = "stopped"
	StateFailed        = "failed"
)

const (
	defaultStartupTimeout  = 10 * time.Second
	defaultRequestTimeout  = 30 * time.Second
	defaultShutdownTimeout = 10 * time.Second
	defaultMaxMessageBytes = 16 << 20
	defaultWriteQueueDepth = 64
	defaultStderrTailBytes = 64 << 10
)

const (
	feat137D4DeterministicProducerHostEnv   = "YIJIE_FEAT137_D4_DETERMINISTIC_PRODUCER_ENABLED"
	feat137DeterministicApprovalProducerEnv = "YIJIE_FEAT137_DETERMINISTIC_APPROVAL_PRODUCER"
)

type Config struct {
	PersonalAccount                bool
	CreditProviderBase             string
	ObserveCreditFact              func(string, json.RawMessage)
	BindCreditChild                func(string, string) error
	Market                         MarketConfig
	ChatModelsEnabled              bool
	KimiK31Candidate               bool
	KimiK31AllowManagedPredecessor bool
	KimiK31ExecutionPaused         bool
	KimiAPIKey                     string
	BinaryPath                     string
	ManifestPath                   string
	CodexHome                      string
	StartupTimeout                 time.Duration
	RequestTimeout                 time.Duration
	ShutdownTimeout                time.Duration
	MaxMessageBytes                int
	WriteQueueDepth                int
	StderrTailBytes                int
	MiniMax                        MiniMaxConfig
	FakeResponses                  FakeResponsesConfig
	ManagedReasoningProfile        ManagedReasoningProfile
	DynamicToolsEnabled            bool
	HostImagesEnabled              bool
	BuiltinMediaEnabled            bool
	BuiltinWebEnabled              bool              // Native-managed delegation; unavailable until service/worker admission is installed.
	BuiltinWebApprovals            map[string]string // Explicit native per-tool policy; empty uses auto.
	BuiltinVideoEnabled            bool
	NativeToolsEnabled             bool
	DocumentRuntimeEnabled         bool
	LegacySkillCatalogEnabled      bool
	NativeSkillMarketplaceEnabled  bool
	SkillMarketplaceRoots          []string
	InteractionToolsEnabled        bool
	ToolSearchEnabled              bool
	CommandApprovalEnabled         bool
	RuntimePermissionsEnabled      bool
	// Native weighted budget for a loaded ordinary-chat root session tree.
	// modelWindowBudget selects the managed default; zero preserves native config.
	RolloutBudgetLimitTokens      int64
	PermissionVerificationBaseURL string
	PermissionVerificationPolicy  string
	// DeterministicApprovalProducerEnabled is a D4-only, Host-validated
	// producer gate. It never changes the command approval authority or
	// execution permissions and cannot be enabled without that authority.
	DeterministicApprovalProducerEnabled bool

	// testArtifactPolicy is intentionally package-private. Production always
	// uses the exact Runtime Baseline 0 artifact policy.
	testArtifactPolicy *artifactPolicy
	// testBeforeArtifactVerification exposes a deterministic cancellation
	// boundary without starting a process. Production never sets it.
	testBeforeArtifactVerification func(context.Context) error
	// These two additional safe test boundaries prove Shutdown linearization
	// around CODEX_HOME mutation and process start. Production never sets them.
	testAfterCodexHomeAuthorityAcquired func(context.Context) error
	testBeforeProcessStart              func(context.Context) error
}

func DefaultConfig() Config {
	return Config{
		StartupTimeout:           defaultStartupTimeout,
		RequestTimeout:           defaultRequestTimeout,
		ShutdownTimeout:          defaultShutdownTimeout,
		MaxMessageBytes:          defaultMaxMessageBytes,
		WriteQueueDepth:          defaultWriteQueueDepth,
		StderrTailBytes:          defaultStderrTailBytes,
		RolloutBudgetLimitTokens: modelWindowBudget,
	}
}

func (c Config) Configured() bool {
	return c.BinaryPath != "" || c.ManifestPath != "" || c.CodexHome != ""
}

func (c Config) validate() error {
	if c.BuiltinWebEnabled && (!c.NativeToolsEnabled || !c.RuntimePermissionsEnabled) {
		return errors.New("builtin web requires the managed native tool profile")
	}
	for name, mode := range c.BuiltinWebApprovals {
		if !c.BuiltinWebEnabled || !builtinWebTool(name) || (mode != "auto" && mode != "prompt") {
			return errors.New("unsupported builtin web native approval policy")
		}
	}
	if err := c.validateSkillMarketplace(); err != nil {
		return err
	}
	if c.DocumentRuntimeEnabled && (!c.NativeToolsEnabled || !c.InteractionToolsEnabled || !c.RuntimePermissionsEnabled) {
		return errors.New("document environment requires the paired cooperative native profile")
	}

	if c.ToolSearchEnabled && (!c.InteractionToolsEnabled || !c.NativeToolsEnabled || !c.KimiK31Candidate) {
		return errors.New("tool search requires the paired native interaction profile")
	}
	if c.InteractionToolsEnabled && !c.NativeToolsEnabled {
		return errors.New("interaction tools require the native tool profile")
	}
	if c.NativeToolsEnabled && (!c.KimiK31Candidate || !c.RuntimePermissionsEnabled || !c.ChatModelsEnabled || c.DynamicToolsEnabled || c.FakeResponses.Enabled) {
		return errors.New("native tool integration requires the managed local model profile")
	}
	if c.RolloutBudgetLimitTokens < modelWindowBudget {
		return errors.New("invalid native rollout budget limit")
	}
	if err := c.Market.validate(); err != nil {
		return err
	}
	if (c.KimiK31AllowManagedPredecessor || c.KimiK31ExecutionPaused) && !c.KimiK31Candidate {
		return errors.New("Kimi activation settings require the explicit candidate")
	}
	if c.HostImagesEnabled && (!c.KimiK31Candidate || !c.RuntimePermissionsEnabled || c.DynamicToolsEnabled) {
		return errors.New("Host image generation requires the managed stable candidate")
	}
	if c.BuiltinVideoEnabled && !c.BuiltinMediaEnabled {
		return errors.New("builtin video requires the existing native media profile")
	}
	if c.BuiltinMediaEnabled && (!c.NativeToolsEnabled || c.HostImagesEnabled || c.DynamicToolsEnabled) {
		return errors.New("builtin MCP images require native tools with the legacy image producers disabled")
	}
	if c.KimiK31Candidate && (!c.ChatModelsEnabled || c.DynamicToolsEnabled) {
		return errors.New("Kimi K3.1 candidate requires managed models; independent dynamic image generation is not enabled")
	}
	if c.Market.enabled() && !c.ChatModelsEnabled {
		return errors.New("market connectors require the managed chat model profile")
	}
	if c.BinaryPath == "" || c.ManifestPath == "" || c.CodexHome == "" {
		return errors.New("runtime binary, manifest, and CODEX_HOME must all be configured")
	}
	if !filepath.IsAbs(c.CodexHome) {
		return errors.New("CODEX_HOME must be an absolute path")
	}
	if c.FakeResponses.Enabled {
		if err := validateFEAT126CodexHome(c.CodexHome); err != nil {
			return err
		}
	} else {
		if err := validateManagedCodexHome(c.CodexHome); err != nil {
			return err
		}
	}
	if c.StartupTimeout <= 0 || c.RequestTimeout <= 0 || c.ShutdownTimeout <= 0 {
		return errors.New("runtime timeouts must be positive")
	}
	if c.MaxMessageBytes < 1024 {
		return errors.New("runtime maximum message size must be at least 1024 bytes")
	}
	if c.WriteQueueDepth < 1 {
		return errors.New("runtime write queue depth must be positive")
	}
	if c.StderrTailBytes < 1024 {
		return errors.New("runtime stderr tail size must be at least 1024 bytes")
	}
	if c.ChatModelsEnabled && (!c.RuntimePermissionsEnabled || !c.MiniMax.Enabled || c.CommandApprovalEnabled || c.FakeResponses.Enabled) {
		return errors.New("chat models require the local native permissions profile")
	}
	if !c.ChatModelsEnabled && c.KimiAPIKey != "" {
		return errors.New("Kimi key configured while chat models are disabled")
	}
	if c.KimiAPIKey != "" {
		if err := (MiniMaxConfig{Enabled: true, APIKey: c.KimiAPIKey}).validate(); err != nil {
			return errors.New("Kimi key is invalid")
		}
	}
	if err := c.MiniMax.validate(); err != nil {
		return err
	}
	if err := c.FakeResponses.validate(); err != nil {
		return err
	}
	if c.MiniMax.Enabled && c.FakeResponses.Enabled {
		return errors.New("MiniMax and fake Responses providers are mutually exclusive")
	}
	if err := c.ManagedReasoningProfile.validate(c.MiniMax.Enabled, c.DynamicToolsEnabled); err != nil {
		return err
	}
	if c.ManagedReasoningProfile == ManagedReasoningProfileNativeHighRaw && (!c.RuntimePermissionsEnabled || c.CommandApprovalEnabled || c.FakeResponses.Enabled) {
		return errors.New("native reasoning requires current native Runtime permissions")
	}
	if c.DynamicToolsEnabled && !c.MiniMax.Enabled {
		return errors.New("Runtime dynamic tools require the MiniMax provider")
	}
	if c.CommandApprovalEnabled && (!c.MiniMax.Enabled || c.FakeResponses.Enabled || c.DynamicToolsEnabled) {
		return errors.New("Runtime command approvals require the exact stable MiniMax profile without dynamic tools")
	}
	if c.DeterministicApprovalProducerEnabled && !c.CommandApprovalEnabled {
		return errors.New("Runtime deterministic approval producer requires FEAT-137 command approval authority")
	}
	return nil
}

func validateFEAT126CodexHome(path string) error {
	if err := validateManagedCodexHome(path); err != nil {
		return fmt.Errorf("FEAT-126 CODEX_HOME authority: %w", err)
	}
	return nil
}

type Status struct {
	State           string `json:"state"`
	Ready           bool   `json:"ready"`
	RuntimeVersion  string `json:"runtime_version,omitempty"`
	UpstreamTag     string `json:"upstream_tag,omitempty"`
	UpstreamCommit  string `json:"upstream_commit,omitempty"`
	Transport       string `json:"transport"`
	ExperimentalAPI bool   `json:"experimental_api"`
	FailureCode     string `json:"failure_code,omitempty"`
	ModelProvider   string `json:"model_provider,omitempty"`
	Model           string `json:"model,omitempty"`
}

type Manager struct {
	skillResourceAdmission sync.RWMutex
	skillSubmissionReady   atomic.Bool
	artifactMCPURL         string
	artifactMCPToken       string
	mediaMCPURL            string
	mediaMCPToken          string
	builtinWeb             builtinWebRuntime
	market                 marketRuntimeState
	permissionCallbacks    runtimeApprovalCallbacks
	userInputs             userInputCallbacks
	threadOperation        sync.Mutex // Shared starts, model changes and scheduled operations.
	config                 Config
	logger                 *slog.Logger

	mu               sync.Mutex
	status           Status
	artifact         ArtifactInfo
	started          bool
	cmd              *exec.Cmd
	client           *Client
	exitDone         chan struct{}
	stderr           *tailBuffer
	nativeConfigArgs []string

	startDone             chan struct{}
	startupCancel         context.CancelFunc
	shutdownRequested     bool
	codexHomeAuthority    *managedCodexHomeAuthority
	authorityCleanupError error

	notificationHandler    NotificationHandler
	dynamicToolHandler     DynamicToolHandler
	hostImageHandler       HostImageHandler
	commandApprovalHandler CommandApprovalHandler
	runtimeGeneration      string
	deleteWaiters          map[string]chan struct{}
	titleCollectors        map[string]*titleCollector
	pendingTitleStarts     int
	draftProofs            map[string]scheduledDraftProof
	kimiK31ThreadProfiles  map[string]string          // guarded by threadOperation
	publicationThreads     map[string]publicationMode // guarded by threadOperation
}

func NewManager(config Config, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Manager{
		config: config,
		logger: logger,
		status: Status{
			State:           StateNotConfigured,
			Transport:       ExpectedTransport,
			ExperimentalAPI: config.DynamicToolsEnabled,
		},
		runtimeGeneration: uuid.NewString(),
		deleteWaiters:     make(map[string]chan struct{}),
		titleCollectors:   make(map[string]*titleCollector),
	}
}

func (m *Manager) Snapshot() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Manager) Start(ctx context.Context) (returnErr error) {
	lifecycleCtx, lifecycleCancel := context.WithCancel(ctx)
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		lifecycleCancel()
		return errors.New("runtime manager may only be started once")
	}
	if m.shutdownRequested {
		m.mu.Unlock()
		lifecycleCancel()
		return errors.New("runtime shutdown was requested before startup")
	}
	m.started = true
	m.startDone = make(chan struct{})
	m.startupCancel = lifecycleCancel
	startDone := m.startDone
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.startupCancel = nil
		close(startDone)
		m.mu.Unlock()
		lifecycleCancel()
	}()

	if !m.config.Configured() {
		m.fail("runtime_not_configured")
		return errors.New("runtime is not configured")
	}
	if err := m.config.validate(); err != nil {
		m.fail("runtime_config_invalid")
		return err
	}
	if err := m.StartMarketProvider(lifecycleCtx); err != nil {
		m.fail("market_worker_unavailable")
		return err
	}
	m.mu.Lock()
	dynamicToolHandler := m.dynamicToolHandler
	commandApprovalHandler := m.commandApprovalHandler
	hostImageHandler := m.hostImageHandler
	m.mu.Unlock()
	if m.config.HostImagesEnabled && hostImageHandler == nil {
		return errors.New("managed image handler unavailable")
	}
	if m.config.DynamicToolsEnabled && dynamicToolHandler == nil {
		m.fail("runtime_config_invalid")
		return errors.New("Runtime dynamic tool handler is not configured")
	}
	if m.config.CommandApprovalEnabled && commandApprovalHandler == nil {
		m.fail("runtime_config_invalid")
		return errors.New("Runtime command approval handler is not configured")
	}
	if err := m.startupBoundaryError(lifecycleCtx); err != nil {
		m.fail("startup_cancelled")
		return err
	}
	startupCtx, cancel := context.WithTimeout(lifecycleCtx, m.config.StartupTimeout)
	defer cancel()
	m.setState(StateVerifying)
	if hook := m.config.testBeforeArtifactVerification; hook != nil {
		if err := hook(startupCtx); err != nil {
			m.fail("startup_cancelled")
			return err
		}
	}
	if err := m.startupBoundaryError(startupCtx); err != nil {
		m.fail("startup_cancelled")
		return err
	}
	var artifact ArtifactInfo
	var err error
	if m.config.testArtifactPolicy == nil {
		artifact, err = VerifyArtifact(
			startupCtx, m.config.BinaryPath, m.config.ManifestPath, m.config.StartupTimeout,
		)
	} else {
		artifact, err = verifyArtifactWithPolicy(
			startupCtx,
			m.config.BinaryPath,
			m.config.ManifestPath,
			m.config.StartupTimeout,
			*m.config.testArtifactPolicy,
		)
	}
	if err != nil {
		m.fail("artifact_verification_failed")
		return err
	}
	if (m.config.NativeSkillMarketplaceEnabled && !artifact.supportsNativeSkillMarketplace()) || (m.config.DocumentRuntimeEnabled && !artifact.supportsDocuments()) || (m.config.ToolSearchEnabled && !artifact.supportsToolSearch()) || m.config.InteractionToolsEnabled != artifact.supportsInteractionTools() || m.config.NativeToolsEnabled != artifact.supportsNativeTools() ||
		(!m.config.NativeToolsEnabled && m.config.HostImagesEnabled != artifact.supportsHostImages()) ||
		(m.config.HostImagesEnabled && !artifact.supportsHostImages()) || m.config.KimiK31Candidate != artifact.SupportsKimiK31() {
		m.fail("artifact_verification_failed")
		return errors.New("Kimi candidate and Runtime artifact must match exactly")
	}
	m.setArtifact(artifact)
	if err := m.startupBoundaryError(startupCtx); err != nil {
		m.fail("startup_cancelled")
		return err
	}

	authority, err := acquireManagedCodexHomeAuthority(m.config.CodexHome)
	if err != nil {
		m.fail("provider_config_failed")
		return err
	}
	if m.config.NativeSkillMarketplaceEnabled {
		authority.nativeSkillRoots = append([]string(nil), m.config.SkillMarketplaceRoots...)
	}
	m.mu.Lock()
	if m.shutdownRequested || startupCtx.Err() != nil {
		m.mu.Unlock()
		releaseErr := authority.releaseWithoutCleanup()
		m.fail("startup_cancelled")
		return errors.Join(m.startupBoundaryError(startupCtx), releaseErr)
	}
	authority.nativeCommandRules = m.config.RuntimePermissionsEnabled && !m.config.CommandApprovalEnabled && !m.config.FakeResponses.Enabled
	m.codexHomeAuthority = authority
	m.authorityCleanupError = nil
	m.mu.Unlock()
	processOwnsAuthority := false
	cleanupAuthority := false
	defer func() {
		if processOwnsAuthority {
			return
		}
		if cleanupErr := m.releaseManagedCodexHomeAuthority(cleanupAuthority); cleanupErr != nil {
			m.fail("provider_config_failed")
			returnErr = errors.Join(returnErr, fmt.Errorf("cleanup managed CODEX_HOME: %w", cleanupErr))
		}
	}()

	if hook := m.config.testAfterCodexHomeAuthorityAcquired; hook != nil {
		if err := hook(startupCtx); err != nil {
			m.fail("startup_cancelled")
			return err
		}
	}
	if err := m.startupBoundaryError(startupCtx); err != nil {
		m.fail("startup_cancelled")
		return err
	}

	var providerErr error
	m.mu.Lock()
	if m.shutdownRequested || startupCtx.Err() != nil {
		m.mu.Unlock()
		m.fail("startup_cancelled")
		return m.startupBoundaryError(startupCtx)
	}
	cleanupAuthority = true
	rulePlan, providerErr := authority.preflightFEAT137ExecPolicy()
	if providerErr == nil && m.config.MiniMax.Enabled {
		if m.usesNativeConfigLayers() {
			m.nativeConfigArgs, providerErr = prepareNativeLayeredConfig(authority, m.config.ManagedReasoningProfile)
		} else {
			providerErr = prepareMiniMaxCodexHomeForAuthority(
				authority,
				m.config.ManagedReasoningProfile,
				m.config.CommandApprovalEnabled,
			)
		}
		if providerErr == nil {
			m.status.ModelProvider = MiniMaxProviderID
			m.status.Model = MiniMaxModel
		}
	}
	if providerErr == nil && m.config.PersonalAccount {
		var scoped []string
		scoped, providerErr = m.scopedPermissionArguments()
		m.nativeConfigArgs = append(m.nativeConfigArgs, scoped...)
	}
	if providerErr == nil && m.config.ChatModelsEnabled {
		var extra []string
		if m.config.KimiK31Candidate {
			extra, providerErr = prepareKimiK31LayerWithPredecessor(authority, m.config.KimiK31AllowManagedPredecessor)
		} else {
			extra, providerErr = prepareChatModelLayer(authority)
		}
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
			m.status.ModelProvider = "kimi"
			m.status.Model = "kimi-k3"
			if m.config.KimiK31Candidate {
				m.status.Model = "kimi-k3.1-pro"
			}
		}
	}
	if providerErr == nil && m.config.FakeResponses.Enabled {
		providerErr = prepareFakeResponsesCodexHome(authority, m.config.FakeResponses)
		if providerErr == nil {
			m.status.ModelProvider = MiniMaxProviderID
			m.status.Model = MiniMaxModel
		}
	}
	if providerErr == nil && (m.MarketEnabled() || m.config.NativeToolsEnabled) {
		var extra []string
		extra, providerErr = marketNativeLayerArguments()
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
		}
	}
	if providerErr == nil && m.config.NativeToolsEnabled {
		var extra []string
		extra, providerErr = prepareNativeToolsLayer(authority)
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
		}
	}
	if providerErr == nil && m.config.DocumentRuntimeEnabled {
		var extra []string
		extra, providerErr = documentRuntimeArguments()
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
		}
	}
	if providerErr == nil && m.config.ToolSearchEnabled {
		providerErr = prepareToolSearchLayer(authority)
	}

	if providerErr == nil && m.config.InteractionToolsEnabled {
		var extra []string
		extra, providerErr = interactionToolsArguments()
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
		}
	}
	if providerErr == nil && m.config.BuiltinMediaEnabled {
		var extra []string
		extra, providerErr = mediaNativeLayerArguments()
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
		}
	}
	if providerErr == nil && m.config.BuiltinWebEnabled {
		var extra []string
		extra, providerErr = m.builtinWebNativeArguments()
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
		}
	}

	if providerErr == nil && m.config.NativeSkillMarketplaceEnabled {
		var extra []string
		extra, providerErr = m.skillMarketplaceArguments()
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
		}
	}
	if providerErr == nil && m.config.KimiK31Candidate {
		var extra []string
		extra, providerErr = m.kimiK31MeterArguments()
		if providerErr == nil {
			m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
		}
	}
	if providerErr == nil && m.config.CreditProviderBase != "" {
		var extra []string
		extra, providerErr = nativeConfigArguments([]byte(fmt.Sprintf("[model_providers.minimax]\nbase_url = %q\n[model_providers.kimi]\nbase_url = %q\n", m.config.CreditProviderBase+"/minimax/v1", m.config.CreditProviderBase+"/kimi/v1")))
		m.nativeConfigArgs = append(m.nativeConfigArgs, extra...)
	}
	if providerErr == nil {
		providerErr = authority.applyFEAT137ExecPolicy(m.config.CommandApprovalEnabled, rulePlan)
	}
	m.mu.Unlock()
	if providerErr != nil {
		m.fail("provider_config_failed")
		return providerErr
	}

	if hook := m.config.testBeforeProcessStart; hook != nil {
		if err := hook(startupCtx); err != nil {
			m.fail("startup_cancelled")
			return err
		}
	}
	if err := m.startupBoundaryError(startupCtx); err != nil {
		m.fail("startup_cancelled")
		return err
	}
	if err := m.validateManagedProviderAuthority(authority); err != nil {
		m.fail("provider_config_failed")
		return err
	}

	m.mu.Lock()
	if m.shutdownRequested || startupCtx.Err() != nil {
		m.mu.Unlock()
		m.fail("startup_cancelled")
		return m.startupBoundaryError(startupCtx)
	}
	m.status.State = StateStarting
	m.status.Ready = false
	stdin, stdout, cmd, stderr, err := m.startProcess()
	if err != nil {
		m.status.State = StateFailed
		m.status.Ready = false
		m.status.FailureCode = "runtime_start_failed"
		m.mu.Unlock()
		return err
	}
	m.cmd = cmd
	m.stderr = stderr
	m.exitDone = make(chan struct{})
	m.mu.Unlock()
	processOwnsAuthority = true

	client := NewClient(
		stdin,
		stdout,
		m.config.MaxMessageBytes,
		m.config.WriteQueueDepth,
		m.handleNotification,
		m.handleClientFailure,
	)
	client.setServerRequestHandler(m.handleServerRequest)
	m.mu.Lock()
	m.client = client
	m.mu.Unlock()
	client.Start()
	go m.waitForExit(cmd)

	m.setState(StateInitializing)
	requestCtx, requestCancel := context.WithTimeout(startupCtx, m.config.RequestTimeout)
	defer requestCancel()
	var initialized initializeResponse
	if err := client.Request(requestCtx, "initialize", initializeParams{
		ClientInfo: clientInfo{
			Name:    "yijie_agent_host",
			Title:   "Yijie Agent Host",
			Version: "0.1.0",
		},
		Capabilities: initializeCapabilities{ExperimentalAPI: m.config.DynamicToolsEnabled || m.config.PersonalAccount},
	}, &initialized); err != nil {
		abortErr := m.abortStartup("initialize_failed")
		return errors.Join(fmt.Errorf("initialize app-server: %w", err), abortErr)
	}
	if err := m.validateInitializeResponse(initialized); err != nil {
		abortErr := m.abortStartup("initialize_response_invalid")
		return errors.Join(err, abortErr)
	}
	if err := client.Notify(requestCtx, "initialized", struct{}{}); err != nil {
		abortErr := m.abortStartup("initialized_notification_failed")
		return errors.Join(fmt.Errorf("notify app-server initialized: %w", err), abortErr)
	}

	if m.MarketEnabled() {
		if err := m.StartMarketBroker(requestCtx); err != nil {
			return errors.Join(err, m.abortStartup("market_worker_unavailable"))
		}
	}
	if m.MarketEnabled() || m.config.InteractionToolsEnabled {
		var effective struct {
			Config map[string]json.RawMessage `json:"config"`
		}
		if err := client.Request(requestCtx, "config/read", map[string]any{"includeLayers": false}, &effective); err != nil {
			return errors.Join(errors.New("native configuration unavailable"), m.abortStartup("native_config_unavailable"))
		}
		if m.MarketEnabled() {
			if err := m.validateMarketIsolationConfig(effective.Config); err != nil {
				return errors.Join(err, m.abortStartup("market_isolation_mismatch"))
			}
		}
		if m.config.NativeSkillMarketplaceEnabled {
			if err := m.validateSkillMarketplaceEffective(effective.Config); err != nil {
				return errors.Join(err, m.abortStartup("skill_marketplace_policy_mismatch"))
			}
		}
		if m.config.InteractionToolsEnabled {
			if err := validateInteractionToolsEffectiveConfig(effective.Config); err != nil {
				return errors.Join(err, m.abortStartup("interaction_config_mismatch"))
			}
		}
	}

	if m.config.BuiltinMediaEnabled {
		if err := m.disableLegacySystemImageSkill(requestCtx, client); err != nil {
			return errors.Join(err, m.abortStartup("media_skill_config_unavailable"))
		}
	}

	m.mu.Lock()
	if m.status.State == StateFailed {
		m.mu.Unlock()
		return errors.New("runtime failed during initialization")
	}
	m.status.State = StateReady
	m.status.Ready = true
	m.status.FailureCode = ""
	m.mu.Unlock()
	return nil
}

func (m *Manager) validateManagedProviderAuthority(authority *managedCodexHomeAuthority) error {
	if m.config.ToolSearchEnabled {
		if err := validateToolSearchLayer(authority); err != nil {
			return err
		}
	}
	if m.config.NativeToolsEnabled {
		if err := validateNativeToolsLayer(authority); err != nil {
			return err
		}
	}
	if m.config.ChatModelsEnabled {
		if err := m.validateSelectedChatModelLayer(authority); err != nil {
			return err
		}
	}
	if !m.config.MiniMax.Enabled {
		return nil
	}
	catalog, err := miniMaxModelCatalog()
	if err != nil {
		return err
	}
	if err := authority.validateManagedFileExact(managedModelCatalogName, catalog); err != nil {
		return err
	}
	expected, err := miniMaxManagedConfigForRuntime(
		m.config.CodexHome,
		m.config.ManagedReasoningProfile,
		m.config.CommandApprovalEnabled,
	)
	if err != nil {
		return err
	}
	if m.usesNativeConfigLayers() {
		if err := authority.validateNativeLayeredConfig(expected); err != nil {
			return err
		}
	} else {
		if err := authority.validateManagedFileExact("config.toml", expected); err != nil {
			return err
		}
	}
	if m.config.CommandApprovalEnabled {
		if _, err := authority.preflightFEAT137ExecPolicy(); err != nil {
			return err
		}
	}
	return nil
}

// RuntimeEvidence is a content-free Host-owned projection for the S10BO1
// orchestrator. It never includes executable paths, argv, environment values,
// Runtime messages, or task content.
type RuntimeEvidence struct {
	SchemaVersion  int    `json:"schema_version"`
	RunID          string `json:"run_id"`
	Role           string `json:"role"`
	PID            int    `json:"pid"`
	PPID           int    `json:"ppid"`
	BinarySHA256   string `json:"binary_sha256"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Nonce          string `json:"nonce"`
	Profile        string `json:"profile"`
	State          string `json:"state"`
	Ready          bool   `json:"ready"`
}

func (m *Manager) RuntimeEvidence(runID, nonce, profile string) (RuntimeEvidence, error) {
	if !isCanonicalRFC4122UUIDv4(runID) || !isCanonicalRFC4122UUIDv4(nonce) ||
		profile != "feat-126-s10-local-lab" {
		return RuntimeEvidence{}, errors.New("runtime evidence authority is invalid")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd == nil || m.cmd.Process == nil || m.artifact.BinarySHA256 == "" || m.artifact.ManifestSHA256 == "" {
		return RuntimeEvidence{}, errors.New("runtime process evidence is unavailable")
	}
	return RuntimeEvidence{
		SchemaVersion: 1, RunID: runID, Role: "runtime",
		PID: m.cmd.Process.Pid, PPID: os.Getpid(),
		BinarySHA256: m.artifact.BinarySHA256, ManifestSHA256: m.artifact.ManifestSHA256,
		Nonce: nonce, Profile: profile, State: m.status.State, Ready: m.status.Ready,
	}, nil
}

func (m *Manager) Shutdown(ctx context.Context) (returnErr error) {
	m.mu.Lock()
	m.shutdownRequested = true
	startDone := m.startDone
	startupCancel := m.startupCancel
	started := m.started
	if !started {
		m.status.State = StateStopped
		m.status.Ready = false
		m.status.FailureCode = ""
	}
	m.mu.Unlock()
	if startupCancel != nil {
		startupCancel()
	}
	m.builtinWebTurn(BuiltinWebTurnEvent{State: "closed"})
	// Broker admission closes before Runtime EOF. STOP_PENDING is mapped to
	// the existing bounded graceful-wait contract; ownership is retained.
	if err := m.closeMarketBroker(ctx); err != nil {
		if errors.Is(err, marketbroker.ErrStopPending) {
			return context.DeadlineExceeded
		}
		// A reaped worker's unsuccessful exit does not excuse leaving the
		// still-owned Runtime alive. Finish its normal EOF lifecycle as well.
		defer func() { returnErr = errors.Join(returnErr, err) }()
	}
	if started && startDone != nil {
		select {
		case <-startDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	m.mu.Lock()
	state := m.status.State
	if state == StateNotConfigured {
		m.mu.Unlock()
		return nil
	}
	if state == StateStopped {
		cleanupErr := m.authorityCleanupError
		m.mu.Unlock()
		return cleanupErr
	}
	client := m.client
	process := m.cmd
	exitDone := m.exitDone
	alreadyExited := false
	if exitDone != nil {
		select {
		case <-exitDone:
			alreadyExited = true
		default:
		}
	}
	if alreadyExited {
		cleanupErr := m.authorityCleanupError
		if cleanupErr == nil {
			m.status.State = StateStopped
			m.status.Ready = false
			m.status.FailureCode = ""
		}
		m.mu.Unlock()
		return cleanupErr
	}
	m.status.State = StateStopping
	m.status.Ready = false
	m.mu.Unlock()

	if client != nil {
		_ = client.CloseInput()
	}
	if process == nil || exitDone == nil {
		cleanupErr := m.releaseManagedCodexHomeAuthority(true)
		if cleanupErr != nil {
			m.fail("provider_config_failed")
			return cleanupErr
		}
		m.mu.Lock()
		m.status.State = StateStopped
		m.status.Ready = false
		m.status.FailureCode = ""
		m.mu.Unlock()
		return m.managedCodexHomeCleanupError()
	}

	select {
	case <-exitDone:
		return m.managedCodexHomeCleanupError()
	case <-ctx.Done():
		// Keep the lease and exact Runtime rule until waitForExit observes a
		// real process exit. A timeout must not strong-kill Runtime or expose a
		// gate-off Host to a still-running session reloader.
		return ctx.Err()
	}
}

func (m *Manager) startProcess() (io.WriteCloser, io.ReadCloser, *exec.Cmd, *tailBuffer, error) {
	args := []string{"app-server", "--listen", "stdio://", "--strict-config"}
	if m.usesNativeConfigLayers() {
		args = append(args, m.nativeConfigArgs...)
	}
	cmd := exec.Command(m.config.BinaryPath, args...)
	if m.usesNativeConfigLayers() {
		// The launcher repository is not an active task workspace. Bootstrap
		// from a neutral directory; native thread/start/resume still receives
		// and validates the real task cwd and its project configuration.
		cmd.Dir = string(filepath.Separator)
	}
	miniMaxKey := ""
	if m.config.MiniMax.Enabled {
		miniMaxKey = m.config.MiniMax.APIKey
	}
	cmd.Env = runtimeEnvironment(
		os.Environ(),
		m.config.CodexHome,
		miniMaxKey,
		m.config.DeterministicApprovalProducerEnabled,
	)
	if m.config.ChatModelsEnabled && m.config.KimiAPIKey != "" {
		cmd.Env = append(cmd.Env, KimiRuntimeEnvKey+"="+m.config.KimiAPIKey)
	}
	var environmentErr error
	cmd.Env, environmentErr = m.marketRuntimeEnvironment(cmd.Env)
	if environmentErr != nil {
		return nil, nil, nil, nil, environmentErr
	}
	if m.artifactMCPToken != "" {
		cmd.Env = append(cmd.Env, ArtifactMCPTokenEnv+"="+m.artifactMCPToken)
	}
	if m.mediaMCPToken != "" {
		cmd.Env = append(cmd.Env, MediaMCPTokenEnv+"="+m.mediaMCPToken)
	}
	if m.builtinWeb.token != "" {
		cmd.Env = append(cmd.Env, BuiltinWebMCPTokenEnv+"="+m.builtinWeb.token)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("open runtime stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("open runtime stdout: %w", err)
	}
	stderr := newTailBuffer(m.config.StderrTailBytes)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("start runtime: %w", err)
	}
	return stdin, stdout, cmd, stderr, nil
}

func (m *Manager) waitForExit(cmd *exec.Cmd) {
	err := cmd.Wait()
	cleanupErr := m.releaseManagedCodexHomeAuthority(true)
	m.mu.Lock()
	state := m.status.State
	if cleanupErr != nil {
		m.status.State = StateFailed
		m.status.FailureCode = "provider_config_failed"
	} else if state == StateStopping {
		m.status.State = StateStopped
		m.status.FailureCode = ""
	} else if state != StateFailed {
		m.status.State = StateFailed
		m.status.FailureCode = "runtime_exited"
	}
	m.status.Ready = false
	exitDone := m.exitDone
	approvalHandler := m.commandApprovalHandler
	generation := m.runtimeGeneration
	m.mu.Unlock()
	if cleanupErr != nil {
		m.logger.Warn("managed CODEX_HOME cleanup failed", "failure_code", "provider_config_failed", "detail", "authority_cleanup")
	}
	m.closeUserInputs("", "", "", true)
	if approvalHandler != nil && generation != "" {
		approvalHandler.HandleCommandApprovalGenerationClosed(generation)
	}
	if m.MarketEnabled() {
		ctx, cancel := context.WithTimeout(context.Background(), m.config.ShutdownTimeout)
		if closeErr := m.closeMarketBroker(ctx); closeErr != nil {
			m.logger.Warn("market generation cleanup pending", "failure_code", "market_cleanup_pending")
		}
		cancel()
	}
	if exitDone != nil {
		close(exitDone)
	}
	if err != nil && state != StateStopping {
		m.logger.Warn("Codex Runtime exited", "failure_code", "runtime_exited")
	}
}

func (m *Manager) handleClientFailure(err error) {
	m.mu.Lock()
	state := m.status.State
	client := m.client
	if state != StateStopping && state != StateStopped && state != StateFailed {
		m.status.State = StateFailed
		m.status.Ready = false
		if errors.Is(err, io.EOF) {
			m.status.FailureCode = "runtime_disconnected"
		} else {
			m.status.FailureCode = "protocol_failure"
		}
	}
	approvalHandler := m.commandApprovalHandler
	generation := m.runtimeGeneration
	m.mu.Unlock()
	m.closeUserInputs("", "", "", true)
	if approvalHandler != nil && generation != "" {
		approvalHandler.HandleCommandApprovalGenerationClosed(generation)
	}
	if state != StateStopping && state != StateStopped && client != nil {
		_ = client.CloseInput()
	}
}

func (m *Manager) handleNotification(method string, params json.RawMessage) {
	if m.config.ObserveCreditFact != nil {
		m.config.ObserveCreditFact(method, params)
	}
	m.handlePermissionNotification(method, params)
	m.observeBuiltinWebNotification(method, params)
	m.observeUserInputNotification(method, params)
	m.observeMarketNotification(method, params)
	m.logger.Debug("Codex Runtime notification", "method", method)
	if method == RuntimeNotificationServerRequestResolved {
		fields, err := decodeUniqueJSONObject(params, map[string]struct{}{"requestId": {}, "threadId": {}})
		if err != nil || len(fields) != 2 {
			m.logger.Warn("discarding malformed Runtime request resolution", "failure_code", "approval_resolution_invalid")
			return
		}
		requestIDKey, err := requestIDKey(fields["requestId"])
		var threadID string
		if err != nil || json.Unmarshal(fields["threadId"], &threadID) != nil || threadID == "" {
			m.logger.Warn("discarding malformed Runtime request resolution", "failure_code", "approval_resolution_invalid")
			return
		}
		m.mu.Lock()
		handler := m.commandApprovalHandler
		generation := m.runtimeGeneration
		enabled := m.config.CommandApprovalEnabled
		m.mu.Unlock()
		if enabled && handler != nil && generation != "" {
			handler.HandleCommandApprovalResolved(CommandApprovalResolved{
				RuntimeGeneration: generation,
				RequestIDKey:      requestIDKey,
				ThreadID:          threadID,
			})
		}
		return
	}
	m.mu.Lock()
	if method == "thread/started" {
		var notification struct {
			Thread struct {
				ID        string `json:"id"`
				Ephemeral bool   `json:"ephemeral"`
			} `json:"thread"`
		}
		if json.Unmarshal(params, &notification) == nil && notification.Thread.ID != "" {
			if _, private := m.titleCollectors[notification.Thread.ID]; private || (m.pendingTitleStarts > 0 && notification.Thread.Ephemeral) {
				m.mu.Unlock()
				return
			}
		}
	}
	if method == RuntimeNotificationThreadDeleted {
		var notification struct {
			ThreadID string `json:"threadId"`
		}
		if json.Unmarshal(params, &notification) == nil {
			m.permissionCallbacks.mu.Lock()
			delete(m.permissionCallbacks.nativeRoots, notification.ThreadID)
			m.permissionCallbacks.mu.Unlock()
			if waiter := m.deleteWaiters[notification.ThreadID]; waiter != nil {
				close(waiter)
				delete(m.deleteWaiters, notification.ThreadID)
			}
		}
	}
	var correlated struct {
		ThreadID string `json:"threadId"`
	}
	if json.Unmarshal(params, &correlated) == nil && correlated.ThreadID != "" {
		if collector := m.titleCollectors[correlated.ThreadID]; collector != nil {
			m.mu.Unlock()
			collector.handle(method, params)
			return
		}
	}
	handler := m.notificationHandler
	m.mu.Unlock()
	if handler != nil {
		handler(method, append(json.RawMessage(nil), params...))
	}
}

func (m *Manager) validateInitializeResponse(response initializeResponse) error {
	if response.UserAgent == "" || response.PlatformFamily == "" || response.PlatformOS == "" {
		return errors.New("app-server initialize response is incomplete")
	}
	if response.PlatformFamily != "unix" || response.PlatformOS != "macos" {
		return errors.New("app-server platform does not match the pinned Runtime target")
	}
	if !filepath.IsAbs(response.CodexHome) {
		return errors.New("app-server returned a non-absolute CODEX_HOME")
	}
	expected, err := filepath.EvalSymlinks(m.config.CodexHome)
	if err != nil {
		return fmt.Errorf("resolve configured CODEX_HOME: %w", err)
	}
	actual, err := filepath.EvalSymlinks(response.CodexHome)
	if err != nil {
		return fmt.Errorf("resolve app-server CODEX_HOME: %w", err)
	}
	if filepath.Clean(expected) != filepath.Clean(actual) {
		return errors.New("app-server initialized with an unexpected CODEX_HOME")
	}
	return nil
}

func (m *Manager) abortStartup(code string) error {
	m.mu.Lock()
	if m.status.State != StateFailed {
		m.status.State = StateFailed
		m.status.Ready = false
		m.status.FailureCode = code
	}
	client := m.client
	exitDone := m.exitDone
	m.mu.Unlock()
	if client != nil {
		_ = client.CloseInput()
	}
	if exitDone == nil {
		return nil
	}
	timer := time.NewTimer(m.config.ShutdownTimeout)
	defer timer.Stop()
	select {
	case <-exitDone:
		return m.managedCodexHomeCleanupError()
	case <-timer.C:
		return errors.New("Runtime did not exit normally after startup failure; managed CODEX_HOME lease retained")
	}
}

func (m *Manager) releaseManagedCodexHomeAuthority(cleanup bool) error {
	m.mu.Lock()
	authority := m.codexHomeAuthority
	m.codexHomeAuthority = nil
	m.mu.Unlock()
	if authority == nil {
		return m.managedCodexHomeCleanupError()
	}
	var err error
	if cleanup {
		err = authority.Close()
	} else {
		err = authority.releaseWithoutCleanup()
	}
	m.mu.Lock()
	if err != nil && m.authorityCleanupError == nil {
		m.authorityCleanupError = err
	}
	stored := m.authorityCleanupError
	m.mu.Unlock()
	return stored
}

func (m *Manager) startupBoundaryError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	requested := m.shutdownRequested
	m.mu.Unlock()
	if requested {
		return errors.New("runtime shutdown was requested during startup")
	}
	return nil
}

func (m *Manager) managedCodexHomeCleanupError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.authorityCleanupError
}

func (m *Manager) setArtifact(artifact ArtifactInfo) {
	m.mu.Lock()
	m.artifact = artifact
	m.status.RuntimeVersion = artifact.RuntimeVersion
	m.status.UpstreamTag = artifact.UpstreamTag
	m.status.UpstreamCommit = artifact.UpstreamCommit
	m.status.Transport = artifact.Transport
	m.status.ExperimentalAPI = m.config.DynamicToolsEnabled || m.config.PersonalAccount
	m.mu.Unlock()
}

func (m *Manager) setState(state string) {
	m.mu.Lock()
	m.status.State = state
	m.status.Ready = state == StateReady
	m.mu.Unlock()
}

func (m *Manager) fail(code string) {
	m.mu.Lock()
	m.status.State = StateFailed
	m.status.Ready = false
	m.status.FailureCode = code
	m.mu.Unlock()
}

type clientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

type initializeCapabilities struct {
	ExperimentalAPI bool `json:"experimentalApi"`
}

type initializeParams struct {
	ClientInfo   clientInfo             `json:"clientInfo"`
	Capabilities initializeCapabilities `json:"capabilities"`
}

type initializeResponse struct {
	UserAgent      string `json:"userAgent"`
	CodexHome      string `json:"codexHome"`
	PlatformFamily string `json:"platformFamily"`
	PlatformOS     string `json:"platformOs"`
}

func runtimeEnvironment(
	current []string,
	codexHome string,
	miniMaxAPIKey string,
	deterministicApprovalProducer bool,
) []string {
	// Market data capabilities are generated by a specific worker owner. An
	// ambient value must never enter an ordinary or later Runtime generation.
	current = marketbroker.ScrubRuntimeCapability(current)
	blocked := map[string]struct{}{
		ArtifactMCPTokenEnv:    {},
		MediaMCPTokenEnv:       {},
		BuiltinWebMCPTokenEnv:  {},
		"OPENAI_API_KEY":       {},
		"CODEX_API_KEY":        {},
		"CODEX_ACCESS_TOKEN":   {},
		"CHATGPT_ACCESS_TOKEN": {},
		"MINIMAX_API_KEY":      {},
		"KIMI_API_KEY":         {}, "MOONSHOT_API_KEY": {}, "YIJIE_KIMI_API_KEY": {}, "YIJIE_KIMI_API_KEY_FILE": {},
		"MINIMAX_API_KEY_FILE":                  {},
		"YIJIE_MINIMAX_API_KEY":                 {},
		"YIJIE_MINIMAX_API_KEY_FILE":            {},
		"CODEX_HOME":                            {},
		SorftimeSecretEnv:                       {},
		SorftimeEnabledEnv:                      {},
		SorftimeProxyEnv:                        {},
		feat137D4DeterministicProducerHostEnv:   {},
		feat137DeterministicApprovalProducerEnv: {},
	}
	clean := make([]string, 0, len(current)+2)
	for _, entry := range current {
		name, _, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		if _, remove := blocked[name]; remove {
			continue
		}
		clean = append(clean, entry)
	}
	clean = append(clean, "CODEX_HOME="+codexHome)
	if miniMaxAPIKey != "" {
		clean = append(clean, MiniMaxRuntimeEnvKey+"="+miniMaxAPIKey)
	}
	if deterministicApprovalProducer {
		clean = append(clean, feat137DeterministicApprovalProducerEnv+"=1")
	}
	return clean
}

type tailBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func newTailBuffer(limit int) *tailBuffer {
	return &tailBuffer{limit: limit}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > b.limit {
		b.data = append([]byte(nil), b.data[len(b.data)-b.limit:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(append([]byte(nil), b.data...))
}
