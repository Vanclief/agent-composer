package migrations

import (
	"context"

	"github.com/uptrace/bun"
	"github.com/vanclief/ez"
)

// Sandboxes carry node (ADR 0019): the compute node a sandbox runs on,
// empty for this host, which every existing sandbox is on. A fresh
// database already has it.
func init() {
	Migrations.MustRegister(sandboxNode, func(ctx context.Context, db *bun.DB) error {
		// Never rolled back: we do not roll back schema.
		return nil
	})
}

func sandboxNode(ctx context.Context, db *bun.DB) error {
	err := addColumn(ctx, db, "sandboxes", "node", "TEXT NOT NULL DEFAULT ''")
	if err != nil {
		return ez.Wrap(err)
	}

	return nil
}
