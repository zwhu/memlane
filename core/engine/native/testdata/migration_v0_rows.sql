INSERT INTO embedding_spaces VALUES
    ('active','test','old',4,1,'space-old'),
    ('building','test','new',4,0,'space-new'),
    ('alternate','test','alt',4,0,'space-alt'),
    ('last','test','last',4,0,'space-last');
INSERT INTO datasets VALUES
    ('ds','Example project','project',1,'dataset-created'),
    ('common','Common','common',0,'other-created');
INSERT INTO dataset_embedding_state VALUES
    ('ds','active','building','building','embedding warning','embed-stamp');
INSERT INTO conflict_watermarks VALUES
    ('ds',12,1,'["service"]','conflict warning','conflict-retry','conflict-stamp');
INSERT INTO project_content_roots VALUES ('root','ds','/example/project',3,'active','root-stamp');

INSERT INTO documents(id,dataset_id,kind,idempotency_key,title,content,content_hash,session_id,lesson_type,state_key,
    common_category,root_id,source_path,source_mtime_ns,last_seen_gen,effective_date,effective_date_src,extract_state,
    lifecycle_state,superseded_by_doc,index_revoked_at,metadata_json,created_at,updated_at)
VALUES
    ('doc','ds','memory','d1','Service notes','retention example','hash-doc','session','decision','service-port',
     '',NULL,'',0,0,'2026-11-20','session_date','extracted','active',NULL,'','{"keep":true}','doc-start','doc-end'),
    ('file','ds','file','d2','Config','file example','hash-file','','','','','root','settings.ini',1234,5,
     '2026-11-21','file_mtime','queued','active',NULL,'','{"mtime":1234}','file-start','file-end'),
    ('superseded','ds','memory','d3','Old notes','prior example','hash-old','old-session','decision','service-port',
     '',NULL,'',0,0,'2026-11-19','session_date','stale','superseded','doc','revoked','{"keep":false}','old-start','old-end');

INSERT INTO raw_entries VALUES
    ('qa','ds','session','user','agent','qa','q1','hash-qa','{"question":"port?"}','2026-11-20','accepted','attempt','qa-end','qa-start'),
    ('trace','ds','session','user','agent','trace','t1','hash-trace','{"tool":"read"}','2026-11-20','pending','','','trace-start');
INSERT INTO extract_attempts VALUES
    ('attempt','ds','sessions','input','["qa"]','committed','digest','pipeline','["qa"]','["doc"]',4,'','','attempt-start','attempt-end');
INSERT INTO extract_attempt_entries VALUES ('attempt','ds','qa','accepted','doc');

INSERT INTO chunks VALUES
    (7,'ds','doc',NULL,'memory',2,'Service notes','Setup > Network','retention example','retention','retention example',
     'hash-doc','indexed','','chunk-doc'),
    (42,'ds','file',NULL,'file',0,'Config','Settings','file example','file','file example',
     'hash-file','indexed','','chunk-file'),
    (90,'ds',NULL,'qa','qa',0,'Session','Question','port example','port','port example',
     'hash-qa','embed_failed','embedding failed','chunk-qa');
INSERT INTO chunks_fts(rowid,exact_tokens,fts_tokens,title,heading_path) SELECT id,exact_tokens,fts_tokens,title,heading_path FROM chunks;
UPDATE sqlite_sequence SET seq=208 WHERE name='chunks';
INSERT INTO chunk_embeddings VALUES
    ('active',7,'ds','hash-doc','later'),
    ('building',7,'ds','old-hash','earlier'),
    ('active',42,'ds','old-hash','later'),
    ('alternate',42,'ds','hash-file','middle'),
    ('last',42,'ds','hash-file','middle');

INSERT INTO entities VALUES
    ('service','ds','Service','component','service','System service','entity-service'),
    ('port','ds','Port','setting','port','Network port','entity-port');
INSERT INTO entity_aliases VALUES ('ds','daemon','service');
INSERT INTO edges VALUES
    (21,'new','ds','service','port','configured_as','Uses new port','2026-11-20',NULL,'',0.9,'edge-new'),
    (12,'old','ds','service','port','configured_as','Used old port','2026-11-19','new','edge-new',0.8,'edge-old');
INSERT INTO edge_sources VALUES ('ds','new','doc','hash-doc'), ('ds','old','superseded','hash-old');

INSERT INTO model_handoffs VALUES
    ('current','old-conf','old-model','en','applying','','handoff-start',''),
    ('historical','past-config','past-model','zh','applied','','past-start','past-end');
INSERT INTO model_runtime_state VALUES (1,'ready','digest','config','ja','current','runtime-stamp');
INSERT INTO file_scan_runs VALUES ('scan','ds','root',5,'partial_error',9,1,2,3,4,'["src"]','scan-start','scan-end');
