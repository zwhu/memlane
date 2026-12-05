INSERT INTO projects(dataset_id,id,kind,name,dataset_name,code_dataset_id,aliases_json,is_protected,status,
 auto_capture,auto_capture_version,auto_capture_updated_at,auto_capture_reason,auto_capture_actor,tool_graph_json,
 conflict_last_reviewed_seq,conflict_dirty,conflict_state_json,config_json,catalog_version,created_at,updated_at)
SELECT n.id,coalesce(p.id,CASE WHEN n.kind='project' THEN n.id ELSE n.kind||':'||n.id END),n.kind,coalesce(p.name,n.name),
 coalesce(nullif(p.dataset_name,''),n.name),coalesce(p.code_dataset_id,''),
 (SELECT json_group_array(alias_path ORDER BY alias_path) FROM old_domain.registry WHERE record_kind='alias' AND project_id=p.id),
 n.protected,CASE WHEN p.status IN ('disabled','removing','unbound') THEN p.status
                  WHEN p.id IS NULL AND n.kind='project' THEN 'unbound' ELSE 'active' END,
 coalesce(p.auto_capture,1),coalesce(p.auto_capture_version,0),coalesce(p.auto_capture_updated_at,''),
 coalesce(p.auto_capture_reason,''),coalesce(p.auto_capture_actor,''),coalesce(p.tool_graph_json,'{}'),
 n.conflict_last_reviewed_seq,n.conflict_dirty,
 json_object('failed_entity_ids',json(n.conflict_failed_entity_ids_json),'last_error',n.conflict_last_error,
 'next_retry_at',n.conflict_next_retry_at,'updated_at',n.conflict_updated_at),
 json_object('code_enabled',coalesce(p.code_enabled,0),'code_configured',coalesce(p.code_configured,0),
 'source',coalesce(p.source,''),'desired_revision',coalesce(p.desired_revision,0),'operation_id',coalesce(p.operation_id,''),
 'import_acl',coalesce(p.import_acl,0),'applied',json(coalesce(p.applied_json,'{}')),'extra',json(coalesce(p.extra_json,'{}')),
 'content_roots',json((SELECT json_group_array(json_object('root_id',root_id,'canonical_path',canonical_path,
 'binding_version',binding_version,'state',state,'updated_at',updated_at) ORDER BY root_id)
 FROM old_native.project_content_roots WHERE dataset_id=n.id))),
 coalesce(nullif(c.catalog_version,''),'1'),n.created_at,coalesce(nullif(c.synced_at,''),n.created_at)
FROM old_native.datasets n LEFT JOIN old_domain.registry p ON p.dataset_id=n.id AND p.record_kind IN ('project','common')
LEFT JOIN old_domain.catalog c ON c.record_kind='dataset' AND c.dataset_id=n.id;

INSERT INTO projects(dataset_id,id,kind,name,dataset_name,code_dataset_id,aliases_json,status,
 auto_capture,auto_capture_version,auto_capture_updated_at,auto_capture_reason,auto_capture_actor,
 tool_graph_json,config_json,created_at,updated_at)
SELECT coalesce(nullif(p.dataset_id,''),'legacy-project:'||p.id),p.id,p.record_kind,p.name,p.dataset_name,p.code_dataset_id,
 (SELECT json_group_array(alias_path ORDER BY alias_path) FROM old_domain.registry WHERE record_kind='alias' AND project_id=p.id),
 CASE WHEN p.status IN ('disabled','removing','unbound') THEN p.status ELSE 'active' END,
 p.auto_capture,p.auto_capture_version,p.auto_capture_updated_at,p.auto_capture_reason,p.auto_capture_actor,
 p.tool_graph_json,json_object('code_enabled',p.code_enabled,'code_configured',p.code_configured,'source',p.source,
 'desired_revision',p.desired_revision,'operation_id',p.operation_id,'import_acl',p.import_acl,
 'applied',json(p.applied_json),'extra',json(p.extra_json),'content_roots',json('[]')),p.created_at,p.updated_at
FROM old_domain.registry p WHERE p.record_kind IN ('project','common')
 AND NOT EXISTS (SELECT 1 FROM projects WHERE dataset_id=p.dataset_id);

INSERT INTO projects(dataset_id,id,kind,name,status,created_at,updated_at)
SELECT dataset_id,'legacy-dataset:'||dataset_id,'project',dataset_id,'unbound','',''
FROM (
 SELECT dataset_id FROM old_domain.conversation WHERE record_kind IN ('message','session','archive_session','removed_owner','removed_binding')
 UNION SELECT dataset_id FROM old_domain.catalog
) AS old_dataset
WHERE coalesce(dataset_id,'')<>'' AND NOT EXISTS (SELECT 1 FROM projects p WHERE p.dataset_id=old_dataset.dataset_id);

