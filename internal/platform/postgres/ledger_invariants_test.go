package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

// assertLedgerInvariants checks the Stage C ledger invariants in one
// consistent snapshot, independently of the posting and balance functions.
func assertLedgerInvariants(t *testing.T, ctx context.Context, conn *pgx.Conn) {
	t.Helper()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		WITH totals AS (
		    SELECT a.id, a.account_id, a.kind,
		           COALESCE(SUM(CASE WHEN e.entry_type = a.normal_balance THEN e.amount
		                             ELSE -e.amount END), 0) AS balance
		    FROM ledger.ledger_accounts a
		    LEFT JOIN ledger.ledger_entries e ON e.ledger_account_id = a.id
		    GROUP BY a.id
		), buckets AS (
		    SELECT ledger_account_id, SUM(balance) AS balance
		    FROM ledger.system_balance_buckets GROUP BY ledger_account_id
		), active_holds AS (
		    SELECT account_id, SUM(amount) AS reserved
		    FROM ledger.holds WHERE status = 'ACTIVE' GROUP BY account_id
		)
		SELECT 'unbalanced journal', j.id
		  FROM ledger.journal_transactions j
		  LEFT JOIN ledger.ledger_entries e ON e.journal_transaction_id = j.id
		 GROUP BY j.id, e.currency
		HAVING COUNT(e.id) < 2 OR SUM(CASE WHEN e.entry_type = 'DEBIT' THEN e.amount ELSE -e.amount END) <> 0
		UNION ALL
		SELECT 'customer or merchant projection mismatch', a.id
		  FROM accounts.accounts a
		  LEFT JOIN ledger.account_balances b ON b.account_id = a.id
		  LEFT JOIN totals v ON v.account_id = a.id AND v.kind = 'AVAILABLE'
		  LEFT JOIN totals h ON h.account_id = a.id AND h.kind = 'HOLD'
		  LEFT JOIN active_holds r ON r.account_id = a.id
		 WHERE b.account_id IS NULL OR v.id IS NULL OR h.id IS NULL
		    OR b.available_amount IS DISTINCT FROM v.balance
		    OR b.reserved_amount IS DISTINCT FROM h.balance
		    OR b.reserved_amount IS DISTINCT FROM COALESCE(r.reserved, 0)
		    OR b.available_amount < 0 OR b.reserved_amount < 0
		UNION ALL
		SELECT 'system projection mismatch', a.id FROM ledger.ledger_accounts a
		  JOIN totals t ON t.id = a.id LEFT JOIN buckets b ON b.ledger_account_id = a.id
		 WHERE a.owner_type = 'SYSTEM' AND b.balance IS DISTINCT FROM t.balance
		UNION ALL
		SELECT 'negative protected bucket', b.ledger_account_id FROM ledger.system_balance_buckets b
		 WHERE NOT b.allow_negative AND b.balance < 0
		UNION ALL
		SELECT 'negative protected entry or currency mismatch', e.id FROM ledger.ledger_entries e
		  JOIN ledger.ledger_accounts a ON a.id = e.ledger_account_id
		 WHERE (NOT a.allow_negative AND e.balance_after < 0) OR e.currency <> a.currency
		UNION ALL
		SELECT 'top-up journal mismatch', t.id FROM simulator.test_topups t
		  LEFT JOIN ledger.journal_transactions j
		    ON j.reference_id = t.id AND j.reference_type = 'SIM_TOPUP' AND j.operation = 'SIM_TOPUP'
		 GROUP BY t.id
		HAVING COUNT(j.id) <> CASE t.status WHEN 'COMPLETED' THEN 1 ELSE 0 END
		UNION ALL
		SELECT 'transfer journal or fee mismatch', t.id FROM transfers.transfers t
		  LEFT JOIN ledger.journal_transactions j
		    ON j.reference_id = t.id AND j.reference_type = 'TRANSFER' AND j.operation = 'TRANSFER'
		  LEFT JOIN ledger.ledger_entries e ON e.journal_transaction_id = j.id
		  LEFT JOIN ledger.ledger_accounts a ON a.id = e.ledger_account_id
		 GROUP BY t.id
		HAVING COUNT(DISTINCT j.id) <> CASE t.status WHEN 'COMPLETED' THEN 1 ELSE 0 END
		    OR (t.status = 'COMPLETED' AND t.fee_amount IS DISTINCT FROM
		        COALESCE(SUM(e.amount) FILTER (WHERE a.system_code = 'FEE_INCOME_TRANSFERS' AND e.entry_type = 'CREDIT'), 0))`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var invariant, id string
		if err := rows.Scan(&invariant, &id); err != nil {
			t.Fatal(err)
		}
		t.Errorf("ledger invariant: %s (%s)", invariant, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
