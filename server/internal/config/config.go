package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/knadh/koanf/parsers/dotenv"
	koanfenv "github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

const (
	environmentPrefix         = "MACRO_TERMINAL_"
	defaultHTTPPort           = 8080
	defaultPostgresPort       = 5432
	defaultAIModel            = "gemini-3.1-flash-lite"
	defaultExplanationModel   = "gemini-3.5-flash-lite"
	defaultBackfillDailyDays  = 1825
	defaultBackfillMinuteDays = 30
	// Retention keeps six months of articles by default; older articles and
	// their dependents are flushed so the vector store stays memory-bound.
	defaultRetentionArticleDays = 183
	minimumRetentionArticleDays = 30
)

type Environment string

const (
	EnvironmentDevelopment Environment = "development"
	EnvironmentProduction  Environment = "production"
)

type Worker struct {
	IndexingParallel, EnrichmentParallel                                      int
	FanOutParallel, WebhookParallel, EmailParallel                            int
	BackfillParallel, SourceParallel, QueueHighWater                          int
	Enqueue, Claim                                                            int32
	Hydration, Clustering, Enrichment, Indexing                               int
	EnrichmentTimeout, HydrationTimeout, IndexingTimeout, ClusteringTimeout   time.Duration
	NotificationFanOutTimeout                                                 time.Duration
	WebhookDeliveryTimeout                                                    time.Duration
	EmailDeliveryTimeout, IngestionTimeout, BackfillTimeout, RetentionTimeout time.Duration
}

func DefaultWorker() Worker {
	return Worker{
		IndexingParallel:          4,
		EnrichmentParallel:        2,
		FanOutParallel:            4,
		WebhookParallel:           4,
		EmailParallel:             2,
		BackfillParallel:          2,
		SourceParallel:            8,
		QueueHighWater:            1000,
		Enqueue:                   100,
		Claim:                     200,
		Hydration:                 50,
		Clustering:                50,
		Enrichment:                10,
		Indexing:                  10,
		EnrichmentTimeout:         2 * time.Minute,
		HydrationTimeout:          2 * time.Minute,
		IndexingTimeout:           2 * time.Minute,
		ClusteringTimeout:         2 * time.Minute,
		WebhookDeliveryTimeout:    45 * time.Second,
		EmailDeliveryTimeout:      45 * time.Second,
		IngestionTimeout:          2 * time.Minute,
		BackfillTimeout:           2 * time.Minute,
		RetentionTimeout:          2 * time.Minute,
		NotificationFanOutTimeout: 2 * time.Minute,
	}
}

type Config struct {
	Worker      Worker
	Environment Environment
	HTTP        HTTP
	Database    Database
	Redis       Redis
	Auth        Auth
	AI          AI
	Ahnlich     Ahnlich
	Resend      Resend
	Backfill    Backfill
	Retention   Retention
}

type HTTP struct {
	Port int
}

type Database struct {
	Host     string
	Port     int
	Name     string
	User     string
	Password string
	SSLMode  string

	APIPoolMax    int32
	WorkerPoolMax int32
}

type Redis struct {
	URL string
}

type Auth struct {
	BaseURL        string
	ClientBaseURL  string
	TrustedOrigins []string
	TrustedProxies []string
	OTPHMACSecret  []byte
}

type Resend struct {
	APIKey      string
	NoReplyFrom string
}

type AI struct {
	APIKey           string
	BackupAPIKey     string
	Model            string
	ExplanationModel string
}

type Ahnlich struct {
	AIAddr string
	DBAddr string
}

type Backfill struct {
	DailyDays  int
	MinuteDays int
}

// Retention bounds how long articles live before the flush pass removes them.
type Retention struct {
	ArticleDays int
}