UPDATE projects AS p SET config_json=json_set(p.config_json,'$.catalog_sync',
 json_object('dataset_hex',c.dataset_hex,'doc_count',c.doc_count,'max_row_id',c.max_rowid,'sum_row_id',c.sum_rowid,
 'max_updated_at',c.max_updated_at,'id_checksum',c.id_checksum,'data_hash',c.data_hash,'knowledge_count',c.knowledge_count,
 'raw_doc_count',c.raw_doc_count,'common_count',c.common_count,'session_count',c.session_count,
 'session_sig',c.session_sig,'synced_at',c.synced_at)),catalog_version=coalesce(nullif(c.catalog_version,''),p.catalog_version)
FROM old_domain.catalog c WHERE c.record_kind='dataset' AND c.has_snapshot=1 AND c.dataset_id=p.dataset_id;

INSERT INTO ops_records(id,kind,scope_id,ref_id,status,attempt_count,payload_json,created_at,updated_at)
SELECT 'catalog:publish:'||c.dataset_id,'app_config',c.dataset_id,'catalog_publish',
 CASE c.publish_phase WHEN 'ok' THEN 'succeeded' ELSE c.publish_phase END,c.publish_attempts,
 json_object('project_id',c.project_id,'last_error',c.publish_error,'last_error_at',c.publish_error_at,'revision',c.publish_revision),
 c.publish_updated_at,c.publish_updated_at
FROM old_domain.catalog c WHERE c.record_kind='dataset' AND c.publish_phase IN ('ok','failed','pending') AND c.dataset_id<>'';

UPDATE projects SET kind='code',
 status=CASE WHEN status='unbound' AND EXISTS (SELECT 1 FROM projects owner WHERE owner.code_dataset_id=projects.dataset_id
 AND owner.dataset_id<>projects.dataset_id AND owner.status='active') THEN 'active' ELSE status END WHERE EXISTS (
 SELECT 1 FROM old_domain.registry p WHERE p.record_kind='project' AND p.code_dataset_id=projects.dataset_id
 AND p.dataset_id<>projects.dataset_id);

INSERT INTO agents(id,kind,name,principal_id,key_file,control_token_file,default_access,host_profile,host_profile_fingerprint,
 capabilities_json,entrypoints_json,installation_json,archived,retired_at,extra_json,created_at,updated_at)
SELECT id,kind,name,principal_id,key_file,control_token_file,default_access,host_profile,host_profile_fingerprint,
 capabilities_json,entrypoints_json,installation_json,archived,retired_at,extra_json,created_at,updated_at
FROM old_domain.registry WHERE record_kind='agent';

INSERT INTO acl_overrides(target_kind,target_id,agent_id,access,capture,auto_process,created_at,updated_at)
SELECT target_kind,target_id,agent_id,access,capture,auto_process,created_at,updated_at
FROM old_domain.registry r WHERE r.record_kind='acl'
 AND EXISTS (SELECT 1 FROM agents a WHERE a.id=r.agent_id);

INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at)
SELECT 'config:defaults','app_config','global','global_defaults','active',
 json_object('access',access,'capture',capture,'auto_process',auto_process,'registry_revision',revision,
 'service_namespace',service_namespace,'runtime_catalog_imported',runtime_catalog_imported,
 'reserved_datasets',json(reserved_datasets_json),'host_targets',json(host_targets_json),'tool_graph',json(tool_graph_json),
 'extra',json(extra_json)),created_at,updated_at FROM old_domain.registry WHERE record_kind='global' AND defaults_present=1
UNION ALL
SELECT 'config:generation','app_config','global','generation_state','active',
 json_object('schema_version',schema_version,'revision',generation_revision,'active_profile_id',active_profile_id,
 'active_revision',active_revision,'next_profile_id',next_profile_id,'next_revision',next_revision,'startup_error',startup_error,
 'connected_agent_selections',json(connected_agent_selections_json),'removed_profiles',json(removed_profiles_json)),
 created_at,updated_at FROM old_domain.registry WHERE record_kind='global' AND generation_present=1
UNION ALL
SELECT 'config:schema','app_config','global','schema_meta','active',
 json_object('schema_version',30,'source_version',29),schema_created_at,schema_updated_at
 FROM old_domain.registry WHERE record_kind='global';

INSERT INTO model_profiles(profile_id,revision,digest,name,mode,provider,endpoint,model,credential_ref,credential_version,
 bridge_kind,bridge_provider,agent_model_mode,reasoning_effort,temperature,max_output_tokens,max_concurrent_requests,
 is_active,is_next,removed,removed_at,validation_json,created_at)
SELECT p.profile_id,p.revision,p.digest,coalesce(p.name,''),p.mode,p.provider,p.endpoint,p.model,p.credential_ref,
 cast(p.credential_version AS INTEGER),p.bridge_kind,p.bridge_provider,p.agent_model_mode,p.reasoning_effort,
 p.temperature,p.max_output_tokens,p.max_concurrent_requests,
 p.profile_id=g.active_profile_id AND p.revision=g.active_revision,
 p.profile_id=g.next_profile_id AND p.revision=g.next_revision,p.removed,
 coalesce(json_extract(g.removed_profiles_json,'$.'||json_quote(p.profile_id)||'.removed_at'),''),
 json_object('legacy_credential_version',p.credential_version),p.created_at
FROM old_domain.registry p CROSS JOIN old_domain.registry g WHERE p.record_kind='model' AND g.record_kind='global';

