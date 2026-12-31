//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package evalkit provides the shared live-evaluation harness used by the
// quick evaluation suites. It reuses trpc-agent-go/evaluation for standard
// dialog cases and pass@k/pass^k statistics while supporting procedural
// runtime checks and Deep-Agents-style efficiency reporting.
package evalkit

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// DefaultCaseTimeout bounds one live case trial.
	DefaultCaseTimeout = 2 * time.Minute
	// DefaultRuns is the default number of trials per case.
	DefaultRuns = 1
	// DefaultOutDir is used when neither the flag nor the environment sets a
	// result directory.
	DefaultOutDir = "quickeval-artifacts"
	// DefaultMaxTokens is the default completion token limit.
	DefaultMaxTokens = 2048
	// DefaultEmbeddingModel is the default OpenAI-compatible embedding model.
	DefaultEmbeddingModel = "text-embedding-3-small"
)

var (
	flagModel        = flag.String("eval.model", "", "Model name for live evaluation (default: MODEL_NAME)")
	flagBaseURL      = flag.String("eval.base-url", "", "OpenAI-compatible base URL (default: OPENAI_BASE_URL)")
	flagTier         = flag.String("eval.tier", "", "Only run cases in this tier (baseline|hillclimb|integration)")
	flagMainline     = flag.String("eval.mainline", "", "Only run cases in this mainline (runtime|context|model|tool|multi_agent|graph|persistence|delivery)")
	flagLayer        = flag.String("eval.layer", "", "Only run cases in this layer (contract|behavior)")
	flagFilter       = flag.String("eval.filter", "", "Only run cases whose ID matches this regular expression")
	flagCapabilities = flag.String("eval.capabilities", "", "Comma-separated declared capabilities (default: QUICKEVAL_CAPABILITIES)")
	flagRuns         = flag.Int("eval.runs", DefaultRuns, "Number of independent trials per case")
	flagOut          = flag.String("eval.out", "", "Directory for trials and summaries (default: QUICKEVAL_OUT or "+DefaultOutDir+")")
	flagList         = flag.Bool("eval.list", false, "Only export the case catalog; do not call a model")
	flagCaseTimeout  = flag.Duration("eval.case-timeout", DefaultCaseTimeout, "Timeout for one case trial")
	flagTemperature  = flag.Float64("eval.temperature", 0, "Temperature for the tested model")
	flagMaxTokens    = flag.Int("eval.max-tokens", DefaultMaxTokens, "Max output tokens for the tested model")
)

// Config is the resolved, process-wide live-evaluation configuration.
type Config struct {
	Model            string
	BaseURL          string
	EmbeddingModel   string
	EmbeddingBaseURL string
	EmbeddingAPIKey  string
	Tier             string
	Mainline         string
	Layer            string
	Filter           string
	FilterRE         *regexp.Regexp
	Capabilities     map[string]bool
	Runs             int
	OutDir           string
	List             bool
	CaseTimeout      time.Duration
	Temperature      float64
	MaxTokens        int
}

