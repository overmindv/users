package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/overmindv/users/internal/adapter/postgres/generated/table"
)

const AvatarMaxAttempts = 8

var ErrAvatarLeaseLost = errors.New("avatar lease lost")

type AvatarEvent struct {
	ID       string
	UserID   string
	FileID   *string
	Version  int64
	Attempts int
}

type AvatarOutbox struct {
	pool *pgxpool.Pool
}

var (
	events = table.UserOutboxEvents.FromSchema("")
	// Литерал соответствует предикату частичного индекса user_outbox_claim_idx.
	pendingState = pg.RawString("'pending'")
)

func NewAvatarOutbox(pool *pgxpool.Pool) *AvatarOutbox {
	return &AvatarOutbox{
		pool: pool,
	}
}

// Claim ограничивает число попыток и всегда читает текущий снимок Users.
func (r *AvatarOutbox) Claim(ctx context.Context) (AvatarEvent, bool, error) {
	if _, err := execStmt(ctx, r.pool, exhaustAvatar()); err != nil {
		return AvatarEvent{}, false, err
	}
	var e AvatarEvent
	err := queryRow(ctx, r.pool, claimAvatar()).Scan(&e.ID, &e.UserID, &e.Attempts, &e.Version, &e.FileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return AvatarEvent{}, false, nil
	}
	if err != nil {
		return AvatarEvent{}, false, fmt.Errorf("claim avatar outbox: %w", err)
	}

	return e, true, nil
}

// Complete не принимает результат просроченной или перехваченной попытки.
func (r *AvatarOutbox) Complete(ctx context.Context, e AvatarEvent) error {
	result, err := execStmt(ctx, r.pool, events.UPDATE(events.Status, events.UpdatedAt, events.LockedAt).SET("published", pg.NOW(), pg.NULL).WHERE(liveAvatar(e)))
	if err != nil {
		return fmt.Errorf("complete avatar outbox: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrAvatarLeaseLost
	}

	return nil
}

// Retry не хранит ответ upstream: в нём могут находиться приватные данные.
func (r *AvatarOutbox) Retry(ctx context.Context, e AvatarEvent, _ error) error {
	delay := time.Duration(1<<min(e.Attempts, 8)) * time.Second
	result, err := execStmt(ctx, r.pool, events.UPDATE(events.Status, events.AvailableAt, events.LastError, events.LockedAt, events.UpdatedAt).
		SET(pg.CASE().WHEN(events.Attempts.GT_EQ(pg.Int(AvatarMaxAttempts))).THEN(pg.Text("failed")).ELSE(pg.Text("pending")),
			pg.NOW().ADD(pg.CAST(pg.Text(delay.String())).AS_INTERVAL()), "media_delivery_failed", pg.NULL, pg.NOW()).WHERE(liveAvatar(e)))
	if err != nil {
		return fmt.Errorf("retry avatar outbox: %w", err)
	}
	if result.RowsAffected() != 1 {
		return ErrAvatarLeaseLost
	}

	return nil
}

func avatarKind() pg.BoolExpression {
	return events.EventType.EQ(pg.RawString("'user.avatar_changed'"))
}
func avatarCutoff() pg.TimestampzExpression { return pg.NOW().SUB(pg.INTERVAL(5, pg.MINUTE)) }
func staleAvatar() pg.BoolExpression {
	return events.Status.EQ(pg.Text("running")).AND(events.LockedAt.LT(avatarCutoff()))
}

func liveAvatar(e AvatarEvent) pg.BoolExpression {
	return pg.AND(events.ID.EQ(uuidParam(e.ID)), events.Attempts.EQ(pg.Int(int64(e.Attempts))),
		events.Status.EQ(pg.Text("running")), events.LockedAt.GT_EQ(avatarCutoff()))
}

func exhaustAvatar() pg.Statement {
	stale := pg.SELECT(events.ID).FROM(events).WHERE(pg.AND(avatarKind(), events.Attempts.GT_EQ(pg.Int(AvatarMaxAttempts)),
		events.Status.EQ(pendingState).OR(staleAvatar()))).ORDER_BY(events.ID.ASC()).LIMIT(100).FOR(pg.UPDATE().SKIP_LOCKED())
	exhausted := pg.CTE("exhausted")
	update := events.UPDATE(events.Status, events.LastError, events.UpdatedAt).SET("failed", "attempts_exhausted", pg.NOW()).
		FROM(exhausted).WHERE(events.ID.EQ(events.ID.From(exhausted)))

	return pg.WITH(exhausted.AS(stale))(update)
}

func claimAvatar() pg.Statement {
	candidate, claimed := pg.CTE("candidate"), pg.CTE("claimed")
	due := events.Status.EQ(pendingState).AND(events.AvailableAt.LT_EQ(pg.NOW()))
	pick := pg.SELECT(events.ID).FROM(events).WHERE(pg.AND(avatarKind(), events.Attempts.LT(pg.Int(AvatarMaxAttempts)), due.OR(staleAvatar()),
		pg.EXISTS(pg.SELECT(accounts.ID).FROM(accounts).WHERE(accounts.ID.EQ(events.AggregateID))))).
		ORDER_BY(events.AvailableAt.ASC(), events.CreatedAt.ASC(), events.ID.ASC()).LIMIT(1).FOR(pg.UPDATE().SKIP_LOCKED())
	claim := events.UPDATE(events.Status, events.LockedAt, events.Attempts, events.UpdatedAt).
		SET("running", pg.NOW(), events.Attempts.ADD(pg.Int(1)), pg.NOW()).FROM(candidate).
		WHERE(events.ID.EQ(events.ID.From(candidate))).RETURNING(events.ID, events.AggregateID, events.Attempts)
	snapshot := pg.SELECT(events.ID.From(claimed), events.AggregateID.From(claimed), events.Attempts.From(claimed), accounts.AvatarVersion,
		pg.CASE().WHEN(accounts.DeletedAt.IS_NULL()).THEN(accounts.AvatarFileID).ELSE(pg.NULL)).
		FROM(claimed.INNER_JOIN(accounts, accounts.ID.EQ(events.AggregateID.From(claimed))))

	return pg.WITH(candidate.AS(pick), claimed.AS(claim))(snapshot)
}
