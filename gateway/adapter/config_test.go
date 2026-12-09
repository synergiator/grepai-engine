package adapter

import (
	"strings"
	"testing"
	"time"
)

// mapGetenv turns a map into the getenv function LoadConfig expects.
func mapGetenv(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

// validPrimaryEnv is the smallest environment that satisfies LoadConfig.
// Tests copy it and remove or corrupt one entry at a time.
func validPrimaryEnv() map[string]string {
	return map[string]string{
		"ADAPTER_PRIMARY_URL":   "https://primary.example/v1",
		"ADAPTER_PRIMARY_MODEL": "provider-model",
		"ADAPTER_PRIMARY_KEY":   "test-key",
		"ADAPTER_PRIMARY_AUTH":  "true",
	}
}

func TestLoadConfigRequiresPrimaryURL(t *testing.T) {
	env := validPrimaryEnv()
	delete(env, "ADAPTER_PRIMARY_URL")
	_, err := LoadConfig(mapGetenv(env))
	if err == nil || !strings.Contains(err.Error(), "ADAPTER_PRIMARY_URL") {
		t.Fatalf("want error naming ADAPTER_PRIMARY_URL, got %v", err)
	}
}

func TestLoadConfigRequiresPrimaryModel(t *testing.T) {
	env := validPrimaryEnv()
	delete(env, "ADAPTER_PRIMARY_MODEL")
	_, err := LoadConfig(mapGetenv(env))
	if err == nil || !strings.Contains(err.Error(), "ADAPTER_PRIMARY_MODEL") {
		t.Fatalf("want error naming ADAPTER_PRIMARY_MODEL, got %v", err)
	}
}

func TestLoadConfigRejectsUnsafeProviderName(t *testing.T) {
	// Provider names become Prometheus label values. A name carrying a quote
	// or a brace would break the exposition format, so constrain it at the
	// door rather than escaping at every use.
	for _, bad := range []string{"bad\"name", "bad{name}", "UPPER", "has space"} {
		env := validPrimaryEnv()
		env["ADAPTER_PRIMARY_NAME"] = bad
		if _, err := LoadConfig(mapGetenv(env)); err == nil {
			t.Fatalf("provider name %q must be rejected", bad)
		}
	}
}

func TestLoadConfigAcceptsSafeProviderName(t *testing.T) {
	env := validPrimaryEnv()
	env["ADAPTER_PRIMARY_NAME"] = "primary"
	cfg, err := LoadConfig(mapGetenv(env))
	if err != nil {
		t.Fatalf("safe name rejected: %v", err)
	}
	if cfg.Primary.Name != "primary" {
		t.Fatalf("name not stored: %q", cfg.Primary.Name)
	}
}

func TestLoadConfigKeyRequiredOnlyWhenAuthenticated(t *testing.T) {
	// The local unauthenticated path is legitimate and must not be forced to
	// carry a key; an authenticated provider must have one.
	env := validPrimaryEnv()
	delete(env, "ADAPTER_PRIMARY_KEY")
	env["ADAPTER_PRIMARY_AUTH"] = "true"
	if _, err := LoadConfig(mapGetenv(env)); err == nil {
		t.Fatal("authenticated provider without a key must fail")
	}

	env["ADAPTER_PRIMARY_AUTH"] = "false"
	if _, err := LoadConfig(mapGetenv(env)); err != nil {
		t.Fatalf("unauthenticated provider must not require a key: %v", err)
	}
}

func TestLoadConfigNeverEchoesKey(t *testing.T) {
	env := validPrimaryEnv()
	env["ADAPTER_PRIMARY_KEY"] = "SENTINELKEY_DO_NOT_EMIT"
	env["ADAPTER_PRIMARY_URL"] = "://broken"
	_, err := LoadConfig(mapGetenv(env))
	if err == nil {
		t.Fatal("want error for malformed URL")
	}
	if strings.Contains(err.Error(), "SENTINELKEY_DO_NOT_EMIT") {
		t.Fatalf("error must never contain the key: %v", err)
	}
}

func TestLoadConfigRejectsOverallTimeoutAtOrAboveClientCeiling(t *testing.T) {
	// grepai abandons a request at 60s and does not retry a timeout, so an
	// adapter budget at or above that can only produce work nobody reads.
	for _, v := range []string{"60s", "120s"} {
		env := validPrimaryEnv()
		env["ADAPTER_OVERALL_TIMEOUT"] = v
		if _, err := LoadConfig(mapGetenv(env)); err == nil {
			t.Fatalf("overall timeout %s must be rejected (client ceiling is 60s)", v)
		}
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig(mapGetenv(validPrimaryEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:11436" {
		t.Fatalf("listen default: %q", cfg.Listen)
	}
	if cfg.DialTimeout != 5*time.Second {
		t.Fatalf("dial default: %v", cfg.DialTimeout)
	}
	if cfg.AttemptTimeout != 45*time.Second {
		t.Fatalf("attempt default: %v", cfg.AttemptTimeout)
	}
	if cfg.OverallTimeout != 55*time.Second {
		t.Fatalf("overall default: %v", cfg.OverallTimeout)
	}
	if cfg.ProbeTTL != 30*time.Second {
		t.Fatalf("probe ttl default: %v", cfg.ProbeTTL)
	}
	if cfg.MaxBody != 8<<20 {
		t.Fatalf("max body default: %d", cfg.MaxBody)
	}
	if cfg.Primary.Name != "primary" {
		t.Fatalf("primary name default: %q", cfg.Primary.Name)
	}
}

func TestLoadConfigFallbackIsOptional(t *testing.T) {
	// Stage 1 runs with one provider. An absent fallback is "not configured",
	// not an error, and must be distinguishable from a configured one.
	cfg, err := LoadConfig(mapGetenv(validPrimaryEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Fallback.Configured() {
		t.Fatal("absent fallback must report not configured")
	}

	env := validPrimaryEnv()
	env["ADAPTER_FALLBACK_URL"] = "https://fallback.example/v1"
	env["ADAPTER_FALLBACK_MODEL"] = "provider-model"
	env["ADAPTER_FALLBACK_KEY"] = "fallback-key"
	env["ADAPTER_FALLBACK_AUTH"] = "true"
	cfg, err = LoadConfig(mapGetenv(env))
	if err != nil {
		t.Fatalf("configured fallback rejected: %v", err)
	}
	if !cfg.Fallback.Configured() {
		t.Fatal("configured fallback reported absent")
	}
	if cfg.Fallback.Name != "fallback" {
		t.Fatalf("fallback name default: %q", cfg.Fallback.Name)
	}
}

func TestLoadConfigRejectsNonPositiveMaxBody(t *testing.T) {
	env := validPrimaryEnv()
	env["ADAPTER_MAX_BODY"] = "0"
	if _, err := LoadConfig(mapGetenv(env)); err == nil {
		t.Fatal("non-positive MaxBody must be rejected")
	}
}