// LoadConfig resolves flags and environment variables.
//
// Explicitly supplied command-line flags always take precedence over
// environment variables, even when a flag is set to its default value.
// List mode never requires model credentials. Credentials are validated
// separately by ValidateLive, so contract-layer cases can run without a model.
func LoadConfig() (*Config, error) {
	explicit := make(map[string]bool)
	if flag.Parsed() {
		flag.Visit(func(f *flag.Flag) {
			explicit[f.Name] = true
		})
	}

	cfg := &Config{
		Model:            resolveString(explicit["eval.model"], *flagModel, os.Getenv("MODEL_NAME")),
		BaseURL:          resolveString(explicit["eval.base-url"], *flagBaseURL, os.Getenv("OPENAI_BASE_URL")),
		EmbeddingModel:   firstNonEmpty(os.Getenv("OPENAI_EMBEDDING_MODEL"), DefaultEmbeddingModel),
		EmbeddingBaseURL: strings.TrimSpace(os.Getenv("OPENAI_EMBEDDING_BASE_URL")),
		EmbeddingAPIKey:  strings.TrimSpace(os.Getenv("OPENAI_EMBEDDING_API_KEY")),
		Tier:             resolveString(explicit["eval.tier"], *flagTier, os.Getenv("QUICKEVAL_TIER")),
		Mainline:         resolveString(explicit["eval.mainline"], *flagMainline, os.Getenv("QUICKEVAL_MAINLINE")),
		Layer:            resolveString(explicit["eval.layer"], *flagLayer, os.Getenv("QUICKEVAL_LAYER")),
		Filter:           resolveString(explicit["eval.filter"], *flagFilter, os.Getenv("QUICKEVAL_FILTER")),
		Runs:             *flagRuns,
		OutDir: firstNonEmpty(
			resolveString(explicit["eval.out"], *flagOut, os.Getenv("QUICKEVAL_OUT")),
			filepath.Join(os.TempDir(), DefaultOutDir),
		),
		List:        (explicit["eval.list"] && *flagList) || (!explicit["eval.list"] && (*flagList || os.Getenv("QUICKEVAL_LIST") == "1")),
		CaseTimeout: *flagCaseTimeout,
		Temperature: *flagTemperature,
		MaxTokens:   *flagMaxTokens,
	}

	capsRaw := resolveString(explicit["eval.capabilities"], *flagCapabilities, os.Getenv("QUICKEVAL_CAPABILITIES"))
	cfg.Capabilities = parseCapabilities(capsRaw)

	if !explicit["eval.runs"] {
		if v := strings.TrimSpace(os.Getenv("QUICKEVAL_RUNS")); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("invalid QUICKEVAL_RUNS %q", v)
			}
			cfg.Runs = n
		}
	}
	if !explicit["eval.case-timeout"] {
		if v := strings.TrimSpace(os.Getenv("QUICKEVAL_CASE_TIMEOUT")); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("invalid QUICKEVAL_CASE_TIMEOUT %q", v)
			}
			cfg.CaseTimeout = d
		}
	}
	if !explicit["eval.temperature"] {
		if v := strings.TrimSpace(os.Getenv("QUICKEVAL_TEMPERATURE")); v != "" {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid QUICKEVAL_TEMPERATURE %q", v)
			}
			cfg.Temperature = f
		}
	}
	if !explicit["eval.max-tokens"] {
		if v := strings.TrimSpace(os.Getenv("QUICKEVAL_MAX_TOKENS")); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("invalid QUICKEVAL_MAX_TOKENS %q", v)
			}
			cfg.MaxTokens = n
		}
	}

	if cfg.Tier != "" && !IsValidTier(cfg.Tier) {
		return nil, fmt.Errorf("invalid tier %q: expected baseline, hillclimb, or integration", cfg.Tier)
	}
	if cfg.Layer != "" && !IsValidLayer(cfg.Layer) {
		return nil, fmt.Errorf("invalid layer %q: expected contract or behavior", cfg.Layer)
	}
	if cfg.Runs < 1 {
		return nil, fmt.Errorf("runs must be >= 1, got %d", cfg.Runs)
	}
	if cfg.MaxTokens <= 0 {
		return nil, fmt.Errorf("max tokens must be positive, got %d", cfg.MaxTokens)
	}
	re, err := compileFilter(cfg.Filter)
	if err != nil {
		return nil, err
	}
	cfg.FilterRE = re
	if cfg.List {
		return cfg, nil
	}
	if cfg.CaseTimeout <= 0 {
		return nil, fmt.Errorf("case timeout must be positive")
	}
	return cfg, nil
}

// ValidateLive enforces the credentials required by live-model cases.
// Contract-layer cases must not call it.
func (c *Config) ValidateLive() error {
	if c == nil {
		return fmt.Errorf("live evaluation configuration is missing")
	}
	if strings.TrimSpace(c.Model) == "" {
		return fmt.Errorf("model is required: pass -eval.model or set MODEL_NAME")
	}
	if strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) == "" {
		return fmt.Errorf("OPENAI_API_KEY is required for live evaluation")
	}
	return nil
}

// MustConfig fails the test immediately when live configuration is invalid.
// Callers must invoke it after testing has parsed flags.
func MustConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("live evaluation configuration: %v", err)
	}
	if err := cfg.ValidateLive(); err != nil {
		t.Fatalf("live evaluation configuration: %v", err)
	}
	abs, err := filepath.Abs(cfg.OutDir)
	if err != nil {
		t.Fatalf("resolve output directory: %v", err)
	}
	cfg.OutDir = abs
	return cfg
}

// HasCapability reports whether capability is declared in config.
func (c *Config) HasCapability(capability string) bool {
	if c == nil || capability == "" {
		return true
	}
	return c.Capabilities[strings.TrimSpace(capability)]
}

// Matches reports whether a case should run under this configuration.
func (c *Config) Matches(spec CaseSpec) bool {
	if c.Tier != "" && string(spec.Tier) != c.Tier {
		return false
	}
	if c.Mainline != "" && string(spec.Mainline) != c.Mainline {
		return false
	}
	if c.Layer != "" && string(spec.EffectiveLayer()) != c.Layer {
		return false
	}
	if c.FilterRE != nil && !c.FilterRE.MatchString(spec.ID) {
		return false
	}
	return true
}

// IsValidTier reports whether tier is a known evaluation tier.
func IsValidTier(tier string) bool {
	switch Tier(tier) {
	case TierBaseline, TierHillclimb, TierIntegration:
		return true
	default:
		return false
	}
}

func parseCapabilities(raw string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name != "" {
			out[name] = true
		}
	}
	return out
}

func compileFilter(pattern string) (*regexp.Regexp, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid -eval.filter %q: %w", pattern, err)
	}
	return re, nil
}

func resolveString(flagExplicit bool, flagVal, envVal string) string {
	if flagExplicit {
		return strings.TrimSpace(flagVal)
	}
	return firstNonEmpty(flagVal, envVal)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
