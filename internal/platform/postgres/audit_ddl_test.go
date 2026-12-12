package postgres

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAuditLogMigration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := startCluster(t)
	if err := Bootstrap(ctx, c.admin, c.owner, c.app, c.readonly); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if err := UpTo(ctx, c.owner, 7); err != nil {
		t.Fatalf("migrate existing schema: %v", err)
	}
	if err := UpTo(ctx, c.owner, 8); err != nil {
		t.Fatalf("upgrade to audit migration: %v", err)
	}
	if err := Down(ctx, c.owner); err != nil {
		t.Fatalf("roll back empty audit log: %v", err)
	}
	if err := UpTo(ctx, c.owner, 8); err != nil {
		t.Fatalf("reapply audit migration: %v", err)
	}

	owner := mustConnect(t, ctx, c.owner)
	defer owner.Close(ctx)
	app := mustConnect(t, ctx, c.app)
	defer app.Close(ctx)
	readonly := mustConnect(t, ctx, c.readonly)
	defer readonly.Close(ctx)

	const table = "audit.audit_logs"
	assertPrivilege(t, ctx, owner, RoleApp, table, "SELECT", true)
	assertPrivilege(t, ctx, owner, RoleApp, table, "INSERT", true)
	for _, privilege := range []string{"UPDATE", "DELETE", "TRUNCATE"} {
		assertPrivilege(t, ctx, owner, RoleApp, table, privilege, false)
		assertPrivilege(t, ctx, owner, RoleReadonly, table, privilege, false)
	}
	assertPrivilege(t, ctx, owner, RoleReadonly, table, "SELECT", true)
	assertPrivilege(t, ctx, owner, RoleReadonly, table, "INSERT", false)

	const insert = `
		INSERT INTO audit.audit_logs (id, actor_type, action, resource_type, resource_id)
		VALUES ($1, 'SYSTEM', 'ACCOUNT_BLOCKED', 'ACCOUNT', $2)
		RETURNING seq`
	// An insert in flight when rollback begins must count as data once it commits.
	writer, err := app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	var first, second int64
	if err := writer.QueryRow(ctx, insert, mustNewID(t), mustNewID(t)).Scan(&first); err != nil {
		t.Fatalf("insert as application: %v", err)
	}

	downCtx, stopDown := context.WithTimeout(ctx, 10*time.Second)
	defer stopDown()
	down := make(chan error, 1)
	go func() { down <- Down(downCtx, c.owner) }()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
waitForLock:
	for {
		select {
		case err := <-down:
			t.Fatalf("rollback returned before the writer committed: %v", err)
		case <-downCtx.Done():
			t.Fatal("rollback did not wait for an exclusive lock")
		case <-ticker.C:
			var waiting bool
			if err := owner.QueryRow(downCtx, `
				SELECT EXISTS (SELECT 1 FROM pg_locks
					WHERE relation = 'audit.audit_logs'::regclass
					  AND mode = 'AccessExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break waitForLock
			}
		}
	}

	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-down; err == nil || !strings.Contains(err.Error(), "audit_logs data present") {
		t.Fatalf("rollback with concurrent insert = %v; want data-presence error", err)
	}
	if err := app.QueryRow(ctx, insert, mustNewID(t), mustNewID(t)).Scan(&second); err != nil {
		t.Fatalf("insert second record: %v", err)
	}
	if second <= first {
		t.Fatalf("audit sequence is not increasing: %d then %d", first, second)
	}

	var count int
	if err := readonly.QueryRow(ctx, `SELECT count(*) FROM audit.audit_logs`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("read-only audit count = %d, %v; want 2", count, err)
	}
	mustFail(t, ctx, owner, `UPDATE audit.audit_logs SET action = 'CHANGED'`)
	mustFail(t, ctx, owner, `DELETE FROM audit.audit_logs`)
	mustFail(t, ctx, owner, `TRUNCATE audit.audit_logs`)
	if err := Down(ctx, c.owner); err == nil || !strings.Contains(err.Error(), "audit_logs data present") {
		t.Fatalf("roll back populated audit log = %v; want data-presence error", err)
	}
}
