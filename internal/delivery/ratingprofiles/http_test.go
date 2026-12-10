package ratingprofiles

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestProfilesRequireServiceTokenAndReturnOnlyProjection(t *testing.T) {
	t.Parallel()
	const displayName = "Участник"
	visible, hidden := uuid.New(), uuid.New()
	mux := http.NewServeMux()
	Register(mux, "rating-secret", func(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
		if len(ids) != 2 || ids[0] != visible || ids[1] != hidden {
			t.Fatalf("unexpected ids %v", ids)
		}

		return map[uuid.UUID]string{visible: displayName}, nil
	})
	call := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/internal/rating/profiles", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		writer := httptest.NewRecorder()
		mux.ServeHTTP(writer, req)

		return writer
	}
	body, _ := json.Marshal([]uuid.UUID{visible, hidden})
	if resp := call("other", string(body)); resp.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", resp.Code)
	}
	response := call("rating-secret", string(body))
	var profiles map[uuid.UUID]string
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &profiles) != nil ||
		len(profiles) != 1 || profiles[visible] != displayName || strings.Contains(response.Body.String(), hidden.String()) {
		t.Fatalf("unexpected projection %d %s", response.Code, response.Body)
	}
	if resp := call("rating-secret", string(body)+" []"); resp.Code != http.StatusBadRequest {
		t.Fatalf("status %d", resp.Code)
	}
}
