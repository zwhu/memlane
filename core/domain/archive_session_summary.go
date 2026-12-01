package domain

import (
	"context"
	"database/sql"
	"strings"
)

const archiveSummaryColumns = `message_row_id,record_kind,dataset_id,agent_id,user_id,session_id,
	started_at,last_activity_at,sort_ts_desc_key,archive_message_count,msg_count,tool_calls,
	parent_session_id,subagent_role,archive_min_auxiliary_kind,archive_max_auxiliary_kind,archive_auxiliary_kind,
	archive_title_priority,archive_title_event_at,archive_title_row_id,archive_title`

const archiveSummaryStates = "('available','legacy_missing')"
const archiveSummaryMessage = "m.record_kind='message' AND m.archive_state IN " + archiveSummaryStates
const archiveSummaryOldMessage = "OLD.record_kind='message' AND OLD.archive_state IN " + archiveSummaryStates
const archiveSummaryNewMessage = "NEW.record_kind='message' AND NEW.archive_state IN " + archiveSummaryStates

// Summary rows use negative IDs, leaving explicit imported archive IDs and the
// next ordinary message row ID available to their original callers.
const archiveSummaryBaseID = "(SELECT min(0,coalesce(min(message_row_id),0)) FROM conversation)"
const archiveSummaryOldKey = `dataset_id=memlane_catalog_identity(OLD.dataset_id)
	AND agent_id=OLD.agent_id AND user_id=OLD.user_id AND session_id=OLD.session_id`

// A bulk erasure drops the complete subject summary in its write transaction
// before tombstoning its messages. Ordinary edits always find the old summary.
const archiveSummaryOldExists = "EXISTS(SELECT 1 FROM conversation WHERE record_kind='archive_session' AND " + archiveSummaryOldKey + ")"
const archiveSummaryOldMessages = ` AND m.session_id=OLD.session_id AND m.agent_id=OLD.agent_id
	AND m.user_id=OLD.user_id AND memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(OLD.dataset_id)`
const archiveSummaryNewScope = `(memlane_catalog_identity(NEW.dataset_id),NEW.agent_id,NEW.user_id,NEW.session_id)
	IS NOT (memlane_catalog_identity(OLD.dataset_id),OLD.agent_id,OLD.user_id,OLD.session_id)`

// Batch backfill and repair use the same reduction. The title is the first
// available QA with a title; an ordinary QA outranks a host auxiliary QA.
func archiveSummaryProjection(subject string) string {
	return `INSERT INTO conversation(` + archiveSummaryColumns + `)
	SELECT ` + archiveSummaryBaseID + ` - row_number() OVER (), 'archive_session',
		dataset,agent_id,user_id,session_id,min(event_at),max(event_at),
		coalesce(-CAST(unixepoch(max(event_at),'subsec')*1000000000 AS INTEGER),0),
		count(*),sum(qa),sum(trace),max(archive_parent_id),max(archive_subagent_role),
		min(archive_auxiliary_kind),max(archive_auxiliary_kind),
		CASE WHEN min(archive_auxiliary_kind)=max(archive_auxiliary_kind) THEN min(archive_auxiliary_kind) ELSE '' END,
		min(priority),max(CASE WHEN rank=1 AND priority<2 THEN event_at ELSE '' END),
		coalesce(max(CASE WHEN rank=1 AND priority<2 THEN message_row_id END),0),
		max(CASE WHEN rank=1 AND priority<2 THEN archive_title ELSE '' END)
	FROM (
		SELECT candidates.*,row_number() OVER (
			PARTITION BY dataset,agent_id,user_id,session_id ORDER BY priority,event_at,message_row_id
		) AS rank
		FROM (
			SELECT memlane_catalog_identity(m.dataset_id) AS dataset,m.agent_id,m.user_id,m.session_id,m.event_at,
				m.message_row_id,m.archive_parent_id,m.archive_subagent_role,m.archive_auxiliary_kind,m.archive_title,
				(m.kind='capture_qa' AND m.archive_state='available') AS qa,
				(m.kind='capture_trace' AND m.archive_state='available') AS trace,
				CASE WHEN m.kind='capture_qa' AND m.archive_state='available' AND m.archive_title<>''
					THEN (m.archive_auxiliary_kind<>'') ELSE 2 END AS priority
			FROM conversation m WHERE ` + archiveSummaryMessage + subject + `
		) candidates
	) ranked GROUP BY dataset,agent_id,user_id,session_id;`
}

const archiveNewTitle = "NEW.kind='capture_qa' AND NEW.archive_state='available' AND NEW.archive_title<>''"
const archiveTitleWins = `(excluded.archive_title_priority,excluded.archive_title_event_at,excluded.archive_title_row_id)
	< (conversation.archive_title_priority,conversation.archive_title_event_at,conversation.archive_title_row_id)`

