package database

import (
	"fmt"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/require"
)

// migrateDatabaseToVersion migrates service's database up or down to version.
func migrateDatabaseToVersion(t *testing.T, service *service, version uint) {
	t.Helper()
	migrateDatabase(t, service, func(migrator *migrate.Migrate) error {
		return migrator.Migrate(version)
	})
}

// migrateDatabaseToLatest migrates service's database up to the newest
// version. Migration tests that step through older versions call it before
// writing through the service, because writes record resource changes in the
// resource_changes outbox, which older versions don't have.
func migrateDatabaseToLatest(t *testing.T, service *service) {
	t.Helper()
	migrateDatabase(t, service, func(migrator *migrate.Migrate) error {
		return migrator.Up()
	})
}

// migrateDatabase runs step with a migrator for service's database.
func migrateDatabase(t *testing.T, service *service, step func(*migrate.Migrate) error) {
	t.Helper()

	source, err := iofs.New(
		migrationsFs,
		fmt.Sprintf("migrations/%s", service.cfg.GetProvider()),
	)
	require.NoError(t, err)

	migrator, err := migrate.NewWithSourceInstance("iofs", source, service.cfg.GetUri())
	require.NoError(t, err)
	defer func() {
		sourceErr, databaseErr := migrator.Close()
		require.NoError(t, sourceErr)
		require.NoError(t, databaseErr)
	}()

	require.NoError(t, step(migrator))
}
