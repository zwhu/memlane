package domain

import (
	"context"
	"database/sql"
	"fmt"
	"os"
)

// ReadGenerationSnapshot reads activation state from an existing private store
// in one read-only transaction. It never creates or migrates the store.
func ReadGenerationSnapshot(ctx context.Context, path string) (GenerationState, []GenerationProfile, []GenerationValidation, error) {
	var state GenerationState
	info, err := os.Lstat(path)
	if err != nil {
		return state, nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return state, nil, nil, fmt.Errorf("generation store must be a private regular file: %w", ErrConflict)
	}
	db, err := openUnifiedReader(path, false)
	if err != nil {
		return state, nil, nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return state, nil, nil, err
	}
	defer tx.Rollback()
	if err := unifiedVersion(ctx, tx, false); err != nil {
		return state, nil, nil, err
	}
	state, err = readUnifiedGenerationConfiguration(ctx, tx)
	if err != nil {
		return state, nil, nil, err
	}
	profiles, err := listUnifiedGenerationProfiles(ctx, tx)
	if err != nil {
		return state, nil, nil, err
	}
	validations, err := listUnifiedGenerationValidations(ctx, tx)
	if err != nil {
		return state, nil, nil, err
	}
	return state, profiles, validations, tx.Commit()
}
