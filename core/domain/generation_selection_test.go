package domain

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestMigrateExtractionModelSelectionPreservesLegacyActiveAndDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memlane.sqlite3")
	db, err := OpenPrivateSQLite(path)
	must(t, err)
	ctx := t.Context()
	_, err = db.Exec(schemaMetaDDL + generationDDL)
	must(t, err)
	prepareCaptureV11Fixture(t, db)
	store := &Store{db: db, path: path}
	must(t, store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := migrateAgentModelSelection(ctx, tx); err != nil {
			return err
		}
		return execSQL(ctx, tx, `ALTER TABLE capture_messages ADD COLUMN extract_reminder_ignored_at TEXT NOT NULL DEFAULT '';
			ALTER TABLE capture_messages ADD COLUMN extract_reminder_ignored_fingerprint TEXT NOT NULL DEFAULT '';
			INSERT INTO generation_state(singleton,updated_at) VALUES (1,'created');
			INSERT INTO schema_meta VALUES (1,12,'created','updated');`)
	}))
	// The v12 writer generated this digest for the original TRAE CLI profile.
	const legacyDigest = "fee4745312237b12f603417de28d0a4505fe3896355f1c1c77f8b7ffc6deeaec"
	_, err = db.Exec(`INSERT INTO generation_profiles(profile_id,revision,digest,mode,bridge_kind,model,created_at)
		VALUES('cli',1,?,'agent_bridge','traex','original','created')`, legacyDigest)
	must(t, err)
	_, err = db.Exec(`UPDATE generation_state SET active_profile_id='cli',active_revision=1 WHERE singleton=1`)
	must(t, err)
	_, err = store.DB().Exec(`ALTER TABLE generation_profiles DROP COLUMN reasoning_effort;
		ALTER TABLE generation_profiles DROP COLUMN agent_model_mode;`)
	must(t, err)
	must(t, store.Close())
	store, err = OpenStore(path)
	must(t, err)
	defer store.Close()
	state, err := store.GetGenerationState(ctx)
	must(t, err)
	read, err := store.GetGenerationProfile(ctx, state.ActiveProfileID, state.ActiveRevision)
	must(t, err)
	if read.AgentModelMode != "" || read.ReasoningEffort != "" || read.Digest != legacyDigest || read.Revision != 1 {
		t.Fatalf("legacy selection changed: %+v", read)
	}
}
