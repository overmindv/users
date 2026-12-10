//go:build component

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/overmindv/users/internal/domain"
	postgresrepo "github.com/overmindv/users/internal/repository/postgres"
)

// Трассируем настоящий repository, чтобы EXPLAIN не расходился с SQL приложения.
type queryRecorder struct {
	statement string
}

func (r *queryRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	fields := strings.Fields(d.SQL)
	if len(fields) == 0 {
		return ctx
	}
	switch strings.ToUpper(fields[0]) {
	case "WITH", "SELECT", "UPDATE", "DELETE", "INSERT":
		r.statement = d.SQL
	}
	return ctx
}

func (*queryRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestQueueGenericPlans(t *testing.T) {
	ctx := t.Context()
	pool := privacyPool(t)
	userID := uuid.NewString()
	// Сохраняем историю версий одного аватара, чтобы был селективен второй ключ индекса.
	_, err := pool.Exec(ctx, `INSERT INTO users(id,username,email,password_hash,created_at,updated_at,avatar_version)
 VALUES($1,'plan_user','plan@example.org','hash',now(),now(),1001)`, userID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO user_outbox_events(id,aggregate_id,event_type,status,payload)
 SELECT gen_random_uuid(), $1, 'user.avatar_changed','published',jsonb_build_object('version',n)
 FROM generate_series(1,1000) n`, userID); err != nil {
		t.Fatal(err)
	}
	requestID := uuid.NewString()
	if _, err = pool.Exec(ctx, `INSERT INTO privacy_requests(id,user_id,session_id,kind,state,receipt_hash,security_version)
 VALUES($1,$2,gen_random_uuid(),'export','processing',decode(repeat('00',32),'hex'),1)`, requestID, userID); err != nil {
		t.Fatal(err)
	}
	// Завершённые запросы содержат те же шаги владельцев, что и текущий экспорт.
	if _, err = pool.Exec(ctx, `INSERT INTO privacy_requests(id,user_id,session_id,kind,state,receipt_hash,security_version,created_at)
 SELECT gen_random_uuid(),$1,gen_random_uuid(),'export','completed',decode(repeat('00',32),'hex'),1,now()-n*interval '1 day'
 FROM generate_series(1,700) n`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO privacy_owner_steps(request_id,owner,state)
 SELECT r.id,o,CASE WHEN r.id=$1 THEN 'pending' ELSE 'completed' END
 FROM privacy_requests r CROSS JOIN unnest($2::text[]) o`, requestID, domain.PrivacyOwners); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "ANALYZE privacy_owner_steps; ANALYZE privacy_requests; ANALYZE users; ANALYZE user_outbox_events"); err != nil {
		t.Fatal(err)
	}
	recorder := new(queryRecorder)
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = recorder
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer observed.Close()
	// Один backend удерживает параметры планировщика на протяжении всех EXPLAIN.
	planner, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer planner.Release()
	if _, err = planner.Exec(ctx, "SET plan_cache_mode=force_generic_plan; SET enable_seqscan=off"); err != nil {
		t.Fatal(err)
	}
	avatar := postgresrepo.NewAvatarOutbox(observed)
	owner := postgresrepo.NewUserRepository(observed)
	tests := []struct {
		name       string
		run        func() error
		index      string
		expression bool
	}{
		{"avatar_reconciliation", func() error { _, e := avatar.Reconcile(ctx, ""); return e }, "user_outbox_avatar_version_idx", true},
		{"avatar_claim", func() error { _, _, e := avatar.Claim(ctx); return e }, "user_outbox_avatar_version_idx", false},
		{"export_claim", func() error { _, _, e := owner.ClaimPrivacyExport(ctx); return e }, "privacy_owner_due", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder.statement = ""
			if err := tt.run(); err != nil {
				t.Fatal(err)
			}
			if recorder.statement == "" {
				t.Fatal("no repository query")
			}
			// Протокол simple query пропускает $n как параметры GENERIC_PLAN на сервере.
			results, err := planner.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, COSTS OFF) "+recorder.statement).ReadAll()
			if err != nil {
				t.Fatal(err)
			}
			var plan strings.Builder
			versionCond := false
			for _, row := range results[0].Rows {
				line := string(row[0])
				plan.WriteString(line)
				plan.WriteByte('\n')
				if strings.Contains(line, "Index Cond:") && strings.Contains(line, "payload") && strings.Contains(line, "version") {
					versionCond = true
				}
			}
			if !strings.Contains(plan.String(), tt.index) {
				t.Fatalf("missing %s in generic plan:\n%s", tt.index, plan.String())
			}
			if tt.expression && !versionCond {
				t.Fatalf("version expression missing from index condition:\n%s", plan.String())
			}
		})
	}
}

func TestRepositoryPagination(t *testing.T) {
	ctx := t.Context()
	pool := privacyPool(t)
	repo := postgresrepo.NewUserRepository(pool)
	id, topic := uuid.New(), uuid.New()
	user, err := domain.NewUser(domain.NewUserParams{
		ID:           id.String(),
		Username:     "page_user",
		Email:        "page@example.org",
		PasswordHash: "hash",
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "INSERT INTO topic_review_grants(topic_id,user_id) VALUES($1,$2)", topic, id); err != nil {
		t.Fatal(err)
	}
	methods := []struct {
		name      string
		hasOffset bool
		read      func(int, int) (int, error)
	}{
		{"list", true, func(limit, offset int) (int, error) { v, e := repo.List(ctx, "", limit, offset); return len(v), e }},
		{"list_public", true, func(limit, offset int) (int, error) {
			v, e := repo.ListPublic(ctx, "", limit, offset)
			return len(v), e
		}},
		{"list_grants", false, func(limit, _ int) (int, error) {
			v, e := repo.ListReviewGrants(ctx, topic, uuid.Nil, limit)
			return len(v), e
		}},
	}
	for _, method := range methods {
		t.Run(method.name, func(t *testing.T) {
			for _, tc := range []struct {
				limit  int
				offset int
				want   int
				code   string
			}{{-1, 0, 0, "2201W"}, {0, 0, 0, ""}, {1, 0, 1, ""}, {1, 1, 0, ""}, {1, -1, 0, "2201X"}} {
				if tc.offset != 0 && !method.hasOffset {
					continue
				}
				n, err := method.read(tc.limit, tc.offset)
				if tc.code != "" {
					var cause *pgconn.PgError
					if !errors.As(err, &cause) || cause.Code != tc.code || n != 0 {
						t.Errorf("limit=%d offset=%d: rows=%d error=%v, want SQLSTATE %s", tc.limit, tc.offset, n, err, tc.code)
					}
				} else if err != nil || n != tc.want {
					t.Errorf("limit=%d offset=%d: rows=%d error=%v, want %d", tc.limit, tc.offset, n, err, tc.want)
				}
			}
		})
	}
}
