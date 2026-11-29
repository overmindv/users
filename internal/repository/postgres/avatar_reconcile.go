package postgres

import (
	"context"

	pg "github.com/go-jet/jet/v2/postgres"
)

// Reconcile обходит не более 100 пользователей; failed события требуют явного replay.
func (r *AvatarOutbox) Reconcile(ctx context.Context, after string) (string, error) {
	page := pg.SELECT(pg.CAST(accounts.ID).AS_TEXT()).FROM(accounts)
	if after != "" {
		page = page.WHERE(accounts.ID.GT(uuidParam(after)))
	}
	rows, err := queryRows(ctx, r.pool, page.ORDER_BY(accounts.ID.ASC()).LIMIT(100))
	if err != nil {
		return after, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()

			return after, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return after, err
	}
	for _, id := range ids {
		// Блокировка Users сериализует reconciliation со сменой avatar и ручным replay.
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			return after, err
		}
		_, err = execStmt(ctx, tx, pg.SELECT(accounts.ID).FROM(accounts).WHERE(accounts.ID.EQ(uuidParam(id))).FOR(pg.UPDATE()))
		if err == nil {
			_, err = execStmt(ctx, tx, pg.SELECT(pg.Func("users_replay_avatar", accounts.ID)).FROM(accounts).WHERE(accounts.ID.EQ(uuidParam(id)).AND(pg.NOT(pg.EXISTS(
				pg.SELECT(events.ID).FROM(events).WHERE(pg.AND(events.AggregateID.EQ(accounts.ID), avatarKind(),
					jsonField(events.Payload, "version").EQ(pg.CAST(accounts.AvatarVersion).AS_TEXT()))))))))
		}
		if err != nil {
			_ = tx.Rollback(ctx)

			return after, err
		}
		if err = tx.Commit(ctx); err != nil {
			return after, err
		}
		after = id
	}
	if len(ids) < 100 {
		return "", nil
	}

	return after, nil
}

func (r *AvatarOutbox) Exhausted(ctx context.Context) (int64, error) {
	var count int64
	err := queryRow(ctx, r.pool, pg.SELECT(pg.COUNT(pg.STAR)).FROM(events).WHERE(avatarKind().AND(events.Status.EQ(pg.Text("failed"))))).Scan(&count)

	return count, err
}

func jsonField(value pg.StringExpression, key string) pg.StringExpression {
	return pg.StringExp(pg.CustomExpression(value, pg.Token("->>"), pg.Text(key)))
}
