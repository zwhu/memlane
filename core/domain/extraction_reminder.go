package domain

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"io"
	"strconv"
	"strings"
)

const extractionReminderScope = `project_id=? AND extract_result_unknown<>0 AND auxiliary_kind=''`
const extractionReminderBound = ` AND (coalesce(json_extract(meta_json,'$.extract_phase_at'),updated_at),row_id)<=(?,?)`

type extractionReminderBoundary struct {
	phaseAt string
	rowID   int64
}

func (b extractionReminderBoundary) fingerprint(sum []byte) string {
	return base64.RawURLEncoding.EncodeToString([]byte(b.phaseAt)) + "." + strconv.FormatInt(b.rowID, 10) + "." + hex.EncodeToString(sum)
}

func parseExtractionReminderBoundary(fingerprint string) (extractionReminderBoundary, error) {
	phaseAt, rest, _ := strings.Cut(fingerprint, ".")
	row, sum, ok := strings.Cut(rest, ".")
	if !ok {
		return extractionReminderBoundary{}, ErrInvalidArgument
	}
	at, phaseErr := base64.RawURLEncoding.DecodeString(phaseAt)
	id, idErr := strconv.ParseInt(row, 10, 64)
	hash, sumErr := hex.DecodeString(sum)
	if phaseErr != nil || idErr != nil || id <= 0 || sumErr != nil || len(hash) != sha256.Size {
		return extractionReminderBoundary{}, ErrInvalidArgument
	}
	return extractionReminderBoundary{phaseAt: string(at), rowID: id}, nil
}

func readExtractionReminder(ctx context.Context, db sqlReader, projectID string, bound extractionReminderBoundary, fingerprint string) (*ExtractionReminder, error) {
	// The runner uses different messages for contact failures, body read errors
	// and invalid responses. Only a contact failure after dispatch proves this cause.
	where := extractionReminderScope + ` AND coalesce(json_extract(meta_json,'$.reminder_ignored_at'),'')=''`
	args := []any{projectID}
	if fingerprint != "" {
		// Include members already dismissed by this exact request so a retry
		// can distinguish an applied dismissal from a replaced attempt.
		where = extractionReminderScope + ` AND (coalesce(json_extract(meta_json,'$.reminder_ignored_at'),'')='' OR json_extract(meta_json,'$.reminder_fingerprint')=?)` + extractionReminderBound
		args = append(args, fingerprint, bound.phaseAt, bound.rowID)
	}
	hash := sha256.New()
	_, _ = io.WriteString(hash, projectID)
	var reminder ExtractionReminder
	var last extractionReminderBoundary
	err := queryEach(ctx, db, func(row scanner) error {
		var key string
		var archived, interrupted int
		if err := row.Scan(&key, &last.phaseAt, &last.rowID, &archived, &interrupted); err != nil {
			return err
		}
		_, _ = io.WriteString(hash, "\n"+key)
		reminder.Count++
		reminder.Interrupted += interrupted
		reminder.Archived += archived
		return nil
	}, `SELECT json_array(row_id,task_id,capture_key,dataset_id,
		extract_batch_id,extract_attempt_id,coalesce(json_extract(meta_json,'$.extract_phase_at'),updated_at)), coalesce(json_extract(meta_json,'$.extract_phase_at'),updated_at),row_id,archive_state='available',
		coalesce(json_extract(meta_json,'$.extract_dispatched_at'),'')<>'' AND coalesce(json_extract(meta_json,'$.extract_error'),'')='extraction result unconfirmed'||char(10)||'unavailable: contact engine runner'
		FROM messages WHERE `+where+` ORDER BY coalesce(json_extract(meta_json,'$.extract_phase_at'),updated_at),row_id`, args...)
	if err != nil || reminder.Count == 0 {
		return nil, err
	}
	reminder.Fingerprint = last.fingerprint(hash.Sum(nil))
	return &reminder, nil
}

func (s *Store) ReadExtractionReminder(ctx context.Context, projectID string) (*ExtractionReminder, error) {
	return readExtractionReminder(ctx, s.Reader(), projectID, extractionReminderBoundary{}, "")
}

func (s *Store) DismissExtractionReminder(ctx context.Context, projectID, fingerprint string) error {
	bound, err := parseExtractionReminderBoundary(fingerprint)
	if err != nil {
		return err
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		reminder, err := readExtractionReminder(ctx, tx, projectID, bound, fingerprint)
		if err != nil {
			return err
		}
		if reminder == nil || reminder.Fingerprint != fingerprint {
			return ErrConflict
		}
		return execSQL(ctx, tx, `UPDATE messages SET meta_json=json_set(meta_json,'$.reminder_ignored_at',?,'$.reminder_fingerprint',?)
			WHERE `+extractionReminderScope+` AND coalesce(json_extract(meta_json,'$.reminder_ignored_at'),'')=''`+extractionReminderBound,
			NowUTCMicro(), fingerprint, projectID, bound.phaseAt, bound.rowID)
	})
}

type ExtractionReminder struct {
	Fingerprint string `json:"fingerprint"`
	Count       int    `json:"count"`
	Interrupted int    `json:"interrupted"`
	Archived    int    `json:"archived"`
}
