package ratingprofiles

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

func Register(mux interface{ Handle(string, http.Handler) }, token string, lookup func(context.Context, []uuid.UUID) (map[uuid.UUID]string, error)) {
	if token == "" {
		return
	}
	digest := sha256.Sum256([]byte(token))
	mux.Handle("POST /internal/rating/profiles", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)

			return
		}
		provided := sha256.Sum256([]byte(strings.TrimPrefix(auth[0], "Bearer ")))
		if subtle.ConstantTimeCompare(digest[:], provided[:]) != 1 {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)

			return
		}

		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		var ids []uuid.UUID
		if err := decoder.Decode(&ids); err != nil || len(ids) == 0 || len(ids) > 50 || slices.Contains(ids, uuid.Nil) ||
			!errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
			http.Error(w, "Invalid profile request", http.StatusBadRequest)

			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		names, err := lookup(ctx, ids)
		if err != nil {
			http.Error(w, "Profiles unavailable", http.StatusServiceUnavailable)

			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(names)
	}))
}
