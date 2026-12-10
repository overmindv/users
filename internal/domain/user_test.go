package domain

import (
	"errors"
	"testing"
	"time"
)

func TestEmail(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr error
	}{
		{
			name:  "lowercase and trim",
			input: " User@Example.COM ",
			want:  "user@example.com",
		},
		{
			name:    "invalid address",
			input:   "broken",
			wantErr: ErrInvalidEmail,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			email, err := NewEmail(test.input)
			if !errors.Is(err, test.wantErr) || (err == nil && email.String() != test.want) {
				t.Fatalf("NewEmail(%q) = %q, %v; want %q, %v", test.input, email, err, test.want, test.wantErr)
			}
		})
	}
}

func TestPhone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr error
	}{
		{
			name:  "international number",
			input: "+79991234567",
			want:  "+79991234567",
		},
		{
			name:    "local number",
			input:   "89991234567",
			wantErr: ErrInvalidPhone,
		},
		{
			name: "empty number",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			phone, err := NewPhone(test.input)
			if !errors.Is(err, test.wantErr) || (err == nil && phone.String() != test.want) {
				t.Fatalf("NewPhone(%q) = %q, %v; want %q, %v", test.input, phone, err, test.want, test.wantErr)
			}
		})
	}
}

func TestUsername(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr error
	}{
		{
			name:  "lowercase and trim",
			input: " Alice_1 ",
			want:  "alice_1",
		},
		{
			name:    "invalid character",
			input:   "a!",
			wantErr: ErrInvalidUsername,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			username, err := NewUsername(test.input)
			if !errors.Is(err, test.wantErr) || (err == nil && username.String() != test.want) {
				t.Fatalf("NewUsername(%q) = %q, %v; want %q, %v", test.input, username, err, test.want, test.wantErr)
			}
		})
	}
}

// TestRestoreAndAllProfileFields проверяет восстановление пользователя и обновление всех полей профиля.
func TestRestoreAndAllProfileFields(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	birthDate := now.AddDate(-20, 0, 0)
	deletedAt := now.Add(time.Hour)
	email, _ := NewEmail("user@example.com")
	username, _ := NewUsername("alice")
	phone, _ := NewPhone("+79991234567")

	user := RestoreUser(RestoreUserParams{
		NewUserParams: NewUserParams{
			ID:           "id",
			Email:        email,
			PasswordHash: "password",
			Username:     username,
			FirstName:    "A",
			LastName:     "B",
			BirthDate:    &birthDate,
			Phone:        phone,
		},
		CreatedAt: now,
		UpdatedAt: now,
		DeletedAt: &deletedAt,
	})
	if user.ID() != "id" || user.Email() != email || user.PasswordHash() != "password" || user.Username() != username || user.LastName() != "B" || user.BirthDate() == nil || user.CreatedAt() != now || user.UpdatedAt() != now || user.DeletedAt() == nil {
		t.Fatalf("restored user does not preserve state")
	}

	newUsername, _ := NewUsername("alice_new")
	first, last := "New", "Name"
	newBirthDate := birthDate.AddDate(1, 0, 0)
	newBirthDatePtr := &newBirthDate

	if err := user.UpdateProfile(ProfilePatch{
		Username:  &newUsername,
		FirstName: &first,
		LastName:  &last,
		BirthDate: &newBirthDatePtr,
		Phone:     &phone,
	}, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if user.Username() != newUsername || user.LastName() != last || !user.BirthDate().Equal(newBirthDate) {
		t.Fatal("all profile fields were not updated")
	}

	var cleared *time.Time
	if err := user.UpdateProfile(ProfilePatch{
		BirthDate: &cleared,
	}, now.Add(3*time.Hour)); err != nil || user.BirthDate() != nil {
		t.Fatalf("clear birth date: %v", err)
	}
}

// TestUserRejectsInvalidNamesOnCreateAndUpdate проверяет ограничения длины имени и фамилии.
func TestUserRejectsInvalidNamesOnCreateAndUpdate(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	email, _ := NewEmail("user@example.com")
	username, _ := NewUsername("alice")
	longName := string(make([]rune, 101))

	if _, err := NewUser(NewUserParams{
		ID:           "id",
		Email:        email,
		Username:     username,
		PasswordHash: "password",
		FirstName:    longName,
		Now:          now,
	}); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("expected invalid first name, got %v", err)
	}

	user, _ := NewUser(NewUserParams{
		ID:           "id",
		Email:        email,
		Username:     username,
		PasswordHash: "password",
		Now:          now,
	})
	if user.Roles() == nil {
		t.Fatal("empty user roles must be encoded as an empty slice, not nil")
	}

	if err := user.UpdateProfile(ProfilePatch{
		LastName: &longName,
	}, now); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("expected invalid last name, got %v", err)
	}

	future := now.Add(time.Hour)
	futurePtr := &future
	if err := user.UpdateProfile(ProfilePatch{
		BirthDate: &futurePtr,
	}, now); !errors.Is(err, ErrInvalidBirthDate) {
		t.Fatalf("expected invalid birth date, got %v", err)
	}
}

