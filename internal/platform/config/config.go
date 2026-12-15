// Package config loads the service configuration from PAYCORE_* environment
// variables. Most variables are optional and have a default. PAYCORE_AUTH_JWT_SECRET
// (≥ 32 bytes) and PAYCORE_ACCOUNTS_CURSOR_SECRET (standard Base64 of exactly
// 32 bytes) are required. Invalid values and unknown PAYCORE_* names are
// reported together and wrap ErrInvalid.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const prefix = "PAYCORE_"

// ErrInvalid is wrapped by every error returned from Load.
var ErrInvalid = errors.New("invalid configuration")

type Env string

const (
	EnvLocal      Env = "local"
	EnvTest       Env = "test"
	EnvProduction Env = "production"
)

type LogFormat string

const (
	LogFormatText LogFormat = "text"
	LogFormatJSON LogFormat = "json"
)

type Config struct {
	Env              Env
	HTTP             HTTP
	Log              Log
	Postgres         Postgres
	Auth             Auth
	Accounts         Accounts
	Checkout         Checkout
	SimulatorEnabled bool
	ShutdownTimeout  time.Duration
}

// Auth holds Identity/Auth runtime settings. Issuer and token TTLs are
// D-41 constants in authcrypto/domain, not environment variables.
type Auth struct {
	JWTSecret string
}

// Accounts holds Accounts HTTP transport settings. CursorSecret is the
// decoded AES-256 key (exactly 32 bytes), not the JWT secret.
type Accounts struct {
	CursorSecret string
}

// Checkout is disabled when no dedicated keyring is configured.
type Checkout struct {
	Active     int
	Keys       map[int][32]byte
	SessionTTL time.Duration
	HoldTTL    time.Duration
}

const (
	DefaultCheckoutSessionTTL = 30 * time.Minute
	DefaultCheckoutHoldTTL    = 7 * 24 * time.Hour
)

// Postgres holds pool and DSN settings. The API uses DSN (paycore_app).
// MigrateDSN, AdminDSN and ReadonlyDSN are for cmd/migrate and tests.
type Postgres struct {
	DSN              string
	MigrateDSN       string
	AdminDSN         string
	ReadonlyDSN      string
	MaxConns         int32
	MinConns         int32
	MaxConnLifetime  time.Duration
	MaxConnIdleTime  time.Duration
	LockTimeout      time.Duration
	StatementTimeout time.Duration
}

type HTTP struct {
	Addr              string
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	// RequestTimeout is the deadline of every request context
	// (docs/database/concurrency.md §10).
	RequestTimeout time.Duration
	MaxBodyBytes   int64
}

type Log struct {
	Level  slog.Level
	Format LogFormat
}

const (
	varSimulatorEnabled     = prefix + "SIMULATOR_ENABLED"
	varEnv                  = prefix + "ENV"
	varHTTPAddr             = prefix + "HTTP_ADDR"
	varHTTPReadHeader       = prefix + "HTTP_READ_HEADER_TIMEOUT"
	varHTTPRead             = prefix + "HTTP_READ_TIMEOUT"
	varHTTPWrite            = prefix + "HTTP_WRITE_TIMEOUT"
	varHTTPIdle             = prefix + "HTTP_IDLE_TIMEOUT"
	varHTTPRequest          = prefix + "HTTP_REQUEST_TIMEOUT"
	varHTTPMaxBodyBytes     = prefix + "HTTP_MAX_BODY_BYTES"
	varShutdownTimeout      = prefix + "SHUTDOWN_TIMEOUT"
	varLogLevel             = prefix + "LOG_LEVEL"
	varLogFormat            = prefix + "LOG_FORMAT"
	varPostgresDSN          = prefix + "POSTGRES_DSN"
	varPostgresMigrate      = prefix + "POSTGRES_MIGRATE_DSN"
	varPostgresAdmin        = prefix + "POSTGRES_ADMIN_DSN"
	varPostgresReadonly     = prefix + "POSTGRES_READONLY_DSN"
	varPostgresMaxConns     = prefix + "POSTGRES_MAX_CONNS"
	varPostgresMinConns     = prefix + "POSTGRES_MIN_CONNS"
	varPostgresLifetime     = prefix + "POSTGRES_MAX_CONN_LIFETIME"
	varPostgresIdle         = prefix + "POSTGRES_MAX_CONN_IDLE_TIME"
	varPostgresLock         = prefix + "POSTGRES_LOCK_TIMEOUT"
	varPostgresStmt         = prefix + "POSTGRES_STATEMENT_TIMEOUT"
	varAuthJWTSecret        = prefix + "AUTH_JWT_SECRET"
	varAccountsCursorSecret = prefix + "ACCOUNTS_CURSOR_SECRET"
	varCheckoutKeys         = prefix + "CHECKOUT_KEYS"
	varCheckoutSessionTTL   = prefix + "CHECKOUT_SESSION_TTL"
	varCheckoutHoldTTL      = prefix + "CHECKOUT_HOLD_TTL"
)