INSERT INTO memories(id,dataset_id,kind,idempotency_key,file_key,lifecycle_state,superseded_by_id,category,lesson_type,
 state_key,title,content,content_hash,session_id,agent_id,effective_date,sort_ts_desc_key,source_message_ids_json,
 source_phrases_json,search_terms_json,code_anchors_json,meta_json,recall_total,created_at,updated_at)
SELECT d.id,d.dataset_id,d.kind,d.idempotency_key,CASE WHEN d.kind='file' THEN json_array(d.root_id,d.source_path) ELSE '' END,
 d.lifecycle_state,d.superseded_by_doc,coalesce(nullif(c.category,''),json_extract(d.metadata_json,'$.category'),d.common_category),d.lesson_type,d.state_key,
 d.title,d.content,d.content_hash,d.session_id,coalesce(json_extract(d.metadata_json,'$.agent_id'),''),
 coalesce(nullif(c.effective_date,''),d.effective_date),
 coalesce(nullif(memlane_v30_sort(c.updated_at_ns),0),nullif(memlane_v30_sort(d.updated_at),0),memlane_v30_sort(d.created_at)),
 coalesce(json_extract(d.metadata_json,'$.source_entry_ids'),json_extract(d.metadata_json,'$.source_qa_ids'),nullif(c.source_qa_ids_json,'[]'),'[]'),
 coalesce(json_extract(d.metadata_json,'$.source_phrases'),'[]'),coalesce(json_extract(d.metadata_json,'$.search_terms'),'[]'),
 coalesce(json_extract(d.metadata_json,'$.code_anchors'),'[]'),
 json_patch(d.metadata_json,json_object('root_id',d.root_id,'source_path',d.source_path,'source_mtime_ns',d.source_mtime_ns,
 'last_seen_gen',d.last_seen_gen,'effective_date_src',coalesce(nullif(c.effective_date_source,''),d.effective_date_src),
 'extract_state',d.extract_state,'index_revoked_at',d.index_revoked_at,'common_category',d.common_category,'recall_auto',coalesce(c.auto_hits,0),
 'recall_explicit',coalesce(c.explicit_hits,0),'recall_rev',coalesce(c.rev,0),'last_recalled_at',coalesce(c.last_recalled_at,''),
 'doc_name',coalesce(c.doc_name,''),'doc_label',coalesce(c.doc_label,''))),
 coalesce(c.total_hits,0),d.created_at,d.updated_at
FROM old_native.documents d LEFT JOIN old_domain.catalog c ON c.record_kind='document' AND c.dataset_id=d.dataset_id AND c.doc_id=d.id;

INSERT INTO messages(row_id,task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
 kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,extract_result_unknown,
 extract_batch_id,extract_attempt_id,extract_ready_at,payload_json,meta_json,event_at,updated_at)
SELECT m.message_row_id,nullif(m.id,''),coalesce(m.entry_id,''),m.capture_key,
 coalesce(nullif(json_extract(m.payload_json,'$.idempotency_key'),''),
  CASE WHEN m.capture_key<>'' AND m.kind IN ('capture_qa','capture_trace') THEN memlane_v30_tuple(m.agent_id,m.dataset_id,m.capture_key) ELSE '' END),
 m.dataset_id,m.project_id,m.session_id,m.agent_id,m.user_id,
 CASE WHEN m.kind IN ('capture_qa','capture_trace','document','session_end') THEN m.kind
      WHEN m.extract_target='session_end' THEN 'session_end' ELSE 'document' END,
 coalesce(nullif(m.delivery_purpose,''),CASE WHEN m.kind='capture_qa' THEN 'qa' WHEN m.kind='capture_trace' THEN 'tool_evidence' ELSE 'document' END),
 CASE WHEN m.archive_cleanup_state IN ('pending','needs_review') THEN 'deleted' ELSE m.archive_state END,
 m.archive_auxiliary_kind,m.capture_phase,
 CASE WHEN m.extract_work_phase='failed' THEN 'failed_permanent' ELSE m.extract_work_phase END,
 CASE m.session_end_phase WHEN 'failed' THEN 'failed_permanent' WHEN 'awaiting_capture' THEN 'historical_unknown' ELSE m.session_end_phase END,
 m.status='unconfirmed' OR m.extract_result_unknown<>0,
 m.extract_batch_id,m.extract_attempt_id,m.extract_ready_at,
 CASE WHEN m.archive_state='deleted' OR m.archive_cleanup_state IN ('pending','needs_review') THEN '{}' ELSE m.payload_json END,
 json_object('message_id',m.message_id,'engine_user_id',json_extract(m.payload_json,'$.engine_user_id'),
 'payload_sha256',m.payload_sha256,'archive_cleanup_state',m.archive_cleanup_state,'extract_target',m.extract_target,
 'extract_attempts',m.extract_attempts,'extract_error',m.extract_error,'extract_error_at',m.extract_error_at,
 'extract_phase_at',m.extract_work_phase_at,'extract_failed_phase',m.extract_failed_phase,
 'extract_dispatched_at',m.extract_dispatched_at,'extract_engine_waiting_at',m.extract_engine_waiting_at,
 'extract_engine_started_at',m.extract_engine_started_at,'extract_checked_at',m.extract_checked_at,
 'session_end_attempt_id',CASE WHEN m.extract_target='session_end' THEN m.extract_attempt_id ELSE '' END,
 'legacy_session_end_phase',m.session_end_phase,
 'session_end_checked_at',CASE WHEN m.extract_target='session_end' THEN m.extract_checked_at ELSE '' END,
 'session_end_result_unknown',m.extract_target='session_end' AND (m.status='unconfirmed' OR m.extract_result_unknown<>0),
 'queued_at',m.extract_first_queued_at,'manual_requested_at',m.archive_manual_requested_at,
 'reminder_ignored_at',m.extract_reminder_ignored_at,'reminder_fingerprint',m.extract_reminder_ignored_fingerprint,
 'policy_version',m.delivery_policy_version,'archive_title',CASE WHEN m.archive_state='deleted' OR m.archive_cleanup_state IN ('pending','needs_review') THEN '' ELSE m.archive_title END,'archive_parent_id',m.archive_parent_id,
 'archive_subagent_role',m.archive_subagent_role,'extract_claimed_at',m.extract_claimed_at,
 'extract_request_started_at',m.extract_request_started_at,'extract_engine_result_at',m.extract_engine_result_at,
 'extract_engine_run_id',m.extract_engine_run_id,'capture_phase_at',m.capture_phase_at,
 'receipt_status',m.receipt_status,'receipt_updated_at',m.receipt_updated_at,'capture_attempts',m.attempts,'capture_created_at',m.created_at,
 'archived_at',m.archived_at,'auxiliary_turn_id',m.auxiliary_turn_id,
 'auxiliary_stop_hash',m.auxiliary_stop_hash,'auxiliary_answer_hash',m.auxiliary_answer_hash,
 'auxiliary_question_hash',m.auxiliary_question_hash,'baseline_count',m.baseline_count,'document_id',m.document_id,
 'task_aliases',json(m.legacy_task_aliases),'legacy_status',m.status),
 coalesce(nullif(m.event_at,''),m.created_at),m.updated_at
