package config

import (
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	HTTP struct {
		Addr        string        `yaml:"addr"`
		ReadTimeout time.Duration `yaml:"read_timeout"`
	} `yaml:"http"`
	Memory struct {
		BudgetBytes int64 `yaml:"budget_bytes"`
	} `yaml:"memory"`
	Dev struct {
		Mode bool `yaml:"mode"`
	} `yaml:"dev"`
	Cloud struct {
		Mode             bool   `yaml:"mode"`
		PublicBaseURL    string `yaml:"public_base_url"`
		DashboardBaseURL string `yaml:"dashboard_base_url"`
	} `yaml:"cloud"`
	Auth struct {
		Issuer   string `yaml:"issuer"`
		Audience string `yaml:"audience"`
		JWKSURL  string `yaml:"jwks_url"`
	} `yaml:"auth"`
	Billing struct {
		Provider            string `yaml:"provider"`
		StripeSecretKey     string `yaml:"stripe_secret_key"`
		StripeWebhookSecret string `yaml:"stripe_webhook_secret"`
	} `yaml:"billing"`
	Metering struct {
		ToolCostPath     string `yaml:"tool_cost_path"`
		PastDueGraceDays int    `yaml:"past_due_grace_days"`
	} `yaml:"metering"`
	JMAP struct {
		URL          string        `yaml:"url"`
		SessionURL   string        `yaml:"session_url"`
		AccountID    string        `yaml:"account_id"`
		Username     string        `yaml:"username"`
		Password     string        `yaml:"password"`
		PushSecret   string        `yaml:"push_secret"`
		PollInterval time.Duration `yaml:"poll_interval"`
	} `yaml:"jmap"`
	SMTP struct {
		Host            string `yaml:"host"`
		Port            int    `yaml:"port"`
		Username        string `yaml:"username"`
		Password        string `yaml:"password"`
		From            string `yaml:"from"`
		RequireStartTLS bool   `yaml:"require_starttls"`
		HeloDomain      string `yaml:"helo_domain"`
	} `yaml:"smtp"`
	Resend struct {
		APIKey  string `yaml:"api_key"`
		BaseURL string `yaml:"base_url"`
	} `yaml:"resend"`
	Database struct {
		DSN string `yaml:"dsn"`
	} `yaml:"database"`
	Qdrant struct {
		URL        string `yaml:"url"`
		Collection string `yaml:"collection"`
		EmbedDim   int    `yaml:"embed_dim"`
	} `yaml:"qdrant"`
	Redis struct {
		URL string `yaml:"url"`
	} `yaml:"redis"`
	ObjectStore struct {
		URL       string `yaml:"url"`
		Bucket    string `yaml:"bucket"`
		AccessKey string `yaml:"access_key"`
		SecretKey string `yaml:"secret_key"`
	} `yaml:"object_store"`
	Embedding struct {
		Provider string `yaml:"provider"`
		Model    string `yaml:"model"`
		Dim      int    `yaml:"dim"`
	} `yaml:"embedding"`
	LLM struct {
		Provider   string `yaml:"provider"`
		Model      string `yaml:"model"`
		OpenAIKey  string `yaml:"openai_key"`
		OllamaURL  string `yaml:"ollama_url"`
		PromptPath string `yaml:"prompt_path"`
	} `yaml:"llm"`
	Policy struct {
		DefaultPath string `yaml:"default_path"`
	} `yaml:"policy"`
	MCP struct {
		ProtocolVersion string   `yaml:"protocol_version"`
		AllowOrigins    []string `yaml:"allow_origins"`
	} `yaml:"mcp"`
	Onboarding struct {
		ControlPlaneURL  string        `yaml:"control_plane_url"`
		DelegationKeyID  string        `yaml:"delegation_key_id"`
		DelegationSecret string        `yaml:"delegation_secret"`
		Timeout          time.Duration `yaml:"timeout"`
	} `yaml:"onboarding"`
	// Hybrid pairs a self-hosted runtime to a Cloud mailbox. It holds no
	// secret: the only credential is the RSA private key inside StatePath,
	// which the runtime generates and never transmits. An unset StatePath
	// leaves hybrid transport off entirely.
	Hybrid struct {
		StatePath    string        `yaml:"state_path"`
		PollInterval time.Duration `yaml:"poll_interval"`
		Timeout      time.Duration `yaml:"timeout"`
	} `yaml:"hybrid"`
	Security struct {
		APIKey                  string           `yaml:"api_key"`
		LocalAPIKeys            []LocalAPIKey    `yaml:"local_api_keys"`
		AllowUnauthenticated    bool             `yaml:"allow_unauthenticated"`
		TokenSigningKey         string           `yaml:"token_signing_key"`
		AllowOutbound           bool             `yaml:"allow_outbound"`
		AllowSendWithWarnings   bool             `yaml:"allow_send_with_warnings"`
		OutboundDomainAllowlist []string         `yaml:"outbound_domain_allowlist"`
		ApprovalMode            string           `yaml:"approval_mode"`
		ApprovalTTL             time.Duration    `yaml:"approval_ttl"`
		OwnerActorID            string           `yaml:"owner_actor_id"`
		ApproverAPIKeyFile      string           `yaml:"approver_api_key_file"`
		ApproverAPIKey          string           `yaml:"approver_api_key"`
		Approvers               []ApproverConfig `yaml:"approvers"`
		OperatorSocketPath      string           `yaml:"operator_socket_path"`
		StdioActorID            string           `yaml:"stdio_actor_id"`
		SMTPAttemptTimeout      time.Duration    `yaml:"smtp_attempt_timeout"`
		AttemptQuarantineDelay  time.Duration    `yaml:"attempt_quarantine_delay"`
	} `yaml:"security"`
	Log struct {
		Level string `yaml:"level"`
	} `yaml:"log"`
}

