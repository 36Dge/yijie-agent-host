package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/36Dge/yijie-agent-host/internal/personalaccount"
	"github.com/36Dge/yijie-agent-host/internal/turncredits"
	"github.com/google/uuid"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/app"
	"github.com/36Dge/yijie-agent-host/internal/artifact"
	"github.com/36Dge/yijie-agent-host/internal/codex"
	builtinweb "github.com/36Dge/yijie-agent-host/internal/contracts/builtinweb"
	"github.com/36Dge/yijie-agent-host/internal/documents"
	"github.com/36Dge/yijie-agent-host/internal/imagegen"
	"github.com/36Dge/yijie-agent-host/internal/security"
	"github.com/36Dge/yijie-agent-host/internal/session"
	"github.com/36Dge/yijie-agent-host/internal/skillmarket"
	"github.com/36Dge/yijie-agent-host/internal/skills"
	"github.com/36Dge/yijie-agent-host/internal/videogen"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--personal-qualify-binding" {
		if err := personalaccount.QualifyBinding(context.Background(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "personal binding unavailable")
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && (os.Args[1] == "--check-media-credential" || os.Args[1] == "--authorize-media-credential") {
		os.Exit(checkMediaCredential(os.Args[1] == "--authorize-media-credential"))
	}
	logOutput := os.Stdout
	marketMode := os.Getenv("YIJIE_MARKET_CONNECTORS_ENABLED") == "true"
	if marketMode {
		logOutput = os.Stderr
	}
	logger := slog.New(slog.NewJSONHandler(logOutput, nil))
	if err := run(logger); err != nil {
		if marketMode {
			logger.Error("yijie-agent-host stopped", "failure_code", "market_host_stopped")
		} else {
			logProcessFailure(logger, err, os.Getenv("YIJIE_FEAT126_S10_TEST_PROFILE_ENABLED") == "true")
		}
		os.Exit(1)
	}
}

func logProcessFailure(logger *slog.Logger, err error, feat126ExactProfile bool) {
	if feat126ExactProfile {
		logger.Error("yijie-agent-host stopped", "failure_code", "feat126_host_process_failed")
		return
	}
	logger.Error("yijie-agent-host stopped", "error", err)
}

