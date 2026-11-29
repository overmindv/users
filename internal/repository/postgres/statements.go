package postgres

import (
	"context"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/overmindv/users/internal/adapter/postgres/generated/table"
)

// search_path задаёт соединение сервиса, включая изолированные схемы в тестах.
var (
	accounts      = table.Users.FromSchema("")
	sessions      = table.UserSessions.FromSchema("")
	families      = table.UserRefreshFamilies.FromSchema("")
	refreshTokens = table.UserRefreshTokens.FromSchema("")
	buckets       = table.LoginThrottleBuckets.FromSchema("")
)

type executor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func execStmt(ctx context.Context, db executor, stmt pg.Statement) (pgconn.CommandTag, error) {
	sql, args := stmt.Sql()

	return db.Exec(ctx, sql, args...)
}

func queryRow(ctx context.Context, db executor, stmt pg.Statement) pgx.Row {
	sql, args := stmt.Sql()

	return db.QueryRow(ctx, sql, args...)
}

func queryRows(ctx context.Context, db executor, stmt pg.Statement) (pgx.Rows, error) {
	sql, args := stmt.Sql()

	return db.Query(ctx, sql, args...)
}

func uuidParam(id string) pg.StringExpression { return pg.CAST(pg.Text(id)).AS_UUID() }

func citext(value string) pg.StringExpression {
	return pg.StringExp(pg.CAST(pg.Text(value)).AS("citext"))
}

func clockNow() pg.TimestampzExpression { return pg.TimestampzExp(pg.Func("clock_timestamp")) }

func activeAccount(id string) pg.BoolExpression {
	return accounts.ID.EQ(uuidParam(id)).AND(accounts.DeletedAt.IS_NULL())
}
