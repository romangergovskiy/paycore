package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/romangergovskiy/paycore/internal/accounts/application"
	"github.com/romangergovskiy/paycore/internal/accounts/domain"
	"github.com/romangergovskiy/paycore/internal/platform/idempotency"
	"github.com/romangergovskiy/paycore/internal/platform/outbox"
	"github.com/romangergovskiy/paycore/pkg/money"
)

type accountOpenStore struct {
	*Accounts
	key string
}

func (s accountOpenStore) Create(ctx context.Context, acc domain.Account) error {
	return s.create(ctx, acc, &s.key)
}

// NewAccountOpenWriter shares one Tx between the HTTP key, the durable
// per-owner key, the Accounts service, its ledger gateway, and the outbox.
func NewAccountOpenWriter(db beginner) application.WriteOpen {
	return func(ctx context.Context, cmd domain.OpenCommand, req idempotency.Request, reply application.OpenReply) (idempotency.Result, error) {
		const maxNumberAttempts = 4
		for attempt := 0; attempt < maxNumberAttempts; attempt++ {
			result, err := openAccountWithKey(ctx, db, cmd, req, reply)
			if !uniqueConstraint(err, "uq_accounts_account_number") {
				return result, err
			}
		}
		return idempotency.Result{}, errors.New("account open: could not allocate a unique account number")
	}
}

func openAccountWithKey(ctx context.Context, db beginner, cmd domain.OpenCommand, req idempotency.Request, reply application.OpenReply) (idempotency.Result, error) {
	var result idempotency.Result
	err := RetryTx(ctx, db, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		result, err = ExecuteIdempotent(ctx, tx, req, func(ctx context.Context) (idempotency.Response, error) {
			if cmd.Currency != money.RUB {
				return reply(domain.Account{}, domain.ErrCurrencyNotSupported)
			}
			cmd.AccountNumber, err = application.NewAccountNumber()
			if err != nil {
				return idempotency.Response{}, err
			}
			store := accountOpenStore{Accounts: NewAccounts(tx), key: req.Key}
			opened, err := (application.Service{Store: store, Opener: NewLedger(tx)}).Open(ctx, cmd)
			if err != nil {
				if uniqueConstraint(err, "uq_accounts_user_open_key") {
					return idempotency.Response{}, idempotency.ErrKeyReused
				}
				return idempotency.Response{}, err
			}
			acc, err := store.Get(ctx, opened.Account.ID)
			if err != nil {
				return idempotency.Response{}, err
			}
			payload, err := json.Marshal(struct {
				AccountID string `json:"account_id"`
			}{AccountID: acc.ID.String()})
			if err != nil {
				return idempotency.Response{}, err
			}
			if _, err := InsertOutboxEvent(ctx, tx, outbox.Event{
				AggregateType:    "account",
				AggregateID:      acc.ID,
				AggregateVersion: acc.Version,
				Type:             "account.opened",
				Payload:          payload,
			}); err != nil {
				return idempotency.Response{}, err
			}
			return reply(acc, nil)
		})
		return err
	})
	return result, err
}

func uniqueConstraint(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}

func formatAccountNumber(n int64) string {
	return application.FormatAccountNumber(n)
}
