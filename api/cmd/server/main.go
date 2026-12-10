package main

import (
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog/log"
	"golang.org/x/time/rate"

	"github.com/marcoshack/taskwondo/internal/config"
	"github.com/marcoshack/taskwondo/internal/crypto"
	"github.com/marcoshack/taskwondo/internal/database"
	"github.com/marcoshack/taskwondo/internal/email"
	"github.com/marcoshack/taskwondo/internal/handler"
	applog "github.com/marcoshack/taskwondo/internal/log"
	"github.com/marcoshack/taskwondo/internal/metrics"
	"github.com/marcoshack/taskwondo/internal/middleware"
	"github.com/marcoshack/taskwondo/internal/model"
	"github.com/marcoshack/taskwondo/internal/repository"
	"github.com/marcoshack/taskwondo/internal/service"
	"github.com/marcoshack/taskwondo/internal/storage"
	"github.com/marcoshack/taskwondo/internal/workers"
)

// commitSHA is set at build time via -ldflags.
var commitSHA = "dev"

func main() {
	migrateOnly := flag.Bool("migrate-only", false, "Run migrations and exit")
	flag.Parse()

	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		log.Fatal().Err(err).Msg("failed to load configuration")
	}

	// Configure logger
	applog.Setup(cfg.LogLevel, cfg.LogFormat, "api")

	baseCtx := log.Logger.WithContext(context.Background())
	// Cancel ctx on SIGINT (Ctrl+C) / SIGTERM so startup and the request loop
	// alike observe shutdown; baseCtx stays live for the graceful-shutdown path.
	ctx, stop := signal.NotifyContext(baseCtx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Info().Msg("starting taskwondo")

	// Connect to database
	db, err := database.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to connect to database")
	}
	defer db.Close()

	log.Info().Msg("connected to database")

	// Register metrics collectors
	metrics.RegisterCollector(metrics.NewDBCollector(db))
	metrics.RegisterCollector(metrics.NewResourceCollector(db))

	// Run migrations
	if err := database.Migrate(ctx, db); err != nil {
		log.Fatal().Err(err).Msg("failed to run migrations")
	}

	if *migrateOnly {
		log.Info().Msg("migrations complete, exiting")
		return
	}

	// Initialize repositories
	userRepo := repository.NewUserRepository(db)
	apiKeyRepo := repository.NewAPIKeyRepository(db)
	projectRepo := repository.NewProjectRepository(db)
	projectMemberRepo := repository.NewProjectMemberRepository(db)
	workItemRepo := repository.NewWorkItemRepository(db)
	workItemEventRepo := repository.NewWorkItemEventRepository(db)
	commentRepo := repository.NewCommentRepository(db)
	descriptionRevisionRepo := repository.NewDescriptionRevisionRepository(db)
	relationRepo := repository.NewWorkItemRelationRepository(db)
	workflowRepo := repository.NewWorkflowRepository(db)
	queueRepo := repository.NewQueueRepository(db)
	queueCategoryRepo := repository.NewQueueCategoryRepository(db)
	queueTeamRepo := repository.NewQueueTeamRepository(db)
	teamRepo := repository.NewTeamRepository(db)
	savedSearchRepo := repository.NewSavedSearchRepository(db)
	milestoneRepo := repository.NewMilestoneRepository(db)
	userSettingRepo := repository.NewUserSettingRepository(db)
	systemSettingRepo := repository.NewSystemSettingRepository(db)
	attachmentRepo := repository.NewAttachmentRepository(db)
	timeEntryRepo := repository.NewTimeEntryRepository(db)
	inboxRepo := repository.NewInboxRepository(db)
	oauthAccountRepo := repository.NewOAuthAccountRepository(db)
	typeWorkflowRepo := repository.NewProjectTypeWorkflowRepository(db)
	inviteRepo := repository.NewInviteRepository(db)
	slaRepo := repository.NewSLARepository(db)
	escalationRepo := repository.NewEscalationRepository(db)
	watcherRepo := repository.NewWatcherRepository(db)
	emailVerificationRepo := repository.NewEmailVerificationRepository(db)
	passwordResetRepo := repository.NewPasswordResetRepository(db)
	statsRepo := repository.NewStatsRepository(db)
	embeddingRepo := repository.NewEmbeddingRepository(db)
	namespaceRepo := repository.NewNamespaceRepository(db)
	namespaceMemberRepo := repository.NewNamespaceMemberRepository(db)

	// Initialize storage
	store, err := storage.NewMinIOStorage(
		cfg.StorageEndpoint, cfg.StorageAccessKey, cfg.StorageSecretKey,
		cfg.StorageBucket, cfg.StorageRegion, cfg.StorageUseSSL,
	)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to initialize storage")
	}

	// Initialize services
	// Build OAuth providers from config
	var oauthProviders []service.OAuthProvider
	if cfg.DiscordClientID != "" && cfg.DiscordClientSecret != "" {
		oauthProviders = append(oauthProviders, service.NewDiscordProvider(
			cfg.DiscordClientID, cfg.DiscordClientSecret, cfg.BaseURL+"/auth/discord/callback", nil,
		))
	}
	if cfg.GoogleClientID != "" && cfg.GoogleClientSecret != "" {
		oauthProviders = append(oauthProviders, service.NewGoogleProvider(
			cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.BaseURL+"/auth/google/callback", nil,
		))
	}
	if cfg.GitHubClientID != "" && cfg.GitHubClientSecret != "" {
		oauthProviders = append(oauthProviders, service.NewGitHubProvider(
			cfg.GitHubClientID, cfg.GitHubClientSecret, cfg.BaseURL+"/auth/github/callback", nil,
		))
	}
	if cfg.MicrosoftClientID != "" && cfg.MicrosoftClientSecret != "" {
		oauthProviders = append(oauthProviders, service.NewMicrosoftProvider(
			cfg.MicrosoftClientID, cfg.MicrosoftClientSecret, cfg.BaseURL+"/auth/microsoft/callback", nil,
		))
	}

	authService := service.NewAuthService(
		userRepo, apiKeyRepo, oauthAccountRepo,
		cfg.JWTSecret, cfg.JWTExpiry,
		oauthProviders,
	)
	projectService := service.NewProjectService(projectRepo, projectMemberRepo, userRepo, workflowRepo, typeWorkflowRepo, systemSettingRepo, inviteRepo, inboxRepo, watcherRepo, userSettingRepo)
	workflowService := service.NewWorkflowService(workflowRepo)
	queueService := service.NewQueueService(queueRepo, queueCategoryRepo, queueTeamRepo, projectRepo, projectMemberRepo)
	teamService := service.NewTeamService(teamRepo, projectRepo, projectMemberRepo)
	oncallRepo := repository.NewOncallRotationRepository(db)
	oncallOverrideRepo := repository.NewOncallOverrideRepository(db)
	oncallService := service.NewOncallService(oncallRepo, teamRepo, projectRepo, projectMemberRepo)
	oncallService.SetOverrideRepository(oncallOverrideRepo)
	savedSearchService := service.NewSavedSearchService(savedSearchRepo, projectRepo, projectMemberRepo)
	milestoneService := service.NewMilestoneService(milestoneRepo, projectRepo, projectMemberRepo)
	slaService := service.NewSLAService(slaRepo, projectRepo, projectMemberRepo, workflowRepo)
	slaService.SetBackfiller(workItemRepo)
	escalationService := service.NewEscalationService(escalationRepo, projectRepo, projectMemberRepo, userRepo)
	workItemService := service.NewWorkItemService(
		service.WithWorkItemRepos(workItemRepo, workItemEventRepo, commentRepo, relationRepo, attachmentRepo, timeEntryRepo, watcherRepo),
		service.WithProjectContext(projectRepo, projectMemberRepo, workflowRepo, typeWorkflowRepo, queueRepo, milestoneRepo),
		service.WithSLA(slaRepo, slaService),
		service.WithStorage(store, cfg.MaxUploadSize),
		service.WithDescriptionRevisions(descriptionRevisionRepo),
	)
	inboxService := service.NewInboxService(inboxRepo, projectMemberRepo)
	userSettingService := service.NewUserSettingService(userSettingRepo, projectRepo, projectMemberRepo)
	systemSettingService := service.NewSystemSettingService(systemSettingRepo)
	namespaceService := service.NewNamespaceService(namespaceRepo, namespaceMemberRepo, projectRepo, projectMemberRepo, userRepo, systemSettingRepo, userSettingRepo, inviteRepo)
	adminRepo := repository.NewAdminRepository(db)
	adminService := service.NewAdminService(userRepo, projectRepo, projectMemberRepo, adminRepo)
	statsService := service.NewStatsService(statsRepo, projectRepo, projectMemberRepo)

	// Initialize embedding and search services
	embeddingService := service.NewEmbeddingService(cfg.OllamaURL, cfg.OllamaModel)
	searchService := service.NewSearchService(embeddingService, embeddingRepo, workItemRepo, teamRepo, queueRepo, milestoneRepo, projectMemberRepo, systemSettingRepo)

	// Seed admin user if configured
	if cfg.AdminEmail != "" && cfg.AdminPassword != "" {
		if err := authService.SeedAdminUser(ctx, cfg.AdminEmail, cfg.AdminPassword); err != nil {
			log.Fatal().Err(err).Msg("failed to seed admin user")
		}
	}

	// Seed default workflows
	if err := workflowService.SeedDefaultWorkflows(ctx); err != nil {
		log.Fatal().Err(err).Msg("failed to seed default workflows")
	}

	// Seed default type-workflow setting
	if err := projectService.SeedDefaultTypeWorkflows(ctx); err != nil {
		log.Fatal().Err(err).Msg("failed to seed default type workflows")
	}

	// Backfill type-workflow mappings for existing projects
	if err := projectService.SeedExistingProjectTypeWorkflows(ctx); err != nil {
		log.Fatal().Err(err).Msg("failed to seed existing project type workflows")
	}

	// Seed default namespace and backfill existing projects
	if err := namespaceService.SeedDefaultNamespace(ctx); err != nil {
		log.Fatal().Err(err).Msg("failed to seed default namespace")
	}

	// Seed default limit settings (max projects/namespaces per user)
	if err := systemSettingService.SeedDefaultLimits(ctx); err != nil {
		log.Fatal().Err(err).Msg("failed to seed default limit settings")
	}

	// Seed default deny lists (reserved namespace slugs and project keys)
	if err := systemSettingService.SeedDefaultDenyLists(ctx); err != nil {
		log.Fatal().Err(err).Msg("failed to seed default deny lists")
	}

	// Sync default namespace display name when brand changes
	systemSettingService.SetBrandChangeHandler(namespaceService.UpdateDefaultNamespaceDisplayName)

	// Initialize encryption
	var encKey []byte
	if cfg.EncryptionKey != "" {
		encKey = []byte(cfg.EncryptionKey)
		if len(encKey) != 32 {
			log.Fatal().Msg("ENCRYPTION_KEY must be exactly 32 bytes")
		}
	} else {
		var err error
		encKey, err = crypto.DeriveKey(cfg.JWTSecret)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to derive encryption key")
		}
	}
	encryptor, err := crypto.NewEncryptor(encKey)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to create encryptor")
	}

	// Initialize email sender
	emailSender := email.NewSender(encryptor, systemSettingRepo)

	// Configure email verification on auth service
	authService.SetEmailVerification(emailVerificationRepo, systemSettingRepo, emailSender, cfg.BaseURL)
	authService.SetPasswordReset(passwordResetRepo)

	// Configure encryptor on auth service (for decrypting OAuth secrets from DB)
	authService.SetEncryptor(encryptor)

	// Configure storage for avatar uploads
	authService.SetStorage(store)

	// Seed OAuth config from env vars if not already in DB
	seedOAuthConfig(ctx, systemSettingRepo, encryptor, cfg)

	// Connect to NATS for event publishing (optional — notifications degrade gracefully)
	publisher, natsCleanup := initEventPublisher(cfg.NatsURL)
	defer natsCleanup()
	workItemService.SetPublisher(publisher)
	projectService.SetPublisher(publisher)
	milestoneService.SetPublisher(publisher)
	queueService.SetPublisher(publisher)
	systemSettingService.SetPublisher(publisher)
	oncallService.SetPublisher(publisher)
	teamService.SetPublisher(publisher)
	namespaceService.SetPublisher(publisher)

	// Wire SLA notification repository for clearing notifications on status transitions
	slaNotificationRepo := repository.NewSLANotificationRepository(db)
	workItemService.SetSLANotifications(slaNotificationRepo)

	// Set up embed feature flag cache (shared across services, 60s TTL)
	embedCache := service.NewFeatureFlagCache(model.SettingFeatureSemanticSearch, 60*time.Second, systemSettingRepo)
	workItemService.SetEmbedCache(embedCache)
	projectService.SetEmbedCache(embedCache)
	milestoneService.SetEmbedCache(embedCache)
	queueService.SetEmbedCache(embedCache)
	teamService.SetEmbedCache(embedCache)

	// Start Ollama availability probe (background goroutine)
	go func() {
		probeAndWrite := func() {
			available, _ := embeddingService.Probe(ctx)
			val, _ := json.Marshal(available)
			_ = systemSettingRepo.Upsert(ctx, &model.SystemSetting{
				Key:   model.SettingOllamaAvailable,
				Value: val,
			})
		}
		probeAndWrite() // Run immediately on startup
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				probeAndWrite()
			case <-ctx.Done():
				return
			}
		}
	}()

	// Initialize handlers
	health := handler.NewHealthHandler(db, commitSHA)
	auth := handler.NewAuthHandler(authService, projectService, projectMemberRepo, namespaceMemberRepo, cfg.BaseURL)
	projects := handler.NewProjectHandler(projectService, cfg.BaseURL)
	workflows := handler.NewWorkflowHandler(workflowService, projectService)
	queues := handler.NewQueueHandler(queueService)
	teams := handler.NewTeamHandler(teamService)
	oncall := handler.NewOncallHandler(oncallService)
	savedSearches := handler.NewSavedSearchHandler(savedSearchService)
	milestones := handler.NewMilestoneHandler(milestoneService)
	items := handler.NewWorkItemHandler(workItemService, slaService, cfg.MaxUploadSize, cfg.BaseURL)
	userSettings := handler.NewUserSettingHandler(userSettingService)
	systemSettings := handler.NewSystemSettingHandler(systemSettingService, encryptor, emailSender, cfg.MaxUploadSize)
	admin := handler.NewAdminHandler(adminService)
	sla := handler.NewSLAHandler(slaService)
	escalations := handler.NewEscalationHandler(escalationService)
	inbox := handler.NewInboxHandler(inboxService, slaService)
	stats := handler.NewStatsHandler(statsService)
	search := handler.NewSearchHandler(searchService)
	namespaces := handler.NewNamespaceHandler(namespaceService, cfg.BaseURL)
	invites := handler.NewInviteHandler(projectService, namespaceService)
	portal := handler.NewPortalHandler(workItemService, queueService, authService, cfg.MaxUploadSize)

	metricsHandler := handler.NewMetricsHandler()

	// OAuth authorization server
	cfg.OAuth.LogStartup(log.Logger)
	oauthRepo := repository.NewOAuthServerRepository(db)
	oauthService := service.NewOAuthServerService(oauthRepo, userRepo, systemSettingRepo, service.OAuthServerConfig{
		Enabled:                 cfg.OAuth.Enabled,
		Issuer:                  cfg.OAuth.Issuer,
		MCPResource:             cfg.OAuth.MCPResource,
		ClientSecrets:           cfg.OAuth.ClientSecrets,
		ExchangeRateLimit:       cfg.OAuth.ExchangeRateLimit,
		ExchangeRateBurst:       cfg.OAuth.ExchangeRateBurst,
		ExchangeFailureLimit:    cfg.OAuth.ExchangeFailureLimit,
		ExchangeFailureBurst:    cfg.OAuth.ExchangeFailureBurst,
		RegisterMaxPending:      cfg.OAuth.RegisterMaxPending,
		RegisterMaxPendingPerIP: cfg.OAuth.RegisterMaxPendingPerIP,
	})
	// Credential resets sign the user out of every connected app.
	authService.SetOAuthRevoker(oauthService)
	adminService.SetOAuthRevoker(oauthService)

	clientIPs := middleware.NewClientIPResolver(cfg.TrustedProxies, cfg.TrustedProxyHops)
	// Registrations are recorded and capped under the OAuth limiter's key:
	// the client address, IPv6 clients as their /64.
	oauth := handler.NewOAuthServerHandler(oauthService, clientIPs.IPKey64)
	authOpts := middleware.AuthOptions{OAuth: oauthService}
	if cfg.OAuth.Enabled {
		authOpts.ResourceMetadataURL = oauthService.ResourceMetadataURL()
	}

	router := newRouter(routerDeps{
		logger:            log.Logger,
		corsOrigin:        cfg.BaseURL,
		authMW:            middleware.AuthWith(authService, authOpts),
		authLimiter:       middleware.RateLimit(rate.Limit(cfg.AuthRateLimit)/60, cfg.AuthRateBurst, clientIPs),
		oauthLimiter:      newOAuthLimiter(cfg.OAuth.RateLimit, cfg.OAuth.RateBurst, clientIPs, oauthService.VerifiesBasic),
		registerLimiter:   newOAuthLimiter(cfg.OAuth.RegisterRateLimit, cfg.OAuth.RegisterRateBurst, clientIPs, nil),
		namespaceMW:       middleware.Namespace(namespaceService),
		excludeCustomerMW: middleware.ExcludeCustomer(projectRepo, projectMemberRepo),
		health:            health,
		auth:              auth,
		projects:          projects,
		workflows:         workflows,
		queues:            queues,
		teams:             teams,
		oncall:            oncall,
		savedSearches:     savedSearches,
		milestones:        milestones,
		items:             items,
		userSettings:      userSettings,
		systemSettings:    systemSettings,
		admin:             admin,
		sla:               sla,
		escalations:       escalations,
		inbox:             inbox,
		stats:             stats,
		search:            search,
		namespaces:        namespaces,
		invites:           invites,
		portal:            portal,
		metricsHandler:    metricsHandler,
		oauth:             oauth,
	})

	// Start HTTP server
	srv := &http.Server{
		Addr:         cfg.ListenAddr(),
		Handler:      router,
		ReadTimeout:  120 * time.Second,
		WriteTimeout: 120 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown
	errCh := make(chan error, 1)
	go func() {
		log.Info().Str("addr", srv.Addr).Msg("http server listening")
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		log.Info().Msg("shutting down")
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("http server error")
		}
	}

	shutdownCtx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Fatal().Err(err).Msg("server shutdown error")
	}

	log.Info().Msg("server stopped")
}

