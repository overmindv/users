package postgres

import (
	"context"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/overmindv/users/internal/domain"
)

func (r *UserRepository) securityTx(ctx context.Context) (pgx.Tx, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if _, err = execStmt(ctx, tx, auditActor(domain.AuditActor(ctx))); err != nil {
		_ = tx.Rollback(ctx)

		return nil, err
	}

	return tx, nil
}

func (r *UserRepository) securityExec(ctx context.Context, stmt pg.Statement) (pgconn.CommandTag, error) {
	tx, err := r.securityTx(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := execStmt(ctx, tx, stmt)
	if err != nil {
		return tag, mapError(err)
	}

	return tag, tx.Commit(ctx)
}

func auditActor(id string) pg.Statement {
	return pg.SELECT(pg.Func("set_config", pg.Text("app.actor_id"), pg.Text(id), pg.Bool(true)))
}
