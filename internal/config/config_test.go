package config

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadEnvOverrides(t *testing.T) {
	t.Setenv("NM_JMAP_URL", "http://example.com/jmap")
	t.Setenv("NM_HTTP_ADDR", ":9000")
	t.Setenv("NM_HTTP_READ_TIMEOUT", "12s")
	t.Setenv("NM_MEMORY_BUDGET_BYTES", "123456")
	t.Setenv("NM_DEV_MODE", "false")
	t.Setenv("NM_CLOUD_MODE", "true")
	t.Setenv("NM_CLOUD_PUBLIC_BASE_URL", "https://cloud.nerve.email")
	t.Setenv("NM_CLOUD_DASHBOARD_BASE_URL", "https://nerve.email")
	t.Setenv("NM_AUTH_ISSUER", "https://auth.nerve.email")
	t.Setenv("NM_AUTH_AUDIENCE", "nerve-runtime")
	t.Setenv("NM_AUTH_JWKS_URL", "https://auth.nerve.email/.well-known/jwks.json")
	t.Setenv("NM_BILLING_PROVIDER", "stripe")
	t.Setenv("NM_STRIPE_SECRET_KEY", "sk_test_123")
	t.Setenv("NM_STRIPE_WEBHOOK_SECRET", "whsec_test_123")
	t.Setenv("NM_METER_TOOL_COST_PATH", "configs/meters/custom_costs.yaml")
	t.Setenv("NM_METER_PAST_DUE_GRACE_DAYS", "14")
	t.Setenv("NM_ONBOARDING_CONTROL_PLANE_URL", "https://control.internal.nerve.email")
	t.Setenv("NM_ONBOARDING_DELEGATION_KEY_ID", "runtime-current")
	t.Setenv("NM_ONBOARDING_DELEGATION_SECRET", "delegation-secret")
	t.Setenv("NM_ONBOARDING_TIMEOUT", "3s")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.JMAP.URL != "http://example.com/jmap" {
		t.Fatalf("expected jmap url override")
	}
	if cfg.HTTP.Addr != ":9000" {
		t.Fatalf("expected http addr override")
	}
	if cfg.HTTP.ReadTimeout != 12*time.Second {
		t.Fatalf("expected HTTP read timeout override, got %s", cfg.HTTP.ReadTimeout)
	}
	if cfg.Memory.BudgetBytes != 123456 {
		t.Fatalf("expected memory budget override, got %d", cfg.Memory.BudgetBytes)
	}
	if cfg.Dev.Mode {
		t.Fatalf("expected dev mode false")
	}
	if !cfg.Cloud.Mode {
		t.Fatalf("expected cloud mode true")
	}
	if cfg.Cloud.PublicBaseURL != "https://cloud.nerve.email" {
		t.Fatalf("expected cloud public base url override")
	}
	if cfg.Cloud.DashboardBaseURL != "https://nerve.email" {
		t.Fatalf("expected cloud dashboard base url override")
	}
	if cfg.Auth.Issuer != "https://auth.nerve.email" {
		t.Fatalf("expected auth issuer override")
	}
	if cfg.Auth.Audience != "nerve-runtime" {
		t.Fatalf("expected auth audience override")
	}
	if cfg.Auth.JWKSURL != "https://auth.nerve.email/.well-known/jwks.json" {
		t.Fatalf("expected auth jwks url override")
	}
	if cfg.Billing.Provider != "stripe" {
		t.Fatalf("expected billing provider override")
	}
	if cfg.Billing.StripeSecretKey != "sk_test_123" {
		t.Fatalf("expected stripe secret key override")
	}
	if cfg.Billing.StripeWebhookSecret != "whsec_test_123" {
		t.Fatalf("expected stripe webhook secret override")
	}
	if cfg.Metering.ToolCostPath != "configs/meters/custom_costs.yaml" {
		t.Fatalf("expected metering tool cost path override")
	}
	if cfg.Metering.PastDueGraceDays != 14 {
		t.Fatalf("expected metering grace-day override")
	}
	if cfg.Onboarding.ControlPlaneURL != "https://control.internal.nerve.email" ||
		cfg.Onboarding.DelegationKeyID != "runtime-current" ||
		cfg.Onboarding.DelegationSecret != "delegation-secret" || cfg.Onboarding.Timeout != 3*time.Second {
		t.Fatalf("unexpected onboarding delegation config: %+v", cfg.Onboarding)
	}

	_ = os.Unsetenv("NM_JMAP_URL")
}

