package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
)

const unifiedGenerationProfileColumns = `profile_id,revision,digest,mode,provider,bridge_kind,bridge_provider,model,endpoint,
	credential_ref,coalesce(json_extract(validation_json,'$.legacy_credential_version'),nullif(CAST(credential_version AS TEXT),'0'),''),
	temperature,max_output_tokens,max_concurrent_requests,removed,created_at,agent_model_mode,reasoning_effort`

const unifiedGenerationConfig = "kind='app_config' AND scope_id='global' AND subject_id='' AND ref_id='generation_state'"

func (s *UnifiedStore) GetGenerationConfiguration(ctx context.Context) (GenerationState, error) {
	return readUnifiedGenerationConfiguration(ctx, s.Reader())
}

func readUnifiedGenerationConfiguration(ctx context.Context, db sqlReader) (state GenerationState, err error) {
	err = db.QueryRowContext(ctx, `WITH config AS (SELECT payload_json,updated_at FROM ops_records WHERE `+unifiedGenerationConfig+`)
	SELECT coalesce((SELECT json_extract(payload_json,'$.schema_version') FROM config),1),
		coalesce((SELECT json_extract(payload_json,'$.revision') FROM config),0),
		coalesce((SELECT profile_id FROM model_profiles WHERE is_active=1 AND removed=0),''),
		coalesce((SELECT revision FROM model_profiles WHERE is_active=1 AND removed=0),0),
		coalesce((SELECT profile_id FROM model_profiles WHERE is_next=1 AND removed=0),''),
		coalesce((SELECT revision FROM model_profiles WHERE is_next=1 AND removed=0),0),
		coalesce((SELECT json_extract(payload_json,'$.startup_error') FROM config),''),
		coalesce((SELECT json_extract(payload_json,'$.connected_agent_selections') FROM config),'{}'),
		coalesce((SELECT json_extract(payload_json,'$.removed_profiles') FROM config),'{}'),
		coalesce((SELECT updated_at FROM config),'')`).Scan(&state.SchemaVersion, &state.Revision, &state.ActiveProfileID, &state.ActiveRevision,
		&state.NextProfileID, &state.NextRevision, &state.StartupError, &state.ConnectedAgentSelectionsJSON, &state.RemovedProfilesJSON, &state.UpdatedAt)
	return
}

func (s *UnifiedStore) GetGenerationProfile(ctx context.Context, id string, revision int) (GenerationProfile, error) {
	return queryRow(ctx, s.Reader(), scanGenerationProfile, `SELECT `+unifiedGenerationProfileColumns+` FROM model_profiles WHERE profile_id=? AND revision=?`, id, revision)
}

func (s *UnifiedStore) LatestGenerationProfileRevision(ctx context.Context, id string) (int, error) {
	return queryScalar[int](ctx, s.Reader(), `SELECT revision FROM model_profiles WHERE profile_id=? ORDER BY revision DESC LIMIT 1`, id)
}

func (s *UnifiedStore) ListGenerationProfiles(ctx context.Context) ([]GenerationProfile, error) {
	return listUnifiedGenerationProfiles(ctx, s.Reader())
}

func listUnifiedGenerationProfiles(ctx context.Context, db sqlReader) ([]GenerationProfile, error) {
	return queryOptionalList(ctx, db, `SELECT `+unifiedGenerationProfileColumns+` FROM model_profiles ORDER BY profile_id,revision`, scanGenerationProfile)
}

func (s *UnifiedStore) SaveGenerationProfile(ctx context.Context, p GenerationProfile, operation string) (GenerationProfile, error) {
	p, err := prepareGenerationProfile(s.path, p)
	if err != nil {
		return GenerationProfile{}, err
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		if p.Revision == 0 {
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(revision),0)+1 FROM model_profiles WHERE profile_id=?`, p.ProfileID).Scan(&p.Revision); err != nil {
				return err
			}
		}
		if err := insertError(execSQL(ctx, tx, `INSERT INTO model_profiles(profile_id,revision,digest,mode,provider,bridge_kind,bridge_provider,
			model,endpoint,credential_ref,temperature,max_output_tokens,max_concurrent_requests,removed,created_at,agent_model_mode,
			reasoning_effort,validation_json) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,json_object('legacy_credential_version',?))`,
			p.ProfileID, p.Revision, p.Digest, p.Mode, p.Provider, p.BridgeKind, p.BridgeProvider, p.Model, p.Endpoint, p.CredentialRef,
			p.Temperature, p.MaxOutputTokens, p.MaxConcurrentRequests, p.Removed, p.CreatedAt, p.AgentModelMode, p.ReasoningEffort, p.CredentialVersion)); err != nil {
			return err
		}
		return recordUnifiedGenerationOperation(ctx, tx, operation, map[string]any{"id": p.ProfileID, "revision": p.Revision, "digest": p.Digest})
	})
	if err != nil {
		return GenerationProfile{}, err
	}
	return p, nil
}

func (s *UnifiedStore) GetGenerationOperation(ctx context.Context, id string) (json.RawMessage, error) {
	raw, err := queryRequiredScalar[string](ctx, s.Reader(), `SELECT json_extract(payload_json,'$.payload') FROM ops_records
		WHERE kind='model_receipt' AND scope_id='generation' AND ref_id=?`, id)
	return json.RawMessage(raw), err
}

func recordUnifiedGenerationOperation(ctx context.Context, tx *sql.Tx, id string, result any) error {
	if id == "" {
		return nil
	}
	if !generationIdentifier.MatchString(id) {
		return ErrInvalidArgument
	}
	raw, err := json.Marshal(map[string]any{"recorded": true, "result": result})
	if err != nil {
		return err
	}
	stamp := NowUTCMicro()
	return insertError(execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
		VALUES('generation-receipt:'||?,'model_receipt','generation',?,'active',json_object('payload',json(?)),?,?)`, id, id, string(raw), stamp, stamp))
}

