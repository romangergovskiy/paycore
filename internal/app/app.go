// Package app wires the service together and owns its lifecycle: load
// configuration, start the HTTP server, and shut down gracefully when ctx is
// cancelled.
package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"

	"github.com/jackc/pgx/v5/pgxpool"

	accountsapp "github.com/romangergovskiy/paycore/internal/accounts/application"
	accountshttp "github.com/romangergovskiy/paycore/internal/accounts/http"
	"github.com/romangergovskiy/paycore/internal/auth/application"
	authhttp "github.com/romangergovskiy/paycore/internal/auth/http"
	merchantshttp "github.com/romangergovskiy/paycore/internal/merchants/http"
	"github.com/romangergovskiy/paycore/internal/payments"
	paymentshttp "github.com/romangergovskiy/paycore/internal/payments/http"
	"github.com/romangergovskiy/paycore/internal/platform/authcrypto"
	"github.com/romangergovskiy/paycore/internal/platform/config"
	"github.com/romangergovskiy/paycore/internal/platform/httpserver"
	"github.com/romangergovskiy/paycore/internal/platform/logging"
	"github.com/romangergovskiy/paycore/internal/platform/postgres"
	simulatorhttp "github.com/romangergovskiy/paycore/internal/simulator/http"
	transfershttp "github.com/romangergovskiy/paycore/internal/transfers/http"
)

// authRuntime is the Identity/Auth composition root.
type authRuntime struct {
	uow    application.UnitOfWork
	svc    application.Service // hasher, issuer, signer, clock; stores come from uow
	read   application.Service // Users/Sessions/Roles on the pool for ValidateSession
	parser httpserver.AccessParser
}

func newAuthRuntime(pool *pgxpool.Pool, jwtSecret string) (*authRuntime, error) {
	if pool == nil {
		return nil, nil
	}
	signer, err := authcrypto.NewHS256([]byte(jwtSecret))
	if err != nil {
		return nil, err
	}
	base := application.Service{
		Hasher: authcrypto.NewArgon2idHasher(),
		Issuer: authcrypto.NewOpaqueRefresh(),
		Access: signer,
		Clock:  authcrypto.NewSystemClock(),
	}
	read := base
	read.Users = postgres.NewAuthUsers(pool)
	read.Sessions = postgres.NewAuthSessions(pool)
	read.Roles = postgres.NewAuthRoles(pool)
	return &authRuntime{
		uow:    postgres.NewAuthUoW(pool),
		svc:    base,
		read:   read,
		parser: signer,
	}, nil
}

// Version is set at build time with -ldflags "-X .../internal/app.Version=...".
var Version = "dev"

// Run blocks until ctx is cancelled or the server fails. Configuration errors
// wrap config.ErrInvalid.
func Run(ctx context.Context, environ []string, logOut io.Writer) error {
	cfg, err := config.Load(environ)
	if err != nil {
		return err
	}
	if cfg.Env == config.EnvProduction && cfg.Postgres.DSN == "" {
		return fmt.Errorf("%w: PAYCORE_POSTGRES_DSN is required in production", config.ErrInvalid)
	}

	log := logging.New(logOut, logging.Format(cfg.Log.Format), cfg.Log.Level).With(
		slog.String("service", "paycore-api"),
		slog.String("env", string(cfg.Env)),
		slog.String("version", Version),
	)
	slog.SetDefault(log)

	pool, err := postgres.Open(ctx, cfg.Postgres)
	if err != nil {
		return err
	}
	if pool != nil {
		defer pool.Close()
		log.Info("postgres connected", slog.String("dsn", postgres.RedactDSN(cfg.Postgres.DSN)))
	}

	auth, err := newAuthRuntime(pool, cfg.Auth.JWTSecret)
	if err != nil {
		return err
	}

	var cursors *accountshttp.CursorCodec
	if auth != nil {
		cursors, err = accountshttp.NewCursorCodec([]byte(cfg.Accounts.CursorSecret))
		if err != nil {
			return err
		}
	}

	var checkoutTokens payments.CheckoutTokens
	if cfg.Checkout.Active != 0 {
		checkoutTokens, err = payments.NewCheckoutTokens(cfg.Checkout.Active, cfg.Checkout.Keys)
		if err != nil {
			return err
		}
	}

	ln, err := net.Listen("tcp", cfg.HTTP.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.HTTP.Addr, err)
	}
	srv := httpserver.New(cfg.HTTP, log)
	if pool != nil {
		srv.SetReadyCheck(pool.Ping)
	}
	if auth != nil {
		authhttp.Mount(srv, authhttp.Compose(auth.uow, postgres.LogoutRefreshRetry(auth.uow), auth.svc, auth.parser, auth.read))
		accountshttp.Mount(srv, accountshttp.New(accountsapp.Service{
			Store:      postgres.NewAccounts(pool),
			Balances:   postgres.NewAccountBalances(pool),
			Statements: postgres.NewAccountStatements(pool),
		}, auth.parser, auth.read, cursors))
		accountshttp.MountOpen(srv, auth.parser, auth.read, postgres.NewAccountOpenWriter(pool))
		accountshttp.MountAdminStatus(srv, auth.parser, auth.read, postgres.NewAccountStatusWriter(pool))
		transfershttp.Mount(srv, auth.parser, auth.read, postgres.NewTransferWriter(pool), postgres.NewTransferReader(pool))
		merchantshttp.Mount(srv, auth.parser, auth.read,
			postgres.NewMerchantWriter(pool), postgres.NewMerchantReader(pool),
			postgres.NewMerchantKeyIssuer(pool), postgres.NewMerchantKeyRevoker(pool))
		merchantshttp.MountPayout(srv, auth.parser, auth.read, postgres.NewPayoutWriter(pool))
		if checkoutTokens.ActiveVersion() != 0 {
			paymentshttp.Mount(srv, auth.parser, auth.read, paymentshttp.Endpoints{
				Authorize: postgres.NewPaymentKeyAuthorizer(pool),
				Create:    postgres.NewPaymentCreator(pool, checkoutTokens, cfg.Checkout.SessionTTL),
				Get:       postgres.NewPaymentReader(pool),
				Checkout:  postgres.NewCheckoutReader(pool),
				Confirm:   postgres.NewPaymentConfirmer(pool, cfg.Checkout.HoldTTL),
				Refund:    postgres.NewPaymentRefunder(pool),
				Capture:   postgres.NewPaymentCapturer(pool),
				Cancel:    postgres.NewPaymentCanceller(pool),
			})
		}
		if cfg.SimulatorEnabled {
			simulatorhttp.Mount(srv, auth.parser, auth.read, postgres.NewSimulatorTopupWriter(pool))
		}
		log.Info("auth runtime ready")
	}

	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	log.Info("http server started", slog.String("addr", ln.Addr().String()))

	select {
	case err := <-served:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	log.Info("shutdown started", slog.Duration("timeout", cfg.ShutdownTimeout))
	srv.SetReady(false)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	if err := <-served; err != nil {
		return fmt.Errorf("http server: %w", err)
	}

	log.Info("shutdown complete")
	return nil
}
