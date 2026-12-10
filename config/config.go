package config

import (
	"os"
	"strconv"
	"strings"
	"time"

	"ambigo-backend/internal/logger"
)

// AppConfig holds all environment variables required by the application
type AppConfig struct {
	MongoURI          string // kept for dual-write transition; remove after PG cutover
	DatabaseURL       string // Postgres DSN — primary after migration
	PGMaxOpenConns    int32
	PGMinOpenConns    int32
	PGMaxConnLifetime time.Duration
	PGMaxConnIdleTime time.Duration
	JWTSecret         string
	JWTAlgorithm      string
	JWTValidityMs     int
	JWTAudience       string
	JWTIssuer         string
	APIKey            string
	GoogleMapsAPIKey  string

	// SMS Country (OTP)
	SMSAPIBaseURL string
	SMSSenderID   string
	SMSCC         string // country code prefix

	// Razorpay
	RazorpayKeyID          string
	RazorpayKeySecret      string
	RazorpayWebhookSecret string

	// Zwitch (Bank Payouts)
	ZwitchKey                   string
	ZwitchSecret                string
	ZwitchVerificationKey       string
	ZwitchVerificationSecret    string
	ZwitchAccountID             string
	ZwitchVerificationAccountID string
	ZwitchAPIBaseURL            string
	ZwitchProxyURL  string
	ZwitchWebhookSecret string

	// Wallet (withdrawals)
	WithdrawalFee float64
	// BankVerificationBypass skips the Zwitch bank-account verification call
	// and the first-payout gate. For launches where the Zwitch verification
	// product is not yet approved. drivers.wallet_verified is left untouched
	// so turning this off re-arms the gate with no data cleanup.
	BankVerificationBypass bool

	// App Store review login: whitelisted test numbers accept a fixed OTP
	// code and receive no SMS. Empty number list disables the feature.
	ReviewOTPNumbers map[string]bool
	ReviewOTPCode    string

	// Google APIs
	GoogleRoutesAPIURL     string
	GooglePlacesAPIURL     string
	GoogleTranslateAPIURL  string

	FirebaseCredentialsPath string
	GCSBucketName           string
	Port                    string
	AllowStaleRefreshChain  bool
	OriginSecret            string
	EnforceOriginSecret     bool

	// Resend (email invites)
	ResendAPIKey      string
	ResendFromEmail   string
	ResendFromName    string
	ResendToTest      string
	ResendUseVerified bool

	// Axiom (30-day hot analytics store). Empty token disables the shipper.
	AxiomAPIToken  string
	AxiomDataset   string
	AxiomAPIBaseURL string

	// Dispatch
	DispatchMaxCandidates   int
	DispatchRadiusKm        float64
	DispatchOfferTimeoutSec int
	DriverPresenceTTLSec    int
	DispatchHospitalFirst   bool

	// LiveKit + Calling (VoIP)
	LiveKitURL                  string
	LiveKitAPIKey               string
	LiveKitAPISecret            string
	APNsVoIPKeyID               string
	APNsTeamID                  string
	APNsVoIPKeyPath             string
	CallRingTimeoutSec   int
	CallPostRideGraceSec int
}

