package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/overmindv/users/internal/domain"
)

var userColumns = pg.ColumnList{accounts.ID, accounts.Email, accounts.PasswordHash, accounts.Username,
	accounts.FirstName, accounts.LastName, accounts.BirthDate, accounts.Phone, accounts.AvatarFileID,
	accounts.Roles, accounts.IsSuperuser, accounts.CreatedAt, accounts.UpdatedAt, accounts.DeletedAt,
	accounts.SecurityVersion, accounts.Timezone, accounts.Locale, accounts.PublicName, accounts.LeaderboardVisible}

func selectUser(filter pg.BoolExpression) pg.SelectStatement {
	return pg.SELECT(userColumns).FROM(accounts).WHERE(filter)
}

func nullablePhone(user *domain.User) pg.Expression {
	return pg.NULLIF(pg.Text(user.Phone().String()), pg.Text(""))
}

func ilike(column, pattern pg.StringExpression) pg.BoolExpression {
	return pg.BoolExp(pg.CustomExpression(column, pg.Token("ILIKE"), pattern))
}

// UserRepository хранит пользователей в PostgreSQL.
type UserRepository struct {
	pool             *pgxpool.Pool
	localCredentials bool
}

// NewUserRepository создаёт PostgreSQL repository поверх готового pgx pool.
func NewUserRepository(pool *pgxpool.Pool) *UserRepository {
	return &UserRepository{
		pool:             pool,
		localCredentials: true,
	}
}

// Create вставляет нового активного пользователя.
func (r *UserRepository) Create(ctx context.Context, user *domain.User) error {
	_, err := r.securityExec(ctx, accounts.INSERT(accounts.ID, accounts.Email, accounts.PasswordHash, accounts.Username, accounts.FirstName, accounts.LastName,
		accounts.BirthDate, accounts.Phone, accounts.AvatarFileID, accounts.Roles, accounts.IsSuperuser, accounts.CreatedAt,
		accounts.UpdatedAt, accounts.Timezone, accounts.Locale, accounts.PublicName, accounts.LeaderboardVisible).
		VALUES(user.ID(), user.Email().String(), user.PasswordHash(), user.Username().String(), user.FirstName(), user.LastName(),
			user.BirthDate(), nullablePhone(user), user.AvatarFileID(), pg.StringArray(user.Roles()...), user.IsSuperuser(), user.CreatedAt(),
			user.UpdatedAt(), user.Timezone(), user.Locale(), user.PublicName(), user.LeaderboardVisible()))

	return mapError(err)
}

// GetByID возвращает активного пользователя по ID.
func (r *UserRepository) GetByID(ctx context.Context, id string) (*domain.User, error) {
	row := queryRow(ctx, r.pool, selectUser(activeAccount(id)))

	return scanUser(row)
}

// GetByEmail возвращает активного пользователя по email.
func (r *UserRepository) GetByEmail(ctx context.Context, email domain.Email) (*domain.User, error) {
	row := queryRow(ctx, r.pool, selectUser(accounts.Email.EQ(citext(email.String())).AND(accounts.DeletedAt.IS_NULL())))

	return scanUser(row)
}

// GetByUsername возвращает активного пользователя по username.
func (r *UserRepository) GetByUsername(ctx context.Context, username domain.Username) (*domain.User, error) {
	row := queryRow(ctx, r.pool, selectUser(accounts.Username.EQ(citext(username.String())).AND(accounts.DeletedAt.IS_NULL())))

	return scanUser(row)
}

// List возвращает активных пользователей с поиском по email или username.
func (r *UserRepository) List(ctx context.Context, search string, limit, offset int) ([]*domain.User, error) {
	filter := accounts.DeletedAt.IS_NULL()
	if search != "" {
		pattern := pg.Text("%" + search + "%")
		filter = filter.AND(ilike(accounts.Username, pattern).OR(ilike(accounts.Email, pattern)))
	}
	rows, err := queryRows(ctx, r.pool, selectUser(filter).
		ORDER_BY(accounts.CreatedAt.ASC(), accounts.ID.ASC()).
		OFFSET(int64(offset)).FETCH_FIRST(pg.Int(int64(limit))).ROWS_ONLY())
	if err != nil {
		return nil, fmt.Errorf("query users: %w", err)
	}
	defer rows.Close()

	users := make([]*domain.User, 0)
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, user)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate users: %w", err)
	}

	return users, nil
}

