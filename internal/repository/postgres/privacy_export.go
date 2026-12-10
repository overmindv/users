package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/users/internal/domain"
	"github.com/overmindv/users/internal/privacyowner"
)

type ExportJob struct {
	RequestID  string
	UserID     string
	Owner      string
	Cursor     string
	Watermark  string
	ClaimToken string
	Attempts   int
}

func (r *UserRepository) ClaimPrivacyExport(ctx context.Context) (ExportJob, bool, error) {
	var job ExportJob
	// Падение последней попытки не должно создавать девятую.
	_, err := execStmt(ctx, r.pool, exhaustExports())
	if err != nil {
		return job, false, err
	}
	_, err = execStmt(ctx, r.pool, requests.UPDATE(requests.State).SET("failed").WHERE(processingExport().AND(pg.EXISTS(
		pg.SELECT(steps.RequestID).FROM(steps).WHERE(steps.RequestID.EQ(requests.ID).AND(steps.State.EQ(pg.Text("failed"))))))))
	if err != nil {
		return job, false, err
	}
	token := uuid.NewString()
	err = queryRow(ctx, r.pool, claimExport(token)).Scan(&job.RequestID, &job.UserID, &job.Owner, &job.Cursor, &job.Watermark, &job.Attempts, &job.ClaimToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return job, false, nil
	}

	return job, err == nil, err
}