func run(logger *slog.Logger) error {
	if len(os.Args) == 2 && strings.HasPrefix(os.Args[1], "--skill-market-maintenance=") {
		return runSkillMaintenance(logger, strings.TrimPrefix(os.Args[1], "--skill-market-maintenance="))
	}
	config, err := app.LoadConfig()
	if err != nil {
		return err
	}
	var credits *turncredits.Recorder
	var accountClient *personalaccount.Client
	creditSourcesReady := make(chan struct{})
	dsn := os.Getenv("YIJIE_CREDIT_DSN_FILE")
	if os.Getenv("YIJIE_LOGIN_PROFILE") == "phone_sms" {
		instance, e := uuid.Parse(os.Getenv("YIJIE_PERSONAL_HOST_INSTANCE"))
		if e != nil || dsn != "" || config.HostHome == "" || config.Runtime.CodexHome == "" {
			return errors.New("personal Host configuration unavailable")
		}
		accountHome := os.Getenv("YIJIE_PERSONAL_HOME")
		accountClient, e = personalaccount.New(accountHome, instance)
		if e != nil {
			return e
		}
		defer accountClient.Close()
		if config.Runtime.BuiltinWebEnabled && strings.TrimSuffix(os.Getenv("YIJIE_WEB_API_ORIGIN"), "/") == "https://localhost:19443" {
			config.Runtime.Market.WebCA.Path = filepath.Join(accountHome, "ca.pem")
			config.Runtime.Market.WebCA.SHA256 = accountClient.RootSHA256()
		}
		credits, e = turncredits.StartPersonal(config.HostHome, config.Runtime.CodexHome, accountClient, creditSourcesReady)
		if e != nil {
			return e
		}
		config.Runtime.PersonalAccount = true
	} else if dsn != "" {
		if os.Getenv("YIJIE_ENV") != "local" || os.Getenv("YIJIE_LOCAL_PROFILE") != "demo_fast" {
			return errors.New("credits require local Demo")
		}
		worker, e := turncredits.WorkerPath()
		if e != nil {
			return e
		}
		credits, e = turncredits.StartWithHistory(config.HostHome, worker, dsn, config.Runtime.CodexHome, creditSourcesReady)
		if e != nil {
			return e
		}
	}
	if credits != nil {
		defer credits.Close()
		observer, e := turncredits.StartModelObserver(credits, config.Runtime.MiniMax.APIKey, config.Runtime.KimiAPIKey, config.Runtime.PermissionVerificationBaseURL)
		if e != nil {
			return e
		}
		defer observer.Close()
		config.Runtime.CreditProviderBase = observer.BaseURL
		config.Runtime.ObserveCreditFact = func(method string, params json.RawMessage) {
			if credits.Related(method, params) != nil {
				logger.Warn("local credit observation pending")
			}
		}
		config.Runtime.BindCreditChild = credits.BindChild
	}
	runtime := codex.NewManager(config.Runtime, logger)
	var sessionService *session.Service
	var sessionStore *session.Store
	var artifactStore *artifact.Store
	var skillService *skills.Service
	var nativeSkills *skillmarket.Service
	var apiToken string
	if config.ExpertsEnabled && !config.Runtime.NativeSkillMarketplaceEnabled {
		// Verify and open the real managed resources before the opt-in schema 10
		// writer. Ordinary launch keeps its original initialization order.
		skillService, err = configuredSkillService(config, runtime)
		if err != nil {
			return err
		}
		defer skillService.Close()
	}
	if config.Runtime.NativeSkillMarketplaceEnabled {
		artifact, checkErr := codex.VerifyArtifact(context.Background(), config.Runtime.BinaryPath, config.Runtime.ManifestPath, config.Runtime.RequestTimeout)
		if checkErr != nil || !artifact.SupportsNativeSkillMarketplace() {
			return errors.New("native Skill marketplace Runtime is unqualified")
		}
		resourceConfig := skills.Config{BundleRoot: config.Skills.BundleRoot, ManagedRoot: config.Skills.InstallRoot, Runtime: runtime}
		if config.ExpertsEnabled {
			resourceConfig.ExpertCatalogDigest = skills.ExpertCatalogDigestForProfile(config.Runtime.KimiK31Candidate)
		}
		if err := skills.ValidateResourceAuthority(resourceConfig); err != nil {
			return err
		}
	}
	if config.HostHome != "" {
		storeOptions := make([]session.StoreOption, 0, 1)
		if config.FEAT126ProjectDir != "" {
			storeOptions = append(storeOptions, session.WithFEAT126Authority(config.FEAT126ProjectDir, config.FEAT126TestRunID))
		}
		if config.ScheduledCandidate != nil {
			// The descriptor alone is not an execution capability. Pin the real
			// candidate before any Store6 writer is opened.
			artifact, checkErr := codex.VerifyArtifact(context.Background(), config.Runtime.BinaryPath, config.Runtime.ManifestPath, config.Runtime.RequestTimeout)
			if checkErr != nil || !artifact.SupportsInputOnly() {
				return errors.New("scheduled candidate Runtime artifact is unqualified")
			}
			storeOptions = append(storeOptions, session.WithScheduledDraftStorage())
		}
		if config.Runtime.ChatModelsEnabled {
			storeOptions = append(storeOptions, session.WithChatModelStorage())
			if config.Runtime.KimiK31Candidate {
				storeOptions = append(storeOptions, session.WithChatModelV2Storage(), session.WithExpertStorageReader())
			}
		}
		if config.Runtime.Market.Manifest != "" {
			storeOptions = append(storeOptions, session.WithMarketStorage(), session.WithExpertStorageReader())
		}
		if config.ExpertsEnabled {
			storeOptions = append(storeOptions, session.WithExpertStorage())
		}
		sessionStore, err = session.OpenStore(config.HostHome, storeOptions...)
		if err != nil {
			return err
		}
		defer sessionStore.Close()
		if config.Runtime.NativeSkillMarketplaceEnabled {
			// The existing bbolt Host store lock now owns the process boundary;
			// only after it is acquired may legacy recovery and v3 handoff run.
			if err := skills.SnapshotNativeMigrationInput(config.Skills.InstallRoot, config.HostHome); err != nil {
				return err
			}
			skillService, err = configuredSkillService(config, runtime)
			if err != nil {
				return err
			}
			defer skillService.Close()
			nativeSkills, err = skillmarket.Open(skillmarket.Config{BundleRoot: config.Skills.NativeBundleRoot, BundleSHA256: config.Skills.NativeBundleSHA256, DataRoot: config.Skills.NativeMarketRoot, HostHome: config.HostHome, Runtime: runtime})
			if err != nil {
				return err
			}
			defer nativeSkills.Close()
			if err := skillService.FinalizeRecoveredOrdinaryOperations(nativeSkills.RecordLegacyRecovery); err != nil {
				return err
			}
			if err = nativeSkills.PrepareMigration(skillService); err != nil {
				return err
			}
		}
		apiToken, err = security.LoadOrCreateAPIToken(config.HostHome)
		if err != nil {
			return err
		}
		serviceOptions := make([]session.ServiceOption, 0, 8)
		if accountClient != nil {
			root := filepath.Dir(config.HostHome)
			serviceOptions = append(serviceOptions, session.WithPersonalAdmissions(accountClient, filepath.Base(filepath.Dir(root)), filepath.Base(root)))
		}
		if credits != nil {
			if err = sessionStore.IndexCreditVideoHistory(credits); err != nil {
				return err
			}
			close(creditSourcesReady)
			serviceOptions = append(serviceOptions, session.WithTurnCredits(credits))
		}
		if skillService != nil {
			serviceOptions = append(serviceOptions, session.WithSelectedSkillResources(skillService))
		}
		if nativeSkills != nil {
			serviceOptions = append(serviceOptions, session.WithSelectedSkillResources(nativeSkills))
		}
		if config.ExpertsEnabled {
			serviceOptions = append(serviceOptions, session.WithExpertResources(skillService))
		}
		if config.Runtime.Market.Manifest != "" {
			serviceOptions = append(serviceOptions, session.WithMarketAuthority(config.InstanceNonce))
		}
		if config.NativeReasoningEnabled {
			serviceOptions = append(serviceOptions, session.WithNativeReasoning())
		}
		if config.FEAT134StreamingEnabled {
			serviceOptions = append(serviceOptions,
				session.WithV4Events(session.NewEventHubVersion(session.EventSchemaVersionV4, 512, 64)),
				session.WithFixedReasoningEffort("high"),
			)
		}
		if config.FEAT134StreamingEnabled && config.FEAT136CommandToolItemsEnabled {
			serviceOptions = append(serviceOptions,
				session.WithV5Events(session.NewEventHubVersion(session.EventSchemaVersionV5, 512, 64)),
			)
		}
		if config.FEAT134StreamingEnabled && config.FEAT136CommandToolItemsEnabled && config.FEAT137CommandApprovalEnabled {
			serviceOptions = append(serviceOptions,
				session.WithV6Approvals(
					session.NewEventHubVersion(session.EventSchemaVersionV6, 512, 64),
					config.Runtime.RequestTimeout,
				),
			)
		}
		if config.FEAT134StreamingEnabled || config.RawReasoningV2Enabled {
			serviceOptions = append(serviceOptions, session.WithRawReasoningProjection(true))
		}
		if config.RawReasoningV2Enabled {
			serviceOptions = append(serviceOptions, session.WithV2Events(session.NewEventHubVersion(session.EventSchemaVersionV2, 512, 64)))
		}
		if config.TitleV2Enabled {
			serviceOptions = append(serviceOptions, session.WithTitleGenerator(runtime))
		}
		if config.ArtifactV3Enabled {
			artifactStore, err = artifact.OpenStore(
				filepath.Join(config.HostHome, "artifact-spool"),
				artifact.Options{SessionLimit: artifact.DefaultSessionLimit, GlobalLimit: artifact.DefaultGlobalLimit, TTL: artifact.DefaultTTL},
			)
			if err != nil {
				return err
			}
			defer artifactStore.Close()
			serviceOptions = append(serviceOptions, session.WithV3Artifacts(
				session.NewEventHubVersion(session.EventSchemaVersionV3, 512, 64), artifactStore, config.ArtifactSynthetic,
			))
		}
		if config.ArtifactMediaEnabled {
			serviceOptions = append(serviceOptions, session.WithArtifactMedia())
		}
		if config.ImageGenerationEnabled || config.Runtime.BuiltinVideoEnabled {
			credential, e := imagegen.PlatformArkCredential(os.Getenv("YIJIE_ARK_KEYCHAIN_ACCOUNT"), config.HostHome, accountClient != nil, false)
			if e != nil {
				// Missing platform configuration affects only media requests.
				credential = func(context.Context) (string, error) {
					return "", &imagegen.ProviderError{Code: imagegen.ErrorAuthentication, CredentialReason: "not_found"}
				}
			}
			if config.ImageGenerationEnabled {
				serviceOptions = append(serviceOptions, session.WithImageGenerator(imagegen.NewSeedreamClient(credential)))
			}
			if config.Runtime.BuiltinVideoEnabled {
				serviceOptions = append(serviceOptions, session.WithVideoGenerator(videogen.NewSeedanceClient(credential)))
			}
		}
		if config.ScheduledCandidate != nil {
			serviceOptions = append(serviceOptions, session.WithScheduledDraftWorkspaceRoot(config.ScheduledCandidate.WorkspaceRoot))
		}
		sessionService = session.NewService(
			runtime,
			sessionStore,
			session.NewEventHub(512, 64),
			logger,
			serviceOptions...,
		)
		if config.Runtime.DocumentRuntimeEnabled {
			sessionService.SetDocumentEnvironment(documents.New(config.DocumentBundleRoot, config.DocumentBundleSHA256, os.Getenv("YIJIE_DOCUMENT_STATE_ROOT")))
		}
		if config.FEAT137CommandApprovalEnabled {
			if err := runtime.SetCommandApprovalHandler(sessionService); err != nil {
				return err
			}
		}
	}
	if config.Skills.Enabled() && skillService == nil {
		skillService, err = configuredSkillService(config, runtime)
		if err != nil {
			return err
		}
		defer skillService.Close()
	}
	if sessionService != nil || skillService != nil {
		if err := runtime.SetNotificationHandler(func(method string, params json.RawMessage) {
			if sessionService != nil {
				sessionService.HandleNotification(method, params)
			}
			if skillService != nil && method == codex.RuntimeNotificationSkillsChanged {
				if err := skillService.HandleRuntimeNotification(params); err != nil {
					logger.Warn("ignored invalid Runtime Skills notification", "failure_code", "skills_changed_invalid")
				}
			}
		}); err != nil {
			return err
		}
	}

	if config.ArtifactMediaEnabled {
		executable, e := os.Executable()
		if e != nil {
			return e
		}
		adapter, e := artifact.StartAdapter(filepath.Join(filepath.Dir(executable), "yijie-artifact-mcp"), "http://127.0.0.1:"+config.Port, apiToken, config.Runtime.DocumentRuntimeEnabled, config.ImageGenerationEnabled)
		if e != nil {
			if !config.ImageGenerationEnabled {
				return e
			}
			logger.Warn("application MCP tools unavailable", "failure_code", "application_mcp_unavailable")
		} else {
			defer func() { _ = adapter.Stop(context.Background()) }()
			if e = runtime.SetArtifactMCP(adapter.URL, adapter.Token); e != nil {
				return e
			}
			if config.ImageGenerationEnabled {
				config.MediaBridgeToken = adapter.MediaHostToken
				if e = runtime.SetMediaMCP(adapter.MediaURL, adapter.MediaToken); e != nil {
					return e
				}
			}
		}
	}
	if config.Runtime.BuiltinWebEnabled && sessionService != nil {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return err
		}
		config.BuiltinWebAdmissionToken = hex.EncodeToString(secret)
		origin := os.Getenv("YIJIE_WEB_API_ORIGIN")
		profile := "product"
		if config.Environment == "local" && os.Getenv("YIJIE_LOCAL_PROFILE") == "demo_fast" {
			profile = "local_demo"
			origin = builtinweb.LocalAPIOrigin
		}
		if origin == "" {
			origin = "https://api.yijie.ai"
		}
		if err := runtime.ConfigureBuiltinWebProfile(origin, "http://127.0.0.1:"+config.Port+"/internal/web-retrieval/admit", config.BuiltinWebAdmissionToken, profile, sessionService.ObserveBuiltinWeb); err != nil {
			return err
		}
	}
	server := &http.Server{
		Addr:              "127.0.0.1:" + config.Port,
		Handler:           app.NewHandler(config, runtime, sessionService, apiToken, app.WithSkillService(skillService), app.WithNativeSkillMarket(nativeSkills)),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       30 * time.Second,
	}

	runtimeCtx, cancelRuntime := context.WithCancel(context.Background())
	defer cancelRuntime()
	if artifactStore != nil {
		go artifactStore.RunJanitor(runtimeCtx, time.Minute)
	}
	if skillService != nil && nativeSkills == nil {
		go skillService.Run(runtimeCtx)
	}
	if nativeSkills != nil {
		nativeWorkerDone := make(chan struct{})
		go func() { defer close(nativeWorkerDone); nativeSkills.Run(runtimeCtx) }()
		defer func() { cancelRuntime(); <-nativeWorkerDone }()
	}
	go func() {
		if config.MarketProviderOnly {
			if err := runtime.StartMarketProvider(runtimeCtx); err != nil {
				logger.Error("market provider unavailable", "failure_code", "market_worker_unavailable")
			}
			return
		}
		if err := runtime.Start(runtimeCtx); err != nil {
			logger.Error("Codex Runtime unavailable", "failure_code", runtime.Snapshot().FailureCode)
			return
		}
		if nativeSkills != nil {
			if err := nativeSkills.Initialize(runtimeCtx); err != nil {
				nativeSkills.SetStartupError(err)
				logger.Error("Skill marketplace initialization pending", "failure_code", skillmarket.ErrorCode(err))
				return
			}
			if err := nativeSkills.Migrate(runtimeCtx, skillService); err != nil {
				nativeSkills.SetStartupError(err)
				logger.Error("Skill migration pending", "failure_code", skillmarket.ErrorCode(err))
				return
			}
			if err := nativeSkills.PrepareOfferUpdates(runtimeCtx); err != nil {
				nativeSkills.SetStartupError(err)
				logger.Error("Skill catalog update pending", "failure_code", skillmarket.ErrorCode(err))
				return
			}
			nativeSkills.MarkReady()
			if !nativeSkills.CompatibleMode() {
				go skillService.Run(runtimeCtx)
			}
		}
	}()
	var marketControlErrors <-chan error
	if config.Runtime.Market.Manifest != "" {
		controlErrors := make(chan error, 1)
		marketControlErrors = controlErrors
		pipeCtx := app.NativeControlPublicationContext(runtimeCtx, config.Environment, os.Getenv("YIJIE_NATIVE_PIPE_PUBLIC_PREVIEW"), sessionService)
		go func() { controlErrors <- app.ServeMarketControl(pipeCtx, os.Stdin, os.Stdout, sessionService) }()
	}

	serverErrors := make(chan error, 1)
	go func() {
		logger.Info("starting yijie-agent-host", "addr", server.Addr)
		serverErrors <- server.ListenAndServe()
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	watchdogContext, cancelWatchdog := context.WithCancel(context.Background())
	defer cancelWatchdog()
	var parentExited <-chan struct{}
	if config.ParentPID != 0 {
		parentExited = watchParent(watchdogContext, config.ParentPID, 100*time.Millisecond, os.Getppid)
	}

	var serveErr error
	controlEnded := false
	select {
	case <-marketControlErrors:
		controlEnded = true
		logger.Info("Native market control closed", "state", "stopping")
	case <-stop:
	case <-parentExited:
		if config.FEAT126TestParentPID != 0 {
			logger.Warn("FEAT-126 test parent exited", "failure_code", "test_parent_exited")
		} else {
			logger.Warn("Agent Host parent exited", "failure_code", "parent_exited")
		}
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("serve HTTP: %w", err)
		}
	}

	if marketControlErrors != nil {
		sessionService.CloseMarketAuthority(context.Background())
		// Close our original reader to release a waiting Scan on normal exit.
		// No signal or replacement process is used to manufacture an exit.
		_ = os.Stdin.Close()
	}
	shutdownErr := shutdownHost(server, runtime, cancelRuntime, config.Runtime.ShutdownTimeout)
	if marketControlErrors != nil && !controlEnded {
		<-marketControlErrors
	}
	return errors.Join(serveErr, shutdownErr)
}