FROM old_domain.conversation m WHERE m.record_kind='message';

-- First resolve identities without reading or copying native bodies. A candidate
-- matched by either key can veto indexing, including when the other key disagrees.
CREATE TEMP TABLE v30_raw_matches AS
SELECT r.dataset_id,r.id,r.kind,r.session_id,r.agent_id,r.user_id,r.idempotency_key,m.row_id,
 (m.session_id=r.session_id AND (r.agent_id='' OR m.agent_id=r.agent_id)
  AND m.kind=CASE r.kind WHEN 'qa' THEN 'capture_qa' ELSE 'capture_trace' END
  AND (m.native_idem_key='' OR m.native_idem_key=r.idempotency_key)
  AND (m.entry_id='' OR m.entry_id=r.id)
  AND (json_extract(m.meta_json,'$.engine_user_id') IS NULL OR json_extract(m.meta_json,'$.engine_user_id')=r.user_id)) AS matches,
 (m.archive_state='deleted' OR m.extract_result_unknown=1 OR json_extract(m.meta_json,'$.session_end_result_unknown')=1) AS blocked
FROM old_native.raw_entries r JOIN messages m ON m.dataset_id=r.dataset_id
 AND (m.entry_id=r.id OR m.native_idem_key=r.idempotency_key);

CREATE INDEX temp.idx_v30_raw_matches_entry ON v30_raw_matches(dataset_id,id);
CREATE INDEX temp.idx_v30_raw_matches_message ON v30_raw_matches(row_id);

CREATE TEMP TABLE v30_raw_resolved AS
SELECT dataset_id,id,min(row_id) AS row_id FROM v30_raw_matches
GROUP BY dataset_id,id HAVING count(*)=1 AND min(matches)=1 AND max(blocked)=0
 AND NOT EXISTS (SELECT 1 FROM v30_raw_matches other WHERE other.row_id=v30_raw_matches.row_id AND other.id<>v30_raw_matches.id);

CREATE UNIQUE INDEX temp.idx_v30_raw_resolved ON v30_raw_resolved(dataset_id,id);

INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,created_at,updated_at)
SELECT 'raw:'||r.id,'migration_quarantine',r.dataset_id,'raw_entries',r.id,'pending',
 CASE WHEN EXISTS(SELECT 1 FROM v30_raw_matches x WHERE x.dataset_id=r.dataset_id AND x.id=r.id AND x.blocked)
 THEN 'blocked_archive_or_unknown' ELSE 'unproven_subject' END,r.created_at,r.created_at
FROM old_native.raw_entries r WHERE NOT EXISTS (SELECT 1 FROM v30_raw_resolved x WHERE x.dataset_id=r.dataset_id AND x.id=r.id);