const (
	secretMinBytes = 32
	cursorKeyBytes = 32
)

var known = []string{
	varEnv, varHTTPAddr, varHTTPReadHeader, varHTTPRead, varHTTPWrite, varHTTPIdle,
	varHTTPRequest, varHTTPMaxBodyBytes, varShutdownTimeout, varLogLevel, varLogFormat,
	varPostgresDSN, varPostgresMigrate, varPostgresAdmin, varPostgresReadonly,
	varPostgresMaxConns, varPostgresMinConns, varPostgresLifetime, varPostgresIdle,
	varPostgresLock, varPostgresStmt, varAuthJWTSecret, varAccountsCursorSecret, varSimulatorEnabled, varCheckoutKeys,
	varCheckoutSessionTTL, varCheckoutHoldTTL,
}

// Load builds a Config from environ, given in the os.Environ "KEY=value" form.
func Load(environ []string) (Config, error) {
	vars := make(map[string]string, len(environ))
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}

	p := parser{vars: vars}
	cfg := Config{
		Env:              Env(p.str(varEnv, string(EnvLocal))),
		SimulatorEnabled: p.boolean(varSimulatorEnabled),
		HTTP: HTTP{
			Addr:              p.str(varHTTPAddr, ":8080"),
			ReadHeaderTimeout: p.duration(varHTTPReadHeader, 5*time.Second),
			ReadTimeout:       p.duration(varHTTPRead, 10*time.Second),
			WriteTimeout:      p.duration(varHTTPWrite, 10*time.Second),
			IdleTimeout:       p.duration(varHTTPIdle, 60*time.Second),
			RequestTimeout:    p.duration(varHTTPRequest, 5*time.Second),
			MaxBodyBytes:      p.positiveInt(varHTTPMaxBodyBytes, 1<<20),
		},
		ShutdownTimeout: p.duration(varShutdownTimeout, 20*time.Second),
		Log: Log{
			Level: p.level(varLogLevel, slog.LevelInfo),
		},
		Postgres: Postgres{
			DSN:              p.dsn(varPostgresDSN),
			MigrateDSN:       p.dsn(varPostgresMigrate),
			AdminDSN:         p.dsn(varPostgresAdmin),
			ReadonlyDSN:      p.dsn(varPostgresReadonly),
			MaxConns:         int32(p.positiveInt(varPostgresMaxConns, 10)),
			MinConns:         int32(p.nonNegativeInt(varPostgresMinConns, 1)),
			MaxConnLifetime:  p.duration(varPostgresLifetime, 30*time.Minute),
			MaxConnIdleTime:  p.duration(varPostgresIdle, 5*time.Minute),
			LockTimeout:      p.duration(varPostgresLock, 3*time.Second),
			StatementTimeout: p.duration(varPostgresStmt, 5*time.Second),
		},
	}

	switch cfg.Env {
	case EnvLocal, EnvTest, EnvProduction:
	default:
		p.fail(varEnv, "must be one of local, test, production")
	}

	defaultFormat := LogFormatJSON
	if cfg.Env == EnvLocal {
		defaultFormat = LogFormatText
	}
	cfg.Log.Format = LogFormat(p.str(varLogFormat, string(defaultFormat)))
	if cfg.Log.Format != LogFormatText && cfg.Log.Format != LogFormatJSON {
		p.fail(varLogFormat, "must be text or json")
	}

	if _, _, err := net.SplitHostPort(cfg.HTTP.Addr); err != nil {
		p.fail(varHTTPAddr, "must be host:port, e.g. :8080")
	}
	// The write timeout must leave room to send the error response after the
	// request deadline fires.
	if cfg.HTTP.WriteTimeout > 0 && cfg.HTTP.RequestTimeout > 0 && cfg.HTTP.WriteTimeout <= cfg.HTTP.RequestTimeout {
		p.fail(varHTTPWrite, "must be greater than "+varHTTPRequest)
	}
	if cfg.Postgres.MinConns > cfg.Postgres.MaxConns {
		p.fail(varPostgresMinConns, "must be less than or equal to "+varPostgresMaxConns)
	}

	cfg.Auth.JWTSecret = p.str(varAuthJWTSecret, "")
	if len(cfg.Auth.JWTSecret) < secretMinBytes {
		p.fail(varAuthJWTSecret, fmt.Sprintf("must be at least %d bytes", secretMinBytes))
	}
	cfg.Accounts.CursorSecret = p.cursorKey(varAccountsCursorSecret)
	cfg.Checkout = p.checkoutKeys(cfg.Auth.JWTSecret, cfg.Accounts.CursorSecret)
	cfg.Checkout.SessionTTL = p.checkoutTTL(varCheckoutSessionTTL, DefaultCheckoutSessionTTL)
	cfg.Checkout.HoldTTL = p.checkoutTTL(varCheckoutHoldTTL, DefaultCheckoutHoldTTL)

	var unknown []string
	for k := range vars {
		if strings.HasPrefix(k, prefix) && !slices.Contains(known, k) {
			unknown = append(unknown, k)
		}
	}
	slices.Sort(unknown)
	for _, k := range unknown {
		p.fail(k, "unknown variable")
	}

	if len(p.errs) > 0 {
		return Config{}, fmt.Errorf("%w:\n%w", ErrInvalid, errors.Join(p.errs...))
	}
	return cfg, nil
}

