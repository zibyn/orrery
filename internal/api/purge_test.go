package api

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestDeleteObjectsThenRows(t *testing.T) {
	t.Run("every object goes before any row", func(t *testing.T) {
		var events []string
		err := deleteObjectsThenRows(context.Background(), []int{1, 2, 3},
			func(_ context.Context, item int) error {
				events = append(events, "object")
				return nil
			},
			func(context.Context) error {
				events = append(events, "rows")
				return nil
			})
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"object", "object", "object", "rows"}; !slices.Equal(events, want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
	})

	t.Run("a failed object delete leaves the rows for the next tick", func(t *testing.T) {
		rowsDeleted := false
		boom := errors.New("object store down")
		items := []int{1, 2, 3}
		err := deleteObjectsThenRows(context.Background(), items,
			func(_ context.Context, item int) error {
				if item == 2 {
					return boom
				}
				return nil
			},
			func(context.Context) error {
				rowsDeleted = true
				return nil
			})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
		if rowsDeleted {
			t.Fatal("rows were deleted after an object delete failed")
		}

		// The retry starts from the top; deleting an already-gone object is a
		// no-op, so the batch completes.
		if err := deleteObjectsThenRows(context.Background(), items,
			func(context.Context, int) error { return nil },
			func(context.Context) error { rowsDeleted = true; return nil }); err != nil {
			t.Fatal(err)
		}
		if !rowsDeleted {
			t.Fatal("the retry did not delete the rows")
		}
	})
}

// api.md §3, schema.md: a Service's Idempotency Key expires after 24 hours and
// its tombstone is purged a day after deletion. A live Service and a fresh
// tombstone stay.
func TestPurgeServices(t *testing.T) {
	s, _ := purgeTestServer(t)
	ctx := context.Background()
	owner := uuid.New()
	if _, err := s.pool.Exec(ctx, `INSERT INTO users (id, name) VALUES ($1, $2)`, owner, "u-"+owner.String()); err != nil {
		t.Fatal(err)
	}
	insert := func(name string, createdAgo time.Duration, deletedAgo *time.Duration, key *string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		var deleted any
		if deletedAgo != nil {
			deleted = time.Now().Add(-*deletedAgo)
		}
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO services (id, owner_id, name, ports, idempotency_key, created_at, deleted_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, owner, name, []int32{5432}, key, time.Now().Add(-createdAgo), deleted); err != nil {
			t.Fatal(err)
		}
		return id
	}
	key := "expired-" + uuid.NewString()
	live := insert("live", 25*time.Hour, nil, &key)
	fresh := insert("fresh", time.Hour, nil, nil)
	oldTombstone := insert("old-tombstone", 25*time.Hour, ptr(25*time.Hour), nil)
	freshTombstone := insert("fresh-tombstone", 25*time.Hour, ptr(time.Hour), nil)

	s.purgeExpiredRows(ctx)

	var cleared bool
	if err := s.pool.QueryRow(ctx,
		`SELECT idempotency_key IS NULL FROM services WHERE id = $1`, live).Scan(&cleared); err != nil {
		t.Fatal(err)
	}
	if !cleared {
		t.Fatal("the expired Service Idempotency Key survived")
	}
	exists := func(id uuid.UUID) bool {
		t.Helper()
		var found bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM services WHERE id = $1)`, id).Scan(&found); err != nil {
			t.Fatal(err)
		}
		return found
	}
	if !exists(fresh) {
		t.Fatal("a live Service was purged")
	}
	if exists(oldTombstone) {
		t.Fatal("the old Service tombstone survived")
	}
	if !exists(freshTombstone) {
		t.Fatal("a fresh Service tombstone was purged")
	}
}

func TestTemplateVersionCleanable(t *testing.T) {
	// A Template deleted mid-build keeps its building version so the build
	// sweep can still release the Sandbox and Allocation; terminal
	// versions are tombstone garbage.
	cases := map[string]bool{
		"building":  false,
		"ready":     true,
		"failed":    true,
		"cancelled": true,
	}
	for state, want := range cases {
		if got := templateVersionCleanable(state); got != want {
			t.Fatalf("cleanable(%q) = %v, want %v", state, got, want)
		}
	}
}

func TestCASSweepable(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	grace := 24 * time.Hour
	old := now.Add(-25 * time.Hour)
	fresh := now.Add(-23 * time.Hour)
	identical := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ownerA, ownerB := uuid.New(), uuid.New()

	referenced := map[casObjectKey]bool{
		{owner: ownerA, sha256: identical}: true,
	}
	cases := []struct {
		name      string
		key       casObjectKey
		createdAt time.Time
		grace     time.Duration
		want      bool
	}{
		{"unreferenced past the grace", casObjectKey{owner: ownerA, sha256: "b"}, old, grace, true},
		{"referenced by a version", casObjectKey{owner: ownerA, sha256: identical}, old, grace, false},
		// The CAS key is owner-scoped: owner A's reference must not
		// protect owner B's row for the same content hash.
		{"the same hash under another owner", casObjectKey{owner: ownerB, sha256: identical}, old, grace, true},
		{"inside the grace window", casObjectKey{owner: ownerA, sha256: "c"}, fresh, grace, false},
		{"a zero grace disables the sweep", casObjectKey{owner: ownerA, sha256: "d"}, old, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := casSweepable(now, c.grace, c.key, c.createdAt, referenced); got != c.want {
				t.Fatalf("sweepable = %v, want %v", got, c.want)
			}
		})
	}
}
