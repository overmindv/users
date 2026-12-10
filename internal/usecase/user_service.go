package usecase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/overmindv/users/internal/domain"
)

// UserService реализует бизнес-сценарии пользователей, профиля, входа и ролей.
type UserService struct {
	repository       UserRepository
	passwords        PasswordHasher
	tokens           TokenManager
	ids              IDGenerator
	clock            Clock
	media            UserMediaStorage
	throttler        LoginThrottler
	localCredentials bool
	privacyEnabled   bool
}

// SetPrivacyEnabled переводит удаление на подтверждаемый workflow.
func (s *UserService) SetPrivacyEnabled(enabled bool) { s.privacyEnabled = enabled }

// NewUserServiceWithMedia собирает Users usecase с проверкой файлов через Media.
func NewUserServiceWithMedia(repository UserRepository, passwords PasswordHasher, tokens TokenManager, ids IDGenerator, clock Clock, media UserMediaStorage) *UserService {
	service := NewUserService(repository, passwords, tokens, ids, clock)
	service.media = media

	return service
}

// NewUserService собирает user usecase из repository, password service, token manager, ID generator и clock.
func NewUserService(repository UserRepository, passwords PasswordHasher, tokens TokenManager, ids IDGenerator, clock Clock) *UserService {
	return &UserService{
		repository:       repository,
		passwords:        passwords,
		tokens:           tokens,
		ids:              ids,
		clock:            clock,
		localCredentials: true,
	}
}

// SetLoginThrottler задаёт ограничитель попыток входа. nil допустим и отключает лимит.
func (s *UserService) SetLoginThrottler(throttler LoginThrottler) {
	s.throttler = throttler
}

// EnsureBootstrapSuperuser создаёт или повышает первого суперпользователя из конфигурации запуска.
func (s *UserService) EnsureBootstrapSuperuser(ctx context.Context, input BootstrapSuperuserInput) error {
	input.Email = strings.TrimSpace(input.Email)
	input.Username = strings.TrimSpace(input.Username)
	if input.Email == "" || input.Username == "" || input.Password == "" {
		return nil
	}
	if len(input.Password) < 8 {
		return domain.ErrInvalidPassword
	}

	email, err := domain.NewEmail(input.Email)
	if err != nil {
		return err
	}

	existing, err := s.repository.GetByEmail(ctx, email)
	if err == nil {
		if existing.IsSuperuser() {
			return nil
		}
		// Повышаем уже существующего пользователя, чтобы bootstrap был идемпотентным и не создавал дубль по email.
		existing.PromoteSuperuser(s.clock.Now())

		return s.repository.UpdateRoles(ctx, existing)
	}
	if !errors.Is(err, domain.ErrUserNotFound) {
		return fmt.Errorf("get bootstrap superuser: %w", err)
	}

	username, err := domain.NewUsername(input.Username)
	if err != nil {
		return err
	}

	hash, err := s.passwords.Hash(input.Password)
	if err != nil {
		return fmt.Errorf("hash bootstrap password: %w", err)
	}

	user, err := domain.NewUser(domain.NewUserParams{
		ID:           s.ids.New(),
		Email:        email,
		PasswordHash: hash,
		Username:     username,
		FirstName:    input.FirstName,
		LastName:     input.LastName,
		Roles:        []string{domain.RoleAdmin},
		IsSuperuser:  true,
		Now:          s.clock.Now(),
	})
	if err != nil {
		return err
	}

	return s.repository.Create(ctx, user)
}

// Register создаёт обычного пользователя и сразу выпускает JWT для входа.
func (s *UserService) Register(ctx context.Context, input RegisterInput) (*AuthResult, error) {
	if len(input.Password) < 8 {
		return nil, domain.ErrInvalidPassword
	}

	email, err := domain.NewEmail(input.Email)
	if err != nil {
		return nil, err
	}

	username, err := domain.NewUsername(input.Username)
	if err != nil {
		return nil, err
	}

	phone, err := domain.NewPhone(input.Phone)
	if err != nil {
		return nil, err
	}

	hash, err := s.passwords.Hash(input.Password)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}

	user, err := domain.NewUser(domain.NewUserParams{
		ID:           s.ids.New(),
		Email:        email,
		PasswordHash: hash,
		Username:     username,
		FirstName:    input.FirstName,
		LastName:     input.LastName,
		BirthDate:    input.BirthDate,
		Phone:        phone,
		Now:          s.clock.Now(),
	})
	if err != nil {
		return nil, err
	}

	if err := s.repository.Create(ctx, user); err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}

	return s.authResult(ctx, user, input.RefreshSession)
}

