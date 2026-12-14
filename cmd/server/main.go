package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/time/rate"

	"ambigo-backend/internal/mailer"

	"ambigo-backend/api/handlers"
	"ambigo-backend/api/middleware"
	"ambigo-backend/config"
	"ambigo-backend/internal/admin"
	"ambigo-backend/internal/adminstats"
	"ambigo-backend/internal/analytics"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/calling"
	"ambigo-backend/internal/dispatch"
	"ambigo-backend/internal/eta"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/hospital"
	"ambigo-backend/internal/location"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/notification"
	"ambigo-backend/internal/offer"
	"ambigo-backend/internal/payment"
	"ambigo-backend/internal/places"
	"ambigo-backend/internal/pricing"
	"ambigo-backend/internal/referral"
	"ambigo-backend/internal/ride"
	"ambigo-backend/internal/safety"
	"ambigo-backend/internal/storage"
	"ambigo-backend/internal/realtime"
	"ambigo-backend/internal/translation"
	"ambigo-backend/internal/websocket"
	migrations "ambigo-backend/migrations"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/joho/godotenv"
	"github.com/pressly/goose/v3"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"
)

var log zerolog.Logger

func main() {
	log = logger.Log

	// Load .env file (if it exists)
	if err := godotenv.Load(); err != nil {
		log.Warn().Err(err).Msg("No .env file found, relying on system environment variables")
	}

	log.Info().Msg("Starting Ambigo Backend V2 (Postgres)...")

	// 1. Load Configuration
	appConfig := config.LoadConfig()

	// Load-test override: longer-lived access tokens so multi-hour suites
	// never outlive their mint (e.g. JWT_VALIDITY_MS=8h). Production default
	// stays 15 minutes when unset.
	if v := os.Getenv("JWT_VALIDITY_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			auth.AccessTokenExpiry = time.Duration(ms) * time.Millisecond
			log.Info().Dur("access_token_expiry", auth.AccessTokenExpiry).Msg("JWT validity override active")
		} else if d, err := time.ParseDuration(v); err == nil && d > 0 {
			auth.AccessTokenExpiry = d
			log.Info().Dur("access_token_expiry", auth.AccessTokenExpiry).Msg("JWT validity override active")
		}
	}

	// 2. Initialize PostgreSQL (primary) — replaces MongoDB
	pgCfg := config.PostgresConfig{
		DatabaseURL:       appConfig.DatabaseURL,
		MaxOpenConns:      appConfig.PGMaxOpenConns,
		MinOpenConns:      appConfig.PGMinOpenConns,
		MaxConnLifetime:   appConfig.PGMaxConnLifetime,
		MaxConnIdleTime:   appConfig.PGMaxConnIdleTime,
		HealthCheckPeriod: 30 * time.Second,
	}
	pool, err := config.InitPostgres(context.Background(), pgCfg)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to connect to PostgreSQL")
	}

	// Run goose migrations (embedded via migrations/embed.go)
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		log.Fatal().Err(err).Msg("Failed to set goose dialect")
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	if err := goose.Up(sqlDB, "."); err != nil {
		log.Fatal().Err(err).Msg("Failed to run Postgres migrations")
	}
	_ = sqlDB.Close()
	log.Info().Msg("Postgres migrations applied")

	// 3. Setup EventBus (Pub/Sub for internal messaging)
	eventBus := eventbus.NewInMemoryBus()

	// 4. Setup Interfaces (Live State)
	locationStore := location.NewMemoryStore()
	locationStore.SetPresenceTTL(time.Duration(appConfig.DriverPresenceTTLSec) * time.Second)
	locationStore.StartCleanupWorker() // Start background sweeper

	// Initialize Stores — single Postgres pool (replaces 4 Mongo DBs)
	authStore := auth.NewStore(pool)
	rideStore := ride.NewStore(pool)
	paymentStore := payment.NewStore(pool)
	adminStore := admin.NewStore(pool)
	counterStore := admin.NewCounterStore(pool)
	hospitalStore := admin.NewHospitalStore(pool)
	hospitalCityStore := admin.NewHospitalCityStore(pool)
	pendingHospitalStore := admin.NewPendingHospitalStore(pool)
	offerStore := offer.NewStore(pool)
	walletStore := payment.NewWalletStore(pool)
	feedbackStore := ride.NewFeedbackStore(pool)
	referralStore := referral.NewStore(pool)
	safetyAlertStore := safety.NewAlertStore(pool)
	safetyStateStore := safety.NewStateStore(pool)
	auditStore := admin.NewAuditStore(pool)

	// Initialize Services & Dispatcher
	referralService := referral.NewService(referralStore, authStore, offerStore, walletStore, eventBus)
	wsManager := websocket.NewManager(locationStore, authStore, eventBus)
	go wsManager.Run() // Start WebSocket Hub

	// Re-arm the session gate from persistent state so a backend restart does
	// not let stale-session connections slip back in for their JWT's lifetime.
	var sessionSeed map[string]string
	if seed, err := authStore.CurrentSessions(context.Background()); err != nil {
		log.Warn().Err(err).Msg("Failed to seed current sessions")
	} else if len(seed) > 0 {
		sessionSeed = seed
		wsManager.SeedCurrentSessions(seed)
		log.Info().Int("sessions", len(seed)).Msg("Seeded current sessions from database")
	}

	routeClient := dispatch.NewRouteClient(appConfig.GoogleMapsAPIKey, appConfig.GoogleRoutesAPIURL)
	fcmClient := notification.NewFCMClient(context.Background(), appConfig.FirebaseCredentialsPath)

	// Hospital seeding: Google Places -> H3-bucketed hospitals, refreshed on a
	// 30-day cadence. Falls back gracefully when no Google key is set.
	placesClient := places.NewPlacesClient(appConfig.GoogleMapsAPIKey, appConfig.GooglePlacesAPIURL)
	hospitalSeeder := hospital.NewSeeder(placesClient, hospitalStore, hospitalCityStore, counterStore)
	hospitalSeeder.StartRefresh()

	ambTypes, _ := adminStore.ListAmbulanceTypes(context.Background())
	ambTypeNames := make(map[string]string, len(ambTypes))
	for _, t := range ambTypes {
		ambTypeNames[t.ID] = t.Name
	}
	matcher := dispatch.NewMatcher(locationStore, routeClient, ambTypeNames)
	matcher.RadiusKm = appConfig.DispatchRadiusKm
	matcher.SetHospitalDeps(adminStore, authStore)
	dispatcher := dispatch.NewDispatcher(matcher, rideStore, eventBus, wsManager)
	dispatcher.OfferStore = rideStore
	dispatcher.MaxCandidates = appConfig.DispatchMaxCandidates
	dispatcher.RadiusKm = appConfig.DispatchRadiusKm
	dispatcher.OfferTimeoutSec = appConfig.DispatchOfferTimeoutSec
	dispatcher.HospitalFirstEnabled = appConfig.DispatchHospitalFirst
	dispatcher.StartStaleRideCleanup()
	etaEngine := eta.NewETAEngine(routeClient, rideStore)
	// Seed ETA snapshots (WATCH_RIDE) from the driver's last known GPS fix.
	etaEngine.SetDriverLocator(locationStore)
	wsManager.ETAEngine = etaEngine
	wsManager.SetSafetyDeps(rideStore, adminStore, ambTypeNames, safetyStateStore)
	seedCtx, seedCancel := context.WithTimeout(context.Background(), 10*time.Second)
	activeRides, activeErr := rideStore.ListActiveDriverRides(seedCtx)
	if activeErr != nil {
		logger.Log.Error().Err(activeErr).Msg("Failed to restore active ride tracking")
	} else {
		wsManager.SeedActiveRides(activeRides)
	}
	safetyStates, safetyErr := safetyStateStore.ListActive(seedCtx)
	if safetyErr != nil {
		logger.Log.Error().Err(safetyErr).Msg("Failed to restore stopped-vehicle tracking")
	} else {
		wsManager.SeedSafetyStates(safetyStates)
	}
	seedCancel()

	// Set Google Translate API URL (used by package-level var)
	translation.TranslateAPIURL = appConfig.GoogleTranslateAPIURL

	rzpService := payment.NewRazorpayService(appConfig.RazorpayKeyID, appConfig.RazorpayKeySecret)
	zwitchService := payment.NewZwitchService(appConfig.ZwitchKey, appConfig.ZwitchSecret, appConfig.ZwitchVerificationKey, appConfig.ZwitchVerificationSecret, appConfig.ZwitchAccountID, appConfig.ZwitchVerificationAccountID, appConfig.ZwitchAPIBaseURL, appConfig.ZwitchProxyURL)

	// Initialize Handlers
	regionStore := pricing.NewRegionStore(pool)
	settingsStore := pricing.NewSettingsStore(pool)
	rideHandler := handlers.NewRideHandler(dispatcher, eventBus, paymentStore, rzpService, authStore, adminStore, routeClient, walletStore, referralService, regionStore, settingsStore)
	regionHandler := handlers.NewRegionHandler(regionStore, settingsStore)
	smsCfg := auth.SMSCountryConfig{
		APIKey:     os.Getenv("SMS_COUNTRY_KEY"),
		APIToken:   os.Getenv("SMS_COUNTRY_TOKEN"),
		APIBaseURL: appConfig.SMSAPIBaseURL,
		SenderID:   appConfig.SMSSenderID,
		CC:         appConfig.SMSCC,
	}
	storageService, err := storage.NewStorageService(context.Background(), appConfig.GCSBucketName)
	if err != nil {
		logger.Log.Warn().Err(err).Msg("GCS Storage Service failed to initialize; falling back to DB storage")
	}

	var jwtOpts []jwt.ParserOption
	if appConfig.JWTAudience != "" {
		jwtOpts = append(jwtOpts, jwt.WithAudience(appConfig.JWTAudience))
	}
	if appConfig.JWTIssuer != "" {
		jwtOpts = append(jwtOpts, jwt.WithIssuer(appConfig.JWTIssuer))
	}

	authHandler := handlers.NewAuthHandler(authStore, eventBus, appConfig.JWTSecret, smsCfg, appConfig.AllowStaleRefreshChain, referralService)
	authHandler.SetMDStore(adminStore)
	authHandler.SetReviewOTP(appConfig.ReviewOTPNumbers, appConfig.ReviewOTPCode)
	if len(appConfig.ReviewOTPNumbers) > 0 {
		logger.Log.Warn().Int("review_numbers", len(appConfig.ReviewOTPNumbers)).Msg("APP_REVIEW_OTP_NUMBERS is set: fixed-OTP review login active for whitelisted numbers (no SMS)")
	}
	profileHandler := handlers.NewProfileHandler(authStore)
	profileHandler.SetAdminStore(adminStore)
	verificationHandler := handlers.NewVerificationHandler(authStore, storageService)
	mediaHandler := handlers.NewMediaHandler(storageService, appConfig.JWTSecret, jwtOpts...)
	mediaHandler.RideStore = rideStore
	mediaHandler.AttendantStore = authStore
	paymentHandler := handlers.NewPaymentHandler(paymentStore, eventBus, rzpService, walletStore, appConfig.RazorpayWebhookSecret)
	resendMailer := mailer.NewResendMailer(appConfig)
	adminHandler := handlers.NewAdminHandler(adminStore, authStore, eventBus, hospitalStore, hospitalCityStore, pendingHospitalStore, counterStore, rideStore, appConfig.JWTSecret, smsCfg, resendMailer)
	adminHandler.SetReviewOTP(appConfig.ReviewOTPNumbers, appConfig.ReviewOTPCode)
	adminStatsHandler := &handlers.AdminStatsHandler{Store: adminstats.NewStore(pool), LocationStore: locationStore, AuditStore: auditStore}
	adminSafetyHandler := &handlers.AdminSafetyHandler{Store: safetyAlertStore, WSManager: wsManager}
	adminFinanceHandler := &handlers.AdminFinanceHandler{
		PaymentStore: paymentStore,
		WalletStore:  walletStore,
		AuthStore:    authStore,
		Pool:         pool,
	}
	adminAuditHandler := &handlers.AdminAuditHandler{
		AuditStore: auditStore,
	}
	adminLiveRideHandler := &handlers.AdminLiveRideHandler{
		RideStore: rideStore, AuthStore: authStore, AdminStore: adminStore,
		HospitalStore: hospitalStore, AlertStore: safetyAlertStore, AuditStore: auditStore,
		SafetyStateStore: safetyStateStore, LocationStore: locationStore,
	}
	hospitalAuthHandler := handlers.NewHospitalAuthHandler(authStore, pendingHospitalStore, hospitalStore, appConfig.JWTSecret, smsCfg)
	receptionistHandler := handlers.NewHospitalReceptionistHandler(authStore, appConfig.JWTSecret, resendMailer)
	attendantAuthHandler := handlers.NewAttendantAuthHandler(authStore, appConfig.JWTSecret, smsCfg, eventBus)
	driverAttendantHandler := handlers.NewDriverAttendantHandler(authStore)
	hospitalDashboardHandler := handlers.NewHospitalDashboardHandler(rideStore, hospitalStore, adminStore, authStore, wsManager, eventBus)
	hospitalDashboardHandler.StorageSvc = storageService
	offerHandler := handlers.NewOfferHandler(offerStore, eventBus)
	sharedHandler := handlers.NewSharedHandler(counterStore, adminStore, hospitalStore, hospitalSeeder)
	sharedHandler.SetAppConfig(appConfig.WithdrawalFee, appConfig.DispatchOfferTimeoutSec)
	walletHandler := handlers.NewWalletHandler(authStore, eventBus, walletStore, zwitchService)
	walletHandler.SetWithdrawalFee(appConfig.WithdrawalFee)
	walletHandler.SetZwitchWebhookSecret(appConfig.ZwitchWebhookSecret)
	walletHandler.SetBankVerificationBypass(appConfig.BankVerificationBypass)
	if appConfig.BankVerificationBypass {
		logger.Log.Warn().Msg("BANK_VERIFICATION_BYPASS is on: Zwitch bank verification and the first-payout gate are disabled")
	}
	// Settle stuck withdrawals: every 5m, resolve 'pending' rows older than 15m.
	walletHandler.StartPendingSweeper(5*time.Minute, 15*time.Minute)
	adminHandler.SetWalletStore(walletStore)
	feedbackHandler := handlers.NewFeedbackHandler(feedbackStore, authStore)
	referralHandler := handlers.NewReferralHandler(referralStore, referralService)
	mdAmbulanceHandler := handlers.NewMDAmbulanceHandler(adminStore, authStore, eventBus)
	accountDeleteHandler := handlers.NewAccountDeleteHandler(authStore, adminStore, hospitalStore, rideStore, paymentStore, walletStore, locationStore, storageService, eventBus)

	callingStore := calling.NewStore(pool)
	livekitClient := calling.NewLiveKitClient(appConfig.LiveKitURL, appConfig.LiveKitAPIKey, appConfig.LiveKitAPISecret)
	sharedHandler.VoIPCallingEnabled = livekitClient.Enabled()
	apnsVoIPClient := calling.NewAPNsVoIPClient(appConfig.APNsVoIPKeyID, appConfig.APNsTeamID, appConfig.APNsVoIPKeyPath)
	callingService := calling.NewService(
		callingStore,
		livekitClient,
		apnsVoIPClient,
		fcmClient,
		eventBus,
		rideStore,
		authStore,
		hospitalStore,
		nil,
		calling.ServiceConfig{
			RingTimeout:   time.Duration(appConfig.CallRingTimeoutSec) * time.Second,
			PostRideGrace: time.Duration(appConfig.CallPostRideGraceSec) * time.Second,
			TokenTTL:      15 * time.Minute,
		},
	)
	callingService.SubscribeToRideEvents(eventBus)
	callingHandler := handlers.NewCallingHandler(callingService)
	accountDeleteHandler.CallStore = callingStore

	// Subscribe EventBus Subscribers
	websocket.NewWSNotifier(wsManager).SubscribeTo(eventBus)
	fcmNotifier := eventbus.NewFCMNotifier(fcmClient, authStore)
	fcmNotifier.SetAdminStore(adminStore)
	fcmNotifier.SubscribeTo(eventBus)
	eventbus.NewMetricsCollector().SubscribeTo(eventBus)
	eventbus.NewCacheInvalidator(counterStore).SubscribeTo(eventBus)
	eventbus.NewAuditLogger(auditStore).SubscribeTo(eventBus)
	var realtimeHub *realtime.Hub
	safety.NewAlertRecorder(safetyAlertStore, func() {
		wsManager.BroadcastToRole("admin", websocket.EventSafetyAlertUpdated, map[string]bool{"refresh": true})
		if realtimeHub != nil {
			realtimeHub.PublishToAdmin("safety", websocket.EventSafetyAlertUpdated, map[string]bool{"refresh": true})
		}
	}).SubscribeTo(eventBus)
	eventbus.NewAnalyticsTracker().SubscribeTo(eventBus)
	adminStatsHandler.SubscribeTo(eventBus)

	// Analytics shipper (Axiom today; BigQuery next) — enabled by a token.
	// The Sink interface keeps provider swaps to one new file + config.
	if appConfig.AxiomAPIToken != "" {
		axiomSink := analytics.NewAxiomSink(appConfig.AxiomAPIToken, appConfig.AxiomDataset, appConfig.AxiomAPIBaseURL)
		if err := axiomSink.EnsureDataset(context.Background()); err != nil {
			log.Warn().Err(err).Msg("Axiom: ensure dataset failed (ingest will retry; metrics/logs will show errors until it exists)")
		}
		analyticsShipper := analytics.NewShipper(eventBus, axiomSink)
		analyticsShipper.Start()
		defer analyticsShipper.Stop()
		log.Info().Str("dataset", appConfig.AxiomDataset).Msg("Analytics shipper started (axiom)")
	} else {
		log.Warn().Msg("AXIOM_API_TOKEN not set — analytics shipper disabled")
	}

	// Middlewares
	jwtAuth := middleware.JWTAuth(appConfig.JWTSecret, jwtOpts...)
	requireUser := func(next http.HandlerFunc) http.Handler { return jwtAuth(middleware.RequireRole("user", next)) }
	requireDriver := func(next http.HandlerFunc) http.Handler { return jwtAuth(middleware.RequireRole("driver", next)) }
	requireUnvrfDriver := func(next http.HandlerFunc) http.Handler { return jwtAuth(middleware.RequireRole("unvrf_driver", next)) }
	requireDriverOrUnvrf := func(next http.HandlerFunc) http.Handler {
		return jwtAuth(middleware.RequireAnyRole([]string{"driver", "unvrf_driver"}, next))
	}
	requireAdmin := func(next http.HandlerFunc) http.Handler { return jwtAuth(middleware.RequireRole("admin", next)) }
	requireHospitalMD := func(next http.HandlerFunc) http.Handler { return jwtAuth(middleware.RequireRole("hospital_md", next)) }
	requireAnyHospital := func(next http.HandlerFunc) http.Handler {
		return jwtAuth(middleware.RequireAnyRole([]string{"hospital_md", "hospital_receptionist"}, next))
	}
	requireUserOrAttendant := func(next http.HandlerFunc) http.Handler {
		return jwtAuth(middleware.RequireAnyRole([]string{"user", "attendant"}, next))
	}
	requireAttendant := func(next http.HandlerFunc) http.Handler { return jwtAuth(middleware.RequireRole("attendant", next)) }
	// A6: Admin sub-role enforcement
	adminAllowedRoles := []string{"super_admin", "admin"}
	requireAdminRole := func(allowedRoles []string, next http.HandlerFunc) http.Handler {
		return jwtAuth(middleware.RequireRole("admin", middleware.RequireAdminPermission(allowedRoles, next)))
	}

	// Embedded Centrifuge realtime hub for mobile clients and ops console
	realtimeHub, err = realtime.NewHub(realtime.HubConfig{
		JWTSecret:       appConfig.JWTSecret,
		JWTOpts:         jwtOpts,
		ExpectedAPIKey:  appConfig.APIKey,
		IsTokenRevoked:  middleware.IsUserTokenRevoked,
		RideStore:       rideStore,
		AttendantLookup: authStore,
		LocStore:        locationStore,
		WSManager:       wsManager,
		DeclineHandler:  dispatcher,
		CallHandler:     callingHandler,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to start Centrifuge hub")
	}
	callingService.SetPresenceChecker(realtimeHub)
	if len(sessionSeed) > 0 {
		realtimeHub.SeedCurrentSessions(sessionSeed)
	}
	realtime.NewCentrifugeNotifier(realtimeHub, locationStore).SubscribeTo(eventBus)
	rideHandler.Realtime = realtimeHub
	hospitalDashboardHandler.Realtime = realtimeHub
	adminSafetyHandler.Realtime = realtimeHub
	driverRealtimeHandler := &handlers.DriverRealtimeHandler{
		LocStore:   locationStore,
		WSManager:  wsManager,
		OfferStore: rideStore,
	}

	// Rate limiters
	otpIPLimiter := middleware.NewIPLimiter(3, 5)                              // V1: IP-based for OTP request
	verifyMobileLimiter := middleware.NewMobileRateLimiter(3, 5)               // V1: mobile-based for OTP verify
	adminLoginLimiter := middleware.NewIPLimiter(5, 10)                        // V7: IP-based for admin login
	refreshIPLimiter := middleware.NewIPLimiter(rate.Every(10*time.Second), 5) // Rate-limit refresh calls: burst 5, max 1 every 10s
	// A5: Global per-IP limit for all authenticated routes. Load-test
	// override via GLOBAL_RPS_LIMIT / GLOBAL_RPS_BURST (single-IP k6 would
	// otherwise measure the limiter, not capacity). Production default 100/200.
	globalRPS, globalBurst := 100, 200
	if v := os.Getenv("GLOBAL_RPS_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			globalRPS = n
		}
	}
	if v := os.Getenv("GLOBAL_RPS_BURST"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			globalBurst = n
		}
	}
	globalRateLimiter := middleware.NewIPLimiter(rate.Limit(globalRPS), globalBurst)
	if globalRPS != 100 || globalBurst != 200 {
		log.Info().Int("rps", globalRPS).Int("burst", globalBurst).Msg("Global rate limiter override active")
	}

	mux := http.NewServeMux()

	apiKeyAuth := middleware.APIKeyAuth(appConfig.APIKey)

	// Metrics endpoint for Prometheus scraping (no API key needed)
	mux.Handle("GET /metrics", promhttp.Handler())

	// pprof endpoint — gated behind ENABLE_PPROF and API-key guard (not public like /metrics).
	// Blank import _ "net/http/pprof" registers handlers on http.DefaultServeMux.
	// Only mounted when ENABLE_PPROF=="true" and always wrapped with apiKeyAuth.
	// Timeout note: main server retains ReadTimeout 10s / WriteTimeout 30s. pprof
	// profiles (heap, goroutine) finish within 30s; long profiles (trace/profile
	// with ?seconds=30) would be truncated by WriteTimeout. To avoid raising the
	// main server's timeout, a loopback-only secondary server with WriteTimeout=0
	// is started for extended traces, while the main mux keeps 30s.
	if os.Getenv("ENABLE_PPROF") == "true" {
		pprofHandler := apiKeyAuth(http.DefaultServeMux)
		mux.Handle("/debug/pprof/", pprofHandler)
		mux.Handle("/debug/pprof/cmdline", pprofHandler)
		mux.Handle("/debug/pprof/profile", pprofHandler)
		mux.Handle("/debug/pprof/symbol", pprofHandler)
		mux.Handle("/debug/pprof/trace", pprofHandler)
		log.Info().Msg("pprof enabled at /debug/pprof/ (API-key guarded; main WriteTimeout 30s retained)")
		go func() {
			pprofMux := http.NewServeMux()
			pprofMux.Handle("/debug/pprof/", http.DefaultServeMux)
			pprofMux.Handle("/debug/pprof/cmdline", http.DefaultServeMux)
			pprofMux.Handle("/debug/pprof/profile", http.DefaultServeMux)
			pprofMux.Handle("/debug/pprof/symbol", http.DefaultServeMux)
			pprofMux.Handle("/debug/pprof/trace", http.DefaultServeMux)
			guarded := apiKeyAuth(pprofMux)
			srv := &http.Server{
				Addr:              "127.0.0.1:6060",
				Handler:           guarded,
				ReadTimeout:       10 * time.Second,
				WriteTimeout:      0, // unlimited for long pprof traces
				ReadHeaderTimeout: 5 * time.Second,
				MaxHeaderBytes:    1 << 20,
			}
			log.Info().Msg("pprof secondary server listening on 127.0.0.1:6060 (WriteTimeout=0)")
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Error().Err(err).Msg("pprof secondary server stopped")
			}
		}()
	}

	// Basic Health Check (no API key needed; DB ping coalesced + cached for 3s)
	mux.HandleFunc("GET /api/v1/health", newHealthHandler(pool.Ping, pool.Stat, appConfig.GoogleMapsAPIKey != ""))

	// WebSocket Endpoints: legacy /ws for portals + Centrifuge /connection/websocket for mobile apps
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		handlers.ServeWS(wsManager, appConfig, w, r)
	})
	mux.Handle("GET /connection/websocket", realtimeHub.WebsocketHandler())

	// Shared Endpoints
	mux.Handle("POST /api/v2/devices/push-tokens", jwtAuth(http.HandlerFunc(callingHandler.HandleRegisterPushTokens)))
	mux.Handle("POST /api/v2/calls/initiate", jwtAuth(http.HandlerFunc(callingHandler.HandleInitiateCall)))
	mux.Handle("POST /api/v2/calls/{id}/ringing", jwtAuth(http.HandlerFunc(callingHandler.HandleMarkRinging)))
	mux.Handle("POST /api/v2/calls/{id}/accept", jwtAuth(http.HandlerFunc(callingHandler.HandleAcceptCall)))
	mux.Handle("POST /api/v2/calls/{id}/token", jwtAuth(http.HandlerFunc(callingHandler.HandleFreshToken)))
	mux.Handle("POST /api/v2/calls/{id}/decline", jwtAuth(http.HandlerFunc(callingHandler.HandleDeclineCall)))
	mux.Handle("POST /api/v2/calls/{id}/cancel", jwtAuth(http.HandlerFunc(callingHandler.HandleCancelCall)))
	mux.Handle("POST /api/v2/calls/{id}/end", jwtAuth(http.HandlerFunc(callingHandler.HandleEndCall)))
	mux.Handle("GET /api/v2/calls/active", jwtAuth(http.HandlerFunc(callingHandler.HandleGetActiveCalls)))
	mux.Handle("GET /api/v2/rides/{id}/calls", jwtAuth(http.HandlerFunc(callingHandler.HandleListRideCalls)))
	mux.HandleFunc("POST /api/v2/webhooks/livekit", callingHandler.HandleLiveKitWebhook)
	mux.Handle("POST /api/v2/shared/updates/ambulance_types/check", http.HandlerFunc(sharedHandler.HandleCheckAmbulanceUpdates))
	mux.Handle("POST /api/v2/shared/ambulance/types/list", http.HandlerFunc(sharedHandler.HandleListAmbulanceTypes)) // Note: V1 POST without Auth for lists? Actually V1 doesn't have auth for /list.
	mux.Handle("POST /api/v2/shared/config", http.HandlerFunc(sharedHandler.HandleGetAppConfig))
	mux.Handle("POST /api/v2/shared/updates/hospitals/check", http.HandlerFunc(sharedHandler.HandleCheckHospitalUpdates))
	mux.Handle("POST /api/v2/shared/hospitals/list", http.HandlerFunc(sharedHandler.HandleListHospitals))
	mux.Handle("POST /api/v2/shared/feedback/submit", jwtAuth(http.HandlerFunc(feedbackHandler.HandleSubmitFeedback)))

	// Payment Endpoints (Protected)
	mux.Handle("POST /api/v2/payment/pending", jwtAuth(http.HandlerFunc(paymentHandler.HandleGetPending)))
	mux.Handle("POST /api/v2/payment/ride", jwtAuth(http.HandlerFunc(paymentHandler.HandleGetByRide)))
	mux.Handle("POST /api/v2/payment/user/process", requireUser(http.HandlerFunc(paymentHandler.HandleProcessUserPayment)))
	mux.Handle("POST /api/v2/payment/user/process-cash", requireUser(http.HandlerFunc(paymentHandler.HandleProcessUserCashPayment)))
	mux.Handle("POST /api/v2/payment/driver/process", requireDriver(http.HandlerFunc(paymentHandler.HandleProcessDriverPayment)))
	mux.HandleFunc("POST /api/v2/payment/webhook/razorpay", paymentHandler.HandleRazorpayWebhook)

	// Wallet Endpoints (Protected)
	mux.Handle("POST /api/v2/driver/wallet/get", requireDriver(http.HandlerFunc(walletHandler.HandleGetWallet)))
	mux.Handle("POST /api/v2/driver/wallet/update", requireDriver(http.HandlerFunc(walletHandler.HandleUpdateWallet)))
	mux.Handle("POST /api/v2/driver/wallet/withdraw", requireDriver(http.HandlerFunc(walletHandler.HandleWithdraw)))
	mux.Handle("POST /api/v2/driver/wallet/transactions/list", requireDriver(http.HandlerFunc(walletHandler.HandleListTransactions)))
	// Zwitch webhooks: canonical V2 path + the two legacy dashboard URLs
	// (transfers.updated + verifications.bank_account.created). Provider-signed.
	mux.HandleFunc("POST /api/v2/payout/webhook/zwitch", walletHandler.HandleZwitchWebhook)
	mux.HandleFunc("POST /payment/driver/complete-pending-transaction", walletHandler.HandleZwitchWebhook)
	mux.HandleFunc("POST /payment/driver/verify-account-details", walletHandler.HandleZwitchWebhook)
	// Driver attendant (one per ambulance, driver creates)
	mux.Handle("POST /api/v2/driver/attendant/create", requireDriver(http.HandlerFunc(driverAttendantHandler.HandleDriverCreateAttendant)))
	mux.Handle("POST /api/v2/driver/attendant/list", requireDriver(http.HandlerFunc(driverAttendantHandler.HandleDriverListAttendants)))
	mux.Handle("POST /api/v2/driver/attendant/delete", requireDriver(http.HandlerFunc(driverAttendantHandler.HandleDriverDeleteAttendant)))

	// Ride Endpoints (Protected)
	mux.Handle("POST /api/v2/rides/request", requireUser(http.HandlerFunc(rideHandler.HandleRequestRide)))
	mux.Handle("POST /api/v2/rides/{id}/accept", requireDriver(http.HandlerFunc(rideHandler.HandleDriverAccept)))
	mux.Handle("POST /api/v2/rides/{id}/arrive", requireDriver(http.HandlerFunc(rideHandler.HandleArrive)))
	mux.Handle("POST /api/v2/rides/{id}/start", requireDriver(http.HandlerFunc(rideHandler.HandleStart)))
	mux.Handle("POST /api/v2/rides/{id}/complete", requireDriver(http.HandlerFunc(rideHandler.HandleComplete)))
	// Both Users and Drivers can cancel
	mux.Handle("POST /api/v2/rides/{id}/cancel", jwtAuth(http.HandlerFunc(rideHandler.HandleCancel)))
	mux.Handle("POST /api/v2/rides/history", jwtAuth(http.HandlerFunc(rideHandler.HandleGetHistory)))
	mux.Handle("POST /api/v2/rides/current", jwtAuth(http.HandlerFunc(rideHandler.HandleGetCurrentRide)))
	mux.Handle("POST /api/v2/rides/recent-completed", jwtAuth(http.HandlerFunc(rideHandler.HandleGetRecentCompletedRide)))
	mux.Handle("POST /api/v2/rides/driver/details", jwtAuth(http.HandlerFunc(rideHandler.HandleGetDriverDetails)))
	mux.Handle("POST /api/v2/rides/user/details", jwtAuth(http.HandlerFunc(rideHandler.HandleGetUserDetails)))
	mux.Handle("POST /api/v2/rides/feedback/list", requireDriver(http.HandlerFunc(feedbackHandler.HandleListFeedback)))
	mux.Handle("POST /api/v2/route", jwtAuth(http.HandlerFunc(rideHandler.HandleRoutePreview)))
	mux.Handle("POST /api/v2/fare/estimate", jwtAuth(http.HandlerFunc(rideHandler.HandleFareEstimate)))

	// Auth Endpoints (Public) — V1: OTP request rate limited by IP, OTP verify rate limited by mobile
	mux.HandleFunc("POST /api/v2/auth/user/request-otp", middleware.RateLimit(authHandler.HandleUserRequestOTP, otpIPLimiter))
	mux.HandleFunc("POST /api/v2/auth/user/verify-otp", middleware.RateLimitMobile(authHandler.HandleUserVerifyOTP, verifyMobileLimiter))
	mux.HandleFunc("POST /api/v2/auth/driver/request-otp", middleware.RateLimit(authHandler.HandleDriverRequestOTP, otpIPLimiter))
	mux.HandleFunc("POST /api/v2/auth/driver/verify-otp", middleware.RateLimitMobile(authHandler.HandleDriverVerifyOTP, verifyMobileLimiter))
	// V8: Token refresh, V4: Logout, V18: Sessions
	mux.HandleFunc("POST /api/v2/auth/refresh", middleware.RateLimit(authHandler.HandleRefreshToken, refreshIPLimiter))
	mux.Handle("POST /api/v2/auth/logout", jwtAuth(http.HandlerFunc(authHandler.HandleLogout)))
	mux.Handle("POST /api/v2/auth/delete-account/preflight", jwtAuth(http.HandlerFunc(accountDeleteHandler.HandleDeleteAccountPreflight)))
	mux.Handle("POST /api/v2/auth/delete-account", jwtAuth(http.HandlerFunc(accountDeleteHandler.HandleDeleteAccount)))
	mux.Handle("POST /api/v2/auth/sessions", jwtAuth(http.HandlerFunc(authHandler.HandleListSessions)))
	mux.Handle("POST /api/v2/auth/sessions/revoke", jwtAuth(http.HandlerFunc(authHandler.HandleRevokeSession)))

	// Profile Endpoints (Protected)
	mux.Handle("POST /api/v2/user/profile", requireUser(profileHandler.HandleGetUserProfile))
	mux.Handle("POST /api/v2/user/fcm", requireUser(profileHandler.HandleUpdateUserFCM))

	// Referral Endpoints (Protected)
	mux.Handle("POST /api/v2/referral/rewards", jwtAuth(http.HandlerFunc(referralHandler.HandleGetRewards)))

	// V10: driver/profile and driver/fcm allow both driver and unvrf_driver roles
	mux.Handle("POST /api/v2/driver/profile", requireDriverOrUnvrf(profileHandler.HandleGetDriverProfile))
	mux.Handle("POST /api/v2/driver/fcm", requireDriverOrUnvrf(profileHandler.HandleUpdateDriverFCM))
	mux.Handle("POST /api/v2/driver/status", requireDriverOrUnvrf(driverRealtimeHandler.HandleDriverStatus))
	mux.Handle("POST /api/v2/driver/offers/active", requireDriverOrUnvrf(driverRealtimeHandler.HandleActiveOffers))

	// Verification & Media Endpoints (Protected)
	mux.Handle("POST /api/v2/driver/verification/check", jwtAuth(http.HandlerFunc(verificationHandler.HandleCheckVerification)))
	mux.Handle("POST /api/v2/driver/verification/update", requireUnvrfDriver(verificationHandler.HandleUpdateVerification))
	mux.HandleFunc("GET /api/v2/media/view", mediaHandler.HandleViewMedia)

	// Admin Endpoints (Protected)
	// V7: Rate limit admin login (username/password — IP-based)
	mux.HandleFunc("POST /api/v2/admin/login", middleware.RateLimit(adminHandler.HandleAdminLogin, adminLoginLimiter))
	// Admin registration / signup (rate-limited by IP)
	mux.HandleFunc("POST /api/v2/admin/register", middleware.RateLimit(adminHandler.HandleAdminRegister, adminLoginLimiter))
	mux.HandleFunc("POST /api/v2/admin/signup", middleware.RateLimit(adminHandler.HandleAdminRegister, adminLoginLimiter))
	// Current admin profile
	mux.Handle("GET /api/v2/admin/me", requireAdmin(http.HandlerFunc(adminHandler.HandleAdminMe)))
	mux.Handle("POST /api/v2/admin/me", requireAdmin(http.HandlerFunc(adminHandler.HandleAdminMe)))
	mux.Handle("GET /api/admin/auth/me", requireAdmin(http.HandlerFunc(adminHandler.HandleAdminMe)))
	// Admin OTP login: request IP-limited, verify mobile-limited
	mux.HandleFunc("POST /api/v2/admin/login/mobile", middleware.RateLimit(adminHandler.HandleAdminMobileRequestOTP, otpIPLimiter))
	mux.HandleFunc("POST /api/v2/admin/login/mobile/verify", middleware.RateLimitMobile(adminHandler.HandleAdminMobileVerifyOTP, verifyMobileLimiter))
	// V19: Admin password change
	mux.Handle("POST /api/v2/admin/password", requireAdmin(http.HandlerFunc(adminHandler.HandleAdminPasswordChange)))
	mux.Handle("POST /api/v2/admin/ambulance_types", requireAdmin(http.HandlerFunc(adminHandler.HandleCreateAmbulanceType)))
	mux.Handle("GET /api/v2/admin/ambulance_types", requireAdmin(http.HandlerFunc(adminHandler.HandleListAmbulanceTypes)))
	mux.Handle("DELETE /api/v2/admin/ambulance_types/{id}", requireAdmin(http.HandlerFunc(adminHandler.HandleDeleteAmbulanceType)))
	// V2 H3 region pricing
	mux.Handle("GET /api/v2/admin/regions", requireAdmin(http.HandlerFunc(regionHandler.HandleListRegions)))
	mux.Handle("POST /api/v2/admin/regions/search", requireAdmin(http.HandlerFunc(regionHandler.HandleSearchRegions)))
	mux.Handle("POST /api/v2/admin/regions/fetch", requireAdmin(http.HandlerFunc(regionHandler.HandleFetchRegionFromOSM)))
	mux.Handle("POST /api/v2/admin/regions/refresh", requireAdmin(http.HandlerFunc(regionHandler.HandleRefreshRegion)))
	mux.Handle("DELETE /api/v2/admin/regions/{id}", requireAdmin(http.HandlerFunc(regionHandler.HandleDeleteRegion)))
	mux.Handle("POST /api/v2/admin/regions/prices", requireAdmin(http.HandlerFunc(regionHandler.HandleUpsertRegionPrice)))
	mux.Handle("GET /api/v2/admin/regions/price", requireAdmin(http.HandlerFunc(regionHandler.HandleGetRegionPrice)))
	mux.Handle("GET /api/v2/admin/regions/prices/all", requireAdmin(http.HandlerFunc(regionHandler.HandleGetRegionPricesAll)))
	// Global surcharge settings (SOS % + night %)
	mux.Handle("GET /api/v2/admin/pricing/settings", requireAdmin(http.HandlerFunc(regionHandler.HandleGetSurchargeSettings)))
	mux.Handle("POST /api/v2/admin/pricing/settings", requireAdmin(http.HandlerFunc(regionHandler.HandleUpsertSurchargeSettings)))
	// Admin: Verified Driver CRUD
	mux.Handle("POST /api/v2/admin/drivers/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListDrivers)))
	mux.Handle("POST /api/v2/admin/drivers/details", requireAdmin(http.HandlerFunc(adminHandler.HandleGetDriverDetails)))
	mux.Handle("POST /api/v2/admin/drivers/add", requireAdmin(http.HandlerFunc(adminHandler.HandleAddDriver)))
	mux.Handle("POST /api/v2/admin/drivers/update", requireAdmin(http.HandlerFunc(adminHandler.HandleUpdateDriver)))
	mux.Handle("POST /api/v2/admin/drivers/wallet/adjust", requireAdmin(http.HandlerFunc(adminHandler.HandleAdjustDriverWallet)))
	mux.Handle("POST /api/v2/admin/drivers/delete", requireAdmin(http.HandlerFunc(adminHandler.HandleDeleteDriver)))
	// Admin: Unverified Driver Flow
	mux.Handle("POST /api/v2/admin/drivers/unverified/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListUnverifiedDrivers)))
	mux.Handle("POST /api/v2/admin/drivers/unverified/list/all", requireAdmin(http.HandlerFunc(adminHandler.HandleListAllUnverifiedDrivers)))
	mux.Handle("POST /api/v2/admin/drivers/unverified/fetch", requireAdmin(http.HandlerFunc(adminHandler.HandleFetchUnverifiedDriver)))
	mux.Handle("POST /api/v2/admin/drivers/unverified/accept", requireAdminRole(adminAllowedRoles, adminHandler.HandleAcceptDriver))
	mux.Handle("POST /api/v2/admin/drivers/unverified/reject", requireAdminRole(adminAllowedRoles, adminHandler.HandleRejectDriver))
	mux.Handle("POST /api/v2/admin/drivers/unverified/counter", requireAdmin(http.HandlerFunc(adminHandler.HandleUnverifiedDriverCounter)))
	// Admin: Driver Ride History
	mux.Handle("POST /api/v2/admin/drivers/rides/list", requireAdmin(http.HandlerFunc(adminHandler.HandleDriverRideList)))
	// Admin: Profile
	mux.Handle("POST /api/v2/admin/profile/fcm", requireAdmin(http.HandlerFunc(adminHandler.HandleAdminFCMUpdate)))
	mux.Handle("POST /api/v2/admin/profile/location", requireAdmin(http.HandlerFunc(adminHandler.HandleAdminLocationUpdate)))
	// Admin: Users
	mux.Handle("POST /api/v2/admin/users/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListUsers)))
	// Admin: User Rides
	mux.Handle("POST /api/v2/admin/rides/user/list", requireAdmin(http.HandlerFunc(adminHandler.HandleUserRideList)))
	// Admin: Ride Listing
	mux.Handle("POST /api/v2/admin/dashboard/stats", requireAdmin(http.HandlerFunc(adminStatsHandler.HandleDashboardStats)))
	mux.Handle("GET /api/v2/admin/fleet", requireAdmin(http.HandlerFunc(adminStatsHandler.HandleFleetSnapshot)))
	mux.Handle("GET /api/v2/admin/activity", requireAdmin(http.HandlerFunc(adminStatsHandler.HandleActivity)))
	mux.Handle("GET /api/v2/admin/rides/{id}/live", requireAdmin(http.HandlerFunc(adminLiveRideHandler.HandleGet)))
	mux.Handle("GET /api/v2/admin/safety/alerts", requireAdmin(http.HandlerFunc(adminSafetyHandler.HandleList)))
	mux.Handle("POST /api/v2/admin/safety/alerts/acknowledge", requireAdmin(http.HandlerFunc(adminSafetyHandler.HandleAcknowledge)))
	mux.Handle("POST /api/v2/admin/safety/alerts/resolve", requireAdmin(http.HandlerFunc(adminSafetyHandler.HandleResolve)))
	mux.Handle("POST /api/v2/admin/analytics/summary", requireAdmin(http.HandlerFunc(adminStatsHandler.HandleAnalyticsSummary)))
	mux.Handle("POST /api/v2/admin/rides/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListRides)))
	mux.Handle("POST /api/v2/admin/rides/completed/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListCompletedRides)))
	mux.Handle("POST /api/v2/admin/rides/ongoing/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListOngoingRides)))
	mux.Handle("GET /api/v2/admin/rides/ongoing/count", requireAdmin(http.HandlerFunc(adminHandler.HandleCountOngoingRides)))
	// Admin: Ambulance Type Update
	mux.Handle("POST /api/v2/admin/ambulance/types/update", requireAdmin(http.HandlerFunc(adminHandler.HandleUpdateAmbulanceType)))
	mux.Handle("POST /api/v2/admin/feedback/list", requireAdmin(http.HandlerFunc(feedbackHandler.HandleAdminListFeedback)))
	mux.Handle("POST /api/v2/admin/hospitals/add", requireAdmin(http.HandlerFunc(adminHandler.HandleAddHospital)))
	mux.Handle("POST /api/v2/admin/hospitals/update", requireAdmin(http.HandlerFunc(adminHandler.HandleUpdateHospital)))
	mux.Handle("POST /api/v2/admin/hospitals/delete", requireAdmin(http.HandlerFunc(adminHandler.HandleDeleteHospital)))
	// Admin: Hospital service areas (cities) — per-area sync only (global sync removed to avoid timeout)
	mux.Handle("POST /api/v2/admin/hospital/cities/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListHospitalCities)))
	mux.Handle("POST /api/v2/admin/hospital/cities/add", requireAdmin(http.HandlerFunc(adminHandler.HandleAddHospitalCity)))
	mux.Handle("POST /api/v2/admin/hospital/cities/update", requireAdmin(http.HandlerFunc(adminHandler.HandleUpdateHospitalCity)))
	mux.Handle("POST /api/v2/admin/hospital/cities/delete", requireAdmin(http.HandlerFunc(adminHandler.HandleDeleteHospitalCity)))
	mux.Handle("POST /api/v2/admin/hospital/city/sync", requireAdmin(http.HandlerFunc(sharedHandler.HandleSyncHospitalCity)))
	mux.Handle("POST /api/v2/admin/hospital/city/sync/status", requireAdmin(http.HandlerFunc(sharedHandler.HandleSyncHospitalCityStatus)))
	// Hospital MD (public signup + OTP)
	mux.HandleFunc("POST /api/v2/hospital/md/request-otp", middleware.RateLimit(hospitalAuthHandler.HandleHospitalMDRequestOTP, otpIPLimiter))
	mux.HandleFunc("POST /api/v2/hospital/md/login/request-otp", middleware.RateLimit(hospitalAuthHandler.HandleHospitalMDLoginRequestOTP, otpIPLimiter))
	mux.HandleFunc("POST /api/v2/hospital/md/signup", middleware.RateLimitMobile(hospitalAuthHandler.HandleHospitalMDSignup, verifyMobileLimiter))
	mux.HandleFunc("POST /api/v2/hospital/md/login/mobile/verify", middleware.RateLimitMobile(hospitalAuthHandler.HandleHospitalMDVerifyOTP, verifyMobileLimiter))
	mux.HandleFunc("POST /api/v2/hospital/md/login/password", middleware.RateLimit(hospitalAuthHandler.HandleHospitalMDLoginPassword, adminLoginLimiter))
	mux.Handle("POST /api/v2/hospital/md/setup-password", requireHospitalMD(http.HandlerFunc(hospitalAuthHandler.HandleHospitalMDSetupPassword)))
	mux.Handle("POST /api/v2/hospital/auth/me", requireHospitalMD(http.HandlerFunc(hospitalAuthHandler.HandleHospitalMDMe)))
	mux.HandleFunc("POST /api/v2/hospital/md/status", hospitalAuthHandler.HandleHospitalMDStatus)
	// Attendant (public, inside driver app)
	mux.HandleFunc("POST /api/v2/attendant/request-otp", middleware.RateLimit(attendantAuthHandler.HandleAttendantRequestOTP, otpIPLimiter))
	mux.HandleFunc("POST /api/v2/attendant/verify-otp", middleware.RateLimitMobile(attendantAuthHandler.HandleAttendantVerifyOTP, verifyMobileLimiter))
	// Admin pending hospitals queue
	mux.Handle("POST /api/v2/admin/hospitals/pending/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListPendingHospitals)))
	mux.Handle("POST /api/v2/admin/hospitals/pending/fetch", requireAdmin(http.HandlerFunc(adminHandler.HandleFetchPendingHospital)))
	mux.Handle("POST /api/v2/admin/hospitals/pending/approve", requireAdmin(http.HandlerFunc(adminHandler.HandleApprovePendingHospital)))
	mux.Handle("POST /api/v2/admin/hospitals/pending/reject", requireAdmin(http.HandlerFunc(adminHandler.HandleRejectPendingHospital)))
	mux.Handle("POST /api/v2/admin/hospitals/pending/counter", requireAdmin(http.HandlerFunc(adminHandler.HandlePendingHospitalCounter)))
	mux.Handle("POST /api/v2/admin/hospital/mds/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListHospitalMDs)))
	mux.Handle("POST /api/v2/admin/hospital/mds/ban", requireAdmin(http.HandlerFunc(adminHandler.HandleBanHospitalMD)))
	mux.Handle("POST /api/v2/admin/hospital/mds/unban", requireAdmin(http.HandlerFunc(adminHandler.HandleUnbanHospitalMD)))
	mux.Handle("POST /api/v2/admin/hospital/mds/delete", requireAdmin(http.HandlerFunc(adminHandler.HandleDeleteHospitalMD)))
	// Hospital staff roles (MD creates and manages custom roles)
	mux.Handle("POST /api/v2/hospital/roles/list", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleListStaffRoles)))
	mux.Handle("POST /api/v2/hospital/roles/create", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleCreateStaffRole)))
	mux.Handle("POST /api/v2/hospital/roles/delete", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleDeleteStaffRole)))
	// Hospital receptionist / staff (MD creates in admin app, receptionist/staff logs into website)
	mux.Handle("POST /api/v2/hospital/receptionist/create", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleCreateReceptionist)))
	mux.Handle("POST /api/v2/hospital/receptionists/list", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleListReceptionists)))
	mux.Handle("POST /api/v2/hospital/receptionist/delete", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleDeleteReceptionist)))
	mux.Handle("POST /api/v2/hospital/receptionist/permissions", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleUpdateReceptionistPermissions)))
	mux.Handle("POST /api/v2/hospital/receptionist/resend-invite", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleResendInvite)))
	mux.Handle("POST /api/v2/hospital/receptionist/change-password", jwtAuth(http.HandlerFunc(receptionistHandler.HandleChangePassword)))
	mux.Handle("POST /api/v2/hospital/receptionist/create-first-password", jwtAuth(http.HandlerFunc(receptionistHandler.HandleChangePassword)))
	mux.HandleFunc("POST /api/v2/hospital/receptionist/login", middleware.RateLimit(receptionistHandler.HandleReceptionistLogin, adminLoginLimiter))
	mux.Handle("POST /api/v2/hospital/receptionist/me", requireAnyHospital(http.HandlerFunc(receptionistHandler.HandleReceptionistMe)))
	// Staff aliases
	mux.Handle("POST /api/v2/hospital/staff/create", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleCreateReceptionist)))
	mux.Handle("POST /api/v2/hospital/staff/list", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleListReceptionists)))
	mux.Handle("POST /api/v2/hospital/staff/delete", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleDeleteReceptionist)))
	mux.Handle("POST /api/v2/hospital/staff/permissions", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleUpdateReceptionistPermissions)))
	mux.Handle("POST /api/v2/hospital/staff/resend-invite", requireHospitalMD(http.HandlerFunc(receptionistHandler.HandleResendInvite)))
	// Hospital dashboard (for receptionist/MD)
	mux.Handle("POST /api/v2/hospital/dashboard/stats", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleHospitalStats)))
	mux.Handle("POST /api/v2/hospital/rides/incoming/list", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleHospitalIncomingRides)))
	mux.Handle("POST /api/v2/hospital/rides/history", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleHospitalHistory)))
	mux.Handle("POST /api/v2/hospital/rides/detail", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleHospitalRideDetail)))
	mux.Handle("POST /api/v2/hospital/rides/acknowledge", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleAcknowledgeRide)))
	mux.Handle("POST /api/v2/hospital/rides/decline", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleDeclineRide)))
	mux.Handle("POST /api/v2/hospital/profile", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleHospitalProfile)))
	mux.Handle("POST /api/v2/hospital/profile/update", requireHospitalMD(http.HandlerFunc(hospitalDashboardHandler.HandleUpdateHospitalProfile)))
	mux.Handle("POST /api/v2/hospital/analytics", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleHospitalAnalytics)))
	// MD ambulances: Add Ambulance module (MD-scoped by hospital_id).
	mux.Handle("POST /api/v2/hospital/ambulances/create", requireHospitalMD(http.HandlerFunc(mdAmbulanceHandler.HandleCreateAmbulance)))
	mux.Handle("POST /api/v2/hospital/ambulances/list", requireHospitalMD(http.HandlerFunc(mdAmbulanceHandler.HandleListAmbulances)))
	mux.Handle("POST /api/v2/hospital/ambulances/numbers/add", requireHospitalMD(http.HandlerFunc(mdAmbulanceHandler.HandleAddNumber)))
	mux.Handle("POST /api/v2/hospital/ambulances/numbers/active", requireHospitalMD(http.HandlerFunc(mdAmbulanceHandler.HandleSetNumberActive)))
	// In-ride patient condition update (ALS/BLS/Emergency/SOS) — user or attendant
	mux.Handle("POST /api/v2/rides/condition", requireUserOrAttendant(http.HandlerFunc(hospitalDashboardHandler.HandleUpdateRideCondition)))
	mux.Handle("POST /api/v2/rides/{id}/condition", requireUserOrAttendant(http.HandlerFunc(hospitalDashboardHandler.HandleUpdateRideCondition)))
	// In-ride WhatsApp-style text & photo chat — user, attendant, or assigned hospital
	mux.Handle("POST /api/v2/rides/chat", requireUserOrAttendant(http.HandlerFunc(hospitalDashboardHandler.HandleSendRideChat)))
	mux.Handle("POST /api/v2/rides/chat/image", requireUserOrAttendant(http.HandlerFunc(hospitalDashboardHandler.HandleSendRideChatImage)))
	mux.Handle("POST /api/v2/hospital/rides/chat", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleHospitalSendRideChat)))
	mux.Handle("POST /api/v2/hospital/rides/chat/image", requireAnyHospital(http.HandlerFunc(hospitalDashboardHandler.HandleHospitalSendRideChatImage)))
	// Attendant: get hospital contact for a ride
	mux.Handle("POST /api/v2/attendant/hospital/contact", requireAttendant(http.HandlerFunc(hospitalDashboardHandler.HandleAttendantHospitalContact)))
	mux.Handle("POST /api/v2/attendant/rides/current", requireAttendant(http.HandlerFunc(hospitalDashboardHandler.HandleAttendantCurrentRide)))
	mux.Handle("POST /api/v2/admin/offers", requireAdmin(http.HandlerFunc(offerHandler.HandleCreate)))
	mux.Handle("GET /api/v2/admin/offers", requireAdmin(http.HandlerFunc(offerHandler.HandleList)))
	mux.Handle("DELETE /api/v2/admin/offers/{id}", requireAdmin(http.HandlerFunc(offerHandler.HandleDelete)))
	// Admin: Referral Config
	mux.Handle("GET /api/v2/admin/referral/config", requireAdmin(http.HandlerFunc(referralHandler.HandleGetConfig)))
	mux.Handle("POST /api/v2/admin/referral/config", requireAdmin(http.HandlerFunc(referralHandler.HandleSaveConfig)))

	// Admin: Staff & Roles (Co-Admin Management)
	mux.Handle("GET /api/v2/admin/staff", requireAdmin(http.HandlerFunc(adminHandler.HandleListStaff)))
	mux.Handle("POST /api/v2/admin/staff/list", requireAdmin(http.HandlerFunc(adminHandler.HandleListStaff)))
	mux.Handle("POST /api/v2/admin/staff/create", requireAdminRole(adminAllowedRoles, adminHandler.HandleCreateStaff))
	mux.Handle("POST /api/v2/admin/staff/update", requireAdminRole(adminAllowedRoles, adminHandler.HandleUpdateStaff))
	mux.Handle("POST /api/v2/admin/staff/toggle", requireAdminRole(adminAllowedRoles, adminHandler.HandleToggleStaff))
	mux.Handle("POST /api/v2/admin/staff/delete", requireAdminRole(adminAllowedRoles, adminHandler.HandleDeleteStaff))
	// Legacy python compatibility
	mux.Handle("GET /api/admin/co_admins", requireAdmin(http.HandlerFunc(adminHandler.HandleListStaff)))
	mux.Handle("POST /api/admin/co_admins", requireAdminRole(adminAllowedRoles, adminHandler.HandleCreateStaff))
	mux.Handle("POST /api/v2/admin/co_admins", requireAdminRole(adminAllowedRoles, adminHandler.HandleCreateStaff))

	// Admin: Financial Ledger & Payments
	mux.Handle("POST /api/v2/admin/finance/summary", requireAdmin(http.HandlerFunc(adminFinanceHandler.HandleFinanceSummary)))
	mux.Handle("POST /api/v2/admin/ledger/transactions", requireAdmin(http.HandlerFunc(adminFinanceHandler.HandleListLedgerTransactions)))
	mux.Handle("POST /api/v2/admin/payments/list", requireAdmin(http.HandlerFunc(adminFinanceHandler.HandleListAdminPayments)))

	// Admin: Audit Log Read & Query Interface
	mux.Handle("POST /api/v2/admin/audit-logs/list", requireAdmin(http.HandlerFunc(adminAuditHandler.HandleListAuditLogs)))
	mux.Handle("POST /api/v2/admin/audit/summary", requireAdmin(http.HandlerFunc(adminAuditHandler.HandleAuditSummary)))
	mux.Handle("GET /api/v2/admin/audit-logs/list", requireAdmin(http.HandlerFunc(adminAuditHandler.HandleLegacyAuditLogs)))
	mux.Handle("GET /admin/audit-logs/list", requireAdmin(http.HandlerFunc(adminAuditHandler.HandleLegacyAuditLogs)))

	// Housekeeping: audit_log TTL 30d + auth_otp 5m cleanup (replaces Mongo TTL indexes)
	// OTP rows expire after 5m — ticker must match (was 1h => 12x bloat of expired rows)
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if _, err := authStore.CleanupExpiredOTPs(ctx); err != nil {
				log.Error().Err(err).Msg("auth_otp cleanup failed")
			}
			if _, err := auditStore.CleanupOldLogs(ctx); err != nil {
				log.Error().Err(err).Msg("audit_log cleanup failed")
			}
			if _, err := authStore.CleanupExpiredRefreshTokens(ctx); err != nil {
				log.Error().Err(err).Msg("refresh_tokens cleanup failed")
			}
			if _, err := walletStore.CleanupOldEvents(ctx); err != nil {
				log.Error().Err(err).Msg("processed_events cleanup failed")
			}
			if _, err := rideStore.CleanupExpiredOffers(ctx); err != nil {
				log.Error().Err(err).Msg("ride_offers cleanup failed")
			}
			cancel()
		}
	}()

	// Call ring-timeout sweeper (marks unanswered INITIATED/RINGING calls MISSED after 30s)
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := callingService.SweepExpiredCalls(ctx); err != nil {
				log.Error().Err(err).Msg("call ring sweep failed")
			}
			cancel()
		}
	}()

	// Apply global rate limiter to all routes, and API key auth to all except
	// /metrics, /health, /ws, /connection/websocket, and provider-signed webhooks.
	protected := middleware.RateLimitMiddleware(globalRateLimiter, newOuterGate(mux, apiKeyAuth))
	originGate := middleware.OriginSecret(appConfig.OriginSecret, appConfig.EnforceOriginSecret)
	if appConfig.OriginSecret != "" || appConfig.EnforceOriginSecret {
		log.Info().Bool("enforce", appConfig.EnforceOriginSecret).Msg("Origin secret middleware active")
	}
	// sql is used via stdlib.OpenDBFromPool for goose
	server := &http.Server{
		Addr:              ":" + appConfig.Port,
		Handler:           middleware.RequestID(middleware.Metrics(originGate(middleware.CORS(middleware.BodyLimit(protected))))),
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1 MB
	}

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Info().Str("port", appConfig.Port).Msg("Server listening (Postgres)")
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("Server stopped")
		}
	}()

	sig := <-quit
	log.Warn().Str("signal", sig.String()).Msg("Starting graceful shutdown (20s drain)")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := realtimeHub.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("Centrifuge hub shutdown error")
	}

	if err := server.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("HTTP server forced shutdown")
	}

	// pgxpool.Close() is deferred via pool.Close() above (no context needed)
	pool.Close()

	log.Info().Msg("Server exited cleanly")
}

