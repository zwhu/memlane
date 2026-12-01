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


async def read_tool_graph_trace(user, dataset, review, start, offset):
    from cognee.infrastructure.session.get_session_manager import get_session_manager
    from cognee.infrastructure.session.session_node_set import bridge_node_set, node_set_from_rows
    from cognee.infrastructure.session.session_persist_watermark import TRACE_PERSIST_WATERMARK
    from cognee.modules.improve.constants import AGENT_TRACE_FEEDBACKS_NODE_SET
    from cognee.tasks.memify.extract_agent_trace_feedbacks import _effective_feedback, _normalize_trace_content
    sid = review.session_id
    if not await session_in_dataset(user, dataset, sid):
        raise PolicyError('tool_graph_session_scope_unverified', 409)
    rows, ids, stored, context = await _trace_snapshot(get_session_manager(), str(user.id), sid, TRACE_PERSIST_WATERMARK)
    if stored < review.persisted or not trace_prefix_matches(ids, review.total, review.prefix):
        raise PolicyError('tool_graph_source_changed', 409)
    index = max(start, stored)
    tags = bridge_node_set([AGENT_TRACE_FEEDBACKS_NODE_SET], node_set_from_rows(context))
    budget, page = 32768, []
    for i in range(index, min(index + 100, review.total)):
        text = (_normalize_trace_content(_effective_feedback(rows[i])) or '')[offset if i == index else 0:]
        page.append({'prefix': trace_prefix(ids[:i + 1]), 'text': text[:budget], 'more': len(text) > budget})
        budget -= len(text)
        if budget <= 0:
            break
    return {'index': index, 'traces': page, 'node_set': tags}


async def advance_trace_watermark(user, review, session_lock):
    from cognee.infrastructure.session.get_session_manager import get_session_manager
    from cognee.infrastructure.session.session_persist_watermark import TRACE_PERSIST_WATERMARK
    uid, sid = str(user.id), review.session_id
    async with session_lock(uid, sid):
        ids, stored = await session_trace_state(user, sid)
        if stored < review.persisted or not trace_prefix_matches(ids, review.total, review.prefix):
            return False
        if stored < review.total:
            await TRACE_PERSIST_WATERMARK.write_count(get_session_manager(), uid, sid, review.total)
            ids, stored = await session_trace_state(user, sid)
        return stored >= review.total and trace_prefix_matches(ids, review.total, review.prefix)