func configuredSkillService(config app.Config, runtime skills.Runtime) (*skills.Service, error) {
	value := skills.Config{BundleRoot: config.Skills.BundleRoot, ManagedRoot: config.Skills.InstallRoot, Runtime: runtime}
	if config.ExpertsEnabled {
		value.ExpertCatalogDigest = skills.ExpertCatalogDigestForProfile(config.Runtime.KimiK31Candidate)
		value.BundledExpertReferences = config.Runtime.PersonalAccount
	}
	return skills.NewService(value)
}

type httpShutdowner interface {
	Shutdown(context.Context) error
}

type runtimeShutdowner interface {
	Shutdown(context.Context) error
}

// shutdownHost first closes HTTP ingress, then asks Runtime to stop through its
// normal stdin lifecycle. The bounded calls control responsiveness only. If a
// deadline expires, Host stays alive and repeats the same graceful wait without
// a deadline so the Runtime lease cannot be released by Host process exit while
// the child is still running.
func shutdownHost(
	server httpShutdowner,
	runtime runtimeShutdowner,
	cancelRuntime context.CancelFunc,
	timeout time.Duration,
) error {
	var shutdownErrors []error

	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), timeout)
	httpErr := server.Shutdown(httpCtx)
	cancelHTTP()
	if httpErr != nil && !isShutdownDeadline(httpErr) {
		shutdownErrors = append(shutdownErrors, fmt.Errorf("shutdown HTTP server: %w", httpErr))
	}

	cancelRuntime()
	runtimeCtx, cancelBoundedRuntime := context.WithTimeout(context.Background(), timeout)
	runtimeErr := runtime.Shutdown(runtimeCtx)
	cancelBoundedRuntime()
	if isShutdownDeadline(runtimeErr) {
		runtimeErr = runtime.Shutdown(context.Background())
	}
	if runtimeErr != nil {
		shutdownErrors = append(shutdownErrors, fmt.Errorf("shutdown Codex Runtime: %w", runtimeErr))
	}

	if httpErr != nil {
		if err := server.Shutdown(context.Background()); err != nil {
			shutdownErrors = append(shutdownErrors, fmt.Errorf("finish HTTP server shutdown: %w", err))
		}
	}
	return errors.Join(shutdownErrors...)
}

func isShutdownDeadline(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func watchParent(ctx context.Context, expectedPID int, interval time.Duration, parentPID func() int) <-chan struct{} {
	exited := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if parentPID() != expectedPID {
				close(exited)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return exited
}