const initialGenerationConfig = `{"schema_version":1,"revision":0}`

func (s *UnifiedStore) SetActiveGeneration(ctx context.Context, id string, revision int) error {
	return s.selectGeneration(ctx, id, revision, true, "", nil)
}

func (s *UnifiedStore) SelectNextGeneration(ctx context.Context, id string, revision int, operation string, receipt any) error {
	return s.selectGeneration(ctx, id, revision, false, operation, receipt)
}

func (s *UnifiedStore) selectGeneration(ctx context.Context, id string, revision int, active bool, operation string, receipt any) error {
	column := "is_next"
	if active {
		column = "is_active"
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var removed, selected bool
		err := tx.QueryRowContext(ctx, `SELECT removed,`+column+` FROM model_profiles WHERE profile_id=? AND revision=?`, id, revision).Scan(&removed, &selected)
		if err != nil {
			return rowError(err)
		}
		if removed {
			return ErrForbidden
		}
		stamp := NowUTCMicro()
		if !selected {
			if err := execSQL(ctx, tx, `UPDATE model_profiles SET `+column+`=0 WHERE `+column+`=1`); err != nil {
				return err
			}
			if err := affectedOne(tx.ExecContext(ctx, `UPDATE model_profiles SET `+column+`=1 WHERE profile_id=? AND revision=?`, id, revision)); err != nil {
				return err
			}
			if err := ensureAppConfig(ctx, tx, "config:generation", "generation_state", initialGenerationConfig, stamp); err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.revision',
				coalesce(json_extract(payload_json,'$.revision'),0)+1),updated_at=? WHERE `+unifiedGenerationConfig, stamp); err != nil {
				return err
			}
		}
		return recordUnifiedGenerationOperation(ctx, tx, operation, receipt)
	})
}

func (s *UnifiedStore) RemoveGenerationProfile(ctx context.Context, id string, revision int, operation string, receipt any) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var latest int
		var selected bool
		err := tx.QueryRowContext(ctx, `SELECT coalesce(max(revision),0),coalesce(max(is_active OR is_next),0)
			FROM model_profiles WHERE profile_id=? AND removed=0`, id).Scan(&latest, &selected)
		if err != nil {
			return err
		}
		if latest == 0 {
			return ErrNotFound
		}
		if selected || revision > 0 && latest != revision {
			return ErrConflict
		}
		if err := execSQL(ctx, tx, `UPDATE model_profiles SET removed=1,removed_at=? WHERE profile_id=?`, NowUTCMicro(), id); err != nil {
			return err
		}
		return recordUnifiedGenerationOperation(ctx, tx, operation, receipt)
	})
}

func (s *UnifiedStore) SetGenerationStartupError(ctx context.Context, code string) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		stamp := NowUTCMicro()
		if err := ensureAppConfig(ctx, tx, "config:generation", "generation_state", initialGenerationConfig, stamp); err != nil {
			return err
		}
		return execSQL(ctx, tx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.startup_error',?),updated_at=? WHERE `+unifiedGenerationConfig, code, stamp)
	})
}

const unifiedValidationColumns = `ref_id,subject_id,coalesce(json_extract(payload_json,'$.profile_revision'),0),
	coalesce(json_extract(payload_json,'$.digest'),''),coalesce(json_extract(payload_json,'$.registered_revision'),0),
	coalesce(json_extract(payload_json,'$.legacy_status'),status),coalesce(json_extract(payload_json,'$.plain_passed'),0),
	coalesce(json_extract(payload_json,'$.schema_passed'),0),coalesce(json_extract(payload_json,'$.quality_passed'),0),
	coalesce(json_extract(payload_json,'$.structured_mode'),''),coalesce(json_extract(payload_json,'$.error_code'),error_code),
	coalesce(json_extract(payload_json,'$.payload'),'{}'),updated_at`

