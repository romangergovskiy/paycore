package config

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

// testJWTSecret is 32 ASCII bytes. testCursorKey is the decoded AES-256 key;
// testCursorSecretB64 is its standard Base64 env value. Not production secrets.
const (
	testJWTSecret = "0123456789abcdef0123456789abcdef"
	testCursorKey = "paycore-accounts-cursor-secret!!"
)

func testCursorSecretB64() string {
	return base64.StdEncoding.EncodeToString([]byte(testCursorKey))
}

func withRequiredSecrets(env ...string) []string {
	return append(append([]string{}, env...),
		varAuthJWTSecret+"="+testJWTSecret,
		varAccountsCursorSecret+"="+testCursorSecretB64(),
	)
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(withRequiredSecrets())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Env: EnvLocal,
		HTTP: HTTP{
			Addr:              ":8080",
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       60 * time.Second,
			RequestTimeout:    5 * time.Second,
			MaxBodyBytes:      1 << 20,
		},
		Log: Log{Level: slog.LevelInfo, Format: LogFormatText},
		Postgres: Postgres{
			MaxConns:         10,
			MinConns:         1,
			MaxConnLifetime:  30 * time.Minute,
			MaxConnIdleTime:  5 * time.Minute,
			LockTimeout:      3 * time.Second,
			StatementTimeout: 5 * time.Second,
		},
		Auth:            Auth{JWTSecret: testJWTSecret},
		Accounts:        Accounts{CursorSecret: testCursorKey},
		Checkout:        Checkout{SessionTTL: 30 * time.Minute, HoldTTL: 168 * time.Hour},
		ShutdownTimeout: 20 * time.Second,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("defaults:\n got %+v\nwant %+v", cfg, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(withRequiredSecrets(
		"PAYCORE_ENV=production",
		"PAYCORE_HTTP_ADDR=127.0.0.1:9000",
		"PAYCORE_HTTP_REQUEST_TIMEOUT=2s",
		"PAYCORE_HTTP_WRITE_TIMEOUT=3s",
		"PAYCORE_HTTP_MAX_BODY_BYTES=2048",
		"PAYCORE_SHUTDOWN_TIMEOUT=1m",
		"PAYCORE_LOG_LEVEL=debug",
		"PAYCORE_SIMULATOR_ENABLED=true",
		"HOME=/ignored",
	))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Env != EnvProduction || cfg.HTTP.Addr != "127.0.0.1:9000" ||
		cfg.HTTP.RequestTimeout != 2*time.Second || cfg.HTTP.WriteTimeout != 3*time.Second ||
		cfg.HTTP.MaxBodyBytes != 2048 || cfg.ShutdownTimeout != time.Minute ||
		cfg.Log.Level != slog.LevelDebug || !cfg.SimulatorEnabled {
		t.Errorf("overrides not applied: %+v", cfg)
	}
	if cfg.Log.Format != LogFormatJSON {
		t.Errorf("log format outside local = %q, want json", cfg.Log.Format)
	}
}

func TestLoadReportsAllErrors(t *testing.T) {
	_, err := Load(withRequiredSecrets(
		"PAYCORE_ENV=staging",
		"PAYCORE_HTTP_ADDR=8080",
		"PAYCORE_HTTP_READ_TIMEOUT=-1s",
		"PAYCORE_HTTP_MAX_BODY_BYTES=lots",
		"PAYCORE_LOG_LEVEL=loud",
		"PAYCORE_LOG_FORMAT=xml",
		"PAYCORE_HTTP_ADRR=:1",
	))
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	for _, name := range []string{
		"PAYCORE_ENV", "PAYCORE_HTTP_ADDR:", "PAYCORE_HTTP_READ_TIMEOUT",
		"PAYCORE_HTTP_MAX_BODY_BYTES", "PAYCORE_LOG_LEVEL", "PAYCORE_LOG_FORMAT",
		"PAYCORE_HTTP_ADRR: unknown variable",
	} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not mention %s:\n%v", name, err)
		}
	}
}