func Load() (Config, error) {
	k, err := loadEnvironment()
	if err != nil {
		return Config{}, err
	}

	limits := DefaultWorker()
	for key, timeout := range map[string]*time.Duration{
		"worker.enrichment_timeout":          &limits.EnrichmentTimeout,
		"worker.hydration_timeout":           &limits.HydrationTimeout,
		"worker.indexing_timeout":            &limits.IndexingTimeout,
		"worker.clustering_timeout":          &limits.ClusteringTimeout,
		"worker.notification_fanout_timeout": &limits.NotificationFanOutTimeout,
		"worker.webhook_delivery_timeout":    &limits.WebhookDeliveryTimeout,
		"worker.email_delivery_timeout":      &limits.EmailDeliveryTimeout,
		"worker.ingestion_timeout":           &limits.IngestionTimeout,
		"worker.backfill_timeout":            &limits.BackfillTimeout,
		"worker.retention_timeout":           &limits.RetentionTimeout,
	} {
		if raw := strings.TrimSpace(k.String(key)); raw != "" {
			value, err := time.ParseDuration(raw)
			if err != nil || value <= 0 {
				return Config{}, fmt.Errorf("%s must be a positive duration", key)
			}
			*timeout = value
		}
	}
	for _, setting := range []struct {
		key string
		set func(int)
	}{
		{"enqueue_batch", func(n int) { limits.Enqueue = int32(n) }},
		{"claim_batch", func(n int) { limits.Claim = int32(n) }},
		{"hydration_concurrency", func(n int) { limits.Hydration = n }},
		{"clustering_concurrency", func(n int) { limits.Clustering = n }},
		{"enrichment_batch", func(n int) { limits.Enrichment = n }},
		{"indexing_parallel", func(n int) { limits.IndexingParallel = n }},
		{"enrichment_parallel", func(n int) { limits.EnrichmentParallel = n }},
		{"fan_out_parallel", func(n int) { limits.FanOutParallel = n }},
		{"webhook_parallel", func(n int) { limits.WebhookParallel = n }},
		{"email_parallel", func(n int) { limits.EmailParallel = n }},
		{"backfill_parallel", func(n int) { limits.BackfillParallel = n }},
		{"source_parallel", func(n int) { limits.SourceParallel = n }},
		{"queue_high_water", func(n int) { limits.QueueHighWater = n }},
		{"indexing_batch", func(n int) { limits.Indexing = n }},
	} {
		if raw := strings.TrimSpace(k.String("worker." + setting.key)); raw != "" {
			n, err := strconv.ParseInt(raw, 10, 32)
			if err != nil || n < 1 {
				return Config{}, fmt.Errorf("worker.%s must be a positive integer", setting.key)
			}
			if setting.key == "indexing_parallel" && n > 4 {
				return Config{}, fmt.Errorf("worker.indexing_parallel cannot exceed 4")
			}
			if strings.HasSuffix(setting.key, "_parallel") && n > 32 {
				return Config{}, fmt.Errorf("worker.%s cannot exceed 32", setting.key)
			}
			setting.set(int(n))
		}
	}
	cfg := Config{
		Worker:      limits,
		Environment: EnvironmentDevelopment,
		HTTP: HTTP{
			Port: defaultHTTPPort,
		},
		Database: Database{
			Port:    defaultPostgresPort,
			SSLMode: "disable",
		},
	}
	if k.Exists("environment") {
		cfg.Environment = Environment(k.String("environment"))
	}
	if k.Exists("http.port") {
		port, err := strconv.Atoi(k.String("http.port"))
		if err != nil {
			return Config{}, fmt.Errorf("MACRO_TERMINAL_HTTP_PORT must be an integer: %w", err)
		}
		cfg.HTTP.Port = port
	}
	cfg.Database.Host = strings.TrimSpace(k.String("database.host"))
	if k.Exists("database.port") {
		port, err := strconv.Atoi(k.String("database.port"))
		if err != nil {
			return Config{}, fmt.Errorf("MACRO_TERMINAL_DATABASE_PORT must be an integer: %w", err)
		}
		cfg.Database.Port = port
	}
	cfg.Database.Name = strings.TrimSpace(k.String("database.name"))
	cfg.Database.User = strings.TrimSpace(k.String("database.user"))
	cfg.Database.Password = k.String("database.password")
	if k.Exists("database.ssl_mode") {
		cfg.Database.SSLMode = strings.TrimSpace(k.String("database.ssl_mode"))
	}
	if pool := strings.TrimSpace(k.String("database.api_pool_max")); pool != "" {
		value, err := strconv.Atoi(pool)
		if err != nil {
			return Config{}, fmt.Errorf("MACRO_TERMINAL_DATABASE_API_POOL_MAX must be an integer: %w", err)
		}
		cfg.Database.APIPoolMax = int32(value)
	}
	if pool := strings.TrimSpace(k.String("database.worker_pool_max")); pool != "" {
		value, err := strconv.Atoi(pool)
		if err != nil {
			return Config{}, fmt.Errorf("MACRO_TERMINAL_DATABASE_WORKER_POOL_MAX must be an integer: %w", err)
		}
		cfg.Database.WorkerPoolMax = int32(value)
	}
	cfg.Redis.URL = k.String("redis.url")
	cfg.Ahnlich.AIAddr = strings.TrimSpace(k.String("ahnlich.ai_addr"))
	cfg.Ahnlich.DBAddr = strings.TrimSpace(k.String("ahnlich.db_addr"))
	cfg.Auth.BaseURL = k.String("auth.base_url")
	cfg.Auth.ClientBaseURL = k.String("auth.client_base_url")
	cfg.Auth.TrustedOrigins = commaSeparated(k.String("auth.trusted_origins"))
	cfg.Auth.TrustedProxies = commaSeparated(k.String("auth.trusted_proxies"))
	if encodedSecret := strings.TrimSpace(k.String("auth.otp_hmac_secret")); encodedSecret != "" {
		decodedSecret, err := base64.StdEncoding.DecodeString(encodedSecret)
		if err != nil {
			return Config{}, fmt.Errorf("MACRO_TERMINAL_AUTH_OTP_HMAC_SECRET must be base64 encoded: %w", err)
		}
		cfg.Auth.OTPHMACSecret = decodedSecret
	}
	cfg.Resend.APIKey = strings.TrimSpace(k.String("resend.api_key"))
	cfg.Resend.NoReplyFrom = strings.TrimSpace(k.String("resend.noreply_from"))
	cfg.AI.APIKey = strings.TrimSpace(k.String("ai.api_key"))
	cfg.AI.BackupAPIKey = strings.TrimSpace(k.String("ai.backup_api_key"))
	cfg.AI.Model = defaultAIModel
	if model := strings.TrimSpace(k.String("ai.model")); model != "" {
		cfg.AI.Model = model
	}
	cfg.AI.ExplanationModel = defaultExplanationModel
	if model := strings.TrimSpace(k.String("ai.explanation_model")); model != "" {
		cfg.AI.ExplanationModel = model
	}

	cfg.Backfill.DailyDays = defaultBackfillDailyDays
	if days := strings.TrimSpace(k.String("backfill.daily_days")); days != "" {
		value, err := strconv.Atoi(days)
		if err != nil {
			return Config{}, fmt.Errorf("MACRO_TERMINAL_BACKFILL_DAILY_DAYS must be an integer: %w", err)
		}
		cfg.Backfill.DailyDays = value
	}
	cfg.Backfill.MinuteDays = defaultBackfillMinuteDays
	if days := strings.TrimSpace(k.String("backfill.minute_days")); days != "" {
		value, err := strconv.Atoi(days)
		if err != nil {
			return Config{}, fmt.Errorf("MACRO_TERMINAL_BACKFILL_MINUTE_DAYS must be an integer: %w", err)
		}
		cfg.Backfill.MinuteDays = value
	}
	cfg.Retention.ArticleDays = defaultRetentionArticleDays
	if days := strings.TrimSpace(k.String("retention.article_days")); days != "" {
		value, err := strconv.Atoi(days)
		if err != nil {
			return Config{}, fmt.Errorf("MACRO_TERMINAL_RETENTION_ARTICLE_DAYS must be an integer: %w", err)
		}
		cfg.Retention.ArticleDays = value
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func loadEnvironment() (*koanf.Koanf, error) {
	k := koanf.New(".")
	transform := func(key, value string) (string, any) {
		key = strings.ToLower(strings.TrimPrefix(key, environmentPrefix))
		group, setting, grouped := strings.Cut(key, "_")
		if grouped {
			key = group + "." + setting
		}
		return key, value
	}
	if err := k.Load(file.Provider(".env"), dotenv.ParserEnvWithValue(environmentPrefix, ".", transform)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("load .env: %w", err)
	}
	if err := k.Load(koanfenv.Provider(".", koanfenv.Opt{Prefix: environmentPrefix, TransformFunc: transform}), nil); err != nil {
		return nil, fmt.Errorf("load environment: %w", err)
	}
	return k, nil
}

func (cfg Config) Validate() error {
	switch cfg.Environment {
	case EnvironmentDevelopment, EnvironmentProduction:
	default:
		return fmt.Errorf("MACRO_TERMINAL_ENVIRONMENT must be development or production")
	}

	if cfg.HTTP.Port < 1 || cfg.HTTP.Port > 65535 {
		return fmt.Errorf("MACRO_TERMINAL_HTTP_PORT must be between 1 and 65535")
	}
	if cfg.Database.Host == "" {
		return fmt.Errorf("MACRO_TERMINAL_DATABASE_HOST is required")
	}
	if cfg.Database.Port < 1 || cfg.Database.Port > 65535 {
		return fmt.Errorf("MACRO_TERMINAL_DATABASE_PORT must be between 1 and 65535")
	}
	if cfg.Database.Name == "" {
		return fmt.Errorf("MACRO_TERMINAL_DATABASE_NAME is required")
	}
	if cfg.Database.User == "" {
		return fmt.Errorf("MACRO_TERMINAL_DATABASE_USER is required")
	}
	if cfg.Database.Password == "" {
		return fmt.Errorf("MACRO_TERMINAL_DATABASE_PASSWORD is required")
	}
	switch cfg.Database.SSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return fmt.Errorf("MACRO_TERMINAL_DATABASE_SSL_MODE must be a supported PostgreSQL SSL mode")
	}
	if cfg.Database.APIPoolMax != 0 && (cfg.Database.APIPoolMax < 1 || cfg.Database.APIPoolMax > 100) {
		return fmt.Errorf("MACRO_TERMINAL_DATABASE_API_POOL_MAX must be between 1 and 100")
	}
	if cfg.Database.WorkerPoolMax != 0 && (cfg.Database.WorkerPoolMax < 1 || cfg.Database.WorkerPoolMax > 100) {
		return fmt.Errorf("MACRO_TERMINAL_DATABASE_WORKER_POOL_MAX must be between 1 and 100")
	}
	if strings.TrimSpace(cfg.Redis.URL) == "" {
		return fmt.Errorf("MACRO_TERMINAL_REDIS_URL is required")
	}
	if _, err := url.ParseRequestURI(cfg.Redis.URL); err != nil {
		return fmt.Errorf("MACRO_TERMINAL_REDIS_URL must be a valid URL: %w", err)
	}
	if err := validateOrigin("MACRO_TERMINAL_AUTH_BASE_URL", cfg.Auth.BaseURL, cfg.Environment); err != nil {
		return err
	}
	if err := validateOrigin("MACRO_TERMINAL_AUTH_CLIENT_BASE_URL", cfg.Auth.ClientBaseURL, cfg.Environment); err != nil {
		return err
	}
	if len(cfg.Auth.OTPHMACSecret) < 32 {
		return fmt.Errorf("MACRO_TERMINAL_AUTH_OTP_HMAC_SECRET must decode to at least 32 bytes")
	}
	if cfg.Resend.APIKey == "" {
		return fmt.Errorf("MACRO_TERMINAL_RESEND_API_KEY is required")
	}
	if _, err := mail.ParseAddress(cfg.Resend.NoReplyFrom); err != nil {
		return fmt.Errorf("MACRO_TERMINAL_RESEND_NOREPLY_FROM must be a valid email sender: %w", err)
	}
	if cfg.Backfill.DailyDays < 1 || cfg.Backfill.DailyDays > 3650 {
		return fmt.Errorf("MACRO_TERMINAL_BACKFILL_DAILY_DAYS must be between 1 and 3650")
	}
	if cfg.Backfill.MinuteDays < 1 || cfg.Backfill.MinuteDays > 365 {
		return fmt.Errorf("MACRO_TERMINAL_BACKFILL_MINUTE_DAYS must be between 1 and 365")
	}
	if cfg.Retention.ArticleDays < minimumRetentionArticleDays || cfg.Retention.ArticleDays > 3650 {
		return fmt.Errorf("MACRO_TERMINAL_RETENTION_ARTICLE_DAYS must be between %d and 3650", minimumRetentionArticleDays)
	}
	return nil
}

func validateOrigin(name, value string, environment Environment) error {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%s must be an HTTP or HTTPS origin without a path", name)
	}
	if environment == EnvironmentProduction && parsed.Scheme != "https" {
		return fmt.Errorf("%s must use HTTPS in production", name)
	}
	return nil
}

func (cfg HTTP) Address() string {
	return ":" + strconv.Itoa(cfg.Port)
}

func (cfg Database) ConnectionString() string {
	connection := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(cfg.User, cfg.Password),
		Host:   net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Path:   cfg.Name,
	}
	query := connection.Query()
	query.Set("sslmode", cfg.SSLMode)
	connection.RawQuery = query.Encode()
	return connection.String()
}

// APIPoolOr returns MACRO_TERMINAL_DATABASE_API_POOL_MAX when set, else fallback.
func (cfg Database) APIPoolOr(fallback int32) int32 {
	if cfg.APIPoolMax > 0 {
		return cfg.APIPoolMax
	}
	return fallback
}

// WorkerPoolOr returns MACRO_TERMINAL_DATABASE_WORKER_POOL_MAX when set, else fallback.
func (cfg Database) WorkerPoolOr(fallback int32) int32 {
	if cfg.WorkerPoolMax > 0 {
		return cfg.WorkerPoolMax
	}
	return fallback
}

func commaSeparated(value string) []string {
	parts := strings.Split(value, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			values = append(values, trimmed)
		}
	}
	return values
}