func TestLoadEnvOverridesPrefersNERVEPrefix(t *testing.T) {
	t.Setenv("NM_HTTP_ADDR", ":9000")
	t.Setenv("NERVE_HTTP_ADDR", ":9100")
	t.Setenv("NM_SMTP_FROM", "legacy@local.neuralmail")
	t.Setenv("NERVE_SMTP_FROM", "modern@local.nerve.email")
	t.Setenv("NM_CLOUD_MODE", "false")
	t.Setenv("NERVE_CLOUD_MODE", "true")
	t.Setenv("NM_ONBOARDING_CONTROL_PLANE_URL", "https://legacy.internal")
	t.Setenv("NERVE_ONBOARDING_CONTROL_PLANE_URL", "https://control.internal.nerve.email")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.HTTP.Addr != ":9100" {
		t.Fatalf("expected NERVE_HTTP_ADDR to override NM_HTTP_ADDR, got %q", cfg.HTTP.Addr)
	}
	if cfg.SMTP.From != "modern@local.nerve.email" {
		t.Fatalf("expected NERVE_SMTP_FROM to override NM_SMTP_FROM, got %q", cfg.SMTP.From)
	}
	if !cfg.Cloud.Mode {
		t.Fatalf("expected NERVE_CLOUD_MODE to override NM_CLOUD_MODE")
	}
	if cfg.Onboarding.ControlPlaneURL != "https://control.internal.nerve.email" {
		t.Fatalf("expected NERVE onboarding URL precedence, got %q", cfg.Onboarding.ControlPlaneURL)
	}
}

func TestConfigPathFromEnvPrefersNERVE(t *testing.T) {
	t.Setenv("NM_CONFIG", "configs/dev/host.yaml")
	t.Setenv("NERVE_CONFIG", "configs/dev/cortex.yaml")
	path := ConfigPathFromEnv()
	if path != "configs/dev/cortex.yaml" {
		t.Fatalf("expected NERVE_CONFIG precedence, got %q", path)
	}
}

func TestDefaultUsesModernLocalDomain(t *testing.T) {
	cfg := Default()
	if cfg.HTTP.ReadTimeout != 30*time.Second {
		t.Fatalf("expected 30s HTTP read timeout, got %s", cfg.HTTP.ReadTimeout)
	}
	if cfg.Memory.BudgetBytes != 64<<20 {
		t.Fatalf("expected 64 MiB memory budget, got %d", cfg.Memory.BudgetBytes)
	}
	if cfg.Onboarding.Timeout != 4*time.Second {
		t.Fatalf("expected 4s onboarding timeout, got %s", cfg.Onboarding.Timeout)
	}
	if cfg.SMTP.From != "dev@local.nerve.email" {
		t.Fatalf("expected modern SMTP default, got %q", cfg.SMTP.From)
	}
	if cfg.SMTP.HeloDomain != "local.nerve.email" {
		t.Fatalf("expected modern HELO default, got %q", cfg.SMTP.HeloDomain)
	}
}

func TestLoadWarnsOnLegacyEnvUsage(t *testing.T) {
	t.Setenv("NM_SMTP_HOST", "legacy-host")
	t.Setenv("NERVE_SMTP_HOST", "")

	var logs bytes.Buffer
	origWriter := log.Writer()
	origFlags := log.Flags()
	log.SetOutput(&logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(origWriter)
		log.SetFlags(origFlags)
	})

	if _, err := Load(""); err != nil {
		t.Fatalf("load: %v", err)
	}

	if !strings.Contains(logs.String(), "NM_SMTP_HOST") {
		t.Fatalf("expected deprecation warning to mention NM_SMTP_HOST, got: %s", logs.String())
	}
}

func TestHostedBillingDashboardEnvUsesCanonicalPrecedence(t *testing.T) {
	for _, scenario := range []struct{ name, canonical, legacy, want string }{
		{"canonical only", "https://canonical.example", "", "https://canonical.example"},
		{"canonical over legacy", "https://canonical.example", "https://legacy.example", "https://canonical.example"},
		{"legacy only", "", "https://legacy.example", "https://legacy.example"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("NERVE_CLOUD_DASHBOARD_BASE_URL", scenario.canonical)
			t.Setenv("NM_CLOUD_DASHBOARD_BASE_URL", scenario.legacy)
			cfg, err := Load("")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Cloud.DashboardBaseURL != scenario.want {
				t.Fatalf("dashboard origin=%q want %q", cfg.Cloud.DashboardBaseURL, scenario.want)
			}
		})
	}
}