func TestLoadPostgresDSN(t *testing.T) {
	cfg, err := Load(withRequiredSecrets(
		"PAYCORE_POSTGRES_DSN=postgres://paycore_app:secret@127.0.0.1:5432/paycore?sslmode=disable",
		"PAYCORE_POSTGRES_MAX_CONNS=4",
		"PAYCORE_POSTGRES_MIN_CONNS=0",
	))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Postgres.DSN == "" || cfg.Postgres.MaxConns != 4 || cfg.Postgres.MinConns != 0 {
		t.Errorf("postgres: %+v", cfg.Postgres)
	}

	_, err = Load(withRequiredSecrets("PAYCORE_POSTGRES_DSN=localhost:5432"))
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "PAYCORE_POSTGRES_DSN") {
		t.Fatalf("err = %v, want invalid DSN", err)
	}
}

func TestLoadWriteTimeoutMustExceedRequestTimeout(t *testing.T) {
	_, err := Load(withRequiredSecrets("PAYCORE_HTTP_REQUEST_TIMEOUT=10s", "PAYCORE_HTTP_WRITE_TIMEOUT=10s"))
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "PAYCORE_HTTP_WRITE_TIMEOUT") {
		t.Fatalf("err = %v, want write timeout error", err)
	}
}

func TestLoadJWTSecret(t *testing.T) {
	b64 := testCursorSecretB64()
	_, err := Load([]string{varAccountsCursorSecret + "=" + b64})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), varAuthJWTSecret) {
		t.Fatalf("missing JWT secret: %v", err)
	}
	if strings.Contains(err.Error(), testJWTSecret) || strings.Contains(err.Error(), b64) || strings.Contains(err.Error(), testCursorKey) {
		t.Error("error leaked a secret value")
	}

	_, err = Load([]string{varAuthJWTSecret + "=", varAccountsCursorSecret + "=" + b64})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), varAuthJWTSecret) {
		t.Fatalf("empty JWT secret: %v", err)
	}

	_, err = Load([]string{varAuthJWTSecret + "=" + testJWTSecret[:31], varAccountsCursorSecret + "=" + b64})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), varAuthJWTSecret) {
		t.Fatalf("31-byte JWT secret: %v", err)
	}

	cfg, err := Load([]string{varAuthJWTSecret + "=" + testJWTSecret, varAccountsCursorSecret + "=" + b64})
	if err != nil {
		t.Fatalf("32-byte secrets: %v", err)
	}
	if cfg.Auth.JWTSecret != testJWTSecret {
		t.Errorf("JWTSecret not stored")
	}

	_, err = Load([]string{varAuthJWTSecret + "=" + testJWTSecret, varAccountsCursorSecret + "=" + b64, "PAYCORE_AUTH_ISSUER=other"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "PAYCORE_AUTH_ISSUER: unknown variable") {
		t.Fatalf("unknown AUTH var: %v", err)
	}
}