// ListPublic ищет активных пользователей только по публичным полям с устойчивым ранжированием.
func (r *UserRepository) ListPublic(ctx context.Context, search string, limit, offset int) ([]*domain.User, error) {
	username := pg.CAST(accounts.Username).AS_TEXT()
	pattern := pg.Text("%" + search + "%")
	matches := ilike(username, pattern).OR(accounts.PublicName.AND(ilike(accounts.FirstName, pattern).OR(ilike(accounts.LastName, pattern))))
	rank := pg.CASE().WHEN(pg.LOWER(username).EQ(pg.LOWER(pg.Text(search)))).THEN(pg.Int32(0)).
		WHEN(pg.LOWER(username).LIKE(pg.LOWER(pg.Text(search)).CONCAT(pg.Text("%")))).THEN(pg.Int32(1)).ELSE(pg.Int32(2))
	rows, err := queryRows(ctx, r.pool, selectUser(accounts.DeletedAt.IS_NULL().AND(matches)).
		ORDER_BY(rank.ASC(), accounts.Username.ASC(), accounts.ID.ASC()).
		OFFSET(int64(offset)).FETCH_FIRST(pg.Int(int64(limit))).ROWS_ONLY())
	if err != nil {
		return nil, fmt.Errorf("query public users: %w", err)
	}
	defer rows.Close()
	result := make([]*domain.User, 0)
	for rows.Next() {
		user, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, user)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate public users: %w", err)
	}

	return result, nil
}

// SetAvatar атомарно сохраняет avatar_file_id и transactional outbox event.
func (r *UserRepository) SetAvatar(ctx context.Context, user *domain.User) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin avatar transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var active bool
	err = queryRow(ctx, tx, pg.SELECT(pg.Bool(true)).FROM(accounts).WHERE(activeAccount(user.ID())).FOR(pg.UPDATE())).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrUserNotFound
	}
	if err != nil {
		return fmt.Errorf("lock user for avatar: %w", err)
	}
	result, err := execStmt(ctx, tx, accounts.UPDATE(accounts.AvatarFileID, accounts.UpdatedAt).SET(user.AvatarFileID(), user.UpdatedAt()).WHERE(activeAccount(user.ID())))
	if err != nil {
		return fmt.Errorf("update user avatar: %w", err)
	}
	if result.RowsAffected() == 0 {
		return domain.ErrUserNotFound
	}
	// Триггер сохраняет versioned outbox в той же транзакции, включая удаление аккаунта.
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit avatar transaction: %w", err)
	}

	return nil
}

// Update сохраняет изменяемые поля профиля пользователя.
func (r *UserRepository) Update(ctx context.Context, user *domain.User, patches ...domain.ProfilePatch) error {
	var patch domain.ProfilePatch
	if len(patches) > 0 {
		patch = patches[0]
	}
	// Отсутствующие настройки не записываются из старого снимка: смена имени
	// в другой вкладке не должна отменить закрытие публичного профиля.
	cols := pg.ColumnList{accounts.Username, accounts.FirstName, accounts.LastName, accounts.BirthDate, accounts.Phone, accounts.UpdatedAt}
	values := []any{user.Username().String(), user.FirstName(), user.LastName(), user.BirthDate(), nullablePhone(user), user.UpdatedAt()}
	if patch.Timezone != nil {
		cols = append(cols, accounts.Timezone)
		values = append(values, user.Timezone())
	}
	if patch.Locale != nil {
		cols = append(cols, accounts.Locale)
		values = append(values, user.Locale())
	}
	if patch.PublicName != nil {
		cols = append(cols, accounts.PublicName)
		values = append(values, user.PublicName())
	}
	if patch.LeaderboardVisible != nil {
		cols = append(cols, accounts.LeaderboardVisible)
		values = append(values, user.LeaderboardVisible())
	}
	result, err := execStmt(ctx, r.pool, accounts.UPDATE(cols).SET(values[0], values[1:]...).WHERE(activeAccount(user.ID())))

	if err = mapError(err); err != nil {
		return err
	}

	if result.RowsAffected() == 0 {
		return domain.ErrUserNotFound
	}

	return nil
}

// UpdatePassword сохраняет новый hash пароля (например, при ленивой миграции).
func (r *UserRepository) UpdatePassword(ctx context.Context, user *domain.User) error {
	result, err := r.securityExec(ctx, accounts.UPDATE(accounts.PasswordHash, accounts.UpdatedAt).SET(user.PasswordHash(), user.UpdatedAt()).WHERE(activeAccount(user.ID())))
	if err != nil {
		return fmt.Errorf("update user password: %w", err)
	}

	if result.RowsAffected() == 0 {
		return domain.ErrUserNotFound
	}

	return nil
}