func Default() Config {
	var cfg Config
	cfg.HTTP.Addr = "127.0.0.1:8088"
	cfg.HTTP.ReadTimeout = 30 * time.Second
	cfg.Memory.BudgetBytes = 64 << 20
	cfg.Dev.Mode = true
	cfg.Billing.Provider = "stripe"
	cfg.JMAP.PollInterval = 30 * time.Second
	cfg.SMTP.Host = "localhost"
	cfg.SMTP.Port = 2525
	cfg.SMTP.From = "dev@local.nerve.email"
	cfg.SMTP.HeloDomain = "local.nerve.email"
	cfg.Resend.BaseURL = "https://api.resend.com"
	cfg.Qdrant.Collection = "messages_v1536"
	cfg.Qdrant.EmbedDim = 1536
	cfg.Embedding.Provider = "noop"
	cfg.Embedding.Dim = 1536
	cfg.LLM.Provider = "noop"
	cfg.LLM.PromptPath = "configs/prompts/v1"
	cfg.Policy.DefaultPath = "configs/policy/support-default-v1.yaml"
	cfg.Metering.ToolCostPath = "configs/meters/tool_costs.yaml"
	cfg.Metering.PastDueGraceDays = 7
	cfg.MCP.ProtocolVersion = "2025-11-25"
	cfg.Onboarding.Timeout = 4 * time.Second
	cfg.Hybrid.PollInterval = 5 * time.Second
	cfg.Hybrid.Timeout = 10 * time.Second
	cfg.Security.ApprovalTTL = 24 * time.Hour
	cfg.Security.SMTPAttemptTimeout = 60 * time.Second
	cfg.Security.AttemptQuarantineDelay = 120 * time.Second
	cfg.Log.Level = "info"
	return cfg
}

func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			if !os.IsNotExist(err) {
				return cfg, err
			}
		} else {
			if err := yaml.Unmarshal(data, &cfg); err != nil {
				return cfg, err
			}
		}
	}

	legacyOnly := applyPreferredEnvAliases()
	applyEnv(&cfg)
	if v := os.Getenv("NERVE_ALLOW_UNAUTHENTICATED"); v != "" {
		if v != "true" && v != "false" {
			return cfg, fmt.Errorf("NERVE_ALLOW_UNAUTHENTICATED must be true or false")
		}
		cfg.Security.AllowUnauthenticated = v == "true"
	}
	if err := applyApprovalEnv(&cfg); err != nil {
		return cfg, err
	}
	if len(legacyOnly) > 0 {
		log.Printf("config warning: legacy NM_* env vars are deprecated; prefer NERVE_* (using: %s)", strings.Join(legacyOnly, ", "))
	}

	return cfg, nil
}