func (s *UnifiedStore) GetGenerationValidation(ctx context.Context, op string) (GenerationValidation, error) {
	return queryRow(ctx, s.Reader(), scanGenerationValidation, `SELECT `+unifiedValidationColumns+`
		FROM ops_records WHERE kind='model_validation' AND ref_id=? AND ref_id<>''`, op)
}

func (s *UnifiedStore) ListGenerationValidations(ctx context.Context) ([]GenerationValidation, error) {
	return listUnifiedGenerationValidations(ctx, s.Reader())
}

func listUnifiedGenerationValidations(ctx context.Context, db sqlReader) ([]GenerationValidation, error) {
	return queryOptionalList(ctx, db, `SELECT `+unifiedValidationColumns+` FROM ops_records WHERE kind='model_validation' AND ref_id<>''`, scanGenerationValidation)
}

const unifiedValidationDigest = `kind='model_validation' AND ref_id<>'' AND json_extract(payload_json,'$.digest')=?1`
const unifiedValidationPassed = `status='passed' AND json_extract(payload_json,'$.plain_passed')=1 AND
	json_extract(payload_json,'$.schema_passed')=1 AND json_extract(payload_json,'$.quality_passed')=1`

func (s *UnifiedStore) IsGenerationDigestValidated(ctx context.Context, digest string) (bool, error) {
	_, passed, err := unifiedValidationHead(ctx, s.Reader(), digest)
	return passed, err
}

func unifiedValidationHead(ctx context.Context, db sqlReader, digest string) (revision int, passed bool, err error) {
	err = db.QueryRowContext(ctx, `WITH validations AS (SELECT payload_json,status FROM ops_records WHERE `+unifiedValidationDigest+`),
		head AS (SELECT coalesce(max(json_extract(payload_json,'$.registered_revision')),0) revision FROM validations)
		SELECT revision,coalesce((SELECT min(`+unifiedValidationPassed+`) FROM validations
			WHERE json_extract(payload_json,'$.registered_revision')=revision),0) FROM head`, digest).Scan(&revision, &passed)
	return
}

func (s *UnifiedStore) RecordGenerationValidationAutoRevision(ctx context.Context, v GenerationValidation, preservePassed bool) (GenerationValidation, error) {
	return s.recordGenerationValidation(ctx, v, true, preservePassed)
}

func (s *Store) RecordGenerationValidation(ctx context.Context, v GenerationValidation) error {
	_, err := s.recordGenerationValidation(ctx, v, false, false)
	return err
}