// TestNewUserRequiresAggregateIdentity проверяет обязательные поля при создании пользователя.
func TestNewUserRequiresAggregateIdentity(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	email, _ := NewEmail("user@example.com")
	username, _ := NewUsername("alice")

	tests := []struct {
		name   string
		params NewUserParams
		want   error
	}{
		{
			name: "id",
			params: NewUserParams{
				Email:        email,
				Username:     username,
				PasswordHash: "password",
				Now:          now,
			},
			want: ErrInvalidUserID,
		},
		{
			name: "email",
			params: NewUserParams{
				ID:           "id",
				Username:     username,
				PasswordHash: "password",
				Now:          now,
			},
			want: ErrInvalidEmail,
		},
		{
			name: "username",
			params: NewUserParams{
				ID:           "id",
				Email:        email,
				PasswordHash: "password",
				Now:          now,
			},
			want: ErrInvalidUsername,
		},
		{
			name: "password",
			params: NewUserParams{
				ID:       "id",
				Email:    email,
				Username: username,
				Now:      now,
			},
			want: ErrInvalidPassword,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if _, err := NewUser(test.params); !errors.Is(err, test.want) {
				t.Fatalf("expected %v, got %v", test.want, err)
			}
		})
	}
}

// TestUserUpdateAndDelete проверяет обновление профиля и пометку пользователя как удалённого.
func TestUserUpdateAndDelete(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	email, _ := NewEmail("user@example.com")
	username, _ := NewUsername("alice")

	user, err := NewUser(NewUserParams{
		ID:           "id",
		Email:        email,
		Username:     username,
		PasswordHash: "password",
		Now:          now,
	})
	if err != nil {
		t.Fatal(err)
	}

	name := " Alice "
	phone, _ := NewPhone("+79991234567")
	if err := user.UpdateProfile(ProfilePatch{
		FirstName: &name,
		Phone:     &phone,
	}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	if user.FirstName() != "Alice" || user.Phone() != phone {
		t.Fatalf("unexpected profile: %q %q", user.FirstName(), user.Phone())
	}

	user.SoftDelete(now.Add(2 * time.Hour))
	if user.DeletedAt() == nil {
		t.Fatal("expected soft deletion")
	}
}

// TestUserRolesAndAdminState проверяет нормализацию ролей и правила admin/superuser.
func TestUserRolesAndAdminState(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	email, _ := NewEmail("user@example.com")
	username, _ := NewUsername("alice")
	user, err := NewUser(NewUserParams{
		ID:           "id",
		Email:        email,
		Username:     username,
		PasswordHash: "password",
		Roles:        []string{" admin ", "ADMIN", ""},
		Now:          now,
	})
	if err != nil {
		t.Fatal(err)
	}

	if !user.IsAdmin() || user.IsSuperuser() || len(user.Roles()) != 1 {
		t.Fatalf("expected regular admin role, got roles=%v superuser=%v", user.Roles(), user.IsSuperuser())
	}

	roles := user.Roles()
	roles[0] = "changed"
	if user.Roles()[0] != RoleAdmin {
		t.Fatal("Roles() must return a defensive copy")
	}

	if err := user.SetAdmin(false, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if user.IsAdmin() {
		t.Fatalf("expected admin role to be removed, got %v", user.Roles())
	}

	user.PromoteSuperuser(now.Add(2 * time.Hour))
	if !user.IsSuperuser() || !user.IsAdmin() {
		t.Fatalf("expected superuser to be admin, got roles=%v", user.Roles())
	}

	if err := user.SetAdmin(false, now.Add(3*time.Hour)); !errors.Is(err, ErrCannotDemoteSuperuser) {
		t.Fatalf("expected superuser demotion to fail, got %v", err)
	}
}

// TestUserRejectsFutureBirthDate проверяет запрет даты рождения в будущем.
func TestUserRejectsFutureBirthDate(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)
	email, _ := NewEmail("user@example.com")
	username, _ := NewUsername("alice")

	_, err := NewUser(NewUserParams{
		ID:           "id",
		Email:        email,
		Username:     username,
		PasswordHash: "password",
		BirthDate:    &future,
		Now:          now,
	})
	if !errors.Is(err, ErrInvalidBirthDate) {
		t.Fatalf("expected ErrInvalidBirthDate, got %v", err)
	}
}
