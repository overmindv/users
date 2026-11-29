package postgres

import (
	"context"
	"errors"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/users/internal/domain"
)

// CreateSession сериализуется с изменениями безопасности и отвергает stale login snapshot.
func (r *UserRepository) CreateSession(ctx context.Context, user *domain.User, id string, expires time.Time) (int64, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var version int64
	err = queryRow(ctx, tx, lockLoginSnapshot(user)).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, domain.ErrUnauthorized
	}
	if err != nil {
		return 0, err
	}
	_, err = execStmt(ctx, tx, sessions.INSERT(sessions.ID, sessions.UserID, sessions.SecurityVersion, sessions.ExpiresAt).VALUES(id, user.ID(), version, expires))
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}

	return version, nil
}

// CheckSession получает свежие роли только для действующей версии сессии.
func (r *UserRepository) CheckSession(ctx context.Context, userID, id string, version int64) ([]string, error) {
	var roles []string
	err := queryRow(ctx, r.pool, pg.SELECT(accounts.Roles).FROM(accounts.INNER_JOIN(sessions, sessions.UserID.EQ(accounts.ID))).
		WHERE(validSession(userID, id, version).AND(usableCredentials(r.localCredentials)))).Scan(&roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrUnauthorized
	}

	return roles, err
}

// RevokeSession сохраняет отзыв; повторный logout безопасен.
func (r *UserRepository) RevokeSession(ctx context.Context, userID, id string) error {
	var familyID string
	err := queryRow(ctx, r.pool, pg.SELECT(pg.COALESCE(pg.CAST(sessions.RefreshFamilyID).AS_TEXT(), pg.Text(""))).FROM(sessions).
		WHERE(sessions.ID.EQ(uuidParam(id)).AND(sessions.UserID.EQ(uuidParam(userID))))).Scan(&familyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	return r.revokeAccessFamily(ctx, userID, id, familyID)
}

// UpgradePassword не перезаписывает пароль, изменённый после проверки входа.
func (r *UserRepository) UpgradePassword(ctx context.Context, user *domain.User, previous string) error {

	tx, err := r.securityTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var version int64
	err = queryRow(ctx, tx, accounts.UPDATE(accounts.PasswordHash, accounts.UpdatedAt).SET(user.PasswordHash(), user.UpdatedAt()).
		WHERE(activeAccount(user.ID()).AND(accounts.PasswordHash.EQ(pg.Text(previous))).AND(accounts.SecurityVersion.EQ(pg.Int(user.SecurityVersion())))).
		RETURNING(accounts.SecurityVersion)).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrUnauthorized
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	user.SetSecurityVersion(version)

	return nil
}

func lockLoginSnapshot(user *domain.User) pg.Statement {
	return pg.SELECT(accounts.SecurityVersion).FROM(accounts).WHERE(pg.AND(
		activeAccount(user.ID()), accounts.PasswordHash.EQ(pg.Text(user.PasswordHash())), accounts.Roles.EQ(pg.StringArray(user.Roles()...)),
		accounts.IsSuperuser.EQ(pg.Bool(user.IsSuperuser())), accounts.SecurityVersion.EQ(pg.Int(user.SecurityVersion())),
	)).FOR(pg.UPDATE())
}

func validSession(userID, sessionID string, version int64) pg.BoolExpression {
	return pg.AND(activeAccount(userID), sessions.ID.EQ(uuidParam(sessionID)), sessions.SecurityVersion.EQ(pg.Int(version)),
		accounts.SecurityVersion.EQ(sessions.SecurityVersion), sessions.RevokedAt.IS_NULL(), sessions.ExpiresAt.GT(clockNow()))
}

func nonDemo() pg.BoolExpression {
	return pg.CAST(accounts.ID).AS_TEXT().NOT_LIKE(pg.Text("00000000-0000-0000-0000-0000000000%"))
}

func usableCredentials(local bool) pg.BoolExpression {
	return pg.Bool(local).OR(nonDemo().AND(accounts.PasswordHash.LIKE(pg.Text("$argon2id$%"))))
}