func (s *Store) recordGenerationValidation(ctx context.Context, v GenerationValidation, assignRevision, preservePassed bool) (GenerationValidation, error) {
	if err := requireIDs(v.OperationID, v.Digest, v.Status); err != nil {
		return GenerationValidation{}, err
	}
	if err := validateGenerationPayload(v.PayloadJSON); err != nil {
		return GenerationValidation{}, err
	}
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if assignRevision {
			revision, passed, err := unifiedValidationHead(ctx, tx, v.Digest)
			if err != nil {
				return err
			}
			v.RegisteredRevision = revision + 1
			if preservePassed && revision >= 1 && passed {
				v.RegisteredRevision = 0
			}
		}
		v.UpdatedAt = defaultText(v.UpdatedAt, NowUTCMicro())
		v.PayloadJSON = defaultText(v.PayloadJSON, "{}")
		status := v.Status
		switch status {
		case "passed", "failed", "cancelled", "result_unknown":
		default:
			status = "archived"
		}
		return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,subject_id,ref_id,status,error_code,payload_json,created_at,updated_at)
			VALUES('validation:'||?,'model_validation',?,?,?,?,json_object('profile_revision',?,'digest',?,'registered_revision',?,
			'legacy_status',?,'plain_passed',?,'schema_passed',?,'quality_passed',?,'structured_mode',?,'payload',json(?)),?,?)
			ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET status=excluded.status,error_code=excluded.error_code,
			payload_json=excluded.payload_json,updated_at=excluded.updated_at`, v.OperationID, v.ProfileID, v.OperationID, status, v.ErrorCode,
			v.ProfileRevision, v.Digest, v.RegisteredRevision, v.Status, v.PlainPassed, v.SchemaPassed, v.QualityPassed, v.StructuredMode, v.PayloadJSON, v.UpdatedAt, v.UpdatedAt)
	})
	return v, err
}

const unifiedHandoffColumns = `ref_id,coalesce(json_extract(payload_json,'$.profile_id'),''),
	coalesce(json_extract(payload_json,'$.profile_revision'),0),coalesce(json_extract(payload_json,'$.digest'),''),
	coalesce(json_extract(payload_json,'$.previous_profile_id'),''),coalesce(json_extract(payload_json,'$.previous_revision'),0),
	coalesce(json_extract(payload_json,'$.legacy_status'),status),coalesce(json_extract(payload_json,'$.reason'),''),
	coalesce(json_extract(payload_json,'$.started_epoch'),0),coalesce(json_extract(payload_json,'$.ended_epoch'),0),
	coalesce(json_extract(payload_json,'$.active_committed'),0),coalesce(json_extract(payload_json,'$.cancelled_sessions'),0),
	coalesce(json_extract(payload_json,'$.pending_sessions'),0),coalesce(json_extract(payload_json,'$.unconfirmed_sessions'),0),
	coalesce(json_extract(payload_json,'$.payload'),'{}'),coalesce(json_extract(payload_json,'$.runtime_payload'),'{}')`
const unifiedGatewayHandoffs = `kind='model_handoff' AND scope_id='gateway' AND ref_id<>''`

func (s *UnifiedStore) GetGenerationHandoff(ctx context.Context, op string) (GenerationHandoff, error) {
	return queryRow(ctx, s.Reader(), scanGenerationHandoff, `SELECT `+unifiedHandoffColumns+` FROM ops_records WHERE `+unifiedGatewayHandoffs+` AND ref_id=?`, op)
}

func (s *UnifiedStore) ListGenerationHandoffs(ctx context.Context) ([]GenerationHandoff, error) {
	return queryOptionalList(ctx, s.Reader(), `SELECT `+unifiedHandoffColumns+` FROM ops_records WHERE `+unifiedGatewayHandoffs+
		` ORDER BY json_extract(payload_json,'$.started_epoch'),ref_id`, scanGenerationHandoff)
}

func (s *UnifiedStore) UpsertGenerationHandoff(ctx context.Context, p GenerationHandoff) error {
	if err := requireIDs(p.OperationID); err != nil {
		return err
	}
	for _, payload := range []string{p.PayloadJSON, p.RuntimePayloadJSON} {
		if err := validateGenerationPayload(payload); err != nil {
			return err
		}
	}
	status := p.Status
	switch status {
	case "applying":
		status = "running"
	case "applied", "failed", "result_unknown":
	default:
		status = "archived"
	}
	stamp := NowUTCMicro()
	return s.write(ctx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
		VALUES('gateway-handoff:'||?,'model_handoff','gateway',?,?,json_object('profile_id',?,'profile_revision',?,'digest',?,
		'previous_profile_id',?,'previous_revision',?,'legacy_status',?,'reason',?,'started_epoch',?,'ended_epoch',?,
		'active_committed',?,'cancelled_sessions',?,'pending_sessions',?,'unconfirmed_sessions',?,'payload',json(?),'runtime_payload',json(?)),?,?)
		ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET status=excluded.status,
		payload_json=excluded.payload_json,updated_at=excluded.updated_at`, p.OperationID, p.OperationID, status,
		p.ProfileID, p.ProfileRevision, p.Digest, p.PreviousProfileID, p.PreviousRevision, p.Status, p.Reason, p.StartedAt, p.EndedAt,
		p.ActiveCommitted, p.CancelledSessions, p.PendingSessions, p.UnconfirmedSessions, defaultText(p.PayloadJSON, "{}"),
		defaultText(p.RuntimePayloadJSON, "{}"), stamp, stamp)
}

func (s *UnifiedStore) HasPendingGenerationHandoffs(ctx context.Context, profile string) (bool, error) {
	return queryScalar[bool](ctx, s.Reader(), `SELECT EXISTS(SELECT 1 FROM ops_records WHERE `+unifiedGatewayHandoffs+
		` AND coalesce(json_extract(payload_json,'$.legacy_status'),status) IN ('applying','result_unknown')
		AND (?1='' OR json_extract(payload_json,'$.profile_id')=?1))`, profile)
}

func (s *UnifiedStore) ActiveGenerationProfile(ctx context.Context) (GenerationProfile, error) {
	return queryRow(ctx, s.Reader(), scanGenerationProfile, `SELECT `+unifiedGenerationProfileColumns+
		` FROM model_profiles WHERE is_active=1 AND removed=0`)
}

func (s *Store) GetGenerationState(ctx context.Context) (state GenerationState, err error) {
	err = transact(ctx, s.Reader(), &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		state, err = readUnifiedGenerationConfiguration(ctx, tx)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT json_group_object(ref_id,json(json_extract(payload_json,'$.payload')))
			FROM ops_records WHERE kind='model_receipt' AND scope_id='generation'`).Scan(&state.OperationsJSON)
	})
	return
}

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
	db, err := openUnifiedReader(path)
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
