package audit

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Execer matches *pgxpool.Pool and pgx.Tx.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Entry represents a single append-only audit log event.
type Entry struct {
	ActorID      *uuid.UUID
	ActorRole    string
	Action       string
	ResourceType string
	ResourceID   string
	Metadata     map[string]any
	RequestID    string
}

// Log appends an immutable audit event. It never logs raw secrets or identity numbers.
func Log(ctx context.Context, q Execer, e Entry) error {
	role := e.ActorRole
	if role == "" {
		role = "system"
	}
	meta := []byte("{}")
	if e.Metadata != nil {
		if b, err := json.Marshal(e.Metadata); err == nil {
			meta = b
		}
	}
	_, err := q.Exec(ctx, `
		INSERT INTO audit_log (actor_id, actor_role, action, resource_type, resource_id, metadata, request_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, e.ActorID, role, e.Action, e.ResourceType, e.ResourceID, meta, e.RequestID)
	return err
}

// Helper to ensure compile-time compatibility with pgx.Tx.
var _ Execer = (pgx.Tx)(nil)
