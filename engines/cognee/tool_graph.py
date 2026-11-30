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
    if not manager.is_available:
        raise PolicyError('tool_graph_source_unavailable', 503)
    rows = await manager.get_agent_trace_session(user_id=uid, session_id=session_id)
    watermark = TRACE_EXTRACTION_WATERMARK if extraction else TRACE_PERSIST_WATERMARK
    stored = await watermark.read_count(manager, uid, session_id)
    return [str(row.trace_id) for row in rows], (stored if stored <= len(rows) else 0)


def trace_prefix(ids):
    return sha256(json.dumps(ids, separators=(',', ':')).encode()).hexdigest()


async def run_tool_graph_pipeline(user, dataset, session_ids, scope):
    from cognee.memify_pipelines.persist_agent_trace_feedbacks_in_knowledge_graph import (
        persist_agent_trace_feedbacks_in_knowledge_graph_pipeline,
    )
    from cognee.modules.pipelines.models import PipelineRunErrored

    upper, prefixes = {}, {}
    for sid in session_ids:
        if not await session_in_dataset(user, dataset, sid):
            raise PolicyError('tool_graph_session_scope_unverified', 409)
        ids, stored = await session_trace_state(user, sid)
        limit, prefix, reviewed_watermark = scope[sid] if scope is not None else (len(ids), trace_prefix(ids), 0)
        if stored < reviewed_watermark or limit > len(ids) or trace_prefix(ids[:limit]) != prefix:
            raise PolicyError('tool_graph_source_changed', 409)
        prefixes[sid] = (limit, prefix)
        if limit > stored:
            upper[sid] = limit
    if not upper:
        return {'touched_doc_ids': [], 'pipeline_run_id': None}
    result = await persist_agent_trace_feedbacks_in_knowledge_graph_pipeline(
        user=user, dataset=dataset, session_ids=list(upper), persist_up_to=upper, run_in_background=False)
    runs = list(result.values()) if isinstance(result, dict) else [result]
    if any(isinstance(run, PipelineRunErrored) for run in runs):
        raise PolicyError('official_tool_graph_failed', 503)
    for sid, (limit, prefix) in prefixes.items():
        ids, stored = await session_trace_state(user, sid)
        if stored < limit or trace_prefix(ids[:limit]) != prefix:
            raise PolicyError('official_tool_graph_unverified', 503)
    run_id = next((str(run.pipeline_run_id) for run in runs if getattr(run, 'pipeline_run_id', None)), None)
    return {'touched_doc_ids': session_ids, 'pipeline_run_id': run_id}