// ConfigPathFromEnv resolves the config file path with modern-key precedence.
// NERVE_CONFIG takes precedence over NM_CONFIG.
func ConfigPathFromEnv() string {
	if v := strings.TrimSpace(os.Getenv("NERVE_CONFIG")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("NM_CONFIG"))
}

func applyPreferredEnvAliases() []string {
	var legacyOnly []string
	legacyVars := []string{
		"NM_HTTP_ADDR",
		"NM_HTTP_READ_TIMEOUT",
		"NM_MEMORY_BUDGET_BYTES",
		"NM_DEV_MODE",
		"NM_CLOUD_MODE",
		"NM_CLOUD_PUBLIC_BASE_URL",
		"NM_CLOUD_DASHBOARD_BASE_URL",
		"NM_AUTH_ISSUER",
		"NM_AUTH_AUDIENCE",
		"NM_AUTH_JWKS_URL",
		"NM_BILLING_PROVIDER",
		"NM_STRIPE_SECRET_KEY",
		"NM_STRIPE_WEBHOOK_SECRET",
		"NM_METER_TOOL_COST_PATH",
		"NM_METER_PAST_DUE_GRACE_DAYS",
		"NM_JMAP_URL",
		"NM_JMAP_SESSION_URL",
		"NM_JMAP_ACCOUNT_ID",
		"NM_JMAP_USERNAME",
		"NM_JMAP_PASSWORD",
		"NM_JMAP_PUSH_SECRET",
		"NM_JMAP_POLL_INTERVAL",
		"NM_SMTP_HOST",
		"NM_SMTP_PORT",
		"NM_SMTP_USERNAME",
		"NM_SMTP_PASSWORD",
		"NM_SMTP_FROM",
		"NM_SMTP_REQUIRE_STARTTLS",
		"NM_SMTP_HELO_DOMAIN",
		"NM_RESEND_API_KEY",
		"NM_RESEND_BASE_URL",
		"NM_DB_DSN",
		"NM_QDRANT_URL",
		"NM_QDRANT_COLLECTION",
		"NM_EMBED_DIM",
		"NM_REDIS_URL",
		"NM_OBJECT_STORE_URL",
		"NM_OBJECT_STORE_BUCKET",
		"NM_OBJECT_STORE_ACCESS_KEY",
		"NM_OBJECT_STORE_SECRET_KEY",
		"NM_EMBED_PROVIDER",
		"NM_EMBED_MODEL",
		"NM_LLM_PROVIDER",
		"NM_LLM_MODEL",
		"NM_OPENAI_API_KEY",
		"NM_OLLAMA_URL",
		"NM_LLM_PROMPT_PATH",
		"NM_POLICY_PATH",
		"NM_MCP_PROTOCOL_VERSION",
		"NM_MCP_ALLOW_ORIGINS",
		"NM_ONBOARDING_CONTROL_PLANE_URL",
		"NM_ONBOARDING_DELEGATION_KEY_ID",
		"NM_ONBOARDING_DELEGATION_SECRET",
		"NM_ONBOARDING_TIMEOUT",
		"NM_HYBRID_STATE_PATH",
		"NM_HYBRID_POLL_INTERVAL",
		"NM_HYBRID_TIMEOUT",
		"NM_API_KEY",
		"NM_ALLOW_OUTBOUND",
		"NM_ALLOW_SEND_WITH_WARNINGS",
		"NM_OUTBOUND_DOMAIN_ALLOWLIST",
		"NM_LOG_LEVEL",
	}

	for _, legacy := range legacyVars {
		modern := "NERVE_" + strings.TrimPrefix(legacy, "NM_")
		modernVal := strings.TrimSpace(os.Getenv(modern))
		legacyVal := strings.TrimSpace(os.Getenv(legacy))
		if modernVal != "" {
			_ = os.Setenv(legacy, modernVal)
			continue
		}
		if legacyVal != "" {
			legacyOnly = append(legacyOnly, legacy)
		}
	}

	// Keep compatibility for legacy token signing env name.
	if modernVal := strings.TrimSpace(os.Getenv("NERVE_TOKEN_SIGNING_KEY")); modernVal != "" {
		_ = os.Setenv("NERVE_TOKEN_SIGNING_KEY", modernVal)
	} else if legacyVal := strings.TrimSpace(os.Getenv("NM_TOKEN_SIGNING_KEY")); legacyVal != "" {
		_ = os.Setenv("NERVE_TOKEN_SIGNING_KEY", legacyVal)
		legacyOnly = append(legacyOnly, "NM_TOKEN_SIGNING_KEY")
	}

	sort.Strings(legacyOnly)
	return legacyOnly
}