UPDATE messages AS m SET entry_id=r.id,
 native_idem_key=r.idempotency_key,
 meta_json=json_set(m.meta_json,'$.engine_user_id',r.user_id,'$.tool_graph',
 json_object('state',r.tool_graph_state,'doc_id',r.tool_graph_doc_id,'op_id',r.tool_graph_op_id,'updated_at',r.tool_graph_updated_at))
FROM v30_raw_resolved x JOIN old_native.raw_entries r ON r.dataset_id=x.dataset_id AND r.id=x.id
WHERE m.row_id=x.row_id;

UPDATE messages SET extract_phase='queued',extract_batch_id='',extract_attempt_id=''
WHERE extract_result_unknown=0 AND archive_state<>'deleted' AND json_extract(meta_json,'$.session_end_result_unknown')=0
 AND extract_phase NOT IN ('succeeded','reviewed_empty','not_required','cancelled_project_removed')
 AND row_id IN (SELECT x.row_id FROM old_native.session_extract_work w,json_each(w.raw_versions_json) j
 JOIN v30_raw_resolved x ON x.dataset_id=w.dataset_id AND x.id=json_extract(j.value,'$.id'));

WITH RECURSIVE eligible AS (
 SELECT a.* FROM old_domain.conversation a WHERE a.record_kind='archive_session'
  AND EXISTS(SELECT 1 FROM messages m WHERE m.dataset_id=a.dataset_id AND m.session_id=a.session_id
   AND m.agent_id=a.agent_id AND m.user_id=a.user_id AND m.archive_state IN ('available','legacy_missing'))
), ancestors AS (
 SELECT dataset_id,agent_id,user_id,session_id,session_id AS root_id,parent_session_id,
  0 AS depth,json_array(session_id) AS visited FROM eligible
 UNION ALL
 SELECT a.dataset_id,a.agent_id,a.user_id,a.session_id,p.session_id,p.parent_session_id,
  a.depth+1,json_insert(a.visited,'$[#]',p.session_id)
 FROM ancestors a JOIN eligible p ON p.dataset_id=a.dataset_id AND p.agent_id=a.agent_id AND p.user_id=a.user_id
  AND p.session_id=a.parent_session_id
 WHERE a.depth<32 AND NOT EXISTS(SELECT 1 FROM json_each(a.visited) WHERE value=p.session_id)
), roots AS (
 SELECT *,row_number() OVER (PARTITION BY dataset_id,agent_id,user_id,session_id ORDER BY depth DESC) AS rank FROM ancestors
)
INSERT INTO sessions(dataset_id,session_id,agent_id,user_id,project_id,parent_session_id,root_session_id,subagent_role,
 nesting_depth,is_top_level,child_count,title,title_priority,title_event_at,title_row_id,auxiliary_kind,status,
 archive_msg_count,qa_count,trace_count,started_at,last_activity_at,sort_ts_desc_key,updated_at)
SELECT a.dataset_id,a.session_id,a.agent_id,a.user_id,coalesce(p.id,''),a.parent_session_id,r.root_id,a.subagent_role,
 r.depth,r.depth=0,(SELECT count(*) FROM eligible c WHERE c.dataset_id=a.dataset_id AND c.agent_id=a.agent_id
  AND c.user_id=a.user_id AND c.parent_session_id=a.session_id AND c.archive_auxiliary_kind<>'codex_title'),
 coalesce(title.title,''),coalesce(title.priority,2),coalesce(title.event_at,''),coalesce(title.row_id,0),
 CASE WHEN min(m.auxiliary_kind)=max(m.auxiliary_kind) THEN min(m.auxiliary_kind) ELSE '' END,'archived',
 count(*),sum(m.kind='capture_qa' AND m.archive_state='available'),sum(m.kind='capture_trace' AND m.archive_state='available'),
 min(m.event_at),max(m.event_at),memlane_v30_sort(max(m.event_at)),max(m.updated_at)
FROM eligible a JOIN roots r USING (dataset_id,agent_id,user_id,session_id)
 JOIN messages m USING (dataset_id,agent_id,user_id,session_id)
 LEFT JOIN projects p ON p.dataset_id=a.dataset_id
 LEFT JOIN (
  SELECT row_id,json_extract(meta_json,'$.archive_title') AS title,event_at,auxiliary_kind<>'' AS priority,
   row_number() OVER (PARTITION BY dataset_id,agent_id,user_id,session_id ORDER BY auxiliary_kind<>'',event_at,row_id) AS rank,
   dataset_id,agent_id,user_id,session_id FROM messages
  WHERE archive_state='available' AND kind='capture_qa' AND json_extract(meta_json,'$.archive_title')<>''
 ) title ON title.dataset_id=a.dataset_id AND title.agent_id=a.agent_id AND title.user_id=a.user_id
  AND title.session_id=a.session_id AND title.rank=1
WHERE r.rank=1 AND m.archive_state IN ('available','legacy_missing')
GROUP BY a.dataset_id,a.agent_id,a.user_id,a.session_id;

INSERT INTO sessions(dataset_id,session_id,agent_id,user_id,project_id,parent_session_id,root_session_id,subagent_role,
 nesting_depth,is_top_level,child_count,title,auxiliary_kind,status,started_at,last_activity_at,sort_ts_desc_key,
 cache_cleanup_state,updated_at)
