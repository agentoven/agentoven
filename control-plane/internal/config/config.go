package config

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
)

// BuildVersion is the version this binary was built as, set at build time:
//
//	go build -ldflags "-X github.com/agentoven/agentoven/control-plane/internal/config.BuildVersion=0.10.0"
//
// The image build reads it from control-plane/VERSION and the release build from the tag. An edition built
// on this control plane (Pro) sets it the same way, to its own version.
var BuildVersion string

// version is what the server reports: AGENTOVEN_VERSION when it is set, else the version it was built as,
// else the module version `go install …@vX` records, else "dev" (a plain build from a checkout).
func version() string {
	if v := strings.TrimSpace(os.Getenv("AGENTOVEN_VERSION")); v != "" {
		return v
	}
	if v := strings.TrimPrefix(strings.TrimSpace(BuildVersion), "v"); v != "" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimPrefix(info.Main.Version, "v"); v != "" && v != "(devel)" {
			return v
		}
	}
	return "dev"
}

// Config holds all configuration for the AgentOven control plane.
type Config struct {
	Port      int
	Version   string
	Telemetry TelemetryConfig
	Auth      AuthConfig
}

type TelemetryConfig struct {
	Enabled      bool
	OTLPEndpoint string
	ServiceName  string
}

type AuthConfig struct {
	// For OSS: simple API key validation
	APIKeyHeader string
	// For Enterprise: OIDC/SAML configuration
	OIDCIssuer   string
	OIDCAudience string
}

// Load reads configuration from environment variables with sensible defaults.
func Load() *Config {
	return &Config{
		Port:    envInt("AGENTOVEN_PORT", 8080),
		Version: version(),
		Telemetry: TelemetryConfig{
			Enabled:      envBool("OTEL_ENABLED", false),
			OTLPEndpoint: envStr("OTEL_EXPORTER_OTLP_ENDPOINT", "localhost:4317"),
			ServiceName:  envStr("OTEL_SERVICE_NAME", "agentoven-control-plane"),
		},
		Auth: AuthConfig{
			APIKeyHeader: envStr("AUTH_API_KEY_HEADER", "Authorization"),
			OIDCIssuer:   envStr("AUTH_OIDC_ISSUER", ""),
			OIDCAudience: envStr("AUTH_OIDC_AUDIENCE", ""),
		},
	}
}

func envStr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

// JournalDir is where run journals are kept: AGENTOVEN_JOURNAL_DIR, else <DataDir>/journal. Two servers
// started with different data folders do not share runs (and so do not see each other's pending approvals).
// Empty only when DataDir is.
func JournalDir() string {
	if d := strings.TrimSpace(os.Getenv("AGENTOVEN_JOURNAL_DIR")); d != "" {
		return d
	}
	if d := DataDir(); d != "" {
		return filepath.Join(d, "journal")
	}
	return ""
}

// LegacyJournalDir is the journal folder used before 0.10.0 when AGENTOVEN_DATA_DIR was set and
// AGENTOVEN_JOURNAL_DIR was not (~/.agentoven/journal, whatever the data folder), when that differs from
// JournalDir and still exists while JournalDir does not. Runs kept there are not read any more; the server
// says so at start. Empty when there is nothing to say.
func LegacyJournalDir() string {
	if strings.TrimSpace(os.Getenv("AGENTOVEN_JOURNAL_DIR")) != "" || strings.TrimSpace(os.Getenv("AGENTOVEN_DATA_DIR")) == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	legacy := filepath.Join(home, ".agentoven", "journal")
	current := JournalDir()
	if filepath.Clean(legacy) == filepath.Clean(current) {
		return ""
	}
	if _, err := os.Stat(current); err == nil {
		return ""
	}
	if st, err := os.Stat(legacy); err != nil || !st.IsDir() {
		return ""
	}
	return legacy
}

// DataDir is where the control plane keeps its local files (the snapshot, keys): AGENTOVEN_DATA_DIR,
// or ~/.agentoven. It is empty only when neither is available.
func DataDir() string {
	if d := strings.TrimSpace(os.Getenv("AGENTOVEN_DATA_DIR")); d != "" {
		return d
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".agentoven")
	}
	return ""
}