type parser struct {
	vars map[string]string
	errs []error
}

func (p *parser) fail(name, reason string) {
	p.errs = append(p.errs, fmt.Errorf("%s: %s", name, reason))
}

func (p *parser) str(name, def string) string {
	if v, ok := p.vars[name]; ok && v != "" {
		return v
	}
	return def
}

func (p *parser) cursorKey(name string) string {
	raw := strings.TrimSpace(p.str(name, ""))
	if raw == "" {
		p.fail(name, fmt.Sprintf("must be standard Base64 of exactly %d bytes", cursorKeyBytes))
		return ""
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(key) != cursorKeyBytes {
		p.fail(name, fmt.Sprintf("must be standard Base64 of exactly %d bytes", cursorKeyBytes))
		return ""
	}
	return string(key)
}

func (p *parser) checkoutKeys(jwtSecret, cursorSecret string) Checkout {
	raw := p.str(varCheckoutKeys, "")
	if raw == "" {
		return Checkout{}
	}
	cfg := Checkout{Keys: make(map[int][32]byte)}
	for i, entry := range strings.Split(raw, ",") {
		version, secret, ok := strings.Cut(entry, ":")
		v, verErr := strconv.ParseInt(version, 10, 32)
		k, keyErr := base64.StdEncoding.Strict().DecodeString(secret)
		if !ok || verErr != nil || v <= 0 || strconv.FormatInt(v, 10) != version ||
			keyErr != nil || len(k) != 32 || base64.StdEncoding.EncodeToString(k) != secret {
			p.fail(varCheckoutKeys, "must contain version:Base64-key entries with positive unique versions and 32-byte keys")
			return Checkout{}
		}
		key := [32]byte(k)
		if _, exists := cfg.Keys[int(v)]; exists || key == [32]byte{} || string(k) == jwtSecret || string(k) == cursorSecret {
			p.fail(varCheckoutKeys, "must use unique versions and nonzero keys distinct from JWT and cursor secrets")
			return Checkout{}
		}
		for _, existing := range cfg.Keys {
			if key == existing {
				p.fail(varCheckoutKeys, "must use a different key for each version")
				return Checkout{}
			}
		}
		cfg.Keys[int(v)] = key
		if i == 0 {
			cfg.Active = int(v)
		}
	}
	return cfg
}

func (p *parser) checkoutTTL(name string, fallback time.Duration) time.Duration {
	d := p.duration(name, fallback)
	if d > 0 && d < time.Second {
		p.fail(name, "must be at least 1s")
	}
	return d
}

func (p *parser) duration(name string, def time.Duration) time.Duration {
	v, ok := p.vars[name]
	if !ok || v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		p.fail(name, fmt.Sprintf("must be a positive duration such as 5s, got %q", v))
		return 0
	}
	return d
}

func (p *parser) dsn(name string) string {
	v := p.str(name, "")
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		p.fail(name, "must be a postgres:// URL with host, e.g. postgres://paycore_app:pass@127.0.0.1:5432/paycore")
		return v
	}
	return v
}

func (p *parser) nonNegativeInt(name string, def int64) int64 {
	v, ok := p.vars[name]
	if !ok || v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		p.fail(name, fmt.Sprintf("must be a non-negative integer, got %q", v))
		return 0
	}
	return n
}

func (p *parser) positiveInt(name string, def int64) int64 {
	v, ok := p.vars[name]
	if !ok || v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		p.fail(name, fmt.Sprintf("must be a positive integer, got %q", v))
		return 0
	}
	return n
}

func (p *parser) level(name string, def slog.Level) slog.Level {
	v, ok := p.vars[name]
	if !ok || v == "" {
		return def
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(v)); err != nil {
		p.fail(name, fmt.Sprintf("must be debug, info, warn or error, got %q", v))
		return def
	}
	return l
}

func (p *parser) boolean(name string) bool {
	switch p.str(name, "false") {
	case "false":
		return false
	case "true":
		return true
	default:
		p.fail(name, "must be true or false")
		return false
	}
}
