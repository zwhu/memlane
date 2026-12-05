package legacymigrate

import (
	"database/sql/driver"

	"modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("memlane_catalog_identity", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if raw, ok := args[0].(string); ok {
			return CatalogIdentityKey(raw), nil
		}
		return args[0], nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("memlane_has_operation_id", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, ok := args[0].(string)
		return ok && HasOperationID(raw), nil
	})
}
