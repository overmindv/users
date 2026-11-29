package postgres

import (
	"context"
	"errors"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
)

type DeletionJob struct {
	ID, UserID, ClaimToken string
	Payload                []byte
	Attempts               int
}

var ErrPrivacyLeaseLost = errors.New("privacy lease lost")

func (r *UserRepository) ClaimDeletion(ctx context.Context) (DeletionJob, bool, error) {
	var job DeletionJob
	_, err := execStmt(ctx, r.pool, exhaustDeletions())
	if err != nil {
		return job, false, err
	}
	err = queryRow(ctx, r.pool, claimDeletionEvent()).Scan(&job.ID, &job.UserID, &job.Payload, &job.Attempts, &job.ClaimToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return job, false, nil
	}

	return job, err == nil, err
}

func (r *UserRepository) FinishDeletion(ctx context.Context, job DeletionJob, success bool) error {
	state, code := "published", ""
	if !success {
		state, code = privacyPending, "publication_failed"
		if job.Attempts >= 8 {
			state = privacyFailed
		}
	}
	delay := time.Duration(1<<min(job.Attempts, 8)) * time.Second
	tag, err := execStmt(ctx, r.pool, events.UPDATE(events.Status, events.LastError, events.AvailableAt, events.LockedAt, events.ClaimToken, events.UpdatedAt).
		SET(state, code, clockNow().ADD(pg.CAST(pg.Text(delay.String())).AS_INTERVAL()), pg.NULL, pg.NULL, clockNow()).
		WHERE(pg.AND(events.ID.EQ(uuidParam(job.ID)), events.ClaimToken.EQ(uuidParam(job.ClaimToken)), events.Status.EQ(pg.Text("running")), events.LockedAt.GT(deletionCutoff()))))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrPrivacyLeaseLost
	}

	return nil
}

func deletionCutoff() pg.TimestampzExpression { return clockNow().SUB(pg.INTERVAL(1, pg.MINUTE)) }
func staleDeletion() pg.BoolExpression {
	return events.Status.EQ(pg.Text("running")).AND(events.LockedAt.LT(deletionCutoff()))
}

func exhaustDeletions() pg.Statement {
	exhausted := pg.CTE("exhausted")
	pick := pg.SELECT(events.ID).FROM(events).WHERE(pg.AND(events.EventType.EQ(pg.Text("user.deleted.v1")), staleDeletion(), events.Attempts.GT_EQ(pg.Int(8)))).
		ORDER_BY(events.ID.ASC()).LIMIT(100).FOR(pg.UPDATE().SKIP_LOCKED())
	mark := events.UPDATE(events.Status, events.LastError).SET("failed", "attempts_exhausted").FROM(exhausted).
		WHERE(events.ID.EQ(events.ID.From(exhausted)))

	return pg.WITH(exhausted.AS(pick))(mark)
}

func claimDeletionEvent() pg.Statement {
	candidate := pg.CTE("candidate")
	due := events.Status.EQ(pg.Text("pending")).AND(events.AvailableAt.LT_EQ(clockNow()))
	pick := pg.SELECT(events.ID).FROM(events).WHERE(pg.AND(events.EventType.EQ(pg.Text("user.deleted.v1")), events.Attempts.LT(pg.Int(8)), due.OR(staleDeletion()))).
		ORDER_BY(events.AvailableAt.ASC(), events.ID.ASC()).LIMIT(1).FOR(pg.UPDATE().SKIP_LOCKED())
	claim := events.UPDATE(events.Status, events.Attempts, events.ClaimToken, events.LockedAt, events.UpdatedAt).
		SET("running", events.Attempts.ADD(pg.Int(1)), pg.Func("gen_random_uuid"), clockNow(), clockNow()).FROM(candidate).
		WHERE(events.ID.EQ(events.ID.From(candidate))).RETURNING(events.ID, events.AggregateID, events.Payload, events.Attempts, events.ClaimToken)

	return pg.WITH(candidate.AS(pick))(claim)
}
