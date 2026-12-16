package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/durandom/token-burn/internal/provider"
	"github.com/pelletier/go-toml/v2"
)

const (
	DefaultPollInterval = 5 * time.Minute
	DefaultHTTPTimeout  = 15 * time.Second
	appDir              = "token-burn"
	configFile          = "config.toml"
	databaseFile        = "token-burn.db"
	controlSocketFile   = "token-burn.sock"
)

type Config struct {
	PollInterval     time.Duration
	HTTPTimeout      time.Duration
	DatabasePath     string
	OTel             OTelConfig
	TUI              TUIConfig
	Service          ServiceConfig
	CreditGrants     map[string][]provider.ConfiguredCreditGrant
	Accounts         []Account
	DisabledAccounts []Account
}

type TUIConfig struct {
	Theme string
}

// ServiceConfig supplies process environment defaults at runtime from config.toml.
// Existing process environment variables take precedence, even when empty.
// Values may contain provider secrets and must never be logged.
type ServiceConfig struct {
	Env map[string]string
}

// envKeyPattern constrains service.env keys to UPPER_SNAKE_CASE identifiers.
var envKeyPattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

var reservedEnvKeys = map[string]bool{
	"PATH": true, "HOME": true, "XDG_CONFIG_HOME": true, "XDG_STATE_HOME": true,
}

type OTelConfig struct {
	Enabled        bool
	Endpoint       string
	Protocol       string
	ExportInterval time.Duration
	Read           OTelReadConfig
}

type OTelReadConfig struct {
	Mode         string
	Endpoint     string
	Organization string
	Username     string
	Password     string
	UsernameEnv  string
	PasswordEnv  string
	Lookback     time.Duration
}

type Account struct {
	Provider              string     `toml:"provider"`
	ID                    string     `toml:"id"`
	Enabled               *bool      `toml:"enabled"`
	ProviderAccountID     string     `toml:"provider_account_id"`
	AuthFile              string     `toml:"auth_file"`
	ClaudeCLIVersion      string     `toml:"claude_cli_version"`
	AntigravityCLIVersion string     `toml:"antigravity_cli_version"`
	ResetDetailsAfter     *time.Time `toml:"-"`
	CredentialsFile       string     `toml:"credentials_file"`
}

func (a Account) IsEnabled() bool {
	return a.Enabled == nil || *a.Enabled
}

// IsAccountDisabled reports whether an account was explicitly disabled in
// config (enabled = false). A disabled entry with an empty ID disables every
// account for that provider.
func (c Config) IsAccountDisabled(providerName, accountID string) bool {
	targetProvider := canonicalProviderName(providerName)
	targetID := strings.TrimSpace(accountID)
	check := func(list []Account) bool {
		for _, acct := range list {
			if acct.IsEnabled() {
				continue
			}
			if canonicalProviderName(acct.Provider) != targetProvider {
				continue
			}
			id := strings.TrimSpace(acct.ID)
			if id == "" || id == targetID {
				return true
			}
		}
		return false
	}
	return check(c.DisabledAccounts) || check(c.Accounts)
}

func canonicalProviderName(name string) string {
	switch p := strings.ToLower(strings.TrimSpace(name)); p {
	case "claude_code":
		return "claude"
	case "github_copilot":
		return "copilot"
	case "agy":
		return "antigravity"
	case "grok":
		return "xai"
	case "zhipuai", "zai-cn":
		return "zai-coding-cn"
	default:
		return p
	}
}

type fileConfig struct {
	PollInterval string                       `toml:"poll_interval"`
	HTTPTimeout  string                       `toml:"http_timeout"`
	DatabasePath string                       `toml:"database_path"`
	OTel         fileOTel                     `toml:"otel"`
	TUI          fileTUI                      `toml:"tui"`
	Service      fileService                  `toml:"service"`
	CreditGrants map[string][]fileCreditGrant `toml:"credit_grants"`
	Accounts     []Account                    `toml:"accounts"`
}

type fileService struct {
	Env map[string]string `toml:"env"`
}

type fileTUI struct {
	Theme string `toml:"theme"`
}

type fileOTel struct {
	Enabled        bool         `toml:"enabled"`
	Endpoint       string       `toml:"endpoint"`
	Protocol       string       `toml:"protocol"`
	ExportInterval string       `toml:"export_interval"`
	Read           fileOTelRead `toml:"read"`
}

type fileOTelRead struct {
	Mode         string `toml:"mode"`
	Endpoint     string `toml:"endpoint"`
	Organization string `toml:"organization"`
	Username     string `toml:"username"`
	Password     string `toml:"password"`
	UsernameEnv  string `toml:"username_env"`
	PasswordEnv  string `toml:"password_env"`
	Lookback     string `toml:"lookback"`
}