// LoadConfig reads configuration from environment variables
func LoadConfig() *AppConfig {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	mongoURI := os.Getenv("MONGODB_URI")
	if mongoURI == "" {
		// Default to local MongoDB for development (dual-write transition)
		mongoURI = "mongodb://localhost:27017/"
	}

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		databaseURL = os.Getenv("POSTGRES_DSN")
	}
	if databaseURL == "" {
		databaseURL = "postgres://ambigo:ambigo_dev_password@localhost:5432/ambigo?sslmode=disable"
	}

	cfg := &AppConfig{
		MongoURI:    mongoURI,
		DatabaseURL: databaseURL,
		PGMaxOpenConns:    int32(envIntOrDefault("PG_MAX_OPEN_CONNS", 50)),
		PGMinOpenConns:    int32(envIntOrDefault("PG_MIN_OPEN_CONNS", 5)),
		PGMaxConnLifetime: envDurationOrDefault("PG_MAX_CONN_LIFETIME", 5*time.Minute),
		PGMaxConnIdleTime: envDurationOrDefault("PG_MAX_CONN_IDLE_TIME", 2*time.Minute),
		JWTSecret:         os.Getenv("JWT_SECRET"),
		JWTAlgorithm:      os.Getenv("JWT_ALGORITHM"),
		JWTAudience:       os.Getenv("JWT_AUDIENCE"),
		JWTIssuer:         os.Getenv("JWT_ISSUER"),
		APIKey:            os.Getenv("API_KEY"),
		GoogleMapsAPIKey:  os.Getenv("GOOGLE_MAPS_API_KEY"),

		SMSAPIBaseURL:     envOrDefault("SMS_API_BASE_URL", "https://restapi.smscountry.com/v0.1/Accounts/%s/SMSes/"),
		SMSSenderID:       envOrDefault("SMS_SENDER_ID", "AMBHPL"),
		SMSCC:             envOrDefault("SMS_COUNTRY_CODE", "91"),

		RazorpayKeyID:          os.Getenv("RAZORPAY_KEY_ID"),
		RazorpayKeySecret:      os.Getenv("RAZORPAY_KEY_SECRET"),
		RazorpayWebhookSecret: os.Getenv("RAZORPAY_WEBHOOK_SECRET"),

		ZwitchKey:                   os.Getenv("ZWITCH_KEY"),
		ZwitchSecret:                os.Getenv("ZWITCH_SECRET"),
		ZwitchVerificationKey:       envOrDefault("ZWITCH_VERIFICATION_KEY", os.Getenv("ZWITCH_KEY")),
		ZwitchVerificationSecret:    envOrDefault("ZWITCH_VERIFICATION_SECRET", os.Getenv("ZWITCH_SECRET")),
		ZwitchAccountID:             os.Getenv("ZWITCH_ACCOUNT_ID"),
		ZwitchVerificationAccountID: envOrDefault("ZWITCH_VERIFICATION_ACCOUNT_ID", os.Getenv("ZWITCH_ACCOUNT_ID")),
		ZwitchAPIBaseURL:            envOrDefault("ZWITCH_API_BASE_URL", "https://api.zwitch.io/v1"),
		ZwitchProxyURL:    os.Getenv("ZWITCH_PROXY_URL"),
		ZwitchWebhookSecret: os.Getenv("ZWITCH_WEBHOOK_SECRET"),
		WithdrawalFee:     envFloatOrDefault("WITHDRAWAL_FEE", 7),
		BankVerificationBypass: os.Getenv("BANK_VERIFICATION_BYPASS") == "true",
		ReviewOTPNumbers:       parseReviewNumbers(os.Getenv("APP_REVIEW_OTP_NUMBERS")),
		ReviewOTPCode:          envOrDefault("APP_REVIEW_OTP_CODE", "123456"),

		GoogleRoutesAPIURL:    envOrDefault("GOOGLE_ROUTES_API_URL", "https://routes.googleapis.com/directions/v2:computeRoutes"),
		GooglePlacesAPIURL:    envOrDefault("GOOGLE_PLACES_API_URL", "https://places.googleapis.com/v1/places:searchNearby"),
		GoogleTranslateAPIURL: envOrDefault("GOOGLE_TRANSLATE_API_URL", "https://translate.googleapis.com/translate_a/single"),

		FirebaseCredentialsPath: os.Getenv("FIREBASE_CREDENTIALS_PATH"),
		GCSBucketName:           envOrDefault("GCS_BUCKET_NAME", "ambigo-driver-docs"),
		Port:                    port,
		AllowStaleRefreshChain:  os.Getenv("ALLOW_STALE_REFRESH_CHAIN") == "true",
		OriginSecret:            os.Getenv("ORIGIN_SECRET"),
		EnforceOriginSecret:     os.Getenv("ENFORCE_ORIGIN_SECRET") == "true",

		ResendAPIKey:      os.Getenv("RESEND_API_KEY"),
		ResendFromEmail:   envOrDefault("RESEND_FROM_EMAIL", "onboarding@resend.dev"),
		ResendFromName:    envOrDefault("RESEND_FROM_NAME", "Ambigo"),
		ResendToTest:      envOrDefault("RESEND_TO_TEST", "delivered@resend.dev"),
		ResendUseVerified: os.Getenv("RESEND_USE_VERIFIED") == "true",

		AxiomAPIToken:  os.Getenv("AXIOM_API_TOKEN"),
		AxiomDataset:   envOrDefault("AXIOM_DATASET", "ambigo-events"),
		AxiomAPIBaseURL: envOrDefault("AXIOM_API_BASE_URL", "https://api.axiom.co"),

		DispatchMaxCandidates:   envIntOrDefault("DISPATCH_MAX_CANDIDATES", 10),
		DispatchRadiusKm:        envFloatOrDefault("DISPATCH_RADIUS_KM", 10.0),
		DispatchOfferTimeoutSec: envIntOrDefault("DISPATCH_OFFER_TIMEOUT_SEC", 120),
		DriverPresenceTTLSec:    envIntOrDefault("DRIVER_PRESENCE_TTL_SEC", 40),
		DispatchHospitalFirst:   os.Getenv("DISPATCH_HOSPITAL_FIRST") == "true",

		LiveKitURL:                 os.Getenv("LIVEKIT_URL"),
		LiveKitAPIKey:              os.Getenv("LIVEKIT_API_KEY"),
		LiveKitAPISecret:           os.Getenv("LIVEKIT_API_SECRET"),
		APNsVoIPKeyID:              os.Getenv("APNS_VOIP_KEY_ID"),
		APNsTeamID:                 envOrDefault("APNS_TEAM_ID", "R3K2MH8LUQ"),
		APNsVoIPKeyPath:            os.Getenv("APNS_VOIP_KEY_PATH"),
		CallRingTimeoutSec:   envIntOrDefault("CALL_RING_TIMEOUT_SEC", 30),
		CallPostRideGraceSec: envIntOrDefault("CALL_POST_RIDE_GRACE_SEC", 900),
	}

	if cfg.JWTSecret == "" {
		logger.Log.Fatal().Msg("JWT_SECRET is required")
	}
	if cfg.APIKey == "" {
		logger.Log.Fatal().Msg("API_KEY is required")
	}

	return cfg
}

func parseReviewNumbers(csv string) map[string]bool {
	numbers := make(map[string]bool)
	for _, n := range strings.Split(csv, ",") {
		if n = strings.TrimSpace(n); n != "" {
			numbers[n] = true
		}
	}
	return numbers
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envIntOrDefault(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func envFloatOrDefault(key string, fallback float64) float64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 0 {
			return n
		}
	}
	return fallback
}

func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}
