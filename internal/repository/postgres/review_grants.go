package postgres

import (
	"context"
	"errors"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/users/internal/adapter/postgres/generated/table"
	"github.com/overmindv/users/internal/domain"
)

var grants = table.TopicReviewGrants.FromSchema("")
var auditLog = table.UserSecurityAudit.FromSchema("")

func (r *UserRepository) ChangeReviewGrant(ctx context.Context, input domain.ReviewGrantChange) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var found int
		if err := queryRow(ctx, tx, pg.SELECT(pg.Int32(1)).FROM(accounts.INNER_JOIN(sessions, sessions.UserID.EQ(accounts.ID))).
			WHERE(validSession(input.ActorID.String(), input.SessionID.String(), input.SessionVersion).
				AND(pg.OR(accounts.IsSuperuser, pg.Text("admin").EQ(pg.ANY(accounts.Roles)), pg.Text("superuser").EQ(pg.ANY(accounts.Roles))))).
			FOR(pg.SHARE().OF(accounts, sessions))).Scan(&found); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrPermissionDenied
			}

			return err
		}
		if input.Grant {
			if err := queryRow(ctx, tx, pg.SELECT(pg.Int32(1)).FROM(accounts).WHERE(activeAccount(input.UserID.String())).FOR(pg.SHARE())).Scan(&found); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return domain.ErrUserNotFound
				}

				return err
			}
		}
		_, err := execStmt(ctx, tx, changeGrant(input))

		return err
	})
}

func (r *UserRepository) ListReviewGrants(ctx context.Context, topicID, after uuid.UUID, limit int) ([]uuid.UUID, error) {
	// Проверяем аккаунт по ID после перехода к курсору в индексе прав.
	rows, err := queryRows(ctx, r.pool, pg.SELECT(grants.UserID).FROM(grants).WHERE(pg.AND(grants.TopicID.EQ(pg.UUID(topicID)), grants.UserID.GT(pg.UUID(after)),
		pg.BoolExp(pg.SELECT(accounts.DeletedAt.IS_NULL().AND(usableCredentials(r.localCredentials))).FROM(accounts).WHERE(accounts.ID.EQ(grants.UserID))))).
		ORDER_BY(grants.UserID.ASC()).FETCH_FIRST(pg.Int(int64(limit))).ROWS_ONLY())
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

func (r *UserRepository) CheckReviewGrants(ctx context.Context, topicID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	values := make([]string, len(ids))
	for i, id := range ids {
		values[i] = id.String()
	}
	rows, err := queryRows(ctx, r.pool, pg.SELECT(grants.UserID).FROM(grants.INNER_JOIN(accounts, accounts.ID.EQ(grants.UserID))).
		WHERE(pg.AND(grants.TopicID.EQ(pg.UUID(topicID)), grants.UserID.EQ(pg.ANY(uuidArray(values))), accounts.DeletedAt.IS_NULL(), usableCredentials(r.localCredentials))).
		ORDER_BY(grants.UserID.ASC()))
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

func changeGrant(input domain.ReviewGrantChange) pg.Statement {
	changed := pg.CTE("changed")
	var mutation pg.CommonTableExpression
	action := "topic_review_revoked"
	if input.Grant {
		action = "topic_review_granted"
		mutation = changed.AS(grants.INSERT(grants.TopicID, grants.UserID).VALUES(pg.UUID(input.TopicID), pg.UUID(input.UserID)).
			ON_CONFLICT().DO_NOTHING().RETURNING(grants.TopicID, grants.UserID))
	} else {
		mutation = changed.AS(grants.DELETE().WHERE(grants.TopicID.EQ(pg.UUID(input.TopicID)).AND(grants.UserID.EQ(pg.UUID(input.UserID)))).
			RETURNING(grants.TopicID, grants.UserID))
	}
	details := pg.Func("jsonb_build_object", pg.Text("topic_id"), grants.TopicID.From(changed), pg.Text("reason"), pg.Text(input.Reason))
	audit := auditLog.INSERT(auditLog.ActorID, auditLog.SubjectID, auditLog.Action, auditLog.Details).
		QUERY(pg.SELECT(pg.UUID(input.ActorID), grants.UserID.From(changed), pg.Text(action), details).FROM(changed))

	return pg.WITH(mutation)(audit)
}

func uuidArray(values []string) pg.Array[pg.StringExpression] {
	return pg.ArrayExp[pg.StringExpression](pg.CAST(pg.StringArray(values...)).AS("uuid[]"))
}
