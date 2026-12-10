package postgres

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/users/internal/adapter/postgres/generated/table"
	"github.com/overmindv/users/internal/domain"
)

var (
	requests    = table.PrivacyRequests.FromSchema("")
	steps       = table.PrivacyOwnerSteps.FromSchema("")
	exportPages = table.PrivacyExportPages.FromSchema("")
	counter     = table.PrivacyDeletionCounter.FromSchema("")
	ledger      = table.PrivacyDeletionLedger.FromSchema("")
)

const (
	privacyDelete    = "delete"
	privacyPending   = "pending"
	privacyCompleted = "completed"
	privacyFailed    = "failed"
)

func (r *UserRepository) PreparePrivacy(ctx context.Context, in domain.PrivacyPreparation) (domain.PrivacyRequest, error) {
	tx, err := r.securityTx(ctx)
	if err != nil {
		return domain.PrivacyRequest{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var valid bool
	err = queryRow(ctx, tx, pg.SELECT(pg.AND(accounts.PasswordHash.EQ(pg.Text(in.PasswordHash)), accounts.SecurityVersion.EQ(pg.Int(in.SecurityVersion)), accounts.DeletedAt.IS_NULL())).
		FROM(accounts).WHERE(accounts.ID.EQ(uuidParam(in.UserID))).FOR(pg.UPDATE())).Scan(&valid)
	if err != nil || !valid {
		return domain.PrivacyRequest{}, domain.ErrUnauthorized
	}
	if err = privacySession(ctx, tx, in.UserID, in.SessionID, in.SecurityVersion); err != nil {
		return domain.PrivacyRequest{}, err
	}
	var count int
	if err = queryRow(ctx, tx, pg.SELECT(pg.COUNT(pg.STAR)).FROM(requests).WHERE(requests.UserID.EQ(uuidParam(in.UserID)).
		AND(requests.CreatedAt.GT(clockNow().SUB(pg.INTERVAL(1, pg.DAY)))))).Scan(&count); err != nil {
		return domain.PrivacyRequest{}, err
	}
	if count >= 5 {
		return domain.PrivacyRequest{}, domain.ErrTooManyRequests
	}
	if _, err = execStmt(ctx, tx, requests.UPDATE(requests.State).SET("expired").WHERE(pg.AND(requests.UserID.EQ(uuidParam(in.UserID)), requests.Kind.EQ(pg.Text(in.Kind)), requests.State.EQ(pg.Text("awaiting_confirmation"))))); err != nil {
		return domain.PrivacyRequest{}, err
	}
	_, err = execStmt(ctx, tx, requests.INSERT(requests.ID, requests.UserID, requests.SessionID, requests.SecurityVersion, requests.Kind, requests.ReceiptHash).
		VALUES(in.ID, in.UserID, in.SessionID, in.SecurityVersion, in.Kind, pg.Bytea(in.ReceiptHash)))
	if err != nil {
		return domain.PrivacyRequest{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.PrivacyRequest{}, err
	}

	return r.PrivacyStatus(ctx, in.ID, in.ReceiptHash)
}

func privacySession(ctx context.Context, tx pgx.Tx, userID, sessionID string, version int64) error {
	var active bool
	err := queryRow(ctx, tx, pg.SELECT(pg.Bool(true)).FROM(sessions).WHERE(pg.AND(sessions.ID.EQ(uuidParam(sessionID)), sessions.UserID.EQ(uuidParam(userID)),
		sessions.SecurityVersion.EQ(pg.Int(version)), sessions.RevokedAt.IS_NULL(), sessions.ExpiresAt.GT(clockNow()))).FOR(pg.UPDATE())).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrUnauthorized
	}

	return err
}

func (r *UserRepository) ConfirmPrivacy(ctx context.Context, id string, proof []byte) (domain.PrivacyRequest, error) {
	var userID string
	if err := queryRow(ctx, r.pool, pg.SELECT(requests.UserID).FROM(requests).WHERE(requests.ID.EQ(uuidParam(id)))).Scan(&userID); err != nil {
		return domain.PrivacyRequest{}, domain.ErrPrivacyRequest
	}
	tx, err := r.securityTx(domain.WithAuditActor(ctx, userID))
	if err != nil {
		return domain.PrivacyRequest{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var version int64
	var deleted *time.Time
	if err = queryRow(ctx, tx, pg.SELECT(accounts.SecurityVersion, accounts.DeletedAt).FROM(accounts).WHERE(accounts.ID.EQ(uuidParam(userID))).FOR(pg.UPDATE())).Scan(&version, &deleted); err != nil {
		return domain.PrivacyRequest{}, err
	}
	var kind, state, session string
	var expected int64
	var digest []byte
	var confirmUntil, expires time.Time
	var confirmed *time.Time
	err = queryRow(ctx, tx, pg.SELECT(requests.Kind, requests.State, requests.SessionID, requests.SecurityVersion, requests.ReceiptHash, requests.ConfirmUntil, requests.ExpiresAt, requests.ConfirmedAt).
		FROM(requests).WHERE(requests.ID.EQ(uuidParam(id))).FOR(pg.UPDATE())).Scan(&kind, &state, &session, &expected, &digest, &confirmUntil, &expires, &confirmed)
	if err != nil || len(proof) != 32 || subtle.ConstantTimeCompare(proof, digest) != 1 || !expires.After(time.Now()) {
		return domain.PrivacyRequest{}, domain.ErrPrivacyRequest
	}
	if confirmed != nil {
		if err = tx.Commit(ctx); err != nil {
			return domain.PrivacyRequest{}, err
		}

		return r.PrivacyStatus(ctx, id, proof)
	}
	if state != "awaiting_confirmation" || !confirmUntil.After(time.Now()) || version != expected || deleted != nil {
		return domain.PrivacyRequest{}, domain.ErrPrivacyRequest
	}
	if err = privacySession(ctx, tx, userID, session, version); err != nil {
		return domain.PrivacyRequest{}, err
	}
	if kind == privacyDelete {
		err = confirmDeletion(ctx, tx, id, userID)
	} else {
		err = confirmExport(ctx, tx, id, userID)
	}
	if err != nil {
		return domain.PrivacyRequest{}, mapError(err)
	}
	for _, owner := range domain.PrivacyOwners {
		if _, err = execStmt(ctx, tx, steps.INSERT(steps.RequestID, steps.Owner).VALUES(id, owner)); err != nil {
			return domain.PrivacyRequest{}, err
		}
	}
	if _, err = execStmt(ctx, tx, requests.UPDATE(requests.State, requests.ConfirmedAt).SET("processing", clockNow()).WHERE(requests.ID.EQ(uuidParam(id)))); err != nil {
		return domain.PrivacyRequest{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.PrivacyRequest{}, err
	}

	return r.PrivacyStatus(ctx, id, proof)
}

func confirmExport(ctx context.Context, tx pgx.Tx, id, userID string) error {
	_, err := execStmt(ctx, tx, requests.UPDATE(requests.Profile).SET(profileSnapshot(userID)).WHERE(requests.ID.EQ(uuidParam(id))))

	return err
}

func confirmDeletion(ctx context.Context, tx pgx.Tx, id, userID string) error {
	var version int64
	err := queryRow(ctx, tx, anonymizeAccount(userID)).Scan(&version)
	if err != nil {
		return err
	}
	exports := requests.UserID.EQ(uuidParam(userID)).AND(requests.Kind.EQ(pg.Text("export")))
	for _, q := range []pg.Statement{
		revokeSessions(sessions.UserID.EQ(uuidParam(userID))),
		revokeFamilies(families.UserID.EQ(uuidParam(userID))),
		refreshTokens.DELETE().WHERE(refreshTokens.FamilyID.IN(pg.SELECT(families.ID).FROM(families).WHERE(families.UserID.EQ(uuidParam(userID))))),
		recoveryTokens.DELETE().WHERE(recoveryTokens.UserID.EQ(uuidParam(userID))),
		grants.DELETE().WHERE(grants.UserID.EQ(uuidParam(userID))),
		requests.UPDATE(requests.State, requests.Profile).SET("expired", pg.NULL).WHERE(exports),
		exportPages.DELETE().WHERE(exportPages.RequestID.IN(pg.SELECT(requests.ID).FROM(requests).WHERE(exports))),
	} {
		if _, err = execStmt(ctx, tx, q); err != nil {
			return err
		}
	}
	event := domain.DeletionEvent{
		EventID:          id,
		EventType:        "user.deleted.v1",
		SchemaVersion:    1,
		AggregateID:      userID,
		AggregateVersion: version,
		OccurredAt:       time.Now().UTC(),
		Payload: domain.DeletionPayload{
			UserID:    userID,
			RequestID: id,
			Tombstone: true,
		},
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	var position int64
	if err = queryRow(ctx, tx, counter.UPDATE(counter.Position).SET(counter.Position.ADD(pg.Int(1))).WHERE(counter.ID).RETURNING(counter.Position)).Scan(&position); err != nil {
		return err
	}
	if _, err = execStmt(ctx, tx, ledger.INSERT(ledger.Position, ledger.RequestID, ledger.UserID, ledger.Event).VALUES(position, id, userID, payload)); err != nil {
		return err
	}
	_, err = execStmt(ctx, tx, events.INSERT(events.ID, events.AggregateID, events.EventType, events.Payload).VALUES(id, userID, "user.deleted.v1", payload))

	return err
}

func profileSnapshot(userID string) pg.SelectStatement {
	// Явный список полей ограничивает экспорт профиля и исключает секреты.
	fields := []pg.Column{accounts.ID, accounts.Email, accounts.Username, accounts.FirstName, accounts.LastName,
		accounts.BirthDate, accounts.Phone, accounts.AvatarFileID, accounts.Timezone, accounts.Locale, accounts.PublicName,
		accounts.LeaderboardVisible, accounts.CreatedAt}
	args := make([]pg.Expression, 0, len(fields)*2)
	for _, field := range fields {
		args = append(args, pg.Text(field.Name()), field)
	}

	return pg.SELECT(pg.Func("jsonb_build_object", args...)).FROM(accounts).WHERE(accounts.ID.EQ(uuidParam(userID)))
}

func anonymizeAccount(userID string) pg.Statement {
	id := pg.CAST(accounts.ID).AS_TEXT()
	email := pg.Text("deleted+").CONCAT(id).CONCAT(pg.Text("@example.invalid"))
	username := pg.Text("deleted_").CONCAT(pg.Func("substr", pg.Func("md5", id), pg.Int32(1), pg.Int32(24)))

	return accounts.UPDATE(accounts.DeletedAt, accounts.UpdatedAt, accounts.Email, accounts.Username, accounts.PasswordHash,
		accounts.FirstName, accounts.LastName, accounts.BirthDate, accounts.Phone, accounts.AvatarFileID, accounts.Roles, accounts.IsSuperuser,
		accounts.PublicName, accounts.LeaderboardVisible, accounts.EmailVerified, accounts.Timezone, accounts.Locale).
		SET(clockNow(), clockNow(), email, username, "deleted", "", "", pg.NULL, pg.NULL, pg.NULL, pg.StringArray([]string{}...), false,
			false, false, false, "UTC", "ru-RU").WHERE(accounts.ID.EQ(uuidParam(userID))).RETURNING(accounts.SecurityVersion)
}