SELECT s.dataset_id,s.session_id,s.agent_id,s.user_id,s.project_id,s.parent_session_id,s.root_session_id,s.subagent_role,
 s.nesting_depth,s.nesting_depth=0,s.child_count,s.archive_title,s.archive_auxiliary_kind,
 CASE WHEN s.status IN ('active','ended','archived','deleted') THEN s.status ELSE 'archived' END,
 s.started_at,s.last_activity_at,memlane_v30_sort(s.last_activity_at),s.archive_cleanup_state,s.updated_at
FROM old_domain.conversation s WHERE s.record_kind='session'
 AND NOT EXISTS(SELECT 1 FROM sessions a WHERE a.dataset_id=s.dataset_id AND a.session_id=s.session_id)
 AND NOT EXISTS(SELECT 1 FROM messages m WHERE m.dataset_id=s.dataset_id AND m.session_id=s.session_id AND m.archive_state='deleted');

INSERT INTO graph_entities(id,dataset_id,name,norm_name,entity_type,summary,aliases_json,created_at,updated_at)
SELECT e.id,e.dataset_id,e.name,e.norm_name,e.entity_type,e.summary,
 (SELECT json_group_array(norm_alias ORDER BY norm_alias) FROM old_native.entity_aliases a
   WHERE a.dataset_id=e.dataset_id AND a.entity_id=e.id),e.updated_at,e.updated_at FROM old_native.entities e;

CREATE TEMP TABLE v30_valid_sources AS
SELECT DISTINCT s.dataset_id,s.edge_id,s.document_id,s.content_hash
FROM old_native.edge_sources s JOIN memories m ON m.dataset_id=s.dataset_id AND m.id=s.document_id
 AND m.content_hash=s.content_hash AND m.lifecycle_state IN ('active','stale');

CREATE INDEX temp.idx_v30_valid_sources ON v30_valid_sources(dataset_id,edge_id);

CREATE TEMP TABLE v30_retained_edges AS
WITH RECURSIVE eligible AS (
 SELECT e.* FROM old_native.edges e WHERE e.src_id<>e.dst_id
 AND EXISTS (SELECT 1 FROM v30_valid_sources s WHERE s.dataset_id=e.dataset_id AND s.edge_id=e.id)
), ranked_active AS (
 SELECT id,dataset_id,row_number() OVER (
  PARTITION BY dataset_id,src_id,dst_id,rel,fact_text ORDER BY seq DESC
 ) AS rank FROM eligible WHERE superseded_by IS NULL
), retained AS (
 SELECT e.* FROM eligible e JOIN ranked_active a USING (dataset_id,id) WHERE a.rank=1
 UNION ALL
 SELECT e.* FROM eligible e JOIN retained successor ON successor.dataset_id=e.dataset_id AND successor.id=e.superseded_by
)
SELECT * FROM retained;

INSERT INTO graph_edges(seq,id,dataset_id,src_id,dst_id,rel,norm_rel,fact_text,source_date,superseded_by,superseded_at,
 sources_json,confidence,created_at,updated_at)
SELECT e.seq,e.id,e.dataset_id,e.src_id,e.dst_id,e.rel,lower(trim(e.rel)),e.fact_text,e.source_date,e.superseded_by,e.superseded_at,
 (SELECT json_group_array(json_object('document_id',document_id,'content_hash',content_hash) ORDER BY document_id,content_hash)
  FROM v30_valid_sources s WHERE s.dataset_id=e.dataset_id AND s.edge_id=e.id),
 e.confidence,e.created_at,coalesce(nullif(e.superseded_at,''),e.created_at)
FROM v30_retained_edges e ORDER BY e.seq;

INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,created_at,updated_at)
SELECT 'edge:'||e.id,'migration_quarantine',e.dataset_id,'edges',e.id,'pending',
 CASE WHEN NOT EXISTS(SELECT 1 FROM v30_valid_sources s WHERE s.dataset_id=e.dataset_id AND s.edge_id=e.id)
  THEN 'no_current_evidence' ELSE 'invalid_edge_or_successor' END,e.created_at,e.superseded_at
FROM old_native.edges e WHERE NOT EXISTS (SELECT 1 FROM graph_edges g WHERE g.dataset_id=e.dataset_id AND g.id=e.id);

INSERT INTO search_chunks(dataset_id,source_kind,memory_id,message_row_id,ordinal,title,heading_path,content,
 exact_tokens,fts_tokens,phrase_exact_tokens,phrase_fts_tokens,content_hash,updated_at)
SELECT c.dataset_id,c.kind,c.document_id,x.row_id,c.chunk_index,c.title,c.heading_path,c.text,c.exact_tokens,c.fts_tokens,
 c.phrase_exact_tokens,c.phrase_fts_tokens,c.content_hash,c.created_at