const healthPingCacheTTL = 3 * time.Second

func newOuterGate(mux http.Handler, apiKeyAuth func(http.Handler) http.Handler) http.Handler {
	apiGuarded := apiKeyAuth(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics", "/api/v1/health", "/ws", "/connection/websocket",
			"/api/v2/payment/webhook/razorpay",
			"/api/v2/payout/webhook/zwitch",
			"/api/v2/webhooks/livekit",
			"/payment/driver/complete-pending-transaction",
			"/payment/driver/verify-account-details":
			mux.ServeHTTP(w, r)
		default:
			apiGuarded.ServeHTTP(w, r)
		}
	})
}

func newHealthHandler(
	pingFn func(context.Context) error,
	statFn func() *pgxpool.Stat,
	googleConfigured bool,
) http.HandlerFunc {
	var (
		mu       sync.Mutex
		cachedAt time.Time
		cachedOK bool
		inflight chan struct{}
	)

	checkPostgres := func(reqCtx context.Context) bool {
		for {
			mu.Lock()
			if !cachedAt.IsZero() && time.Since(cachedAt) < healthPingCacheTTL {
				ok := cachedOK
				mu.Unlock()
				return ok
			}
			if inflight != nil {
				wait := inflight
				mu.Unlock()
				select {
				case <-wait:
					continue
				case <-reqCtx.Done():
					return false
				}
			}
			done := make(chan struct{})
			inflight = done
			mu.Unlock()

			pingCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			ok := pingFn(pingCtx) == nil
			cancel()

			mu.Lock()
			cachedOK = ok
			cachedAt = time.Now()
			inflight = nil
			close(done)
			mu.Unlock()
			return ok
		}
	}

	return func(w http.ResponseWriter, r *http.Request) {
		postgresOK := "ok"
		if !checkPostgres(r.Context()) {
			postgresOK = "unreachable"
		}
		googleOK := "ok"
		if !googleConfigured {
			googleOK = "not_configured"
		}

		status := http.StatusOK
		overall := "ok"
		if postgresOK != "ok" {
			overall = "degraded"
			status = http.StatusServiceUnavailable
		}

		checks := map[string]interface{}{
			"postgres": postgresOK,
			"googleap": googleOK,
		}
		if statFn != nil {
			stat := statFn()
			checks["pool_total_conns"] = stat.TotalConns()
			checks["pool_acquired_conns"] = stat.AcquiredConns()
			checks["pool_idle_conns"] = stat.IdleConns()
			checks["pool_max_conns"] = stat.MaxConns()
			checks["pool_constructing_conns"] = fmt.Sprintf("%d", stat.ConstructingConns())
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  overall,
			"version": "v2-pg",
			"checks":  checks,
		})
	}
}
