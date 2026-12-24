module github.com/zeayush/hotel-reservation-go

go 1.25.0

// Direct dependencies only; `go mod tidy` adds the indirect ones and go.sum.
// Each dependency arrives in the change that first needs it
// (IMPLEMENTATION_PLAN.md §14).
require (
	github.com/google/uuid v1.6.0
	github.com/jackc/pgx/v5 v5.7.5
	github.com/pressly/goose/v3 v3.24.1
	github.com/redis/go-redis/v9 v9.7.3
	github.com/testcontainers/testcontainers-go v0.40.0
	github.com/testcontainers/testcontainers-go/modules/postgres v0.40.0
	github.com/testcontainers/testcontainers-go/modules/redis v0.40.0
	// notification-system-go's SDK (F20). Tag it first: `git tag pkg/client/v0.1.0`
	// in that repo (§7). Never commit a replace; use an uncommitted go.work.
	github.com/zeayush/notification-system-go/pkg/client v0.1.0
)
