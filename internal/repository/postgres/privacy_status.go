package postgres

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"slices"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/overmindv/users/internal/domain"
)

func (r *UserRepository) PrivacyStatus(ctx context.Context, id string, proof []byte) (domain.PrivacyRequest, error) {
	var result domain.PrivacyRequest
	var digest []byte
	var live bool
	err := queryRow(ctx, r.pool, requestStatus(id)).Scan(&result.ID, &result.Kind, &result.State, &result.CreatedAt, &result.ExpiresAt, &digest, &live, &result.Publication)
	if err != nil || !live || len(proof) != 32 || subtle.ConstantTimeCompare(digest, proof) != 1 {
		return domain.PrivacyRequest{}, domain.ErrPrivacyRequest
	}
	result.Owners = []domain.PrivacyOwnerStatus{}
	rows, err := queryRows(ctx, r.pool, pg.SELECT(steps.Owner, steps.State, steps.ErrorCode).FROM(steps).WHERE(steps.RequestID.EQ(uuidParam(id))).ORDER_BY(steps.Owner.ASC()))
	if err != nil {
		return domain.PrivacyRequest{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner domain.PrivacyOwnerStatus
		if err = rows.Scan(&owner.Owner, &owner.State, &owner.ErrorCode); err != nil {
			return domain.PrivacyRequest{}, err
		}
		result.Owners = append(result.Owners, owner)
	}

	return result, rows.Err()
}

// AcknowledgePrivacy получает owner только из проверенного service token.
func (r *UserRepository) AcknowledgePrivacy(ctx context.Context, id, owner, state, code string) error {
	if uuid.Validate(id) != nil || !slices.Contains(domain.PrivacyOwners, owner) || (state != privacyCompleted && state != privacyFailed) || (code != "" && code != "processing_failed" && code != "policy_pending") {
		return domain.ErrPrivacyRequest
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var kind string
	if err = queryRow(ctx, tx, pg.SELECT(requests.Kind).FROM(requests).WHERE(requests.ID.EQ(uuidParam(id)).AND(requests.ConfirmedAt.IS_NOT_NULL())).FOR(pg.UPDATE())).Scan(&kind); err != nil || kind != privacyDelete {
		return domain.ErrPrivacyRequest
	}
	if state == privacyCompleted {
		code = ""
	}
	if _, err = execStmt(ctx, tx, steps.UPDATE(steps.State, steps.ErrorCode).SET(state, code).WHERE(ownerStep(id, owner).AND(steps.State.NOT_EQ(pg.Text("completed"))))); err != nil {
		return err
	}
	if _, err = execStmt(ctx, tx, requests.UPDATE(requests.State).SET(pg.CASE().WHEN(allOwnersComplete(id)).THEN(pg.Text("completed")).ELSE(pg.Text("processing"))).WHERE(requests.ID.EQ(uuidParam(id)))); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

type DeletionLedgerPage struct {
	Watermark int64             `json:"watermark"`
	NextAfter int64             `json:"next_after"`
	Events    []json.RawMessage `json:"events"`
}

// DeletionLedger не удаляется по TTL: он защищает от восстановления старых данных.
func (r *UserRepository) DeletionLedger(ctx context.Context, after, watermark int64, limit int) (DeletionLedgerPage, error) {
	if after < 0 || watermark < 0 || limit < 1 || limit > 100 {
		return DeletionLedgerPage{}, domain.ErrPrivacyRequest
	}
	var current int64
	if err := queryRow(ctx, r.pool, pg.SELECT(counter.Position).FROM(counter).WHERE(counter.ID)).Scan(&current); err != nil {
		return DeletionLedgerPage{}, err
	}
	if watermark == 0 {
		watermark = current
	}
	if watermark > current {
		return DeletionLedgerPage{}, domain.ErrPrivacyRequest
	}
	if after > watermark {
		return DeletionLedgerPage{}, domain.ErrPrivacyRequest
	}
	result := DeletionLedgerPage{
		Watermark: watermark,
		NextAfter: watermark,
		Events:    []json.RawMessage{},
	}
	rows, err := queryRows(ctx, r.pool, pg.SELECT(ledger.Position, ledger.Event).FROM(ledger).WHERE(ledger.Position.GT(pg.Int(after)).AND(ledger.Position.LT_EQ(pg.Int(watermark)))).
		ORDER_BY(ledger.Position.ASC()).LIMIT(int64(limit+1)))
	if err != nil {
		return result, err
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		var position int64
		var event []byte
		if err = rows.Scan(&position, &event); err != nil {
			return result, err
		}
		if len(result.Events) == limit {
			result.NextAfter = last

			break
		}
		result.Events = append(result.Events, json.RawMessage(event))
		last = position
	}

	return result, rows.Err()
}

func requestStatus(id string) pg.Statement {
	expired := requests.State.EQ(pg.Text("awaiting_confirmation")).AND(requests.ConfirmUntil.LT_EQ(clockNow()))
	state := pg.CASE().WHEN(expired).THEN(pg.Text("expired")).ELSE(requests.State)
	eventStatus := pg.SELECT(events.Status).FROM(events).WHERE(events.ID.EQ(requests.ID))
	publication := pg.CASE().WHEN(requests.Kind.EQ(pg.Text(privacyDelete))).THEN(pg.COALESCE(pg.WRAP(eventStatus), pg.Text("not_queued"))).ELSE(pg.Text(""))

	return pg.SELECT(requests.ID, requests.Kind, state, requests.CreatedAt, requests.ExpiresAt, requests.ReceiptHash,
		requests.ExpiresAt.GT(clockNow()), publication).FROM(requests).WHERE(requests.ID.EQ(uuidParam(id)))
}
