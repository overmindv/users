package postgres

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strings"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

// LoginThrottler разделяет TTL-счётчики всех реплик в PostgreSQL.
type LoginThrottler struct {
	pool       *pgxpool.Pool
	secret     []byte
	emailLimit int
	ipLimit    int
	window     time.Duration
}

// NewLoginThrottler получает проверенные настройки; секрет общий для всех реплик.
func NewLoginThrottler(pool *pgxpool.Pool, secret string, emailLimit, ipLimit int, window time.Duration) *LoginThrottler {
	return &LoginThrottler{
		pool:       pool,
		secret:     []byte(secret),
		emailLimit: emailLimit,
		ipLimit:    ipLimit,
		window:     window,
	}
}

func (t *LoginThrottler) digest(scope, value string) string {
	mac := hmac.New(sha256.New, t.secret)
	_, _ = mac.Write([]byte("login-throttle-v1\n" + scope + "\n" + value))

	return hex.EncodeToString(mac.Sum(nil))
}

// Check атомарно учитывает оба лимита. Отказ тоже учитывается в пределах окна.
func (t *LoginThrottler) Check(ctx context.Context, email, ip string) (bool, error) {
	if addr, err := netip.ParseAddr(ip); err == nil {
		ip = addr.Unmap().WithZone("").String()
	} else {
		ip = "unknown"
	}
	tx, err := t.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin login throttle: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	allowed := true
	for _, bucket := range []struct {
		scope string
		key   string
		limit int
	}{
		{"ip", ip, t.ipLimit},
		{"email", strings.ToLower(strings.TrimSpace(email)), t.emailLimit},
	} {
		var attempts int
		err = queryRow(ctx, tx, consumeBucket(bucket.scope, t.digest(bucket.scope, bucket.key), bucket.limit, t.window.Milliseconds())).Scan(&attempts)
		if err != nil {
			return false, fmt.Errorf("consume login throttle: %w", err)
		}
		allowed = attempts <= bucket.limit
		// Заблокированный IP не создаёт новые email buckets и не расходует чужую квоту.
		if !allowed {
			break
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit login throttle: %w", err)
	}

	return allowed, nil
}

// ResetEmail сбрасывает только email: успешный вход не обнуляет ограничение IP.
func (t *LoginThrottler) ResetEmail(ctx context.Context, email string) error {
	_, err := execStmt(ctx, t.pool, buckets.DELETE().WHERE(buckets.Scope.EQ(pg.Text("email")).AND(buckets.KeyHash.EQ(pg.Text(t.digest("email", strings.ToLower(strings.TrimSpace(email))))))))
	if err != nil {
		return fmt.Errorf("reset login throttle: %w", err)
	}

	return nil
}

// Cleanup удаляет ограниченный пакет, не блокируя активные запросы и другие реплики.
func (t *LoginThrottler) Cleanup(ctx context.Context) error {
	_, err := execStmt(ctx, t.pool, buckets.DELETE().WHERE(pg.ROW(buckets.Scope, buckets.KeyHash).IN(
		pg.SELECT(buckets.Scope, buckets.KeyHash).FROM(buckets).WHERE(buckets.ExpiresAt.LT_EQ(statementNow())).
			ORDER_BY(buckets.ExpiresAt.ASC()).LIMIT(1000).FOR(pg.UPDATE().SKIP_LOCKED()))))
	if err != nil {
		return fmt.Errorf("cleanup login throttle: %w", err)
	}

	return nil
}

func statementNow() pg.TimestampzExpression { return pg.TimestampzExp(pg.Func("statement_timestamp")) }

func consumeBucket(scope, key string, limit int, millis int64) pg.Statement {
	until := statementNow().ADD(pg.INTERVAL(1, pg.MILLISECOND).MUL(pg.Int64(millis)))
	expired := buckets.ExpiresAt.LT_EQ(statementNow())
	attempts := pg.CASE().WHEN(expired).THEN(pg.Int(1)).ELSE(pg.LEAST(buckets.Attempts.ADD(pg.Int(1)), pg.Int(int64(limit)+1)))
	expiry := pg.CASE().WHEN(expired).THEN(until).ELSE(buckets.ExpiresAt)

	return buckets.INSERT(buckets.Scope, buckets.KeyHash, buckets.Attempts, buckets.ExpiresAt).VALUES(scope, key, 1, until).
		ON_CONFLICT(buckets.Scope, buckets.KeyHash).DO_UPDATE(pg.SET(buckets.Attempts.SET(pg.IntExp(attempts)), buckets.ExpiresAt.SET(pg.TimestampzExp(expiry)))).
		RETURNING(buckets.Attempts)
}