// Login проверяет email и пароль существующего пользователя и возвращает JWT.
// Если пользователь не найден, аккаунт не создаётся и возвращается ошибка входа.
// Число попыток по email ограничивается throttler против перебора пароля, а устаревший
// hash пароля лениво пере-хэшируется Argon2id после успешной проверки.
func (s *UserService) Login(ctx context.Context, input LoginInput) (*AuthResult, error) {
	email, err := domain.NewEmail(input.Email)
	if err != nil {
		return nil, domain.ErrInvalidCredentials
	}

	key := email.String()
	if s.throttler != nil {
		allowed, throttleErr := s.throttler.Check(ctx, key, input.ClientIP)
		if throttleErr != nil {
			return nil, fmt.Errorf("check login throttle: %w", throttleErr)
		}
		if !allowed {
			return nil, domain.ErrTooManyRequests
		}
	}

	user, err := s.repository.GetByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, domain.ErrUserNotFound) {
			return nil, domain.ErrInvalidCredentials
		}

		return nil, fmt.Errorf("get user by email: %w", err)
	}

	if !s.localCredentials && (strings.HasPrefix(user.ID(), "00000000-0000-0000-0000-0000000000") || !strings.HasPrefix(user.PasswordHash(), "$argon2id$")) {
		return nil, domain.ErrInvalidCredentials
	}

	if err := s.passwords.Compare(user.PasswordHash(), input.Password); err != nil {
		return nil, domain.ErrInvalidCredentials
	}

	if s.throttler != nil {
		if err := s.throttler.ResetEmail(ctx, key); err != nil {
			return nil, fmt.Errorf("reset login throttle: %w", err)
		}
	}

	if s.passwords.RequiresUpgrade(user.PasswordHash()) {
		hash, err := s.passwords.Hash(input.Password)
		if err != nil {
			return nil, fmt.Errorf("rehash password: %w", err)
		}
		previous := user.PasswordHash()
		user.SetPassword(hash, s.clock.Now())
		if upgrader, ok := s.repository.(interface {
			UpgradePassword(context.Context, *domain.User, string) error
		}); ok {
			err = upgrader.UpgradePassword(domain.WithAuditActor(ctx, user.ID()), user, previous)
		} else {
			err = s.repository.UpdatePassword(ctx, user)
		}
		if err != nil {
			return nil, fmt.Errorf("upgrade password hash: %w", err)
		}
	}

	return s.authResult(ctx, user, input.RefreshSession)
}

// Get возвращает активного пользователя по ID.
func (s *UserService) Get(ctx context.Context, id string) (*domain.User, error) {
	if strings.TrimSpace(id) == "" {
		return nil, domain.ErrUserNotFound
	}

	user, err := s.repository.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}

	return user, nil
}

// GetByUsername возвращает активного пользователя по username.
func (s *UserService) GetByUsername(ctx context.Context, username string) (*domain.User, error) {
	value, err := domain.NewUsername(username)
	if err != nil {
		return nil, err
	}

	user, err := s.repository.GetByUsername(ctx, value)
	if err != nil {
		return nil, fmt.Errorf("get user by username: %w", err)
	}

	return user, nil
}

// List возвращает список активных пользователей с поиском и ограниченной пагинацией.
func (s *UserService) List(ctx context.Context, input ListUsersInput) ([]*domain.User, error) {
	limit := input.Limit
	offset := input.Offset
	if limit <= 0 {
		limit = 20
	}

	if limit > 100 {
		limit = 100
	}

	if offset < 0 {
		offset = 0
	}

	users, err := s.repository.List(ctx, input.Search, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}

	return users, nil
}

// ListPublic возвращает безопасный поиск по username, имени и фамилии.
func (s *UserService) ListPublic(ctx context.Context, input ListUsersInput) ([]*domain.User, error) {
	input.Search = strings.TrimSpace(input.Search)
	if len([]rune(input.Search)) < 2 || len([]rune(input.Search)) > 64 {
		return nil, domain.ErrInvalidUsername
	}
	if input.Limit <= 0 {
		input.Limit = 20
	}
	if input.Limit > 50 {
		input.Limit = 50
	}
	if input.Offset < 0 {
		input.Offset = 0
	}
	users, err := s.repository.ListPublic(ctx, input.Search, input.Limit, input.Offset)
	if err != nil {
		return nil, fmt.Errorf("list public users: %w", err)
	}

	return users, nil
}

// SetAvatar проверяет готовый Media-файл и сохраняет avatar_file_id с outbox event.
func (s *UserService) SetAvatar(ctx context.Context, input SetAvatarInput) (*domain.User, error) {
	user, err := s.repository.GetByID(ctx, input.UserID)
	if err != nil {
		return nil, fmt.Errorf("get user for avatar: %w", err)
	}
	if input.FileID != nil {
		if s.media == nil {
			return nil, fmt.Errorf("media storage не настроен")
		}
		if err := s.media.ValidateAvatar(ctx, input.UserID, *input.FileID); err != nil {
			return nil, fmt.Errorf("validate avatar: %w", err)
		}
	}
	user.SetAvatar(input.FileID, s.clock.Now())
	if err := s.repository.SetAvatar(ctx, user); err != nil {
		return nil, fmt.Errorf("set user avatar: %w", err)
	}

	return user, nil
}