func TestApprovalConfigDefaultsYAMLAndEnv(t *testing.T) {
	def := Default()
	if def.Security.ApprovalMode != "" {
		t.Fatalf("default approval_mode=%q, want empty before #2c cutover", def.Security.ApprovalMode)
	}
	if def.Security.ApprovalTTL != 24*time.Hour {
		t.Fatalf("default approval_ttl=%s, want 24h", def.Security.ApprovalTTL)
	}
	if def.Security.SMTPAttemptTimeout != 60*time.Second {
		t.Fatalf("default smtp_attempt_timeout=%s, want 60s", def.Security.SMTPAttemptTimeout)
	}
	if def.Security.AttemptQuarantineDelay != 120*time.Second {
		t.Fatalf("default attempt_quarantine_delay=%s, want 120s", def.Security.AttemptQuarantineDelay)
	}

	tmpPath := t.TempDir() + "/config.yaml"
	yamlBody := `security:
  approval_mode: required
  approval_ttl: 12h
  owner_actor_id: 11111111-1111-4111-8111-111111111111
  approver_api_key_file: /run/secrets/approver.key
  operator_socket_path: /run/nerve/operator.sock
  stdio_actor_id: 22222222-2222-4222-8222-222222222222
  smtp_attempt_timeout: 45s
  attempt_quarantine_delay: 90s
  local_api_keys:
    - token: agent-tok
      actor_id: 33333333-3333-4333-8333-333333333333
      role: agent
      inbox_ids:
        - inbox-1
  approvers:
    - actor_id: 44444444-4444-4444-8444-444444444444
      key_file: /run/secrets/op1.key
      secret_env: OP1_KEY
      inbox_ids:
        - inbox-1
      can_reconcile: true
`
	if err := os.WriteFile(tmpPath, []byte(yamlBody), 0600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	cfg, err := Load(tmpPath)
	if err != nil {
		t.Fatalf("Load yaml: %v", err)
	}
	if cfg.Security.ApprovalMode != "required" ||
		cfg.Security.ApprovalTTL != 12*time.Hour ||
		cfg.Security.OwnerActorID != "11111111-1111-4111-8111-111111111111" ||
		cfg.Security.ApproverAPIKeyFile != "/run/secrets/approver.key" ||
		cfg.Security.OperatorSocketPath != "/run/nerve/operator.sock" ||
		cfg.Security.StdioActorID != "22222222-2222-4222-8222-222222222222" ||
		cfg.Security.SMTPAttemptTimeout != 45*time.Second ||
		cfg.Security.AttemptQuarantineDelay != 90*time.Second {
		t.Fatalf("unexpected yaml security config: %+v", cfg.Security)
	}
	if len(cfg.Security.LocalAPIKeys) != 1 || cfg.Security.LocalAPIKeys[0].ActorID != "33333333-3333-4333-8333-333333333333" || cfg.Security.LocalAPIKeys[0].Role != "agent" {
		t.Fatalf("unexpected local_api_keys: %+v", cfg.Security.LocalAPIKeys)
	}
	if len(cfg.Security.Approvers) != 1 || !cfg.Security.Approvers[0].CanReconcile || cfg.Security.Approvers[0].ActorID != "44444444-4444-4444-8444-444444444444" {
		t.Fatalf("unexpected approvers: %+v", cfg.Security.Approvers)
	}

	t.Setenv("NERVE_APPROVAL_MODE", "required")
	t.Setenv("NERVE_APPROVAL_TTL", "6h")
	t.Setenv("NERVE_APPROVER_KEY_FILE", "/etc/nerve/op.key")
	t.Setenv("NERVE_APPROVER_KEY", "secret-val")
	t.Setenv("NERVE_OPERATOR_SOCKET", "/tmp/op.sock")
	t.Setenv("NERVE_STDIO_ACTOR_ID", "55555555-5555-4555-8555-555555555555")
	t.Setenv("NERVE_OWNER_ACTOR_ID", "66666666-6666-4666-8666-666666666666")
	t.Setenv("NERVE_SMTP_ATTEMPT_TIMEOUT", "30s")
	t.Setenv("NERVE_ATTEMPT_QUARANTINE_DELAY", "75s")
	envCfg, err := Load(tmpPath)
	if err != nil {
		t.Fatalf("Load env overrides: %v", err)
	}
	if envCfg.Security.ApprovalTTL != 6*time.Hour ||
		envCfg.Security.ApproverAPIKeyFile != "/etc/nerve/op.key" ||
		envCfg.Security.ApproverAPIKey != "secret-val" ||
		envCfg.Security.OperatorSocketPath != "/tmp/op.sock" ||
		envCfg.Security.StdioActorID != "55555555-5555-4555-8555-555555555555" ||
		envCfg.Security.OwnerActorID != "66666666-6666-4666-8666-666666666666" ||
		envCfg.Security.SMTPAttemptTimeout != 30*time.Second ||
		envCfg.Security.AttemptQuarantineDelay != 75*time.Second {
		t.Fatalf("unexpected env overrides: %+v", envCfg.Security)
	}

	for _, envVar := range []string{"NERVE_APPROVAL_TTL", "NERVE_SMTP_ATTEMPT_TIMEOUT", "NERVE_ATTEMPT_QUARANTINE_DELAY"} {
		t.Run("invalid_"+envVar, func(t *testing.T) {
			t.Setenv(envVar, "not-a-duration")
			if _, err := Load(""); err == nil {
				t.Fatalf("expected error for invalid %s", envVar)
			}
			t.Setenv(envVar, "-5s")
			if _, err := Load(""); err == nil {
				t.Fatalf("expected error for non-positive %s", envVar)
			}
		})
	}
}
