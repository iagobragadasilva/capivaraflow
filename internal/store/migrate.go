package store

import (
	"context"
	"fmt"

	"github.com/uptrace/bun/migrate"

	"capivaraflow/internal/store/migrations"
)

// Migrate applies pending migrations and returns the names applied.
func (s *Store) Migrate(ctx context.Context) ([]string, error) {
	m := migrate.NewMigrator(s.db, migrations.Migrations, migrate.WithMarkAppliedOnSuccess(true))
	if err := m.Init(ctx); err != nil {
		return nil, fmt.Errorf("init migrations: %w", err)
	}
	if err := m.Lock(ctx); err != nil {
		return nil, fmt.Errorf("lock migrations: %w", err)
	}
	defer m.Unlock(ctx) //nolint:errcheck
	if err := refuseOldSchema(ctx, m); err != nil {
		return nil, err
	}
	group, err := m.Migrate(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, mg := range group.Migrations {
		names = append(names, mg.String())
	}
	return names, nil
}

// MigrationStatus lists applied and pending migrations.
func (s *Store) MigrationStatus(ctx context.Context) (applied, pending []string, err error) {
	m := migrate.NewMigrator(s.db, migrations.Migrations)
	if err := m.Init(ctx); err != nil {
		return nil, nil, err
	}
	ms, err := m.MigrationsWithStatus(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, mg := range ms {
		if mg.IsApplied() {
			applied = append(applied, mg.String())
		} else {
			pending = append(pending, mg.String())
		}
	}
	return applied, pending, nil
}

// firstMigration is the oldest migration of the schema as it is now. Before
// it, until v0.1.44, the schema was one migration that later changed (see
// docs/development.md); those databases cannot be carried over.
const firstMigration = "20261218000001"

// refuseOldSchema stops a database made before firstMigration from being
// migrated: its tables exist under migrations this version no longer has.
func refuseOldSchema(ctx context.Context, m *migrate.Migrator) error {
	applied, err := m.AppliedMigrations(ctx)
	if err != nil {
		return fmt.Errorf("read applied migrations: %w", err)
	}
	for _, mg := range applied {
		if mg.Name < firstMigration {
			return fmt.Errorf("this database was made by capivaraflow v0.1.44 or older (migration %s), whose schema this version replaced; "+
				"install this version on an empty data directory (capi local uninstall --purge, then install again)", mg.String())
		}
	}
	return nil
}
