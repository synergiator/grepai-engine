// Package adapter serves an OpenAI-compatible embeddings endpoint in front of
// one or two embedding providers, so the caller sees a single stable endpoint
// while the operator chooses which provider serves it.
//
// Provider credentials live here, in the environment, rather than in each
// repository's grepai config file. That is why the config loader is careful
// never to put a key into an error message: those messages reach logs.
package adapter

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// clientCeiling is grepai's measured request timeout. Measured 2026-12-09:
// a request completing in 55s is accepted; one that would finish at 70s is
// abandoned at 60s with "context deadline exceeded" and is NOT retried.
// Any overall budget at or above this can only produce work nobody reads.
const clientCeiling = 60 * time.Second

// providerNameRE constrains provider names because they become Prometheus
// label values. Restricting the alphabet here means the exposition code never
// has to quote or escape a value.
var providerNameRE = regexp.MustCompile(`^[a-z0-9_-]+$`)

// Provider is one embedding backend.
type Provider struct {
	Name string
	// BaseURL is the provider's OpenAI-compatible root, e.g. https://host/v1.
	// The adapter appends /embeddings and /models.
	BaseURL *url.URL
	APIKey  string
	Model   string
	// Authenticated says whether this provider needs a bearer token. The
	// local unauthenticated path is legitimate, so a missing key is only an
	// error when this is true.
	Authenticated bool
}

// Configured reports whether this provider was supplied at all. A zero
// Provider is "not configured", which Stage 1 uses for the absent fallback.
func (p Provider) Configured() bool { return p.BaseURL != nil }

// Config is the adapter's complete runtime contract.
type Config struct {
	Primary  Provider
	Fallback Provider

	Listen         string
	DialTimeout    time.Duration
	AttemptTimeout time.Duration
	OverallTimeout time.Duration
	ProbeTTL       time.Duration
	MaxBody        int64

	// Pacer is per-provider pacing. It always exists; a provider that should
	// not be throttled is one band covering the whole week at its ceiling,
	// rather than a special case that skips scheduling.
	Pacer    PacerConfig
	PacerTZ  string
	// PacerFile is the config path the schedule was read from, kept so a SIGHUP
	// can re-read the same file. Empty when the schedule came from the
	// environment, which is also what makes "nothing to reload" detectable.
	PacerFile string
}