FROM old_native.chunks c LEFT JOIN v30_raw_resolved x ON x.dataset_id=c.dataset_id AND x.id=c.raw_entry_id
LEFT JOIN memories m ON m.dataset_id=c.dataset_id AND m.id=c.document_id
WHERE (c.kind='qa' AND x.row_id IS NOT NULL AND EXISTS (
 SELECT 1 FROM messages msg WHERE msg.row_id=x.row_id AND msg.archive_state='available' AND msg.delivery_purpose='qa'))
 OR (m.lifecycle_state IN ('active','stale') AND c.kind<>'qa');

INSERT INTO search_chunks(dataset_id,source_kind,entity_id,edge_id,content,exact_tokens,fts_tokens,content_hash,updated_at)
SELECT l.dataset_id,l.target_kind,e.id,g.id,l.text,l.exact_tokens,l.fts_tokens,l.content_hash,l.updated_at
FROM old_native.graph_lexical l
LEFT JOIN graph_entities e ON l.target_kind='entity' AND l.dataset_id=e.dataset_id AND l.target_id=e.id
LEFT JOIN graph_edges g ON l.target_kind='edge' AND l.dataset_id=g.dataset_id AND l.target_id=g.id AND g.superseded_by IS NULL
WHERE e.id IS NOT NULL OR g.id IS NOT NULL;

INSERT INTO search_fts(search_fts) VALUES('rebuild');

INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
SELECT 'conversation:'||message_row_id,
 CASE record_kind WHEN 'binding' THEN 'session_binding' WHEN 'filter' THEN 'filter_event' ELSE record_kind END,
 CASE WHEN record_kind IN ('removed_binding','removed_owner') THEN dataset_id ELSE '' END,
 CASE WHEN record_kind IN ('removed_binding','removed_owner') THEN session_id ELSE '' END,
 CASE WHEN record_kind='removed_owner' THEN json_array(agent_id,user_id)
      WHEN record_kind='filter' THEN '' ELSE coalesce(session_key,'') END,
 CASE WHEN record_kind IN ('removed_binding','removed_owner') THEN 'archived' WHEN record_kind='filter' THEN 'committed' ELSE 'active' END,
 json_object('project_id',project_id,'session_id',session_id,'agent_id',agent_id,'user_id',user_id,
 'removed_at',removed_at,'binding_updated_at',binding_updated_at,'reason',reason,'rule',rule,'tool_name',tool_name,
 'category',category,'source',source,'next_action',next_action),coalesce(nullif(occurred_at,''),created_at),updated_at
FROM old_domain.conversation WHERE record_kind IN ('binding','removed_owner','removed_binding','filter');

INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
SELECT 'catalog:'||c.rid,
 CASE WHEN c.record_kind='redirect' THEN 'doc_redirect' WHEN c.record_kind='key_evidence' THEN 'key_evidence' ELSE 'recall_count' END,
 c.dataset_id,CASE WHEN c.record_kind='key_evidence' THEN c.provenance_type ELSE c.doc_id END,
 CASE c.record_kind WHEN 'redirect' THEN 'redirect' WHEN 'key_evidence' THEN c.provenance_key ELSE 'count' END,
 'active',
 CASE c.record_kind WHEN 'redirect' THEN json_object('target_dataset_id',c.dataset_id,'target_doc_id',c.replacement_id)
 WHEN 'key_evidence' THEN json_object('first_source_date',c.first_source_date,'evidence_state',c.source_date_status)
 ELSE json_object('total_hits',c.total_hits,'auto_hits',c.auto_hits,'explicit_hits',c.explicit_hits,'last_recalled_at',c.last_recalled_at,'rev',c.rev) END,
 c.created_at_ns,coalesce(nullif(c.redirect_updated_at,''),nullif(c.provenance_updated_at,''),c.updated_at_ns)
FROM old_domain.catalog c WHERE c.record_kind IN ('redirect','key_evidence') OR (c.has_recall=1
 AND NOT EXISTS (SELECT 1 FROM memories m WHERE m.dataset_id=c.dataset_id AND m.id=c.doc_id));

INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
SELECT 'attempt:'||a.attempt_id,'extract_attempt',a.dataset_id,'',a.attempt_id,
 CASE a.phase WHEN 'committed' THEN 'committed' WHEN 'failed' THEN 'failed' ELSE 'running' END,
 json_object('mode',a.mode,'input_digest',a.input_digest,'model_digest',a.model_digest,'pipeline_run_id',a.pipeline_run_id,
 'llm_calls',a.llm_calls,'terminated_at',a.finished_at,'error_class',a.error_class,'error_message',a.error_message,
 'claimed_ids',json(a.claimed_ids_json),'touched_doc_ids',json(a.touched_doc_ids_json),'session_run',json(a.session_run_json),
 'entries',json((SELECT json_group_array(json_object('entry_id',raw_entry_id,'outcome',outcome,'output_doc_id',output_doc_id)
 ORDER BY raw_entry_id) FROM old_native.extract_attempt_entries WHERE attempt_id=a.attempt_id))),
 a.started_at,a.finished_at FROM old_native.extract_attempts a;

INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
SELECT 'scan:'||scan_id,'file_scan_run',dataset_id,root_id,scan_id,
 CASE phase WHEN 'completed' THEN 'succeeded' WHEN 'partial_error' THEN 'partial_failed' WHEN 'running' THEN 'interrupted' ELSE phase END,
 json_object('generation',generation,'scanned_count',scanned_count,'added_count',added_count,'updated_count',updated_count,
 'deleted_count',deleted_count,'skipped_count',skipped_count,'error_dirs',json(error_dirs_json),
 'started_at',started_at,'finished_at',finished_at),started_at,finished_at FROM old_native.file_scan_runs
UNION ALL
SELECT 'native-handoff:'||operation_id,'model_handoff','native','',operation_id,
 CASE status WHEN 'applying' THEN 'running' ELSE status END,
 json_object('config_digest',config_digest,'model_digest',model_digest,'output_language',output_language,
 'error_message',error_message,'is_current',is_current),started_at,finished_at FROM old_native.model_handoffs;

INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
SELECT 'domain:'||o.rid,
 CASE o.kind WHEN 'recall' THEN 'recall_event' WHEN 'recall_stats' THEN 'recall_stat' WHEN 'validation' THEN 'model_validation'
 WHEN 'handoff' THEN 'model_handoff' WHEN 'profile_current' THEN 'user_profile' WHEN 'tool_graph' THEN 'tool_graph_job' ELSE o.kind END,
 CASE o.kind WHEN 'recall_stats' THEN 'global' WHEN 'handoff' THEN 'gateway' WHEN 'model_receipt' THEN o.namespace
 WHEN 'legacy_history' THEN o.namespace WHEN 'discovered_workspace' THEN '' ELSE coalesce(o.dataset_id,'') END,
 CASE o.kind WHEN 'recall' THEN o.agent_id WHEN 'recall_stats' THEN 'channel' WHEN 'validation' THEN o.profile_id
 WHEN 'profile_current' THEN o.user_id WHEN 'profile_attempt' THEN o.user_id
 WHEN 'tool_graph' THEN coalesce(o.namespace,'') ELSE '' END,
 CASE o.kind WHEN 'recall' THEN o.event_id WHEN 'recall_stats' THEN o.channel WHEN 'profile_current' THEN coalesce('current:'||nullif(o.instance_id,''),'current')
 WHEN 'model_receipt' THEN CASE WHEN o.namespace='generation_source' THEN 'source' ELSE o.operation_id END
 WHEN 'discovered_workspace' THEN o.operation_id ELSE coalesce(o.operation_id,'') END,
 CASE o.kind WHEN 'recall' THEN 'committed' WHEN 'recall_stats' THEN 'active' WHEN 'legacy_history' THEN 'archived'
 WHEN 'model_receipt' THEN 'active' ELSE CASE WHEN o.op_status IN ('pending','running','staged','linked','dismissed','passed',
 'applied','succeeded','failed','rejected_conflict','result_unknown','cancelled') THEN o.op_status ELSE 'archived' END END,
 json_object('legacy_status',o.op_status,'namespace',o.namespace,'legacy_updated_at',o.legacy_updated_at,
 'payload',json(o.payload_json),'runtime_payload',json(o.runtime_payload_json),'extra',json(o.extra_json),'user_id',o.user_id,
 'progress',json(o.progress_json),'details',json(coalesce(nullif(o.op_details_json,''),'null')),'agent_id',o.agent_id,
 'channel',o.channel,'request_hash',o.request_hash,'query_hit_count',o.query_hit_count,'total_queries',o.total_queries,
 'hit_queries',o.hit_queries,'empty_queries',o.empty_queries,'total_hits',o.total_hits,'last_query_at',o.last_query_at,
 'profile_id',o.profile_id,'profile_revision',o.profile_revision,'reason',o.reason,'schema_ver',1,
 'previous_profile_id',o.previous_profile_id,'structured_mode',o.structured_mode,
 'started_epoch',o.started_epoch,'ended_epoch',o.ended_epoch,'updated_epoch',o.updated_epoch,
 'active_committed',o.active_committed,'cancelled_sessions',o.cancelled_sessions,'pending_sessions',o.pending_sessions,
 'unconfirmed_sessions',o.unconfirmed_sessions,'profile_kind',o.profile_kind,'method',o.method,
 'content_hash',o.content_hash,'exit_code',o.exit_code,'signature',o.signature,
 'started_at',o.started_at,'ended_at',o.ended_at,'digest',o.digest,'registered_revision',o.registered_revision,
 'plain_passed',o.plain_passed,'schema_passed',o.schema_passed,'quality_passed',o.quality_passed,'error_code',o.error_code,
 'document_dataset_id',o.document_dataset_id,'document_data_id',o.document_data_id,'previous_dataset_id',o.previous_dataset_id,
 'previous_data_id',o.previous_data_id,'failure_reason',o.failure_reason,'instance_id',o.instance_id,
 'hits',json((SELECT json_group_array(json_object('dataset_id',dataset_id,'document_id',document_id) ORDER BY dataset_id,document_id)
 FROM old_domain.operations WHERE kind='hit' AND agent_id=o.agent_id AND event_id=o.event_id))),
 coalesce(o.event_at,o.created_at),o.updated_at
FROM old_domain.operations o WHERE o.kind<>'hit';
