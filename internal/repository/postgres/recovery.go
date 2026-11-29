package postgres

import (
	"context"
	"errors"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/users/internal/adapter/postgres/generated/table"
	"github.com/overmindv/users/internal/domain"
)

var recoveryTokens = table.UserRecoveryTokens.FromSchema("")

func (r *UserRepository) QueueRecovery(ctx context.Context, email, purpose string, hash, sealed []byte) error {
	if len(hash) != 32 || len(sealed) == 0 || (purpose != domain.RecoveryReset && purpose != domain.RecoveryVerify) {
		return domain.ErrInvalidRecoveryToken
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	var version int64
	var verified bool
	err = queryRow(ctx, tx, pg.SELECT(accounts.ID, accounts.SecurityVersion, accounts.EmailVerified).FROM(accounts).
		WHERE(pg.AND(accounts.Email.EQ(citext(email)), accounts.DeletedAt.IS_NULL(), pg.Bool(r.localCredentials).OR(nonDemo()))).FOR(pg.UPDATE())).Scan(&id, &version, &verified)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if purpose == domain.RecoveryVerify && verified {
		return nil
	}
	// Только последнее письмо данного назначения остаётся действительным.
	if _, err = execStmt(ctx, tx, recoveryTokens.UPDATE(recoveryTokens.UsedAt).SET(clockNow()).
		WHERE(pg.AND(recoveryTokens.UserID.EQ(uuidParam(id)), recoveryTokens.Purpose.EQ(pg.Text(purpose)), recoveryTokens.UsedAt.IS_NULL()))); err != nil {
		return err
	}
	minutes := 30
	if purpose == domain.RecoveryVerify {
		minutes = 1440
	}
	if _, err = execStmt(ctx, tx, recoveryTokens.INSERT(recoveryTokens.TokenHash, recoveryTokens.UserID, recoveryTokens.Email, recoveryTokens.SecurityVersion, recoveryTokens.Purpose, recoveryTokens.ExpiresAt).
		VALUES(pg.Bytea(hash), id, email, version, purpose, clockNow().ADD(pg.INTERVAL(1, pg.MINUTE).MUL(pg.Int64(int64(minutes)))))); err != nil {
		return err
	}
	if _, err = execStmt(ctx, tx, mailQueue.INSERT(mailQueue.TokenHash, mailQueue.Payload).VALUES(pg.Bytea(hash), pg.Bytea(sealed))); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func (r *UserRepository) ConsumeRecovery(ctx context.Context, hash []byte, purpose, passwordHash string) error {
	if len(hash) != 32 || (purpose != domain.RecoveryReset && purpose != domain.RecoveryVerify) || (purpose == domain.RecoveryReset && passwordHash == "") {
		return domain.ErrInvalidRecoveryToken
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	err = queryRow(ctx, tx, pg.SELECT(recoveryTokens.UserID).FROM(recoveryTokens).WHERE(recoveryTokens.TokenHash.EQ(pg.Bytea(hash)))).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrInvalidRecoveryToken
	}
	if err != nil {
		return err
	}
	// Тот же порядок блокировок, что у login/refresh: сначала account, затем token.
	var email string
	var version int64
	err = queryRow(ctx, tx, pg.SELECT(accounts.Email, accounts.SecurityVersion).FROM(accounts).WHERE(activeAccount(id)).FOR(pg.UPDATE())).Scan(&email, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrInvalidRecoveryToken
	}
	if err != nil {
		return err
	}
	var consumed string
	err = queryRow(ctx, tx, recoveryTokens.UPDATE(recoveryTokens.UsedAt).SET(clockNow()).WHERE(pg.AND(
		recoveryTokens.TokenHash.EQ(pg.Bytea(hash)), recoveryTokens.Purpose.EQ(pg.Text(purpose)), recoveryTokens.Email.EQ(pg.Text(email)),
		recoveryTokens.SecurityVersion.EQ(pg.Int(version)), recoveryTokens.UsedAt.IS_NULL(), recoveryTokens.ExpiresAt.GT(clockNow()),
	)).RETURNING(recoveryTokens.UserID)).Scan(&consumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrInvalidRecoveryToken
	}
	if err != nil {
		return err
	}
	if _, err = execStmt(ctx, tx, auditActor(id)); err != nil {
		return err
	}
	if purpose == domain.RecoveryReset {
		// Триггер users_security_version также блокирует stale login snapshots.
		if _, err = execStmt(ctx, tx, accounts.UPDATE(accounts.PasswordHash, accounts.UpdatedAt).SET(passwordHash, clockNow()).WHERE(accounts.ID.EQ(uuidParam(id)))); err != nil {
			return err
		}
		if _, err = execStmt(ctx, tx, revokeSessions(sessions.UserID.EQ(uuidParam(id)))); err != nil {
			return err
		}
		if _, err = execStmt(ctx, tx, revokeFamilies(families.UserID.EQ(uuidParam(id)))); err != nil {
			return err
		}
	} else {
		if _, err = execStmt(ctx, tx, accounts.UPDATE(accounts.EmailVerified, accounts.UpdatedAt).SET(true, clockNow()).WHERE(accounts.ID.EQ(uuidParam(id)))); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}