func initEventPublisher(natsURL string) (service.EventPublisher, func()) {
	noop := func() {}
	if natsURL == "" {
		log.Warn().Msg("NATS_URL not configured, notifications disabled")
		return workers.NoopPublisher{}, noop
	}

	nc, err := nats.Connect(natsURL,
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				log.Error().Err(err).Msg("nats disconnected")
			}
		}),
		nats.ReconnectHandler(func(_ *nats.Conn) {
			log.Info().Msg("nats reconnected")
		}),
	)
	if err != nil {
		log.Warn().Err(err).Msg("failed to connect to NATS, notifications disabled")
		return workers.NoopPublisher{}, noop
	}

	pub, err := workers.NewEventPublisher(nc, log.Logger)
	if err != nil {
		log.Warn().Err(err).Msg("failed to create event publisher, notifications disabled")
		nc.Close()
		return workers.NoopPublisher{}, noop
	}

	log.Info().Str("url", natsURL).Msg("connected to NATS for event publishing")
	return pub, nc.Close
}

// seedOAuthConfig seeds OAuth provider config from env vars into the database
// if no DB config exists yet. This provides backward compatibility — env vars
// are used only for initial seeding, then the DB config takes over.
func seedOAuthConfig(ctx context.Context, settings service.SystemSettingRepositoryInterface, encryptor *crypto.Encryptor, cfg *config.Config) {
	type providerEnv struct {
		name       string
		settingKey string
		enabledKey string
		clientID   string
		secret     string
	}

	providers := []providerEnv{
		{
			name:       "discord",
			settingKey: model.SettingOAuthDiscordConfig,
			enabledKey: model.SettingAuthDiscordEnabled,
			clientID:   cfg.DiscordClientID,
			secret:     cfg.DiscordClientSecret,
		},
		{
			name:       "google",
			settingKey: model.SettingOAuthGoogleConfig,
			enabledKey: model.SettingAuthGoogleEnabled,
			clientID:   cfg.GoogleClientID,
			secret:     cfg.GoogleClientSecret,
		},
		{
			name:       "github",
			settingKey: model.SettingOAuthGitHubConfig,
			enabledKey: model.SettingAuthGitHubEnabled,
			clientID:   cfg.GitHubClientID,
			secret:     cfg.GitHubClientSecret,
		},
		{
			name:       "microsoft",
			settingKey: model.SettingOAuthMicrosoftConfig,
			enabledKey: model.SettingAuthMicrosoftEnabled,
			clientID:   cfg.MicrosoftClientID,
			secret:     cfg.MicrosoftClientSecret,
		},
	}

	for _, p := range providers {
		if p.clientID == "" || p.secret == "" {
			continue // env vars not set, skip
		}

		// Check if DB config already exists
		_, err := settings.Get(ctx, p.settingKey)
		if err == nil {
			log.Debug().Str("provider", p.name).Msg("oauth config already in database, skipping seed")
			continue
		}

		// Encrypt the client secret
		encryptedSecret, err := encryptor.Encrypt(p.secret)
		if err != nil {
			log.Error().Err(err).Str("provider", p.name).Msg("failed to encrypt oauth client secret for seeding")
			continue
		}

		oauthCfg := model.OAuthProviderConfig{
			ClientID:     p.clientID,
			ClientSecret: encryptedSecret,
		}

		value, err := json.Marshal(oauthCfg)
		if err != nil {
			log.Error().Err(err).Str("provider", p.name).Msg("failed to marshal oauth config for seeding")
			continue
		}

		if err := settings.Upsert(ctx, &model.SystemSetting{Key: p.settingKey, Value: value}); err != nil {
			log.Error().Err(err).Str("provider", p.name).Msg("failed to seed oauth config")
			continue
		}

		// Also seed the enabled setting
		enabledValue, _ := json.Marshal(true)
		if err := settings.Upsert(ctx, &model.SystemSetting{Key: p.enabledKey, Value: enabledValue}); err != nil {
			log.Error().Err(err).Str("provider", p.name).Msg("failed to seed oauth enabled setting")
			continue
		}

		log.Info().Str("provider", p.name).Msg("seeded oauth config from environment variables")
	}
}
