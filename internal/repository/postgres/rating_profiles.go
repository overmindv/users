package postgres

import (
	"context"
	"fmt"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/overmindv/users/internal/domain"
)

// RatingProfiles возвращает только имена активных участников, открывших участие в рейтинге.
func (r *UserRepository) RatingProfiles(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	result := make(map[uuid.UUID]string)
	if len(ids) == 0 {
		return result, nil
	}
	requested := make([]pg.Expression, 0, len(ids))
	for _, id := range ids {
		requested = append(requested, uuidParam(id.String()))
	}
	filter := accounts.ID.IN(requested...).AND(accounts.DeletedAt.IS_NULL()).AND(accounts.LeaderboardVisible)
	rows, err := queryRows(ctx, r.pool, pg.SELECT(accounts.ID, accounts.Username, accounts.FirstName, accounts.LastName, accounts.PublicName).FROM(accounts).WHERE(filter))
	if err != nil {
		return nil, fmt.Errorf("query rating profiles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var username, first, last string
		var publicName bool
		if err := rows.Scan(&id, &username, &first, &last, &publicName); err != nil {
			return nil, fmt.Errorf("scan rating profile: %w", err)
		}
		result[id] = domain.PublicDisplayName(username, first, last, publicName)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rating profiles: %w", err)
	}

	return result, nil
}
