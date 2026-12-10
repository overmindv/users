package postgres

import (
	"context"
	"errors"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/users/internal/domain"
)

// CreateRefreshSession атомарно сохраняет access-сессию и первый hash family.
func (r *UserRepository) CreateRefreshSession(ctx context.Context, user *domain.User, familyID, sessionID string, hash []byte, accessExpiry, refreshExpiry time.Time) (int64, error) {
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
	if _, err = execStmt(ctx, tx, families.INSERT(families.ID, families.UserID, families.SecurityVersion, families.ExpiresAt).VALUES(familyID, user.ID(), version, refreshExpiry)); err != nil {
		return 0, err
	}
	if _, err = execStmt(ctx, tx, insertRefreshToken(hash, familyID)); err != nil {
		return 0, err
	}
	if _, err = execStmt(ctx, tx, insertFamilySession(sessionID, user.ID(), version, pg.LEAST(pg.TimestampzT(accessExpiry), pg.TimestampzT(refreshExpiry)), familyID)); err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}

	return version, nil
}

// lockRefresh соблюдает порядок users → family, общий для rotation и logout.
func (r *UserRepository) lockRefresh(ctx context.Context, tx pgx.Tx, hash []byte) (string, domain.RefreshGrant, bool, error) {
	var familyID, userID string
	err := queryRow(ctx, tx, pg.SELECT(families.ID, families.UserID).FROM(refreshTokens.INNER_JOIN(families, families.ID.EQ(refreshTokens.FamilyID))).
		WHERE(refreshTokens.TokenHash.EQ(pg.Bytea(hash)))).Scan(&familyID, &userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.RefreshGrant{}, false, domain.ErrUnauthorized
	}
	if err != nil {
		return "", domain.RefreshGrant{}, false, err
	}
	grant := domain.RefreshGrant{
		UserID: userID,
	}
	grant.User, err = scanUser(queryRow(ctx, tx, selectUser(activeAccount(userID).AND(usableCredentials(r.localCredentials))).FOR(pg.UPDATE())))
	if errors.Is(err, domain.ErrUserNotFound) {
		return "", grant, false, domain.ErrUnauthorized
	}
	if err != nil {
		return "", grant, false, err
	}
	grant.Roles = grant.User.Roles()
	grant.SecurityVersion = grant.User.SecurityVersion()
	var version int64
	var revoked *time.Time
	err = queryRow(ctx, tx, pg.SELECT(families.SecurityVersion, families.ExpiresAt, families.RevokedAt).FROM(families).
		WHERE(families.ID.EQ(uuidParam(familyID))).FOR(pg.UPDATE())).Scan(&version, &grant.RefreshExpiresAt, &revoked)
	if err != nil {
		return "", grant, false, err
	}
	// Время проверяем после ожидания блокировки, не по timestamp начала транзакции.
	var expired, used bool
	err = queryRow(ctx, tx, pg.SELECT(families.ExpiresAt.LT_EQ(clockNow()), refreshTokens.UsedAt.IS_NOT_NULL()).
		FROM(families.INNER_JOIN(refreshTokens, refreshTokens.FamilyID.EQ(families.ID))).WHERE(refreshTokens.TokenHash.EQ(pg.Bytea(hash)))).Scan(&expired, &used)
	if err != nil {
		return "", grant, false, err
	}
	if expired || revoked != nil || version != grant.SecurityVersion {
		return "", grant, false, domain.ErrUnauthorized
	}

	return familyID, grant, used, nil
}