func (r *UserRepository) SavePrivacyExport(ctx context.Context, job ExportJob, page domain.ExportPage) error {
	if err := privacyowner.ValidatePage(job.Owner, job.UserID, job.Cursor, job.Watermark, page); err != nil {
		return err
	}
	payload, err := json.Marshal(page)
	if err != nil {
		return err
	}
	if len(payload) > privacyowner.MaxPageBytes {
		return domain.ErrPrivacyRequest
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var active bool
	if err = queryRow(ctx, tx, pg.SELECT(accounts.DeletedAt.IS_NULL()).FROM(accounts).WHERE(accounts.ID.EQ(uuidParam(job.UserID))).FOR(pg.UPDATE())).Scan(&active); err != nil || !active {
		return domain.ErrPrivacyRequest
	}
	var state string
	if err = queryRow(ctx, tx, pg.SELECT(requests.State).FROM(requests).WHERE(pg.AND(requests.ID.EQ(uuidParam(job.RequestID)), requests.UserID.EQ(uuidParam(job.UserID)),
		requests.Kind.EQ(pg.Text("export")), requests.ExpiresAt.GT(clockNow()))).FOR(pg.UPDATE())).Scan(&state); err != nil || state != "processing" {
		return domain.ErrPrivacyRequest
	}
	var pages int
	var cursor string
	err = queryRow(ctx, tx, pg.SELECT(steps.Pages, steps.Cursor).FROM(steps).WHERE(liveExport(job)).FOR(pg.UPDATE())).Scan(&pages, &cursor)
	if err != nil || cursor != job.Cursor {
		return domain.ErrPrivacyRequest
	}
	var bytes int64
	var reused bool
	if err = queryRow(ctx, tx, pg.SELECT(pg.COALESCE(pg.SUMi(steps.Bytes), pg.Int(0))).FROM(steps).WHERE(steps.RequestID.EQ(uuidParam(job.RequestID)))).Scan(&bytes); err != nil {
		return err
	}
	if err = queryRow(ctx, tx, pg.SELECT(pg.EXISTS(pg.SELECT(exportPages.RequestID).FROM(exportPages).WHERE(pg.AND(exportPages.RequestID.EQ(uuidParam(job.RequestID)),
		exportPages.Owner.EQ(pg.Text(job.Owner)), jsonField(exportPages.Payload, pg.Text("next_cursor")).EQ(pg.Text(page.NextCursor))))))).Scan(&reused); err != nil {
		return err
	}
	if pages >= 1000 || bytes+int64(len(payload)) > 10<<20 || (page.NextCursor != "" && reused) {
		return domain.ErrPrivacyRequest
	}
	if _, err = execStmt(ctx, tx, exportPages.INSERT(exportPages.RequestID, exportPages.Owner, exportPages.Page, exportPages.Payload).VALUES(job.RequestID, job.Owner, pages, payload)); err != nil {
		return err
	}
	nextState := privacyPending
	if page.NextCursor == "" {
		nextState = privacyCompleted
	}
	_, err = execStmt(ctx, tx, steps.UPDATE(steps.State, steps.Cursor, steps.Watermark, steps.Pages, steps.Bytes, steps.Attempts, steps.ErrorCode, steps.ClaimToken, steps.LeaseUntil, steps.AvailableAt).
		SET(nextState, page.NextCursor, page.Watermark, steps.Pages.ADD(pg.Int(1)), steps.Bytes.ADD(pg.Int(int64(len(payload)))), 0, "", pg.NULL, pg.NULL, clockNow()).
		WHERE(ownerStep(job.RequestID, job.Owner)))
	if err != nil {
		return err
	}
	if _, err = execStmt(ctx, tx, requests.UPDATE(requests.State).SET("completed").WHERE(requests.ID.EQ(uuidParam(job.RequestID)).AND(allOwnersComplete(job.RequestID)))); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func (r *UserRepository) RetryPrivacyExport(ctx context.Context, job ExportJob) error {
	delay := time.Duration(1<<min(job.Attempts, 8)) * time.Second
	_, err := execStmt(ctx, r.pool, steps.UPDATE(steps.State, steps.ErrorCode, steps.AvailableAt, steps.ClaimToken, steps.LeaseUntil).
		SET(pg.CASE().WHEN(steps.Attempts.GT_EQ(pg.Int(8))).THEN(pg.Text("failed")).ELSE(pg.Text("pending")),
			"owner_export_failed", clockNow().ADD(pg.CAST(pg.Text(delay.String())).AS_INTERVAL()), pg.NULL, pg.NULL).WHERE(liveExport(job)))

	return err
}

type PrivacyExport struct {
	Profile json.RawMessage                `json:"profile"`
	Pages   map[string][]domain.ExportPage `json:"services"`
}

func (r *UserRepository) DownloadPrivacyExport(ctx context.Context, userID, id string) (PrivacyExport, error) {
	result := PrivacyExport{
		Pages: map[string][]domain.ExportPage{},
	}
	// Один snapshot не допускает выдачу половины артефакта при concurrent cleanup.
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = queryRow(ctx, tx, pg.SELECT(requests.Profile).FROM(requests.INNER_JOIN(accounts, accounts.ID.EQ(requests.UserID))).
		WHERE(pg.AND(requests.ID.EQ(uuidParam(id)), requests.UserID.EQ(uuidParam(userID)), requests.Kind.EQ(pg.Text("export")),
			requests.State.EQ(pg.Text("completed")), requests.ExpiresAt.GT(clockNow()), accounts.DeletedAt.IS_NULL()))).Scan(&result.Profile)
	if err != nil {
		return result, domain.ErrPrivacyRequest
	}
	rows, err := queryRows(ctx, tx, pg.SELECT(exportPages.Owner, exportPages.Payload).FROM(exportPages).WHERE(exportPages.RequestID.EQ(uuidParam(id))).ORDER_BY(exportPages.Owner.ASC(), exportPages.Page.ASC()))
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var owner string
		var payload []byte
		if err = rows.Scan(&owner, &payload); err != nil {
			rows.Close()

			return result, err
		}
		var page domain.ExportPage
		if err = json.Unmarshal(payload, &page); err != nil {
			rows.Close()

			return result, err
		}
		result.Pages[owner] = append(result.Pages[owner], page)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}

	return result, tx.Commit(ctx)
}

func (r *UserRepository) ExpirePrivacyExports(ctx context.Context) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := queryRows(ctx, tx, pg.SELECT(requests.ID).FROM(requests).WHERE(pg.AND(requests.Kind.EQ(pg.Text("export")), requests.ExpiresAt.LT_EQ(clockNow()),
		requests.Profile.IS_NOT_NULL().OR(requests.State.NOT_EQ(pg.Text("expired"))))).ORDER_BY(requests.ExpiresAt.ASC()).LIMIT(100).FOR(pg.UPDATE().SKIP_LOCKED()))
	if err != nil {
		return err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()

			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if _, err = execStmt(ctx, tx, exportPages.DELETE().WHERE(exportPages.RequestID.EQ(pg.ANY(uuidArray(ids))))); err != nil {
		return err
	}
	if _, err = execStmt(ctx, tx, requests.UPDATE(requests.State, requests.Profile).SET("expired", pg.NULL).WHERE(requests.ID.EQ(pg.ANY(uuidArray(ids))))); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func ownerStep(requestID, owner string) pg.BoolExpression {
	return steps.RequestID.EQ(uuidParam(requestID)).AND(steps.Owner.EQ(pg.Text(owner)))
}

func liveExport(job ExportJob) pg.BoolExpression {
	return pg.AND(ownerStep(job.RequestID, job.Owner), steps.State.EQ(pg.Text("running")), steps.ClaimToken.EQ(uuidParam(job.ClaimToken)), steps.LeaseUntil.GT(clockNow()))
}

func allOwnersComplete(id string) pg.BoolExpression {
	return pg.NOT(pg.EXISTS(pg.SELECT(steps.RequestID).FROM(steps).WHERE(steps.RequestID.EQ(uuidParam(id)).AND(steps.State.NOT_EQ(pg.Text("completed"))))))
}

func processingExport() pg.BoolExpression {
	return requests.Kind.EQ(pg.Text("export")).AND(requests.State.EQ(pg.Text("processing")))
}

// Состояния в предикате privacy_owner_due должны быть видны generic plan.
var runningOwnerState = pg.RawString("'running'")

func exhaustExports() pg.Statement {
	exhausted := pg.CTE("exhausted")
	pick := pg.SELECT(steps.RequestID, steps.Owner).FROM(steps.INNER_JOIN(requests, requests.ID.EQ(steps.RequestID))).
		WHERE(pg.AND(processingExport(), steps.State.EQ(runningOwnerState), steps.LeaseUntil.LT(clockNow()), steps.Attempts.GT_EQ(pg.Int(8)))).
		ORDER_BY(steps.RequestID.ASC(), steps.Owner.ASC()).LIMIT(100).FOR(pg.UPDATE().OF(steps).SKIP_LOCKED())
	mark := steps.UPDATE(steps.State, steps.ErrorCode).SET("failed", "attempts_exhausted").FROM(exhausted).
		WHERE(steps.RequestID.EQ(steps.RequestID.From(exhausted)).AND(steps.Owner.EQ(steps.Owner.From(exhausted))))

	return pg.WITH(exhausted.AS(pick))(mark)
}

func claimExport(token string) pg.Statement {
	candidate := pg.CTE("candidate")
	due := steps.State.EQ(pendingState).AND(steps.AvailableAt.LT_EQ(clockNow()))
	stale := steps.State.EQ(runningOwnerState).AND(steps.LeaseUntil.LT(clockNow()))
	pick := pg.SELECT(steps.RequestID, steps.Owner).FROM(steps.INNER_JOIN(requests, requests.ID.EQ(steps.RequestID)).INNER_JOIN(accounts, accounts.ID.EQ(requests.UserID))).
		WHERE(pg.AND(processingExport(), requests.ExpiresAt.GT(clockNow()), accounts.DeletedAt.IS_NULL(), steps.Attempts.LT(pg.Int(8)), due.OR(stale))).
		ORDER_BY(steps.AvailableAt.ASC(), steps.RequestID.ASC(), steps.Owner.ASC()).LIMIT(1).FOR(pg.UPDATE().OF(steps).SKIP_LOCKED())
	claim := steps.UPDATE(steps.State, steps.Attempts, steps.ClaimToken, steps.LeaseUntil).
		SET("running", steps.Attempts.ADD(pg.Int(1)), uuidParam(token), clockNow().ADD(pg.INTERVAL(1, pg.MINUTE))).
		FROM(candidate, requests).WHERE(pg.AND(steps.RequestID.EQ(steps.RequestID.From(candidate)), steps.Owner.EQ(steps.Owner.From(candidate)), requests.ID.EQ(steps.RequestID))).
		RETURNING(steps.RequestID, requests.UserID, steps.Owner, steps.Cursor, steps.Watermark, steps.Attempts, steps.ClaimToken)

	return pg.WITH(candidate.AS(pick))(claim)
}