// Update применяет частичное обновление профиля пользователя.
func (s *UserService) Update(ctx context.Context, input UpdateUserInput) (*domain.User, error) {
	user, err := s.repository.GetByID(ctx, input.ID)
	if err != nil {
		return nil, fmt.Errorf("get user for update: %w", err)
	}

	patch := domain.ProfilePatch{
		FirstName:          input.FirstName,
		LastName:           input.LastName,
		Timezone:           input.Timezone,
		Locale:             input.Locale,
		PublicName:         input.PublicName,
		LeaderboardVisible: input.LeaderboardVisible,
	}
	if input.Username != nil {
		value, err := domain.NewUsername(*input.Username)
		if err != nil {
			return nil, err
		}
		patch.Username = &value
	}

	if input.Phone != nil {
		value, err := domain.NewPhone(*input.Phone)
		if err != nil {
			return nil, err
		}
		patch.Phone = &value
	}

	if input.ClearBirthDate {
		var empty *time.Time
		// Используем указатель на nil, чтобы отличить очистку birth_date от отсутствия поля в update input.
		patch.BirthDate = &empty
	} else if input.BirthDate != nil {
		patch.BirthDate = &input.BirthDate
	}

	if err := user.UpdateProfile(patch, s.clock.Now()); err != nil {
		return nil, err
	}

	if err := s.repository.Update(ctx, user, patch); err != nil {
		return nil, fmt.Errorf("update user: %w", err)
	}

	return s.repository.GetByID(ctx, input.ID)
}

// SetAdmin меняет роль admin у пользователя после проверки прав actor.
func (s *UserService) SetAdmin(ctx context.Context, input SetAdminInput) (*domain.User, error) {
	if err := s.RequireAdmin(ctx, input.ActorID); err != nil {
		return nil, err
	}

	user, err := s.repository.GetByID(ctx, input.UserID)
	if err != nil {
		return nil, fmt.Errorf("get user for admin change: %w", err)
	}

	if err := user.SetAdmin(input.Admin, s.clock.Now()); err != nil {
		return nil, err
	}

	if err := s.repository.UpdateRoles(domain.WithAuditActor(ctx, input.ActorID), user); err != nil {
		return nil, fmt.Errorf("update user roles: %w", err)
	}

	return user, nil
}

// SetAdminByUsername меняет роль admin у пользователя, найденного по username.
func (s *UserService) SetAdminByUsername(ctx context.Context, input SetAdminByUsernameInput) (*domain.User, error) {
	username, err := domain.NewUsername(input.Username)
	if err != nil {
		return nil, err
	}

	user, err := s.repository.GetByUsername(ctx, username)
	if err != nil {
		return nil, fmt.Errorf("get user by username for admin change: %w", err)
	}

	return s.SetAdmin(ctx, SetAdminInput{
		ActorID: input.ActorID,
		UserID:  user.ID(),
		Admin:   input.Admin,
	})
}

// Delete выполняет soft delete пользователя, запрещая удаление суперпользователя.
func (s *UserService) Delete(ctx context.Context, id string) error {
	if s.privacyEnabled {
		return domain.ErrPermissionDenied
	}
	user, err := s.repository.GetByID(ctx, id)
	if err != nil {
		return fmt.Errorf("get user for delete: %w", err)
	}
	if user.IsSuperuser() {
		return domain.ErrPermissionDenied
	}

	user.SoftDelete(s.clock.Now())
	if err := s.repository.SoftDelete(ctx, user); err != nil {
		return fmt.Errorf("delete user: %w", err)
	}

	return nil
}

// authResult выпускает JWT и собирает результат успешной регистрации или входа.
func (s *UserService) authResult(ctx context.Context, user *domain.User, refresh bool) (*AuthResult, error) {
	if refresh {
		manager, ok := s.tokens.(RefreshTokenManager)
		if !ok {
			return nil, domain.ErrUnauthorized
		}
		tokens, err := manager.IssueRefreshSession(ctx, user)
		if err != nil {
			return nil, err
		}

		return refreshAuthResult(user, tokens), nil
	}
	var token string
	var expiresAt time.Time
	var err error
	if issuer, ok := s.tokens.(interface {
		IssueUser(context.Context, *domain.User) (string, time.Time, error)
	}); ok {
		token, expiresAt, err = issuer.IssueUser(ctx, user)
	} else {
		token, expiresAt, err = s.tokens.Issue(user.ID(), user.Roles())
	}
	if err != nil {
		return nil, fmt.Errorf("issue token: %w", err)
	}

	return &AuthResult{
		User:      user,
		Token:     token,
		ExpiresAt: expiresAt,
	}, nil
}

// RequireAdmin проверяет, что actor существует и имеет административные права.
func (s *UserService) RequireAdmin(ctx context.Context, userID string) error {
	if strings.TrimSpace(userID) == "" {
		return domain.ErrUnauthorized
	}

	user, err := s.repository.GetByID(ctx, userID)
	if err != nil {
		return fmt.Errorf("get actor: %w", err)
	}
	if !user.IsAdmin() {
		return domain.ErrPermissionDenied
	}

	return nil
}

// SetLocalCredentials разрешает demo/legacy credentials только локальному профилю.
func (s *UserService) SetLocalCredentials(allowed bool) { s.localCredentials = allowed }