const archiveSummaryAppend = `INSERT INTO conversation(` + archiveSummaryColumns + `)
	VALUES (` + archiveSummaryBaseID + `-1,'archive_session',memlane_catalog_identity(NEW.dataset_id),
		NEW.agent_id,NEW.user_id,NEW.session_id,NEW.event_at,NEW.event_at,
		coalesce(-CAST(unixepoch(NEW.event_at,'subsec')*1000000000 AS INTEGER),0),1,
		(NEW.archive_state='available' AND NEW.kind='capture_qa'),(NEW.archive_state='available' AND NEW.kind='capture_trace'),
		NEW.archive_parent_id,NEW.archive_subagent_role,NEW.archive_auxiliary_kind,NEW.archive_auxiliary_kind,NEW.archive_auxiliary_kind,
		CASE WHEN ` + archiveNewTitle + ` THEN (NEW.archive_auxiliary_kind<>'') ELSE 2 END,
		CASE WHEN ` + archiveNewTitle + ` THEN NEW.event_at ELSE '' END,
		CASE WHEN ` + archiveNewTitle + ` THEN NEW.message_row_id ELSE 0 END,
		CASE WHEN ` + archiveNewTitle + ` THEN NEW.archive_title ELSE '' END)
	ON CONFLICT (dataset_id,agent_id,user_id,session_id) WHERE record_kind='archive_session' DO UPDATE SET
		started_at=min(conversation.started_at,excluded.started_at),
		last_activity_at=max(conversation.last_activity_at,excluded.last_activity_at),
		sort_ts_desc_key=CASE WHEN excluded.last_activity_at>conversation.last_activity_at THEN excluded.sort_ts_desc_key ELSE conversation.sort_ts_desc_key END,
		archive_message_count=conversation.archive_message_count+1,
		msg_count=conversation.msg_count+excluded.msg_count,tool_calls=conversation.tool_calls+excluded.tool_calls,
		parent_session_id=max(conversation.parent_session_id,excluded.parent_session_id),
		subagent_role=max(conversation.subagent_role,excluded.subagent_role),
		archive_min_auxiliary_kind=min(conversation.archive_min_auxiliary_kind,excluded.archive_min_auxiliary_kind),
		archive_max_auxiliary_kind=max(conversation.archive_max_auxiliary_kind,excluded.archive_max_auxiliary_kind),
		archive_auxiliary_kind=CASE WHEN conversation.archive_auxiliary_kind=excluded.archive_auxiliary_kind THEN excluded.archive_auxiliary_kind ELSE '' END,
		archive_title_priority=CASE WHEN ` + archiveTitleWins + ` THEN excluded.archive_title_priority ELSE conversation.archive_title_priority END,
		archive_title_event_at=CASE WHEN ` + archiveTitleWins + ` THEN excluded.archive_title_event_at ELSE conversation.archive_title_event_at END,
		archive_title_row_id=CASE WHEN ` + archiveTitleWins + ` THEN excluded.archive_title_row_id ELSE conversation.archive_title_row_id END,
		archive_title=CASE WHEN ` + archiveTitleWins + ` THEN excluded.archive_title ELSE conversation.archive_title END;`

const archiveSummaryInputs = "record_kind,archive_state,dataset_id,agent_id,user_id,session_id,kind,event_at,message_row_id,archive_parent_id,archive_subagent_role,archive_auxiliary_kind,archive_title"

func archiveSummaryTriggers() string {
	columns := strings.Split(archiveSummaryInputs, ",")
	changed := "(NEW." + strings.Join(columns, ",NEW.") + ") IS NOT (OLD." + strings.Join(columns, ",OLD.") + ")"
	restoreOld := `DELETE FROM conversation WHERE record_kind='archive_session' AND ` + archiveSummaryOldKey + ";\n" + archiveSummaryProjection(archiveSummaryOldMessages)
	return `CREATE TRIGGER archive_session_insert AFTER INSERT ON conversation WHEN ` + archiveSummaryNewMessage + ` BEGIN ` + archiveSummaryAppend + ` END;
	CREATE TRIGGER archive_session_gain AFTER UPDATE OF ` + archiveSummaryInputs + ` ON conversation
		WHEN ` + archiveSummaryNewMessage + ` AND (NOT (` + archiveSummaryOldMessage + `) OR ` + archiveSummaryNewScope + `)
		BEGIN ` + archiveSummaryAppend + ` END;
	CREATE TRIGGER archive_session_repair AFTER UPDATE OF ` + archiveSummaryInputs + ` ON conversation
		WHEN ` + archiveSummaryOldMessage + ` AND ` + changed + ` AND ` + archiveSummaryOldExists + ` BEGIN ` + restoreOld + ` END;
	CREATE TRIGGER archive_session_delete AFTER DELETE ON conversation WHEN ` + archiveSummaryOldMessage + ` AND ` + archiveSummaryOldExists + ` BEGIN ` + restoreOld + ` END;`
}

func installArchiveSessionSummaries(ctx context.Context, tx *sql.Tx) error {
	return execSQL(ctx, tx, archiveSummaryProjection("")+"\n"+archiveSummaryTriggers())
}
