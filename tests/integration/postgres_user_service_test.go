//go:build component

package integration

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/overmindv/parker"
	"github.com/overmindv/users/internal/auth"
	"github.com/overmindv/users/internal/domain"
	postgresrepo "github.com/overmindv/users/internal/repository/postgres"
	"github.com/overmindv/users/internal/security"
	"github.com/overmindv/users/internal/usecase"
)

// ids создаёт реальные UUID для PostgreSQL component-теста.
type ids struct{}

// New возвращает новый UUID string.
func (ids) New() string { return uuid.NewString() }

// clock возвращает текущее UTC-время для PostgreSQL component-теста.
type clock struct{}

// Now возвращает текущее время в UTC.
func (clock) Now() time.Time { return time.Now().UTC() }

// TestRegistrationLoginProfileUpdateAndSoftDelete проверяет user lifecycle через PostgreSQL repository.
func TestRegistrationLoginProfileUpdateAndSoftDelete(t *testing.T) {
	dsn := os.Getenv("COMPONENT_TEST_DSN")
	if dsn == "" {
		t.Fatal("COMPONENT_TEST_DSN is required")
	}

	ctx := context.Background()
	pool, err := parker.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if _, err := pool.Exec(ctx, "TRUNCATE privacy_deletion_ledger,privacy_export_pages,privacy_owner_steps,privacy_requests,recovery_mail_outbox,user_recovery_tokens,user_refresh_tokens,user_refresh_families,topic_review_grants, user_sessions, user_outbox_events, users"); err != nil {
		t.Fatal(err)
	}

	repository := postgresrepo.NewUserRepository(pool)
	service := usecase.NewUserService(repository, security.PlainTextHasher{}, auth.NewManager("component-secret", "users", 24*time.Hour), ids{}, clock{})
	registered, err := service.Register(ctx, usecase.RegisterInput{
		Email:     "component@example.com",
		Password:  "password",
		Username:  "component_user",
		FirstName: "Old",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Login(ctx, usecase.LoginInput{
		Email:    "component@example.com",
		Password: "password",
	}); err != nil {
		t.Fatal(err)
	}

	name, username := "New", "component_updated"
	updated, err := service.Update(ctx, usecase.UpdateUserInput{
		ID:        registered.User.ID(),
		FirstName: &name,
		Username:  &username,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.FirstName() != name || updated.Username().String() != username {
		t.Fatalf("profile not updated: %q %q", updated.FirstName(), updated.Username())
	}

	avatarFileID := uuid.NewString()
	updated.SetAvatar(&avatarFileID, clock{}.Now())
	if err := repository.SetAvatar(ctx, updated); err != nil {
		t.Fatalf("set avatar with outbox: %v", err)
	}
	var storedAvatarFileID, eventStatus string
	if err := pool.QueryRow(ctx, `
		SELECT u.avatar_file_id::text,e.status
		  FROM users u JOIN user_outbox_events e ON e.aggregate_id=u.id
		 WHERE u.id=$1 AND e.event_type='user.avatar_changed'`, updated.ID()).Scan(&storedAvatarFileID, &eventStatus); err != nil {
		t.Fatalf("read avatar outbox: %v", err)
	}
	if storedAvatarFileID != avatarFileID || eventStatus != "pending" {
		t.Fatalf("avatar transaction mismatch: file=%s status=%s", storedAvatarFileID, eventStatus)
	}

	if err := service.Delete(ctx, registered.User.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Get(ctx, registered.User.ID()); !errors.Is(err, domain.ErrUserNotFound) {
		t.Fatalf("expected soft-deleted user to be hidden, got %v", err)
	}

	var deletedAt *time.Time
	if err := pool.QueryRow(ctx, "SELECT deleted_at FROM users WHERE id=$1", registered.User.ID()).Scan(&deletedAt); err != nil {
		t.Fatal(err)
	}
	if deletedAt == nil {
		t.Fatal("expected deleted_at to be set")
	}
}