func applyEnv(cfg *Config) {
	if v := os.Getenv("NM_HTTP_ADDR"); v != "" {
		cfg.HTTP.Addr = v
	}
	if v := os.Getenv("NM_HTTP_READ_TIMEOUT"); v != "" {
		if duration, err := time.ParseDuration(v); err == nil && duration > 0 {
			cfg.HTTP.ReadTimeout = duration
		}
	}
	if v := os.Getenv("NM_MEMORY_BUDGET_BYTES"); v != "" {
		if bytes, err := strconv.ParseInt(v, 10, 64); err == nil && bytes > 0 {
			cfg.Memory.BudgetBytes = bytes
		}
	}
	if v := os.Getenv("NM_DEV_MODE"); v != "" {
		cfg.Dev.Mode = parseBool(v, cfg.Dev.Mode)
	}
	if v := os.Getenv("NM_CLOUD_MODE"); v != "" {
		cfg.Cloud.Mode = parseBool(v, cfg.Cloud.Mode)
	}
	if v := os.Getenv("NM_CLOUD_PUBLIC_BASE_URL"); v != "" {
		cfg.Cloud.PublicBaseURL = v
	}
	if v := os.Getenv("NM_CLOUD_DASHBOARD_BASE_URL"); v != "" {
		cfg.Cloud.DashboardBaseURL = v
	}
	if v := os.Getenv("NM_AUTH_ISSUER"); v != "" {
		cfg.Auth.Issuer = v
	}
	if v := os.Getenv("NM_AUTH_AUDIENCE"); v != "" {
		cfg.Auth.Audience = v
	}
	if v := os.Getenv("NM_AUTH_JWKS_URL"); v != "" {
		cfg.Auth.JWKSURL = v
	}
	if v := os.Getenv("NM_BILLING_PROVIDER"); v != "" {
		cfg.Billing.Provider = v
	}
	if v := os.Getenv("NM_STRIPE_SECRET_KEY"); v != "" {
		cfg.Billing.StripeSecretKey = v
	}
	if v := os.Getenv("NM_STRIPE_WEBHOOK_SECRET"); v != "" {
		cfg.Billing.StripeWebhookSecret = v
	}
	if v := os.Getenv("NM_METER_TOOL_COST_PATH"); v != "" {
		cfg.Metering.ToolCostPath = v
	}
	if v := os.Getenv("NM_METER_PAST_DUE_GRACE_DAYS"); v != "" {
		if days, err := strconv.Atoi(v); err == nil {
			cfg.Metering.PastDueGraceDays = days
		}
	}
	if v := os.Getenv("NM_JMAP_URL"); v != "" {
		cfg.JMAP.URL = v
	}
	if v := os.Getenv("NM_JMAP_SESSION_URL"); v != "" {
		cfg.JMAP.SessionURL = v
	}
	if v := os.Getenv("NM_JMAP_ACCOUNT_ID"); v != "" {
		cfg.JMAP.AccountID = v
	}
	if v := os.Getenv("NM_JMAP_USERNAME"); v != "" {
		cfg.JMAP.Username = v
	}
	if v := os.Getenv("NM_JMAP_PASSWORD"); v != "" {
		cfg.JMAP.Password = v
	}
	if v := os.Getenv("NM_JMAP_PUSH_SECRET"); v != "" {
		cfg.JMAP.PushSecret = v
	}
	if v := os.Getenv("NM_JMAP_POLL_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.JMAP.PollInterval = d
		}
	}
	if v := os.Getenv("NM_SMTP_HOST"); v != "" {
		cfg.SMTP.Host = v
	}
	if v := os.Getenv("NM_SMTP_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			cfg.SMTP.Port = p
		}
	}
	if v := os.Getenv("NM_SMTP_USERNAME"); v != "" {
		cfg.SMTP.Username = v
	}
	if v := os.Getenv("NM_SMTP_PASSWORD"); v != "" {
		cfg.SMTP.Password = v
	}
	if v := os.Getenv("NM_SMTP_FROM"); v != "" {
		cfg.SMTP.From = v
	}
	if v := os.Getenv("NM_SMTP_REQUIRE_STARTTLS"); v != "" {
		cfg.SMTP.RequireStartTLS = parseBool(v, cfg.SMTP.RequireStartTLS)
	}
	if v := os.Getenv("NM_SMTP_HELO_DOMAIN"); v != "" {
		cfg.SMTP.HeloDomain = v
	}
	if v := os.Getenv("NM_RESEND_API_KEY"); v != "" {
		cfg.Resend.APIKey = v
	}
	if v := os.Getenv("NM_RESEND_BASE_URL"); v != "" {
		cfg.Resend.BaseURL = v
	}
	if v := os.Getenv("NM_DB_DSN"); v != "" {
		cfg.Database.DSN = v
	}
	if v := os.Getenv("NM_QDRANT_URL"); v != "" {
		cfg.Qdrant.URL = v
	}
	if v := os.Getenv("NM_QDRANT_COLLECTION"); v != "" {
		cfg.Qdrant.Collection = v
	}
	if v := os.Getenv("NM_EMBED_DIM"); v != "" {
		if dim, err := strconv.Atoi(v); err == nil {
			cfg.Qdrant.EmbedDim = dim
			cfg.Embedding.Dim = dim
		}
	}
	if v := os.Getenv("NM_REDIS_URL"); v != "" {
		cfg.Redis.URL = v
	}
	if v := os.Getenv("NM_OBJECT_STORE_URL"); v != "" {
		cfg.ObjectStore.URL = v
	}
	if v := os.Getenv("NM_OBJECT_STORE_BUCKET"); v != "" {
		cfg.ObjectStore.Bucket = v
	}
	if v := os.Getenv("NM_OBJECT_STORE_ACCESS_KEY"); v != "" {
		cfg.ObjectStore.AccessKey = v
	}
	if v := os.Getenv("NM_OBJECT_STORE_SECRET_KEY"); v != "" {
		cfg.ObjectStore.SecretKey = v
	}
	if v := os.Getenv("NM_EMBED_PROVIDER"); v != "" {
		cfg.Embedding.Provider = v
	}
	if v := os.Getenv("NM_EMBED_MODEL"); v != "" {
		cfg.Embedding.Model = v
	}
	if v := os.Getenv("NM_LLM_PROVIDER"); v != "" {
		cfg.LLM.Provider = v
	}
	if v := os.Getenv("NM_LLM_MODEL"); v != "" {
		cfg.LLM.Model = v
	}
	if v := os.Getenv("NM_OPENAI_API_KEY"); v != "" {
		cfg.LLM.OpenAIKey = v
	}
	if v := os.Getenv("NM_OLLAMA_URL"); v != "" {
		cfg.LLM.OllamaURL = v
	}
	if v := os.Getenv("NM_LLM_PROMPT_PATH"); v != "" {
		cfg.LLM.PromptPath = v
	}
	if v := os.Getenv("NM_POLICY_PATH"); v != "" {
		cfg.Policy.DefaultPath = v
	}
	if v := os.Getenv("NM_MCP_PROTOCOL_VERSION"); v != "" {
		cfg.MCP.ProtocolVersion = v
	}
	if v := os.Getenv("NM_MCP_ALLOW_ORIGINS"); v != "" {
		cfg.MCP.AllowOrigins = splitCSV(v)
	}
	if v := os.Getenv("NM_ONBOARDING_CONTROL_PLANE_URL"); v != "" {
		cfg.Onboarding.ControlPlaneURL = v
	}
	if v := os.Getenv("NM_ONBOARDING_DELEGATION_KEY_ID"); v != "" {
		cfg.Onboarding.DelegationKeyID = v
	}
	if v := os.Getenv("NM_ONBOARDING_DELEGATION_SECRET"); v != "" {
		cfg.Onboarding.DelegationSecret = v
	}
	if v := os.Getenv("NM_ONBOARDING_TIMEOUT"); v != "" {
		if duration, err := time.ParseDuration(v); err == nil && duration > 0 {
			cfg.Onboarding.Timeout = duration
		}
	}
	if v := os.Getenv("NM_HYBRID_STATE_PATH"); v != "" {
		cfg.Hybrid.StatePath = v
	}
	if v := os.Getenv("NM_HYBRID_POLL_INTERVAL"); v != "" {
		if duration, err := time.ParseDuration(v); err == nil && duration > 0 {
			cfg.Hybrid.PollInterval = duration
		}
	}
	if v := os.Getenv("NM_HYBRID_TIMEOUT"); v != "" {
		if duration, err := time.ParseDuration(v); err == nil && duration > 0 {
			cfg.Hybrid.Timeout = duration
		}
	}
	if v := os.Getenv("NM_API_KEY"); v != "" {
		cfg.Security.APIKey = v
	}
	if v := os.Getenv("NERVE_TOKEN_SIGNING_KEY"); v != "" {
		cfg.Security.TokenSigningKey = v
	}
	if v := os.Getenv("NM_ALLOW_OUTBOUND"); v != "" {
		cfg.Security.AllowOutbound = parseBool(v, cfg.Security.AllowOutbound)
	}
	if v := os.Getenv("NM_ALLOW_SEND_WITH_WARNINGS"); v != "" {
		cfg.Security.AllowSendWithWarnings = parseBool(v, cfg.Security.AllowSendWithWarnings)
	}
	if v := os.Getenv("NM_OUTBOUND_DOMAIN_ALLOWLIST"); v != "" {
		cfg.Security.OutboundDomainAllowlist = splitCSV(v)
	}
	if v := os.Getenv("NM_LOG_LEVEL"); v != "" {
		cfg.Log.Level = v
	}
}

