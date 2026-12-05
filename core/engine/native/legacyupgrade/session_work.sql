-- Private, unpublished session distillation state. A checkpoint is never indexed.
ALTER TABLE extract_attempts ADD COLUMN session_work_key TEXT NOT NULL DEFAULT '';
ALTER TABLE extract_attempts ADD COLUMN session_run_json TEXT NOT NULL DEFAULT '{}';
CREATE INDEX idx_extract_attempts_session_work ON extract_attempts(dataset_id, session_work_key)
    WHERE phase = 'committed' AND session_work_key <> '';

CREATE TABLE session_extract_work (
    work_key           TEXT PRIMARY KEY,
    dataset_id         TEXT NOT NULL REFERENCES datasets(id) ON DELETE CASCADE,
    input_version      TEXT NOT NULL,
    raw_versions_json  TEXT NOT NULL,
    references_json    TEXT NOT NULL,
    glossary           TEXT NOT NULL,
    groups_json        TEXT NOT NULL
);
CREATE INDEX idx_session_extract_work_dataset ON session_extract_work(dataset_id);

CREATE TRIGGER delete_session_extract_work_raw AFTER DELETE ON raw_entries BEGIN
    DELETE FROM session_extract_work WHERE dataset_id = OLD.dataset_id
    AND EXISTS (SELECT 1 FROM json_each(session_extract_work.raw_versions_json) WHERE json_extract(value, '$.id') = OLD.id);
END;

CREATE TRIGGER delete_session_extract_work_doc AFTER UPDATE OF lifecycle_state ON documents
WHEN NEW.lifecycle_state <> 'active' AND NEW.lifecycle_state <> OLD.lifecycle_state BEGIN
    DELETE FROM session_extract_work WHERE dataset_id = OLD.dataset_id
    AND EXISTS (SELECT 1 FROM json_each(session_extract_work.references_json) WHERE value = 'document:' || OLD.id);
END;

CREATE TRIGGER update_session_extract_work_raw
AFTER UPDATE OF dataset_id, session_id, user_id, agent_id, kind, content_hash, payload_json, context_date, created_at
ON raw_entries BEGIN
    DELETE FROM session_extract_work WHERE dataset_id = OLD.dataset_id
    AND EXISTS (SELECT 1 FROM json_each(session_extract_work.raw_versions_json) WHERE json_extract(value, '$.id') = OLD.id);
END;

CREATE TRIGGER delete_session_extract_work_doc_hard AFTER DELETE ON documents BEGIN
    DELETE FROM session_extract_work WHERE dataset_id = OLD.dataset_id
    AND EXISTS (SELECT 1 FROM json_each(session_extract_work.references_json) WHERE value = 'document:' || OLD.id);
END;

CREATE TRIGGER delete_session_extract_work_entity AFTER DELETE ON entities BEGIN
    DELETE FROM session_extract_work WHERE dataset_id = OLD.dataset_id
    AND EXISTS (SELECT 1 FROM json_each(session_extract_work.references_json) WHERE value = 'entity:' || OLD.id);
END;
