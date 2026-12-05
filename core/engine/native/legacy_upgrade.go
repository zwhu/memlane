package native

import (
	"context"

	"github.com/zwhu/memlane/core/engine/native/legacyupgrade"
)

// UpgradeLegacyStoreOffline upgrades a private, stopped native database copy for
// the v30 migration. The caller owns the store lock and backup.
func UpgradeLegacyStoreOffline(ctx context.Context, path string) error {
	return legacyupgrade.Upgrade(ctx, path)
}