func applyApprovalEnv(cfg *Config) error {
	if v := strings.TrimSpace(os.Getenv("NERVE_APPROVAL_MODE")); v != "" {
		cfg.Security.ApprovalMode = v
	}
	if v := strings.TrimSpace(os.Getenv("NERVE_APPROVAL_TTL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("NERVE_APPROVAL_TTL must be a positive duration")
		}
		cfg.Security.ApprovalTTL = d
	}
	if v := strings.TrimSpace(os.Getenv("NERVE_APPROVER_KEY_FILE")); v != "" {
		cfg.Security.ApproverAPIKeyFile = v
	}
	if v := strings.TrimSpace(os.Getenv("NERVE_APPROVER_KEY")); v != "" {
		cfg.Security.ApproverAPIKey = v
	}
	if v := strings.TrimSpace(os.Getenv("NERVE_OPERATOR_SOCKET")); v != "" {
		cfg.Security.OperatorSocketPath = v
	}
	if v := strings.TrimSpace(os.Getenv("NERVE_STDIO_ACTOR_ID")); v != "" {
		cfg.Security.StdioActorID = v
	}
	if v := strings.TrimSpace(os.Getenv("NERVE_OWNER_ACTOR_ID")); v != "" {
		cfg.Security.OwnerActorID = v
	}
	if v := strings.TrimSpace(os.Getenv("NERVE_SMTP_ATTEMPT_TIMEOUT")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("NERVE_SMTP_ATTEMPT_TIMEOUT must be a positive duration")
		}
		cfg.Security.SMTPAttemptTimeout = d
	}
	if v := strings.TrimSpace(os.Getenv("NERVE_ATTEMPT_QUARANTINE_DELAY")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("NERVE_ATTEMPT_QUARANTINE_DELAY must be a positive duration")
		}
		cfg.Security.AttemptQuarantineDelay = d
	}
	return nil
}

func parseBool(input string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(input)) {
	case "1", "true", "yes", "y", "on":
		return true
	case "0", "false", "no", "n", "off":
		return false
	default:
		return fallback
	}
}

func splitCSV(input string) []string {
	parts := strings.Split(input, ",")
	var out []string
	for _, part := range parts {
		val := strings.TrimSpace(part)
		if val == "" {
			continue
		}
		out = append(out, val)
	}
	return out
}