func Default() Config {
	return Config{
		PollInterval: DefaultPollInterval,
		HTTPTimeout:  DefaultHTTPTimeout,
		DatabasePath: DefaultDatabasePath(),
		OTel: OTelConfig{
			Endpoint:       "http://localhost:4318",
			Protocol:       "http/protobuf",
			ExportInterval: 60 * time.Second,
			Read: OTelReadConfig{
				Mode: "sqlite", Organization: "default",
				UsernameEnv: "OPENOBSERVE_USER", PasswordEnv: "OPENOBSERVE_PASSWORD",
				Lookback: 24 * time.Hour,
			},
		},
		TUI: TUIConfig{Theme: "auto"},
		Accounts: []Account{
			{Provider: "codex", ID: "codex-default"},
			{Provider: "claude", ID: "claude-default"},
			{Provider: "copilot", ID: "copilot-default"},
			{Provider: "antigravity", ID: "antigravity-default"},
			{Provider: "xai", ID: "xai-default"},
			{Provider: "zai", ID: "zai-default"},
		},
	}
}

func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		path = DefaultPath()
	}

	expanded, err := ExpandPath(path)
	if err != nil {
		return Config{}, err
	}

	data, err := os.ReadFile(expanded)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, writeDefaultFile(expanded)
	}
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	var fc fileConfig
	if err := toml.Unmarshal(data, &fc); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}

	if fc.PollInterval != "" {
		cfg.PollInterval, err = time.ParseDuration(fc.PollInterval)
		if err != nil {
			return Config{}, fmt.Errorf("parse poll_interval: %w", err)
		}
	}
	if fc.HTTPTimeout != "" {
		cfg.HTTPTimeout, err = time.ParseDuration(fc.HTTPTimeout)
		if err != nil {
			return Config{}, fmt.Errorf("parse http_timeout: %w", err)
		}
	}
	if fc.DatabasePath != "" {
		cfg.DatabasePath = fc.DatabasePath
	}
	cfg.DatabasePath, err = ExpandPath(cfg.DatabasePath)
	if err != nil {
		return Config{}, err
	}

	cfg.OTel.Enabled = fc.OTel.Enabled
	if fc.OTel.Endpoint != "" {
		cfg.OTel.Endpoint = fc.OTel.Endpoint
	}
	if fc.OTel.Protocol != "" {
		cfg.OTel.Protocol = fc.OTel.Protocol
	}
	if fc.OTel.ExportInterval != "" {
		cfg.OTel.ExportInterval, err = time.ParseDuration(fc.OTel.ExportInterval)
		if err != nil {
			return Config{}, fmt.Errorf("parse otel.export_interval: %w", err)
		}
	}
	if fc.OTel.Read.Mode != "" {
		cfg.OTel.Read.Mode = fc.OTel.Read.Mode
	}
	switch cfg.OTel.Read.Mode {
	case "sqlite", "auto", "openobserve":
	default:
		return Config{}, fmt.Errorf("invalid otel.read.mode %q; want sqlite, auto, or openobserve", cfg.OTel.Read.Mode)
	}
	if fc.OTel.Read.Endpoint != "" {
		cfg.OTel.Read.Endpoint = fc.OTel.Read.Endpoint
	}
	if fc.OTel.Read.Organization != "" {
		cfg.OTel.Read.Organization = fc.OTel.Read.Organization
	}
	if fc.OTel.Read.Username != "" {
		cfg.OTel.Read.Username = fc.OTel.Read.Username
	}
	if fc.OTel.Read.Password != "" {
		cfg.OTel.Read.Password = fc.OTel.Read.Password
	}
	if fc.OTel.Read.UsernameEnv != "" {
		cfg.OTel.Read.UsernameEnv = fc.OTel.Read.UsernameEnv
	}
	if fc.OTel.Read.PasswordEnv != "" {
		cfg.OTel.Read.PasswordEnv = fc.OTel.Read.PasswordEnv
	}
	if fc.OTel.Read.Lookback != "" {
		cfg.OTel.Read.Lookback, err = time.ParseDuration(fc.OTel.Read.Lookback)
		if err != nil {
			return Config{}, fmt.Errorf("parse otel.read.lookback: %w", err)
		}
		if cfg.OTel.Read.Lookback <= 0 {
			return Config{}, errors.New("otel.read.lookback must be positive")
		}
	}
	if fc.Accounts != nil {
		cfg.Accounts = make([]Account, 0, len(fc.Accounts))
		for _, acct := range fc.Accounts {
			if acct.IsEnabled() {
				cfg.Accounts = append(cfg.Accounts, acct)
			} else {
				cfg.DisabledAccounts = append(cfg.DisabledAccounts, acct)
			}
		}
	}
	if fc.TUI.Theme != "" {
		cfg.TUI.Theme = fc.TUI.Theme
	}
	switch cfg.TUI.Theme {
	case "auto", "dark", "light":
	default:
		return Config{}, fmt.Errorf("invalid tui.theme %q; want auto, dark, or light", cfg.TUI.Theme)
	}
	// The struct decoder omits empty tables. Preserve an empty [service.env]
	// section so daemon startup can still check config permissions.
	if fc.Service.Env == nil {
		var tables map[string]any
		if err := toml.Unmarshal(data, &tables); err != nil {
			return Config{}, fmt.Errorf("parse config: %w", err)
		}
		if service, ok := tables["service"].(map[string]any); ok {
			if _, exists := service["env"]; exists {
				fc.Service.Env = map[string]string{}
			}
		}
	}
	if fc.Service.Env != nil {
		cfg.Service.Env = make(map[string]string, len(fc.Service.Env))
		for key, value := range fc.Service.Env {
			if !envKeyPattern.MatchString(key) {
				return Config{}, fmt.Errorf("invalid service.env key %q; want UPPER_SNAKE_CASE", key)
			}
			if reservedEnvKeys[key] {
				return Config{}, fmt.Errorf("service.env %q is reserved and cannot be overridden", key)
			}
			if strings.TrimSpace(value) == "" {
				return Config{}, fmt.Errorf("service.env %q must not be empty", key)
			}
			cfg.Service.Env[key] = value
		}
	}

	cfg.CreditGrants, err = parseCreditGrants(fc.CreditGrants)
	if err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func DefaultPath() string {
	return filepath.Join(XDGConfigHome(), appDir, configFile)
}