func TestLoadCursorSecret(t *testing.T) {
	b64 := testCursorSecretB64()
	_, err := Load([]string{varAuthJWTSecret + "=" + testJWTSecret})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), varAccountsCursorSecret) {
		t.Fatalf("missing cursor secret: %v", err)
	}
	if strings.Contains(err.Error(), testJWTSecret) || strings.Contains(err.Error(), b64) || strings.Contains(err.Error(), testCursorKey) {
		t.Error("error leaked a secret value")
	}

	_, err = Load([]string{varAuthJWTSecret + "=" + testJWTSecret, varAccountsCursorSecret + "="})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), varAccountsCursorSecret) {
		t.Fatalf("empty cursor secret: %v", err)
	}

	_, err = Load([]string{varAuthJWTSecret + "=" + testJWTSecret, varAccountsCursorSecret + "=" + "not-base64!!!"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), varAccountsCursorSecret) {
		t.Fatalf("invalid Base64: %v", err)
	}

	short := base64.StdEncoding.EncodeToString([]byte(testCursorKey[:31]))
	_, err = Load([]string{varAuthJWTSecret + "=" + testJWTSecret, varAccountsCursorSecret + "=" + short})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), varAccountsCursorSecret) {
		t.Fatalf("31-byte cursor key: %v", err)
	}
	if strings.Contains(err.Error(), short) || strings.Contains(err.Error(), testCursorKey) {
		t.Error("error leaked a secret value")
	}

	long := base64.StdEncoding.EncodeToString([]byte(testCursorKey + "x"))
	_, err = Load([]string{varAuthJWTSecret + "=" + testJWTSecret, varAccountsCursorSecret + "=" + long})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), varAccountsCursorSecret) {
		t.Fatalf("33-byte cursor key: %v", err)
	}

	cfg, err := Load([]string{varAuthJWTSecret + "=" + testJWTSecret, varAccountsCursorSecret + "=" + b64})
	if err != nil {
		t.Fatalf("32-byte cursor secret: %v", err)
	}
	if cfg.Accounts.CursorSecret != testCursorKey {
		t.Errorf("CursorSecret not stored decoded")
	}
	if len(cfg.Accounts.CursorSecret) != cursorKeyBytes {
		t.Errorf("decoded key len %d", len(cfg.Accounts.CursorSecret))
	}
	if cfg.Accounts.CursorSecret == cfg.Auth.JWTSecret {
		t.Fatal("cursor secret must not be the JWT secret")
	}
}

func TestLoadRejectsBootstrapAdminVars(t *testing.T) {
	password := "twelvechars!"
	_, err := Load(withRequiredSecrets(
		"PAYCORE_BOOTSTRAP_ADMIN_EMAIL=a@b.c",
		"PAYCORE_BOOTSTRAP_ADMIN_PASSWORD="+password,
	))
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	for _, name := range []string{
		"PAYCORE_BOOTSTRAP_ADMIN_EMAIL: unknown variable",
		"PAYCORE_BOOTSTRAP_ADMIN_PASSWORD: unknown variable",
	} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not mention %s:\n%v", name, err)
		}
	}
	if strings.Contains(err.Error(), password) {
		t.Fatal("error leaked bootstrap password")
	}
}

func TestCheckoutKeys(t *testing.T) {
	encode := func(v byte) string { return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(string(v), 32))) }
	good := varCheckoutKeys + "=2:" + encode('b') + ",1:" + encode('a')
	cfg, err := Load(withRequiredSecrets(good))
	if err != nil || cfg.Checkout.Active != 2 || cfg.Checkout.Keys[1][0] != 'a' || cfg.Checkout.Keys[2][0] != 'b' {
		t.Fatalf("valid versioned checkout keyring was rejected")
	}
	for _, raw := range []string{"1:" + encode('a') + ",1:" + encode('b'), "1:" + encode('a') + ",2:" + encode('a'), "0:" + encode('a'),
		"1:" + testCursorSecretB64(), "1:" + base64.StdEncoding.EncodeToString([]byte(testJWTSecret)),
		"1:" + encode(0), "1:invalid-secret-for-test", "1:" + encode('a') + ",", "2147483648:" + encode('a')} {
		if _, err := Load(withRequiredSecrets(varCheckoutKeys + "=" + raw)); !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), raw) {
			t.Fatal("bad checkout keyring was accepted or its content appeared in an error")
		}
	}
}

func TestCheckoutTTL(t *testing.T) {
	cfg, err := Load(withRequiredSecrets(varCheckoutSessionTTL+"=45m", varCheckoutHoldTTL+"=48h"))
	if err != nil || cfg.Checkout.SessionTTL != 45*time.Minute || cfg.Checkout.HoldTTL != 48*time.Hour {
		t.Fatalf("checkout TTL overrides: session=%v hold=%v err=%v", cfg.Checkout.SessionTTL, cfg.Checkout.HoldTTL, err)
	}
	for _, name := range []string{varCheckoutSessionTTL, varCheckoutHoldTTL} {
		for _, raw := range []string{"0s", "-1s", "1ms", "invalid"} {
			_, err := Load(withRequiredSecrets(name + "=" + raw))
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%s: expected configuration error, got %v", name, raw, err)
			}
		}
	}
}