// UpdateRoles сохраняет роли пользователя и флаг суперпользователя.
func (r *UserRepository) UpdateRoles(ctx context.Context, user *domain.User) error {
	result, err := r.securityExec(ctx, accounts.UPDATE(accounts.Roles, accounts.IsSuperuser, accounts.UpdatedAt).SET(pg.StringArray(user.Roles()...), user.IsSuperuser(), user.UpdatedAt()).WHERE(activeAccount(user.ID())))
	if err != nil {
		return fmt.Errorf("update user roles: %w", err)
	}

	if result.RowsAffected() == 0 {
		return domain.ErrUserNotFound
	}

	return nil
}

// SoftDelete сохраняет soft delete пользователя.
func (r *UserRepository) SoftDelete(ctx context.Context, user *domain.User) error {
	result, err := r.securityExec(ctx, accounts.UPDATE(accounts.DeletedAt, accounts.UpdatedAt).SET(user.DeletedAt(), user.UpdatedAt()).WHERE(activeAccount(user.ID())))
	if err != nil {
		return fmt.Errorf("soft delete user: %w", err)
	}

	if result.RowsAffected() == 0 {
		return domain.ErrUserNotFound
	}

	return nil
}

// scanner описывает общий contract pgx.Row и pgx.Rows для scanUser.
type scanner interface{ Scan(...any) error }

// scanUser восстанавливает доменную модель пользователя из строки PostgreSQL.
func scanUser(row scanner) (*domain.User, error) {
	var id, emailValue, passwordHash, usernameValue, firstName, lastName string
	var birthDate, deletedAt *time.Time
	var phoneValue, avatarFileID *string
	var roles []string
	var isSuperuser bool
	var securityVersion int64
	var createdAt, updatedAt time.Time
	var settings domain.LearnerSettings

	if err := row.Scan(&id, &emailValue, &passwordHash, &usernameValue, &firstName, &lastName, &birthDate, &phoneValue, &avatarFileID, &roles, &isSuperuser, &createdAt, &updatedAt, &deletedAt, &securityVersion, &settings.Timezone, &settings.Locale, &settings.PublicName, &settings.LeaderboardVisible); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrUserNotFound
		}

		return nil, fmt.Errorf("scan user: %w", err)
	}

	email, err := domain.NewEmail(emailValue)
	if err != nil {
		return nil, fmt.Errorf("stored email: %w", err)
	}

	username, err := domain.NewUsername(usernameValue)
	if err != nil {
		return nil, fmt.Errorf("stored username: %w", err)
	}

	phone := domain.Phone("")
	if phoneValue != nil {
		phone, err = domain.NewPhone(*phoneValue)
		if err != nil {
			return nil, fmt.Errorf("stored phone: %w", err)
		}
	}

	// Повторно создаём value objects, чтобы повреждённые данные в БД не попали выше repository слоя.
	return domain.RestoreUser(domain.RestoreUserParams{
		SecurityVersion: securityVersion,
		NewUserParams: domain.NewUserParams{
			Settings:     settings,
			ID:           id,
			Email:        email,
			PasswordHash: passwordHash,
			Username:     username,
			FirstName:    firstName,
			LastName:     lastName,
			BirthDate:    birthDate,
			Phone:        phone,
			AvatarFileID: avatarFileID,
			Roles:        roles,
			IsSuperuser:  isSuperuser,
		},
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
		DeletedAt: deletedAt,
	}), nil
}

// mapError переводит ошибки PostgreSQL constraint в доменные ошибки Users.
func mapError(err error) error {
	if err == nil {
		return nil
	}

	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) && postgresError.ConstraintName == "users_last_admin" {
		return domain.ErrPermissionDenied
	}
	if errors.As(err, &postgresError) && postgresError.Code == "23505" {
		// Имя constraint используется для стабильного выбора бизнес-ошибки при конфликте уникальности.
		switch postgresError.ConstraintName {
		case "users_email_active_key":
			return domain.ErrEmailAlreadyExists
		case "users_username_active_key":
			return domain.ErrUsernameExists
		}
	}

	return fmt.Errorf("postgres operation: %w", err)
}

// SetLocalCredentials ограничивает уже выданные demo/legacy сессии вне local.
// Вызывается только при сборке до обработки запросов.
func (r *UserRepository) SetLocalCredentials(allowed bool) { r.localCredentials = allowed }
