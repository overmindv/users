//go:build component

package integration

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/overmindv/parker"
	"github.com/overmindv/users/internal/domain"
	postgresrepo "github.com/overmindv/users/internal/repository/postgres"
)

func TestLearnerSettingsPostgres(t *testing.T) {
	pool, err := parker.OpenPool(t.Context(), os.Getenv("COMPONENT_TEST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repo := postgresrepo.NewUserRepository(pool)
	suffix := uuid.NewString()[:8]
	user, err := domain.NewUser(domain.NewUserParams{
		ID:           uuid.NewString(),
		Email:        domain.Email(suffix + "@example.org"),
		Username:     domain.Username("u_" + suffix),
		PasswordHash: "hash",
		FirstName:    "Secret" + suffix,
		Now:          time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Create(t.Context(), user); err != nil {
		t.Fatal(err)
	}
	found, err := repo.ListPublic(t.Context(), user.FirstName(), 10, 0)
	if err != nil || len(found) != 0 {
		t.Fatal("private name searchable", err)
	}
	yes, zone, locale := true, "Asia/Tokyo", "ja-JP"
	patch := domain.ProfilePatch{
		PublicName:         &yes,
		LeaderboardVisible: &yes,
		Timezone:           &zone,
		Locale:             &locale,
	}
	if err := user.UpdateProfile(patch, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := repo.Update(t.Context(), user, patch); err != nil {
		t.Fatal(err)
	}
	restored, err := repo.GetByID(t.Context(), user.ID())
	if err != nil || restored.Timezone() != zone || restored.Locale() != locale || !restored.PublicName() || !restored.LeaderboardVisible() {
		t.Fatal("settings not persisted", err)
	}
	found, err = repo.ListPublic(t.Context(), user.FirstName(), 10, 0)
	if err != nil || len(found) != 1 {
		t.Fatal("public name not searchable", err)
	}
	no := false
	privatePatch := domain.ProfilePatch{
		PublicName:         &no,
		LeaderboardVisible: &no,
	}
	if err := restored.UpdateProfile(privatePatch, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := repo.Update(t.Context(), restored, privatePatch); err != nil {
		t.Fatal(err)
	}
	// Старый снимок public=true не должен отменить opt-out другим изменением.
	if err := repo.Update(t.Context(), user); err != nil {
		t.Fatal(err)
	}
	restored, err = repo.GetByID(t.Context(), user.ID())
	if err != nil || restored.PublicName() || restored.LeaderboardVisible() {
		t.Fatal("stale profile update undid privacy", err)
	}
	found, err = repo.ListPublic(t.Context(), user.FirstName(), 10, 0)
	if err != nil || len(found) != 0 {
		t.Fatal("private name searchable after opt-out", err)
	}
}

func TestCitextLookupAndRank(t *testing.T) {
	ctx := t.Context()
	pool := throttlePool(t)
	repo := postgresrepo.NewUserRepository(pool)
	prefix := "u" + uuid.NewString()[:8]
	created := time.Now().UTC()
	names := []string{"a" + prefix, prefix + "x", prefix}
	ids := make([]string, 0, len(names))
	for _, name := range names {
		id := uuid.NewString()
		user, err := domain.NewUser(domain.NewUserParams{
			ID:           id,
			Username:     domain.Username(name),
			Email:        domain.Email(name + "@example.org"),
			PasswordHash: "hash",
			Now:          created,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = repo.Create(ctx, user); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	upper := strings.ToUpper(prefix)
	byUsername, err := repo.GetByUsername(ctx, domain.Username(upper))
	if err != nil || byUsername.ID() != ids[2] {
		t.Fatal("citext username", err)
	}
	byEmail, err := repo.GetByEmail(ctx, domain.Email(upper+"@EXAMPLE.ORG"))
	if err != nil || byEmail.ID() != ids[2] {
		t.Fatal("citext email", err)
	}
	public, err := repo.ListPublic(ctx, upper, 3, 0)
	if err != nil || len(public) != 3 {
		t.Fatal("ranked search", err)
	}
	for i, name := range []string{prefix, prefix + "x", "a" + prefix} {
		if public[i].Username().String() != name {
			t.Fatalf("rank %d: got %s, want %s", i, public[i].Username().String(), name)
		}
	}
	slices.Sort(ids)
	window, err := repo.List(ctx, upper, 1, 1)
	if err != nil || len(window) != 1 || window[0].ID() != ids[1] {
		t.Fatal("stable search page", err)
	}
	var missing bool
	if err = pool.QueryRow(ctx, "SELECT phone IS NULL AND birth_date IS NULL AND avatar_file_id IS NULL FROM users WHERE id=$1", ids[1]).Scan(&missing); err != nil || !missing {
		t.Fatal("missing optional fields", err)
	}
}
