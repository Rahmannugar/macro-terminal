package config

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestLoadBackgroundJobTimeouts(t *testing.T) {
	setRequiredEnvironment(t)
	t.Setenv("MACRO_TERMINAL_WORKER_ENRICHMENT_TIMEOUT", "90s")
	t.Setenv("MACRO_TERMINAL_WORKER_HYDRATION_TIMEOUT", "75s")
	t.Setenv("MACRO_TERMINAL_WORKER_CLUSTERING_TIMEOUT", "80s")
	t.Setenv("MACRO_TERMINAL_WORKER_NOTIFICATION_FANOUT_TIMEOUT", "70s")
	t.Setenv("MACRO_TERMINAL_WORKER_INGESTION_TIMEOUT", "95s")
	t.Setenv("MACRO_TERMINAL_WORKER_BACKFILL_TIMEOUT", "110s")
	t.Setenv("MACRO_TERMINAL_WORKER_RETENTION_TIMEOUT", "105s")
	cfg, err := Load()
	if err != nil || cfg.Worker.EnrichmentTimeout != 90*time.Second {
		t.Fatalf("enrichment timeout = %v, error = %v", cfg.Worker.EnrichmentTimeout, err)
	}
	if cfg.Worker.HydrationTimeout != 75*time.Second {
		t.Fatalf("hydration timeout = %v", cfg.Worker.HydrationTimeout)
	}
	if cfg.Worker.ClusteringTimeout != 80*time.Second {
		t.Fatalf("clustering timeout = %v", cfg.Worker.ClusteringTimeout)
	}
	if cfg.Worker.NotificationFanOutTimeout != 70*time.Second {
		t.Fatalf("fan-out timeout = %v", cfg.Worker.NotificationFanOutTimeout)
	}
	if cfg.Worker.IngestionTimeout != 95*time.Second {
		t.Fatalf("ingestion timeout = %v", cfg.Worker.IngestionTimeout)
	}
	if cfg.Worker.BackfillTimeout != 110*time.Second {
		t.Fatalf("backfill timeout = %v", cfg.Worker.BackfillTimeout)
	}
	if cfg.Worker.RetentionTimeout != 105*time.Second {
		t.Fatalf("retention timeout = %v", cfg.Worker.RetentionTimeout)
	}
	t.Setenv("MACRO_TERMINAL_WORKER_RETENTION_TIMEOUT", "0s")
	if _, err := Load(); err == nil {
		t.Fatal("accepted an invalid retention timeout")
	}
	t.Setenv("MACRO_TERMINAL_WORKER_RETENTION_TIMEOUT", "105s")
	t.Setenv("MACRO_TERMINAL_WORKER_BACKFILL_TIMEOUT", "0s")
	if _, err := Load(); err == nil {
		t.Fatal("accepted an invalid backfill timeout")
	}
	t.Setenv("MACRO_TERMINAL_WORKER_BACKFILL_TIMEOUT", "110s")
	t.Setenv("MACRO_TERMINAL_WORKER_INGESTION_TIMEOUT", "0s")
	if _, err := Load(); err == nil {
		t.Fatal("accepted an invalid ingestion timeout")
	}
	t.Setenv("MACRO_TERMINAL_WORKER_INGESTION_TIMEOUT", "95s")
	t.Setenv("MACRO_TERMINAL_WORKER_ENRICHMENT_TIMEOUT", "0s")
	if _, err := Load(); err == nil {
		t.Fatal("accepted an invalid enrichment timeout")
	}
	t.Setenv("MACRO_TERMINAL_WORKER_ENRICHMENT_TIMEOUT", "90s")
	t.Setenv("MACRO_TERMINAL_WORKER_HYDRATION_TIMEOUT", "0s")
	if _, err := Load(); err == nil {
		t.Fatal("accepted an invalid hydration timeout")
	}
}

func TestLoadAppliesAIDefaultsAndOverrides(t *testing.T) {
	setRequiredEnvironment(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with defaults: %v", err)
	}
	if cfg.AI.Model != "gemini-3.1-flash-lite" {
		t.Errorf("model = %q, want the shipped default", cfg.AI.Model)
	}
	if cfg.AI.ExplanationModel != "gemini-3.5-flash-lite" {
		t.Errorf("explanation model = %q, want the shipped default", cfg.AI.ExplanationModel)
	}

	t.Setenv("MACRO_TERMINAL_AI_API_KEY", " key ")
	t.Setenv("MACRO_TERMINAL_AI_BACKUP_API_KEY", " backup-key ")
	t.Setenv("MACRO_TERMINAL_AI_MODEL", "other-model")
	t.Setenv("MACRO_TERMINAL_AI_EXPLANATION_MODEL", "other-explain-model")
	t.Setenv("MACRO_TERMINAL_AHNLICH_AI_ADDR", "ahnlich-ai:1370")
	t.Setenv("MACRO_TERMINAL_AHNLICH_DB_ADDR", " ahnlich-db:1369 ")

	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load with overrides: %v", err)
	}
	if cfg.AI.APIKey != "key" {
		t.Errorf("api key = %q, want the trimmed override", cfg.AI.APIKey)
	}
	if cfg.AI.BackupAPIKey != "backup-key" {
		t.Errorf("backup key was not loaded and trimmed")
	}
	if cfg.AI.Model != "other-model" {
		t.Errorf("model = %q, want the override", cfg.AI.Model)
	}
	if cfg.AI.ExplanationModel != "other-explain-model" {
		t.Errorf("explanation model = %q, want the override", cfg.AI.ExplanationModel)
	}
	if cfg.Ahnlich.AIAddr != "ahnlich-ai:1370" {
		t.Errorf("ahnlich AI address = %q, want the override", cfg.Ahnlich.AIAddr)
	}
	if cfg.Ahnlich.DBAddr != "ahnlich-db:1369" {
		t.Errorf("ahnlich db addr = %q, want the trimmed override", cfg.Ahnlich.DBAddr)
	}
}

func setRequiredEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("MACRO_TERMINAL_ENVIRONMENT", "development")
	t.Setenv("MACRO_TERMINAL_HTTP_PORT", "8081")
	t.Setenv("MACRO_TERMINAL_DATABASE_HOST", "localhost")
	t.Setenv("MACRO_TERMINAL_DATABASE_PORT", "5433")
	t.Setenv("MACRO_TERMINAL_DATABASE_NAME", "macro_terminal")
	t.Setenv("MACRO_TERMINAL_DATABASE_USER", "macro_terminal")
	t.Setenv("MACRO_TERMINAL_DATABASE_PASSWORD", "test-password")
	t.Setenv("MACRO_TERMINAL_DATABASE_SSL_MODE", "disable")
	t.Setenv("MACRO_TERMINAL_REDIS_URL", "redis://localhost:6380/0")
	t.Setenv("MACRO_TERMINAL_AUTH_BASE_URL", "http://localhost:8081")
	t.Setenv("MACRO_TERMINAL_AUTH_CLIENT_BASE_URL", "http://localhost:5173")
	t.Setenv("MACRO_TERMINAL_AUTH_OTP_HMAC_SECRET", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("MACRO_TERMINAL_RESEND_API_KEY", "re_test_key")
	t.Setenv("MACRO_TERMINAL_RESEND_NOREPLY_FROM", "Macro Terminal <noreply@example.com>")
}

func TestLoadAppliesRetentionDefaultsAndOverrides(t *testing.T) {
	setRequiredEnvironment(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with defaults: %v", err)
	}
	if cfg.Retention.ArticleDays != 183 {
		t.Errorf("article retention = %d, want the shipped default", cfg.Retention.ArticleDays)
	}

	t.Setenv("MACRO_TERMINAL_RETENTION_ARTICLE_DAYS", "90")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load with retention override: %v", err)
	}
	if cfg.Retention.ArticleDays != 90 {
		t.Errorf("article retention = %d, want the override", cfg.Retention.ArticleDays)
	}
}

func TestValidateRequiresRetentionWindow(t *testing.T) {
	setRequiredEnvironment(t)
	base, err := Load()
	if err != nil {
		t.Fatalf("Load with required environment: %v", err)
	}

	tooShort := base
	tooShort.Retention.ArticleDays = 7
	if err := tooShort.Validate(); err == nil ||
		!strings.Contains(err.Error(), "MACRO_TERMINAL_RETENTION_ARTICLE_DAYS") {
		t.Errorf("short retention error = %v, want the setting named", err)
	}

	if err := base.Validate(); err != nil {
		t.Errorf("Validate with required configuration: %v", err)
	}
}

func TestValidateRequiresOTPAndResendConfiguration(t *testing.T) {
	setRequiredEnvironment(t)
	base, err := Load()
	if err != nil {
		t.Fatalf("Load with required environment: %v", err)
	}

	shortSecret := base
	shortSecret.Auth.OTPHMACSecret = make([]byte, 31)
	if err := shortSecret.Validate(); err == nil ||
		!strings.Contains(err.Error(), "MACRO_TERMINAL_AUTH_OTP_HMAC_SECRET") {
		t.Errorf("short OTP secret error = %v, want the secret named", err)
	}

	missingKey := base
	missingKey.Resend.APIKey = ""
	if err := missingKey.Validate(); err == nil ||
		!strings.Contains(err.Error(), "MACRO_TERMINAL_RESEND_API_KEY") {
		t.Errorf("missing Resend key error = %v, want the key named", err)
	}

	badSender := base
	badSender.Resend.NoReplyFrom = "not-an-address"
	if err := badSender.Validate(); err == nil ||
		!strings.Contains(err.Error(), "MACRO_TERMINAL_RESEND_NOREPLY_FROM") {
		t.Errorf("invalid sender error = %v, want the sender named", err)
	}

	if err := base.Validate(); err != nil {
		t.Errorf("Validate with required configuration: %v", err)
	}
}

func TestWorkerParallelLimits(t *testing.T) {
	setRequiredEnvironment(t)
	t.Setenv("MACRO_TERMINAL_WORKER_INDEXING_PARALLEL", "2")
	t.Setenv("MACRO_TERMINAL_WORKER_ENRICHMENT_PARALLEL", "3")
	t.Setenv("MACRO_TERMINAL_WORKER_QUEUE_HIGH_WATER", "120")
	cfg, err := Load()
	if err != nil || cfg.Worker.IndexingParallel != 2 || cfg.Worker.EnrichmentParallel != 3 || cfg.Worker.QueueHighWater != 120 {
		t.Fatalf("limits %+v, error %v", cfg.Worker, err)
	}
	for _, n := range []string{"0", "-1", "5", "33"} {
		t.Setenv("MACRO_TERMINAL_WORKER_INDEXING_PARALLEL", n)
		if _, err := Load(); err == nil {
			t.Fatalf("accepted parallelism %s", n)
		}
	}
}