// RotateRefreshSession потребляет token и создаёт преемника в той же транзакции.
// Reuse коммитит отзыв перед возвратом Unauthorized: rollback здесь был бы уязвимостью.
func (r *UserRepository) RotateRefreshSession(ctx context.Context, hash, nextHash []byte, sessionID string, accessExpiry time.Time) (domain.RefreshGrant, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.RefreshGrant{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	familyID, grant, used, err := r.lockRefresh(ctx, tx, hash)
	if err != nil {
		return domain.RefreshGrant{}, err
	}
	if used {
		if err = revokeRefreshFamily(ctx, tx, familyID); err != nil {
			return domain.RefreshGrant{}, err
		}
		if err = tx.Commit(ctx); err != nil {
			return domain.RefreshGrant{}, err
		}

		return domain.RefreshGrant{}, domain.ErrUnauthorized
	}
	if _, err = execStmt(ctx, tx, refreshTokens.UPDATE(refreshTokens.UsedAt).SET(clockNow()).WHERE(refreshTokens.TokenHash.EQ(pg.Bytea(hash)))); err != nil {
		return domain.RefreshGrant{}, err
	}
	if _, err = execStmt(ctx, tx, insertRefreshToken(nextHash, familyID)); err != nil {
		return domain.RefreshGrant{}, err
	}
	grant.AccessExpiresAt = accessExpiry
	if grant.RefreshExpiresAt.Before(accessExpiry) {
		grant.AccessExpiresAt = grant.RefreshExpiresAt
	}
	if _, err = execStmt(ctx, tx, insertFamilySession(sessionID, grant.UserID, grant.SecurityVersion, pg.TimestampzT(grant.AccessExpiresAt), familyID)); err != nil {
		return domain.RefreshGrant{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.RefreshGrant{}, err
	}

	return grant, nil
}

// revokeRefreshFamily отзывает family и все выданные из неё access JWT.
func revokeRefreshFamily(ctx context.Context, tx pgx.Tx, familyID string) error {
	if _, err := execStmt(ctx, tx, revokeFamilies(families.ID.EQ(uuidParam(familyID)))); err != nil {
		return err
	}
	_, err := execStmt(ctx, tx, revokeSessions(sessions.RefreshFamilyID.EQ(uuidParam(familyID))))

	return err
}

// RevokeRefreshSession не раскрывает существование token и допускает повтор logout.
func (r *UserRepository) RevokeRefreshSession(ctx context.Context, hash []byte) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	familyID, _, _, err := r.lockRefresh(ctx, tx, hash)
	if errors.Is(err, domain.ErrUnauthorized) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = revokeRefreshFamily(ctx, tx, familyID); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// revokeAccessFamily сериализует обычный logout с refresh того же устройства.
func (r *UserRepository) revokeAccessFamily(ctx context.Context, userID, sessionID, familyID string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	if err = queryRow(ctx, tx, pg.SELECT(accounts.ID).FROM(accounts).WHERE(accounts.ID.EQ(uuidParam(userID))).FOR(pg.UPDATE())).Scan(&id); err != nil {
		return err
	}
	if familyID != "" {
		if err = revokeRefreshFamily(ctx, tx, familyID); err != nil {
			return err
		}
	} else {
		if _, err = execStmt(ctx, tx, revokeSessions(sessions.ID.EQ(uuidParam(sessionID)).AND(sessions.UserID.EQ(uuidParam(userID))))); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

func insertRefreshToken(hash []byte, familyID string) pg.Statement {
	return refreshTokens.INSERT(refreshTokens.TokenHash, refreshTokens.FamilyID).VALUES(pg.Bytea(hash), familyID)
}

func insertFamilySession(id, userID string, version int64, expiry pg.Expression, familyID string) pg.Statement {
	return sessions.INSERT(sessions.ID, sessions.UserID, sessions.SecurityVersion, sessions.ExpiresAt, sessions.RefreshFamilyID).
		VALUES(id, userID, version, expiry, familyID)
}

func revokeFamilies(where pg.BoolExpression) pg.Statement {
	return families.UPDATE(families.RevokedAt).SET(pg.COALESCE(families.RevokedAt, clockNow())).WHERE(where)
}

func revokeSessions(where pg.BoolExpression) pg.Statement {
	return sessions.UPDATE(sessions.RevokedAt).SET(pg.COALESCE(sessions.RevokedAt, clockNow())).WHERE(where)
}
