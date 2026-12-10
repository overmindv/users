package postgres

import (
	"context"
	"errors"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/overmindv/users/internal/adapter/postgres/generated/table"
)

type RecoveryMail struct {
	ID         string
	ClaimToken string
	Payload    []byte
}
type RecoveryOutbox struct {
	pool *pgxpool.Pool
}

var mailQueue = table.RecoveryMailOutbox.FromSchema("")

func NewRecoveryOutbox(pool *pgxpool.Pool) *RecoveryOutbox {
	return &RecoveryOutbox{
		pool: pool,
	}
}

func (o *RecoveryOutbox) Claim(ctx context.Context) (RecoveryMail, bool, error) {
	mail := RecoveryMail{
		ClaimToken: uuid.NewString(),
	}
	err := queryRow(ctx, o.pool, claimRecoveryMail(mail.ClaimToken)).Scan(&mail.ID, &mail.Payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return RecoveryMail{}, false, nil
	}

	return mail, err == nil, err
}

func (o *RecoveryOutbox) Complete(ctx context.Context, mail RecoveryMail) error {
	_, err := execStmt(ctx, o.pool, mailQueue.UPDATE(mailQueue.SentAt, mailQueue.Payload, mailQueue.ClaimToken, mailQueue.LeaseUntil).
		SET(clockNow(), pg.Bytea([]byte{}), pg.NULL, pg.NULL).WHERE(liveMail(mail)))

	return err
}

func (o *RecoveryOutbox) Retry(ctx context.Context, mail RecoveryMail) error {
	seconds := pg.FloatExp(pg.LEAST(pg.Int(900), pg.POWER(pg.Int(2), mailQueue.Attempts).MUL(pg.Float(5))))
	_, err := execStmt(ctx, o.pool, mailQueue.UPDATE(mailQueue.Exhausted, mailQueue.NextAttemptAt, mailQueue.ClaimToken, mailQueue.LeaseUntil).
		SET(mailQueue.Attempts.GT_EQ(pg.Int(8)), clockNow().ADD(pg.INTERVAL(1, pg.SECOND).MUL(seconds)), pg.NULL, pg.NULL).WHERE(liveMail(mail)))

	return err
}

func (o *RecoveryOutbox) Cleanup(ctx context.Context) error {
	expired := pg.CTE("expired")
	pick := pg.SELECT(recoveryTokens.TokenHash).FROM(recoveryTokens).
		WHERE(recoveryTokens.ExpiresAt.LT_EQ(clockNow()).OR(recoveryTokens.UsedAt.IS_NOT_NULL())).
		ORDER_BY(recoveryTokens.ExpiresAt.ASC()).LIMIT(1000).FOR(pg.UPDATE().SKIP_LOCKED())
	remove := recoveryTokens.DELETE().WHERE(recoveryTokens.TokenHash.IN(pg.SELECT(recoveryTokens.TokenHash.From(expired)).FROM(expired)))
	_, err := execStmt(ctx, o.pool, pg.WITH(expired.AS(pick))(remove))
	if err != nil {
		return err
	}
	_, err = execStmt(ctx, o.pool, mailQueue.UPDATE(mailQueue.Exhausted, mailQueue.Payload).SET(true, pg.Bytea([]byte{})).WHERE(mailQueue.ID.IN(
		pg.SELECT(mailQueue.ID).FROM(mailQueue).WHERE(pg.AND(mailQueue.Attempts.GT_EQ(pg.Int(8)), pg.NOT(mailQueue.Exhausted), mailQueue.SentAt.IS_NULL(), mailQueue.LeaseUntil.LT_EQ(clockNow()))).
			LIMIT(1000).FOR(pg.UPDATE().SKIP_LOCKED()))))

	return err
}

func liveMail(mail RecoveryMail) pg.BoolExpression {
	return pg.AND(mailQueue.ID.EQ(uuidParam(mail.ID)), mailQueue.ClaimToken.EQ(uuidParam(mail.ClaimToken)), mailQueue.LeaseUntil.GT(clockNow()))
}

func claimRecoveryMail(token string) pg.Statement {
	candidate := pg.CTE("candidate")
	pick := pg.SELECT(mailQueue.ID).FROM(mailQueue.INNER_JOIN(recoveryTokens, recoveryTokens.TokenHash.EQ(mailQueue.TokenHash))).
		WHERE(pg.AND(mailQueue.SentAt.IS_NULL(), pg.NOT(mailQueue.Exhausted), mailQueue.Attempts.LT(pg.Int(8)), mailQueue.NextAttemptAt.LT_EQ(clockNow()),
			mailQueue.LeaseUntil.IS_NULL().OR(mailQueue.LeaseUntil.LT_EQ(clockNow())), recoveryTokens.UsedAt.IS_NULL(), recoveryTokens.ExpiresAt.GT(clockNow()))).
		ORDER_BY(mailQueue.NextAttemptAt.ASC(), mailQueue.ID.ASC()).LIMIT(1).FOR(pg.UPDATE().OF(mailQueue).SKIP_LOCKED())
	claim := mailQueue.UPDATE(mailQueue.ClaimToken, mailQueue.LeaseUntil, mailQueue.Attempts).
		SET(uuidParam(token), clockNow().ADD(pg.INTERVAL(1, pg.MINUTE)), mailQueue.Attempts.ADD(pg.Int(1))).
		FROM(candidate).WHERE(mailQueue.ID.EQ(mailQueue.ID.From(candidate))).RETURNING(mailQueue.ID, mailQueue.Payload)

	return pg.WITH(candidate.AS(pick))(claim)
}