// LoadConfig reads the adapter contract from the environment. getenv is
// injected so tests do not need to touch the process environment.
//
// Errors name the offending variable and never echo a value: this function
// handles API keys, and its errors end up in container logs.
func LoadConfig(getenv func(string) string) (Config, error) {
	var cfg Config

	primary, err := loadProvider(getenv, "PRIMARY", "primary")
	if err != nil {
		return Config{}, err
	}
	cfg.Primary = primary

	// A fallback is optional: Stage 1 runs with one provider, and the
	// zero Provider reports Configured() == false.
	if getenv("ADAPTER_FALLBACK_URL") != "" {
		fallback, err := loadProvider(getenv, "FALLBACK", "fallback")
		if err != nil {
			return Config{}, err
		}
		cfg.Fallback = fallback
	}

	cfg.Listen = orDefault(getenv("ADAPTER_LISTEN"), "127.0.0.1:11436")

	if cfg.DialTimeout, err = durationEnv(getenv, "ADAPTER_DIAL_TIMEOUT", 5*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.AttemptTimeout, err = durationEnv(getenv, "ADAPTER_ATTEMPT_TIMEOUT", 45*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.OverallTimeout, err = durationEnv(getenv, "ADAPTER_OVERALL_TIMEOUT", 55*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ProbeTTL, err = durationEnv(getenv, "ADAPTER_PROBE_TTL", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.OverallTimeout >= clientCeiling {
		return Config{}, fmt.Errorf(
			"ADAPTER_OVERALL_TIMEOUT must be below the client's %s ceiling, got %s",
			clientCeiling, cfg.OverallTimeout)
	}
	if cfg.AttemptTimeout > cfg.OverallTimeout {
		return Config{}, fmt.Errorf(
			"ADAPTER_ATTEMPT_TIMEOUT (%s) must not exceed ADAPTER_OVERALL_TIMEOUT (%s)",
			cfg.AttemptTimeout, cfg.OverallTimeout)
	}

	rawMax := orDefault(getenv("ADAPTER_MAX_BODY"), "8MiB")
	n, err := parseBytes(rawMax)
	if err != nil {
		return Config{}, fmt.Errorf("ADAPTER_MAX_BODY: %v", err)
	}
	if n <= 0 {
		return Config{}, fmt.Errorf("ADAPTER_MAX_BODY must be positive, got %q", rawMax)
	}
	cfg.MaxBody = n

	// Pacing. The config file is the contract because a schedule is too
	// structured for environment variables: it carries days, windows, a
	// per-band ceiling and a target. SIGHUP re-reads it (see reloadLoop in
	// adapter/cmd), so a band change never needs a container recreate.
	cfg.PacerTZ = firstNonEmpty(getenv("ADAPTER_PACER_TZ"), "Europe/Berlin")
	if path := getenv("ADAPTER_PACER_FILE"); path != "" {
		fileCfg, found, err := LoadPacerFile(path)
		if err != nil {
			return Config{}, err
		}
		if found {
			if err := fileCfg.Validate(); err != nil {
				return Config{}, fmt.Errorf("%s: %w", path, err)
			}
			cfg.Pacer = fileCfg
			// Record the path: Reload re-reads exactly this file, and its
			// presence is what distinguishes "reloadable" from "environment
			// only" at runtime.
			cfg.PacerFile = path
		}
	}
	if cfg.Pacer.Mode == "" {
		// No file, or a file that does not set a mode: an unconfigured pacer
		// is OFF, because an always-on limiter silently taxes every index run
		// and is indistinguishable from a slow provider.
		cfg.Pacer = PacerConfig{Mode: PaceOff}
	}

	return cfg, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// loadProvider reads one provider's four settings. prefix is the uppercase
// environment infix (PRIMARY/FALLBACK); defaultName is the label used when the
// operator does not name the provider explicitly.
func loadProvider(getenv func(string) string, prefix, defaultName string) (Provider, error) {
	env := func(suffix string) string { return getenv("ADAPTER_" + prefix + "_" + suffix) }

	rawURL := env("URL")
	if rawURL == "" {
		return Provider{}, fmt.Errorf("ADAPTER_%s_URL is required", prefix)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		// url.Parse's error can include the input, which is a host, not a
		// secret; still, report the variable so the fix is obvious.
		return Provider{}, fmt.Errorf("ADAPTER_%s_URL is not a valid URL", prefix)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Provider{}, fmt.Errorf("ADAPTER_%s_URL must be an absolute http(s) URL", prefix)
	}

	model := env("MODEL")
	if model == "" {
		return Provider{}, fmt.Errorf("ADAPTER_%s_MODEL is required", prefix)
	}

	name := orDefault(env("NAME"), defaultName)
	if !providerNameRE.MatchString(name) {
		return Provider{}, fmt.Errorf(
			"ADAPTER_%s_NAME must match %s (it becomes a metric label), got %q",
			prefix, providerNameRE.String(), name)
	}

	authenticated := true
	if raw := env("AUTH"); raw != "" {
		switch raw {
		case "true":
			authenticated = true
		case "false":
			authenticated = false
		default:
			return Provider{}, fmt.Errorf("ADAPTER_%s_AUTH must be true or false, got %q", prefix, raw)
		}
	}

	key := env("KEY")
	if authenticated && key == "" {
		return Provider{}, fmt.Errorf("ADAPTER_%s_KEY is required when ADAPTER_%s_AUTH is true", prefix, prefix)
	}

	return Provider{
		Name:          name,
		BaseURL:       u,
		APIKey:        key,
		Model:         model,
		Authenticated: authenticated,
	}, nil
}

func orDefault(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

func durationEnv(getenv func(string) string, name string, fallback time.Duration) (time.Duration, error) {
	raw := getenv(name)
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %v", name, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive, got %q", name, raw)
	}
	return d, nil
}

// parseBytes accepts a plain integer or a MiB suffix. The only value anyone
// sets here is the body cap, and writing 8388608 in a compose file invites a
// miscount.
func parseBytes(raw string) (int64, error) {
	const mib = 1 << 20
	if len(raw) > 3 && raw[len(raw)-3:] == "MiB" {
		n, err := strconv.ParseInt(raw[:len(raw)-3], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid size %q", raw)
		}
		return n * mib, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", raw)
	}
	return n, nil
}