func DefaultDatabasePath() string {
	return filepath.Join(XDGStateHome(), appDir, databaseFile)
}

func DefaultLogPath() string {
	return filepath.Join(XDGStateHome(), appDir, "token-burn.log")
}

func DefaultControlSocketPath() string {
	return filepath.Join(XDGStateHome(), appDir, controlSocketFile)
}

func XDGConfigHome() string {
	if value := os.Getenv("XDG_CONFIG_HOME"); value != "" {
		return value
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".config")
	}
	return filepath.Join("~", ".config")
}

func XDGStateHome() string {
	if value := os.Getenv("XDG_STATE_HOME"); value != "" {
		return value
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state")
	}
	return filepath.Join("~", ".local", "state")
}

func writeDefaultFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(defaultFileContents()), 0600); err != nil {
		return fmt.Errorf("write default config: %w", err)
	}
	return nil
}

func ExpandPath(path string) (string, error) {
	if path == "" || path[0] != '~' {
		return path, nil
	}
	if len(path) > 1 && path[1] != '/' {
		return "", fmt.Errorf("unsupported home path %q", path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	if len(path) == 1 {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

func defaultFileContents() string {
	return fmt.Sprintf(`poll_interval = "5m"
http_timeout = "15s"
database_path = %q

# Optional manual credit expiry, shared by accounts for this provider.
# [credit_grants]
# codex = [{ label = "Pro promo", amount = 62500, expires_at = "2026-12-31" }]

[otel]
enabled = false
endpoint = "http://localhost:4318"
protocol = "http/protobuf"
export_interval = "60s"

[tui]
theme = "auto"

# [service.env]
# Environment defaults read at runtime from config.toml, before provider startup.
# Existing process environment variables win, even when empty. The service unit
# no longer carries these values. Keep config.toml mode 0600 for secrets;
# the daemon warns if this section is present in a group/world-readable file.
# Restart the daemon after changes, e.g. for the Antigravity CLI OAuth client:
# TOKEN_BURN_ANTIGRAVITY_OAUTH_CLIENT_ID = "..."
# TOKEN_BURN_ANTIGRAVITY_OAUTH_CLIENT_SECRET = "..."

[otel.read]
mode = "sqlite"
endpoint = ""
organization = "default"
username = ""
password = ""
username_env = "OPENOBSERVE_USER"
password_env = "OPENOBSERVE_PASSWORD"
lookback = "24h"

[[accounts]]
provider = "codex"
id = "codex-default"

[[accounts]]
provider = "claude"
id = "claude-default"

[[accounts]]
provider = "copilot"
id = "copilot-default"

[[accounts]]
provider = "antigravity"
id = "antigravity-default"

[[accounts]]
provider = "xai"
id = "xai-default"
# enabled = false

[[accounts]]
provider = "zai"
id = "zai-default"
# enabled = false
`, DefaultDatabasePath())
}
