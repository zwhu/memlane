"""Run the pinned trace graph pipeline through its public session interfaces."""
from hashlib import sha256
import json

from . import PolicyError


async def session_in_dataset(user, dataset_id, session_id, *, allow_absent=False):
    from cognee.modules.session_lifecycle.metrics import get_session_row
    row = await get_session_row(session_id=session_id, user_id=user.id)
    return allow_absent if row is None else row.dataset_id == dataset_id


async def session_trace_state(user, session_id, *, extraction=False):
    from cognee.infrastructure.session.get_session_manager import get_session_manager
    from cognee.infrastructure.session.agent_context_extraction import TRACE_EXTRACTION_WATERMARK
    from cognee.infrastructure.session.session_persist_watermark import TRACE_PERSIST_WATERMARK
    manager, uid = get_session_manager(), str(user.id)
    watermark = TRACE_EXTRACTION_WATERMARK if extraction else TRACE_PERSIST_WATERMARK
    _, ids, stored, _ = await _trace_snapshot(manager, uid, session_id, watermark)
    return ids, stored


async def _trace_snapshot(manager, uid, sid, watermark):
    from cognee.infrastructure.session.session_node_set import read_session_context_strict
    if not manager.is_available:
        raise PolicyError('tool_graph_source_unavailable', 503)
    rows = await manager.get_agent_trace_session(user_id=uid, session_id=sid)
    ids = [str(row.trace_id) for row in rows]
    context = await read_session_context_strict(manager, uid, sid)
    stored = watermark.count_from_rows(context)
    return rows, ids, stored if stored <= len(ids) else 0, context


def trace_prefix(ids):
    return sha256(json.dumps(ids, separators=(',', ':')).encode()).hexdigest()


def trace_prefix_matches(ids, limit, prefix):
    return limit <= len(ids) and trace_prefix(ids[:limit]) == prefix


async def run_tool_graph_pipeline(user, dataset, session_ids, scope, session_lock):
    from cognee import add, cognify
    from cognee.infrastructure.llm.exceptions import raise_if_budget_exhausted
    from cognee.infrastructure.session.get_session_manager import get_session_manager
    from cognee.infrastructure.session.session_node_set import bridge_node_set, node_set_from_rows
    from cognee.infrastructure.session.session_persist_watermark import TRACE_PERSIST_WATERMARK
    from cognee.modules.improve.constants import AGENT_TRACE_FEEDBACKS_NODE_SET
    from cognee.modules.pipelines.exceptions import AfterRunHookError
    from cognee.modules.pipelines.models import PipelineRunCompleted, PipelineRunErrored
    from cognee.tasks.memify.extract_agent_trace_feedbacks import _effective_feedback, _normalize_trace_content

    manager, uid = get_session_manager(), str(user.id)
    documents, evidence = [], {}
    for sid in session_ids:
        if not await session_in_dataset(user, dataset, sid):
            raise PolicyError('tool_graph_session_scope_unverified', 409)
        rows, ids, stored, context_rows = await _trace_snapshot(manager, uid, sid, TRACE_PERSIST_WATERMARK)
        limit, prefix, reviewed_watermark = scope[sid] if scope is not None else (len(ids), trace_prefix(ids), 0)
        if stored < reviewed_watermark or not trace_prefix_matches(ids, limit, prefix):
            raise PolicyError('tool_graph_source_changed', 409)
        evidence[sid] = (limit, prefix, stored)
        # Use the same cache snapshot for ID validation and content. A second
        # read by count could pull in unreviewed replacements after TTL expiry.
        values = [value for row in rows[stored:limit]
                  if (value := _normalize_trace_content(_effective_feedback(row))) is not None]
        if values:
            documents.append((f'Session ID: {sid}\n\n' + '\n'.join(values),
                              bridge_node_set([AGENT_TRACE_FEEDBACKS_NODE_SET], node_set_from_rows(context_rows))))
    if not any(limit > stored for limit, _, stored in evidence.values()):
        return {'touched_doc_ids': [], 'pipeline_run_id': None}

    async def verify_and_advance():
        unverified = False
        for sid, (limit, prefix, stored_before) in evidence.items():
            async with session_lock(uid, sid):
                ids, stored = await session_trace_state(user, sid)
                if stored < stored_before or not trace_prefix_matches(ids, limit, prefix):
                    unverified = True
                elif stored < limit:
                    await TRACE_PERSIST_WATERMARK.write_count(manager, uid, sid, limit)
                    ids, stored = await session_trace_state(user, sid)
                    unverified |= stored < limit or not trace_prefix_matches(ids, limit, prefix)
        if unverified:
            raise PolicyError('official_tool_graph_unverified', 503)

    run = None
    if documents:
        for text, node_set in documents:
            staged = await add(text, dataset_id=dataset, user=user, node_set=node_set, run_in_background=False)
            if isinstance(staged, PipelineRunErrored) or not getattr(staged, 'data_ids', None):
                raise PolicyError('official_tool_graph_failed', 503)
        try:
            result = await cognify(datasets=[dataset], user=user)
        except AfterRunHookError:
            # Cognee has already committed the graph if its post-run hook fails.
            await verify_and_advance()
            raise
        except Exception as error:
            raise_if_budget_exhausted(error)
            raise
        run = result.get(dataset) if isinstance(result, dict) else result
        if not isinstance(run, PipelineRunCompleted) or run.dataset_id != dataset or not run.pipeline_run_id:
            raise PolicyError('official_tool_graph_failed', 503)
    await verify_and_advance()
    return {'touched_doc_ids': session_ids, 'pipeline_run_id': str(run.pipeline_run_id) if run else None}
