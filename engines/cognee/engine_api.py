"""Loopback-only internal v1 transport and pinned Cognee SDK adapter."""
import asyncio
from bisect import bisect_right
from collections import OrderedDict
from contextlib import asynccontextmanager, contextmanager
from contextvars import ContextVar
from datetime import date
import hashlib, hmac, json, logging, os, re
from pathlib import Path
from typing import Any, Literal
from uuid import UUID

from fastapi import APIRouter, Depends, Header, HTTPException, Query, Request
from fastapi.exceptions import RequestValidationError
from fastapi.responses import JSONResponse
from fastapi.routing import APIRoute
from pydantic import BaseModel, Field, ValidationError, model_validator
from starlette.exceptions import HTTPException as StarletteHTTPException

from . import ENGINE_NAME, ENGINE_VERSION, PolicyError, cognee_adapter_rules, read_secret
from .language_egress import scoped_output_language
from .tool_graph import read_tool_graph_trace, advance_trace_watermark, session_in_dataset, session_trace_state, trace_prefix, trace_prefix_matches
logger = logging.getLogger(__name__)
_EXTRACT_PROGRESS = {}
_SUPERSEDED_TAG_RE = re.compile(r'\[superseded(?:;|\])', re.IGNORECASE)
_HYBRID_EXTERNAL_METADATA_KEYS = ('kind', 'memlane_kind', 'lesson_type', 'state_key', 'category', 'common_category', 'session_id', 'session_date', 'node_set')
_BRIDGE_REPLY = re.compile(r'\bmemlane-bridge ([a-z0-9_]+) ref:((?:[a-f0-9]{4}\.){7}[a-f0-9]{4})\b')
_EXTRACT_BRIDGE_REPLIES = ContextVar('extract_bridge_replies', default=None)


async def observe_extraction_bridge_reply(response):
    observation = _EXTRACT_BRIDGE_REPLIES.get()
    if (observation and response.is_error and str(response.request.url) == observation[0]
            and len(observation[1]) < 1024):
        if receipt := _BRIDGE_REPLY.fullmatch(response.headers.get('X-Memlane-Bridge-Receipt', '')):
            observation[1].add(receipt.groups())


def _extract_failure(stages=(), error=None, run=None):
    from .probe import failure
    failed = [stage for stage in stages if getattr(stage, 'status', None) == 'errored']
    unknown = PolicyError('official_extract_failed', 503)
    stage = next(iter(failed), None)
    ambiguous = len(failed) > 1 or (getattr(stage, 'counts', None) or {}).get('sessions_failed', 0) > 1
    if stage is not None and not ambiguous:
        error, run = error or getattr(stage, 'exception', None), getattr(stage, 'run', None)
    observation = _EXTRACT_BRIDGE_REPLIES.get()
    if observation and not ambiguous:
        evidence = ' '.join(str(item)[:4096] for item in (error, getattr(stage, 'error', None), getattr(run, 'error_message', None)))
        confirmed = observation[1].intersection(_BRIDGE_REPLY.findall(evidence))
        if len(confirmed) == 1:
            code, reference = confirmed.pop()
            return PolicyError(code, 502, bridge_request_id=reference.replace('.', ''))
    rules = cognee_adapter_rules()
    if error is not None:
        _, code = failure(error, structured=True)
        if status := rules['improve_provider_error_statuses'].get(code):
            return PolicyError(code, status)
    classified = rules['improve_stage_errors'].get(getattr(run, 'error_class', None))
    return PolicyError(*classified) if classified else unknown


class Scope(BaseModel):
    dataset_id: str; user_id: str | None = None
class SourceMeta(BaseModel):
    session_id: str | None = None; context_date: date | None = None; external_metadata: dict | None = None; node_set: list[str] | None = None
    document_id: UUID | None = None; tool_graph_token: str = ''
class Ingest(BaseModel):
    scope: Scope; kind: Literal['capture_qa', 'capture_trace', 'document']; idempotency_key: str | None = Field(default=None, max_length=256); content: str | dict; source_meta: SourceMeta = Field(default_factory=SourceMeta)
class ToolGraphTraceScope(BaseModel):
    session_id: str; total: int = Field(ge=1); prefix: str; persisted: int = Field(default=0, ge=0)

class ToolGraphBatch(BaseModel):
    scope: Scope; action: Literal['prepare', 'check', 'observe', 'finish']; token: str
    review: ToolGraphTraceScope; start: int = Field(default=0, ge=0); offset: int = Field(default=0, ge=0); document_id: UUID | None = None
    cleanup: bool = False; content_md5: str = ''; content_sha256: str = ''

class Extract(BaseModel):
    scope: Scope; mode: Literal['documents', 'sessions', 'tool_graph', 'conflict_review']; doc_ids: list[str] | None = None; session_ids: list[str] | None = None; expected_model_digest: str | None = None; output_language: str | None = None; expected_entry_ids: list[str] | None = None; attempt_id: str | None = None; tool_graph_scope: list[ToolGraphTraceScope] | None = None
    tool_graph_token: str = ''
    @model_validator(mode='after')
    def _validate_targets(self):
        if self.mode == 'documents' and (self.doc_ids is None or self.session_ids is not None):
            raise ValueError('documents requires doc_ids only')
        if self.mode in ('sessions', 'tool_graph') and (self.session_ids is None or self.doc_ids is not None):
            raise ValueError('sessions and tool_graph require session_ids only')
        if self.mode == 'conflict_review' and (self.doc_ids or self.session_ids):
            raise ValueError('conflict_review does not accept target IDs')
        return self
class SearchFilters(BaseModel):
    kind: str | None = None; limit: int | None = Field(default=None, ge=1, le=100); node_sets: list[str] | None = None; session_id: str | None = None; include_session_context: bool = False
class Search(BaseModel):
    scopes: list[Scope]; query: str; mode: Literal['chunks', 'hybrid', 'graph', 'code'] = 'chunks'; filters: SearchFilters = Field(default_factory=SearchFilters); limit: int | None = Field(default=None, ge=1, le=100)
class ModelApply(BaseModel):
    generation_config: dict; output_language: str | None = None; operation_id: str
class DatasetEnsure(BaseModel):
    name: str = Field(min_length=1)
class CodeIndex(BaseModel):
    dataset_id: str; repo_path: str = Field(min_length=1)
class SessionCacheDelete(BaseModel):
    scope: Scope; session_id: str = Field(min_length=1)

class ToolGraphPreview(BaseModel):
    scope: Scope; session_ids: list[str] = Field(default_factory=list); reviewed_scope: list[ToolGraphTraceScope] = Field(default_factory=list); require_sources: bool = False; expected_entry_ids: list[str] = Field(default_factory=list)
def _uuid(value):
    try:
        return UUID(value)
    except ValueError:
        raise PolicyError('invalid_identifier', 422) from None

class CogneeBackend:
    def __init__(self):
        self._provision_lock, self._dataset_locks, self._session_locks = asyncio.Lock(), {}, {}
        self._tool_graph_dirty, self._tool_graph_finished = {}, {}

    def _dataset_lock(self, dataset) -> asyncio.Lock:
        return self._dataset_locks.setdefault(str(dataset), asyncio.Lock())

    def _session_lock(self, user_id: str, session_id: str) -> asyncio.Lock:
        return self._session_locks.setdefault((user_id, session_id), asyncio.Lock())

    async def _dataset(self, scope, permission='read', *, allow_provision=False):
        from cognee.infrastructure.databases.exceptions import DatabaseNotCreatedError, EntityNotFoundError
        from cognee.modules.data.methods import get_authorized_existing_datasets
        from cognee.modules.users.exceptions import PermissionDeniedError
        from cognee.modules.users.methods.get_user import get_user
        from cognee.modules.users.methods.get_default_user import get_default_user
        dataset = _uuid(scope.dataset_id)
        user_id = (scope.user_id or '').strip()
        try:
            user = await get_user(_uuid(user_id)) if user_id else await get_default_user()
        except DatabaseNotCreatedError:
            if not allow_provision:
                raise PolicyError('dataset_not_provisioned', 404) from None
            if user_id:
                raise PolicyError('dataset_access_required', 403) from None
            from cognee.modules.engine.operations.setup import setup
            async with self._provision_lock:
                await setup()
                user = await get_default_user()
        except EntityNotFoundError:
            raise PolicyError('user_not_found', 404) from None
        async def authorized():
            try:
                return await get_authorized_existing_datasets(
                    user=user, datasets=[dataset], permission_type=permission)
            except (PermissionDeniedError, DatabaseNotCreatedError):
                return []
        if await authorized():
            return user, dataset
        if not allow_provision:
            if not await self._dataset_exists(dataset):
                raise PolicyError('dataset_not_provisioned', 404)
            raise PolicyError('dataset_access_required', 403)
        if not user_id or user.id == (await get_default_user()).id:
            # Serialize new owner writes until the dataset and its ACLs are visible.
            async with self._provision_lock:
                await self._provision_owner_dataset(user, dataset)
                if await authorized():
                    return user, dataset
        raise PolicyError('dataset_access_required', 403)

    @staticmethod
    async def _dataset_exists(dataset) -> bool:
        from cognee.infrastructure.databases.exceptions import DatabaseNotCreatedError
        from cognee.infrastructure.databases.relational import get_relational_engine
        from cognee.modules.data.models import Dataset
        try:
            async with get_relational_engine().get_async_session() as session:
                return await session.get(Dataset, dataset) is not None
        except DatabaseNotCreatedError:
            return False

    @staticmethod
    async def _provision_owner_dataset(user, dataset):
        from cognee.infrastructure.databases.relational import get_relational_engine
        from cognee.modules.data.models import Dataset
        from cognee.modules.users.permissions.methods import give_permission_on_dataset
        from sqlalchemy.exc import IntegrityError
        async with get_relational_engine().get_async_session() as session:
            if await session.get(Dataset, dataset) is not None:
                return False
            session.add(Dataset(id=dataset, name=str(dataset), data=[], owner_id=user.id,
                                tenant_id=getattr(user, 'tenant_id', None)))
            try:
                await session.commit()
            except IntegrityError:
                await session.rollback()
                return False  # Another writer may have created the dataset. Recheck its ACL.
        for permission in ('read', 'write', 'delete', 'share'):
            await give_permission_on_dataset(user, dataset, permission)
        return True

    @staticmethod
    def _session_manager_for(user):
        uid = _text(getattr(user, 'id', None))
        if not uid:
            return '', None
        from cognee.infrastructure.session.get_session_manager import get_session_manager
        sm = get_session_manager()
        return uid, (sm if getattr(sm, 'is_available', False) else None)

    @classmethod
    async def _find_existing_capture(cls, user, session: str, kind: str, marker: dict) -> str | None:
        uid, sm = cls._session_manager_for(user)
        if sm is None:
            return None
        rows = (await sm.get_session(user_id=uid, session_id=session, formatted=False)
                if kind == 'capture_qa' else await sm.get_agent_trace_session(user_id=uid, session_id=session)) or []
        for row in reversed(rows):
            if kind == 'capture_qa':
                stored, eid = _extract_capture_marker(getattr(row, 'context', None)), _text(getattr(row, 'qa_id', None))
            else:
                stored = _extract_capture_marker(getattr(row, 'memory_context', None))
                if stored is None:
                    params = getattr(row, 'method_params', None)
                    stored = params.get('_memlane_capture') if isinstance(params, dict) and isinstance(params.get('_memlane_capture'), dict) else None
                eid = _text(getattr(row, 'trace_id', None))
            if isinstance(stored, dict):
                if stored.get('key') == marker['key'] and eid:
                    return eid
                if stored.get('id') == marker['id']:
                    raise PolicyError('idempotency_key_conflict', 409)
        return None

    async def ingest(self, payload, content):
        from cognee import add, remember
        from cognee.memory import QAEntry, TraceEntry
        from cognee.modules.pipelines.models import PipelineRunErrored
        from cognee.tasks.ingestion.data_item import DataItem
        user, dataset = await self._dataset(payload.scope, 'write', allow_provision=True)
        meta = payload.source_meta
        if payload.kind == 'document':
            body = content if isinstance(content, str) else _json(content)
            async with self._dataset_lock(dataset):
                self._tool_graph_slot(dataset, meta.tool_graph_token)
                run = await add(DataItem(body, data_id=meta.document_id, external_metadata=meta.external_metadata, literal_text=True, node_set=meta.node_set),
                                dataset_id=dataset, user=user, run_in_background=False)
            if isinstance(run, PipelineRunErrored) or not getattr(run, 'data_ids', None):
                raise PolicyError('official_document_ingest_unconfirmed', 503)
            return {'entry_id': str(run.data_ids[0]), 'document_id': str(run.data_ids[0])}
        entry_model, session = (QAEntry if payload.kind == 'capture_qa' else TraceEntry), meta.session_id
        if not session:
            raise PolicyError('capture_session_required', 422)
        content = _capture_content(payload, _content_hash(payload.content))
        if payload.kind == 'capture_qa':
            marker = _extract_capture_marker(content['context'])
            content['context'] = _json(content['context'])
        else:
            marker = _extract_capture_marker(content.get('memory_context'))
        try:
            entry = entry_model.model_validate(content)
        except ValidationError:
            raise PolicyError('invalid_capture_entry', 422) from None
        uid = _text(getattr(user, 'id', None))
        async def persist():
            with _no_llm_context():
                return await remember(entry, dataset_id=dataset, user=user, session_id=session, node_set=meta.node_set)
        if uid:
            async with self._session_lock(uid, session):
                if marker and (existing_id := await self._find_existing_capture(user, session, payload.kind, marker)):
                    return {'entry_id': existing_id, 'document_id': None, 'deduplicated': True}
                result = await persist()
        else:
            result = await persist()
        if result.status != 'session_stored' or result.entry_id is None:
            raise PolicyError('official_capture_ingest_unconfirmed', 503)
        return {'entry_id': str(result.entry_id), 'document_id': None}

    @classmethod
    def _watermark_manager(cls, user):
        uid, manager = cls._session_manager_for(user)
        if not callable(getattr(manager, 'get_session_context_entries', None)):
            raise RuntimeError('session context manager unavailable')
        return uid, manager

    @staticmethod
    async def _distillable_entry_ids(manager, uid, session):
        from cognee.infrastructure.session.session_context_builder import coerce_active_context_entries
        from cognee.modules.session_distillation.distill import is_entry_distillable
        rows = await manager.get_session_context_entries(user_id=uid, session_id=session, raise_on_error=True)
        return {entry.id for entry in coerce_active_context_entries(rows) if is_entry_distillable(entry)}

    @classmethod
    async def _snapshot_session_targets(cls, user, sessions: list[str]) -> tuple[dict[str, int], dict[str, set[str]], set[str]]:
        try:
            uid, sm = cls._watermark_manager(user)
        except Exception as err:
            logger.warning('session manager unavailable while snapshotting %s: %s', sessions, err)
            return {}, {}, set(sessions)
        qa_targets, pre_distill_ids, read_errors = {}, {}, set()
        for sid in sessions:
            try:
                qa_targets[sid] = len(await sm.get_session(user_id=uid, session_id=sid, formatted=False) or [])
                pre_distill_ids[sid] = await cls._distillable_entry_ids(sm, uid, sid)
            except Exception as err:
                read_errors.add(sid)
                logger.warning('failed to snapshot session targets for %s: %s', sid, err)
        return qa_targets, pre_distill_ids, read_errors

    @classmethod
    async def _verify_session_watermarks(cls, user, dataset, sessions: list[str], qa_targets: dict[str, int],
                                         pre_distill_ids: dict[str, set[str]], read_errors: set[str], stages) -> None:
        if read_errors:
            logger.warning('session snapshot read failed dataset=%s sessions=%s', dataset, sorted(read_errors))
            raise PolicyError('official_extract_failed', 503)
        try:
            uid, sm = cls._watermark_manager(user)
        except Exception as err:
            logger.warning('session manager unavailable while verifying watermarks for %s: %s', dataset, err)
            raise PolicyError('official_extract_failed', 503) from None
        from cognee.infrastructure.session.session_persist_watermark import SESSION_PERSIST_WATERMARK, get_distilled_entry_ids
        by_name = {getattr(st, 'stage', ''): st for st in (stages or [])}
        qa_skipped = getattr(by_name.get('persist_session_qa'), 'status', None) == 'skipped'
        distill_skipped = getattr(by_name.get('distill_sessions'), 'status', None) == 'skipped'
        for sid in sessions:
            try:
                if (expected := qa_targets.get(sid, 0)) > 0 and not qa_skipped:
                    if (persisted := await SESSION_PERSIST_WATERMARK.read_count(sm, uid, sid)) < expected:
                        logger.warning('session persist watermark incomplete dataset=%s session=%s persisted=%d expected=%d', dataset, sid, persisted, expected)
                        raise PolicyError('official_extract_failed', 503)
                if not distill_skipped:
                    post_ids = await cls._distillable_entry_ids(sm, uid, sid)
                    if expected_ids := (pre_distill_ids.get(sid, set()) | post_ids):
                        distilled = await get_distilled_entry_ids(sm, uid, sid, dataset)
                        if not expected_ids.issubset(distilled):
                            logger.warning('session distill watermark incomplete dataset=%s session=%s expected=%d distilled=%d', dataset, sid, len(expected_ids), len(distilled))
                            raise PolicyError('official_extract_failed', 503)
            except PolicyError:
                raise
            except Exception as err:
                logger.warning('session watermark verification failed dataset=%s session=%s: %s', dataset, sid, err)
                raise PolicyError('official_extract_failed', 503) from None

    @staticmethod
    async def _run_official_extraction(improve_fn, **kwargs):
        from cognee.exceptions import CogneeApiError
        try:
            return await improve_fn(**kwargs)
        except PolicyError:
            raise
        except Exception as exc:
            partial = getattr(exc, 'improve_result', None)
            classified = _extract_failure(getattr(partial, 'stages', None) or (), error=exc)
            if classified.code != 'official_extract_failed':
                raise classified from None
            statuses = {401: 'dataset_access_required', 403: 'dataset_access_required',
                        404: 'dataset_not_provisioned', 422: 'invalid_extract_request'}
            if isinstance(exc, CogneeApiError) and (code := statuses.get(exc.status_code)):
                raise PolicyError(code, exc.status_code) from None
            if isinstance(exc, CogneeApiError) or partial is not None:
                raise classified from None
            raise

    @classmethod
    async def _session_qa_ids(cls, user, sessions):
        uid, sm = cls._session_manager_for(user)
        return {sid: [_text(getattr(qa, 'qa_id', None)) for qa in
                      (await sm.get_session(user_id=uid, session_id=sid, formatted=False) or [])]
                for sid in sessions}
    @classmethod
    async def _covered_session_entries(cls, user, sessions, before, expected):
        from cognee.infrastructure.session.session_persist_watermark import SESSION_PERSIST_WATERMARK
        uid, sm = cls._session_manager_for(user)
        old_qa, old_traces = before
        after = await cls._session_qa_ids(user, sessions)
        covered = set()
        for sid in sessions:
            count = await SESSION_PERSIST_WATERMARK.read_count(sm, uid, sid)
            if after[sid][:len(old_qa[sid])] == old_qa[sid] and 0 <= count <= len(after[sid]):
                covered.update(old_qa[sid][:count])
            if sid in old_traces:
                ids, sealed = await session_trace_state(user, sid, extraction=True)
                if ids[:len(old_traces[sid])] == old_traces[sid]:
                    covered.update(old_traces[sid][:sealed])
        return sorted(covered.intersection(expected))
    async def confirm_session_entry_coverage(self, payload):
        # Compatibility for older clients. Cache and distill state do not prove
        # that the original attempt published an exact entry successfully.
        await self._dataset(payload.scope, 'write', allow_provision=False)
        return []
    @asynccontextmanager
    async def _extract_slot(self, dataset, payload):
        if attempt := payload.attempt_id:
            _EXTRACT_PROGRESS[attempt] = 'engine_waiting'
        async with self._dataset_lock(dataset):
            self._tool_graph_slot(dataset, payload.tool_graph_token)
            if attempt:
                _EXTRACT_PROGRESS[attempt] = 'engine_started'
            yield
    @classmethod
    async def _session_evidence_ids(cls, user, targets, expected):
        qa = await cls._session_qa_ids(user, targets)
        missing = set(expected).difference(entry for ids in qa.values() for entry in ids)
        traces = {sid: (await session_trace_state(user, sid, extraction=True))[0]
                  for sid in targets} if missing else {}
        missing.difference_update(entry for ids in traces.values() for entry in ids)
        return (qa, traces), missing

    def _tool_graph_slot(self, dataset, token):
        if (dataset, token) in self._tool_graph_finished:
            raise PolicyError('tool_graph_batch_stopped', 409)
        if (dirty := self._tool_graph_dirty.get(dataset)) and dirty != token:
            raise PolicyError('tool_graph_cleanup_pending', 503)
        if token:
            self._tool_graph_dirty[dataset] = token

    async def tool_graph_batch(self, payload):
        from cognee.modules.data.methods.publish_updated_data import COGNIFY_PIPELINE_NAME
        from cognee.modules.pipelines.models.DataItemStatus import is_data_item_completed
        user, dataset = await self._dataset(payload.scope, 'write', allow_provision=False)
        async with self._dataset_lock(dataset):
            reply = {'token': payload.token, 'dataset_id': str(dataset)}
            if payload.action == 'prepare':
                self._tool_graph_slot(dataset, '')
                return {**reply, **await read_tool_graph_trace(user, dataset, payload.review, payload.start, payload.offset)}
            key = dataset, payload.token
            if payload.action == 'observe' or (payload.action == 'finish' and key in self._tool_graph_finished):
                return self._tool_graph_finished.get(key, reply)
            self._tool_graph_slot(dataset, payload.token)
            row = await self._find_data(user, dataset, str(payload.document_id)) if payload.document_id else None
            completed = not payload.cleanup and payload.document_id is None
            if row is not None:
                metadata = row.external_metadata or {}
                owns = metadata.get('memlane_tool_graph_owner') == payload.token
                matches = (row.id, row.content_hash, metadata.get('memlane_tool_graph_sha256')) == (
                    payload.document_id, payload.content_md5, payload.content_sha256)
                if (owns or not payload.cleanup) and not matches:
                    raise PolicyError('tool_graph_batch_identity_unverified', 409)
                pipeline = (row.pipeline_status or {}).get(COGNIFY_PIPELINE_NAME) or {}
                completed = matches and is_data_item_completed(pipeline.get(str(dataset)))
                reply.update(document_id=str(row.id), completed=completed, owned=owns)
                if payload.action == 'finish' and payload.cleanup and matches and owns and not completed:
                    reply.update(await self.delete_item(payload.scope, str(payload.document_id)))
            if payload.action != 'finish':
                return reply
            if not payload.cleanup and not completed:
                raise PolicyError('tool_graph_extract_unconfirmed', 503)
            reply['watermark_confirmed'] = bool(completed and payload.start and
                                                await advance_trace_watermark(user, payload.review, self._session_lock))
            self._tool_graph_finished[key] = reply
            self._tool_graph_dirty.pop(dataset, None)
            return reply

    async def extract(self, payload):
        from cognee import cognify, improve
        from cognee.modules.pipelines.models.PipelineRunInfo import get_errored_run_info
        if payload.mode == 'tool_graph':
            raise PolicyError('tool_graph_journal_required', 409)
        review = payload.mode == 'conflict_review'
        targets = list(dict.fromkeys((payload.doc_ids if payload.mode == 'documents' else payload.session_ids) or ()))
        user, dataset = await self._dataset(payload.scope, 'write', allow_provision=bool(targets and payload.mode == 'sessions'))
        if not targets and not review:
            return {'touched_doc_ids': [], 'pipeline_run_id': None}
        async with self._extract_slot(dataset, payload):
            if payload.mode == 'documents':
                for document_id in targets:
                    if await self._find_data(user, dataset, document_id) is None:
                        raise PolicyError('item_not_found', 404)
                result = await self._run_official_extraction(cognify, datasets=[dataset], user=user, data_per_batch=1, run_in_background=False)
                completed = list(result.values()) if isinstance(result, dict) else [result]
                if failed := get_errored_run_info(result):
                    raise _extract_failure(run=failed)
                return {'touched_doc_ids': list(dict.fromkeys(str(doc) for run in completed for doc in (run.data_ids or []))),
                        'pipeline_run_id': str(completed[0].pipeline_run_id) if completed else None}
            expected_entries = None if review else getattr(payload, 'expected_entry_ids', None)
            before, missing = await self._session_evidence_ids(user, targets, expected_entries) if expected_entries else (None, ())
            if missing:
                raise PolicyError('session_materials_expired', 409)
            snapshot = await self._snapshot_session_targets(user, targets) if not review else None
            options = {'build_global_context_index': False} if review else {}
            result = await self._run_official_extraction(
                improve, dataset=dataset, user=user, session_ids=None if review else targets,
                run_in_background=False, review_conflicts=review, **options,
            )
            stages = result.stages or []
            if result.status == 'errored' or any(getattr(st, 'status', None) == 'errored' for st in stages):
                raise _extract_failure(stages)
            if review:
                stage = next((stage for stage in stages if getattr(stage, 'stage', None) == 'review_conflicts'), None)
                counts = getattr(stage, 'counts', None) or {}
                if (result.status == 'skipped' or getattr(stage, 'status', None) not in ('completed', 'already_completed')
                        or int(counts.get('entities_failed') or 0) > 0):
                    raise PolicyError('official_extract_failed', 503)
                run_id = next((str(stage.run.pipeline_run_id) for stage in stages
                               if getattr(getattr(stage, 'run', None), 'pipeline_run_id', None)), None)
                return {'touched_doc_ids': [], 'pipeline_run_id': run_id}
            await self._verify_session_watermarks(user, dataset, targets, *snapshot, stages)
            runs = [stage.run for stage in stages if stage.run is not None]
            touched = list(targets) if result.status == 'completed' else []
            touched.extend(str(doc) for run in runs for doc in (getattr(run, 'data_ids', None) or []))
            covered = await self._covered_session_entries(user, targets, before, expected_entries) if expected_entries else []
            return {'touched_doc_ids': list(dict.fromkeys(touched)), 'pipeline_run_id': str(runs[0].pipeline_run_id) if runs else None,
                    **({'covered_entry_ids': covered} if expected_entries else {})}

    async def search(self, payload, limit):
        from cognee import SearchType, search
        from cognee.modules.retrieval.exceptions.exceptions import NoDataError
        node_sets = _clean_strings(payload.filters.node_sets) or None
        authorized = await asyncio.gather(*(self._dataset(scope) for scope in payload.scopes))
        async def search_chunks(user, dataset, *, degraded=False):
            kwargs = {'query_text': payload.query, 'query_type': SearchType.CHUNKS, 'user': user, 'dataset_ids': [dataset], 'top_k': limit}
            if node_sets:
                kwargs['node_name'] = node_sets
            try:
                hits, conflicts = _parse_chunk_results(await search(**kwargs), dataset, payload.filters.kind)
                return _scope_result(hits=hits, conflicts=conflicts, degraded_to_chunks=degraded)
            except NoDataError:
                return _scope_result()
        async def search_scope(user, dataset):
            if payload.mode == 'chunks':
                return await search_chunks(user, dataset)
            if payload.mode in ('hybrid', 'graph'):
                query_type = SearchType.HYBRID_COMPLETION if payload.mode == 'hybrid' else SearchType.GRAPH_COMPLETION
                search_kwargs = {'query_text': payload.query, 'query_type': query_type, 'user': user, 'dataset_ids': [dataset],
                                 'top_k': limit, 'node_name': node_sets, 'only_context': True, 'verbose': True, 'include_references': True}
                if payload.mode == 'hybrid':
                    search_kwargs['retriever_specific_config'] = {'include_external_metadata': True, 'external_metadata_keys': list(_HYBRID_EXTERNAL_METADATA_KEYS)}
                try:
                    result = await search(**search_kwargs)
                except NoDataError:
                    return await search_chunks(user, dataset, degraded=True)
                hits, entities, facts, conflicts = _parse_verbose_results(result, dataset, payload.filters.kind, graph_only=payload.mode == 'graph')
                return _scope_result(hits=hits, entities=entities, facts=facts, conflicts=conflicts)
            if not payload.query.strip():
                return _scope_result()
            from cognee.modules.retrieval.code_retriever import CodeSeedNotFoundError
            try:
                result = await search(query_text=payload.query, query_type=SearchType.CODE, user=user, dataset_ids=[dataset], top_k=limit,
                                      retriever_specific_config={'operation': 'ask', 'question': payload.query, 'max_seeds': min(limit, 10), 'max_nodes': min(max(limit * 4, limit), 200)})
            except (NoDataError, CodeSeedNotFoundError):
                return _scope_result()
            return _scope_result(code_facts=_parse_code_results(result, dataset, limit))
        scope_results = await asyncio.gather(*(search_scope(user, dataset) for user, dataset in authorized))
        hits, entities, facts, conflicts, code_facts = [], [], [], [], []
        seen_facts, seen_conflicts, seen_code_facts, degraded_to_chunks = set(), set(), set(), False
        for part in scope_results:
            hits.extend(part['hits']); entities.extend(part['entities'])
            for fact in part['facts']:
                if (key := (fact['dataset_id'], fact['text'])) not in seen_facts:
                    seen_facts.add(key); facts.append(fact)
            for conflict in part['conflicts']:
                if (key := (conflict['dataset_id'], conflict['text'])) not in seen_conflicts:
                    seen_conflicts.add(key); conflicts.append(conflict)
            for cf in part['code_facts']:
                if (key := (cf['dataset_id'], cf['name'], cf.get('file', ''), cf.get('line', 0))) not in seen_code_facts:
                    seen_code_facts.add(key); code_facts.append(cf)
            degraded_to_chunks = degraded_to_chunks or part['degraded_to_chunks']
        hits.sort(key=lambda hit: hit['score'] if hit['score'] is not None else float('inf'))
        graph_context = {k: v for k, v in (('entities', entities), ('facts', facts), ('conflicts', conflicts),
                                           ('code_facts', code_facts[:limit]), ('degraded_to_chunks', degraded_to_chunks)) if v}
        return {'hits': hits[:limit], 'graph_context': graph_context or None}

    async def list_items(self, scope, limit, offset):
        from cognee.modules.data.methods import get_dataset_data
        _, dataset = await self._dataset(scope)
        return [row.to_json() for row in await get_dataset_data(
            dataset, limit=limit, offset=offset, order_by='created_at')]

    @staticmethod
    async def _find_data(user, dataset, item_id):
        from cognee.modules.data.methods import get_data
        try:
            identifier = UUID(item_id)
        except ValueError:
            return None
        return await get_data(user.id, identifier, dataset_id=dataset, verify_owner=False)

    async def get_item(self, scope, item_id):
        user, dataset = await self._dataset(scope)
        row = await self._find_data(user, dataset, item_id)
        if row is None:
            raise PolicyError('item_not_found', 404)
        return row.to_json()

    async def delete_item(self, scope, item_id):
        from cognee import datasets
        user, dataset = await self._dataset(scope, 'delete')
        receipt = await datasets.delete_data(dataset, _uuid(item_id), user=user)
        if receipt['status'] == 'not_found':
            raise PolicyError('item_not_found', 404)
        if receipt['status'] != 'success':
            raise PolicyError('official_delete_unconfirmed', 503)
        return {'deleted': True, 'receipt': receipt}

    async def graph(self, dataset_id, filter_text):
        from cognee.api.v1.visualize.visualize import fetch_visualization_data
        from cognee.modules.visualization.preprocessor import CompactGraphAccumulator, compact_chunk
        user, dataset = await self._dataset(Scope(dataset_id=dataset_id))
        (nodes_data, edges_data), _ = await fetch_visualization_data(
            user=user, dataset=dataset, query=(filter_text or '').strip() or None,
            max_nodes=500, include_session_events=False)
        raw_by_id, nodes_by_id = {}, {}
        for nid, props in nodes_data:
            if isinstance(props, dict):
                raw_by_id.setdefault(str(nid), props)
        nodes, links = compact_chunk(nodes_data, edges_data)
        for node in nodes:
            nodes_by_id.setdefault(node['id'], node)
        deduped = list(nodes_by_id.values())
        links = [link for link in links if link['source'] in nodes_by_id and link['target'] in nodes_by_id]
        acc = CompactGraphAccumulator()
        acc.add(deduped, links)
        summary = acc.summary()
        node_meta, out_nodes = summary['nodes'], []
        for n in deduped:
            props = {k: v for k, v in n.items() if k not in {'id', 'name', 'type'}}
            props.update(node_meta.get(n['id'], {}))
            raw = raw_by_id.get(n['id'], {})
            for key in ('description', 'document_id', 'data_id'):
                if isinstance(val := raw.get(key), str) and val.strip():
                    props[key] = val.strip()[:400]
            out_nodes.append({'id': n['id'], 'label': n.get('name') or n['id'], 'type': n.get('type') or '', 'properties': props})
        out_edges = [{'source': l['source'], 'target': l['target'], 'label': l.get('relation') or '',
                      'relationship': l.get('relation') or '', 'properties': {'edge_class': l.get('edge_class', '')}}
                     for l in links]
        return {'nodes': out_nodes, 'edges': out_edges, 'color_maps': summary['color_maps']}

    async def delete_session_cache(self, payload: SessionCacheDelete):
        from cognee.api.v1.session.session import delete_session
        user, dataset = await self._dataset(payload.scope, 'write', allow_provision=False)
        async with self._dataset_lock(dataset), self._session_lock(str(user.id), payload.session_id):
            if not await session_in_dataset(user, dataset, payload.session_id, allow_absent=True):
                raise PolicyError('session_cache_scope_unverified', 409)
            await delete_session(payload.session_id, user=user)

    async def preview_tool_graph(self, payload: ToolGraphPreview) -> dict:
        user, dataset = await self._dataset(payload.scope)
        sids = dict.fromkeys(s.strip() for s in payload.session_ids if s.strip())
        sessions, covered, entry_coverage = [], [], {}
        for sid in [sid for sid in sids if await session_in_dataset(user, dataset, sid)]:
            ids, stored = await session_trace_state(user, sid)
            entry_coverage.update({entry: i < stored for i, entry in enumerate(ids) if entry in payload.expected_entry_ids})
            covered.extend(scope.model_dump() for scope in payload.reviewed_scope
                           if scope.session_id == sid and scope.total <= stored and trace_prefix_matches(ids, scope.total, scope.prefix))
            if (pending := len(ids) - stored) > 0 or (payload.require_sources and ids):
                sessions.append({'session_id': sid, 'total': len(ids), 'persisted': stored,
                                 'pending': pending, 'prefix': trace_prefix(ids)})
        return {'session_count': len(sessions), 'tool_steps': sum(row['pending'] for row in sessions),
                'sessions': sessions, **({'entry_coverage': entry_coverage} if payload.expected_entry_ids else {}), **({'covered_reviewed': covered} if covered else {})}

    async def ensure_dataset(self, name: str) -> dict:
        from cognee.infrastructure.databases.exceptions import DatabaseNotCreatedError
        from cognee.modules.data.methods.create_authorized_dataset import create_authorized_dataset
        from cognee.modules.users.methods.get_default_user import get_default_user
        clean = name.strip()
        if not clean:
            raise PolicyError('invalid_dataset_name', 422)
        async with self._provision_lock:
            try:
                user = await get_default_user()
            except DatabaseNotCreatedError:
                from cognee.modules.engine.operations.setup import setup
                await setup()
                user = await get_default_user()
            ds = await create_authorized_dataset(clean, user)
        created = getattr(ds, 'created_at', None)
        return {'id': str(ds.id), 'name': ds.name, 'created_at': created.isoformat() if hasattr(created, 'isoformat') else _text(created)}

    async def index_code(self, payload: CodeIndex) -> dict:
        from cognee.infrastructure.locks.dataset_lock import dataset_lock
        from cognee.modules.data.methods import get_authorized_existing_datasets
        from cognee.tasks.code_graph.cluster import code_repo_path, dataset_code_repo_rows, refresh_dataset_code_graph
        from cognee.tasks.code_graph.resolve_repo import CodeRepositoryError, resolve_repo_source

        repo = payload.repo_path.strip()
        if '://' in repo or not os.path.isabs(repo) or Path(repo).is_symlink() or not os.path.isdir(repo):
            raise PolicyError('invalid_repo_path', 422)
        try:
            repo_path = await resolve_repo_source(repo)
        except CodeRepositoryError:
            raise PolicyError('invalid_repo_path', 422) from None
        user, dataset = await self._dataset(Scope(dataset_id=payload.dataset_id), 'write', allow_provision=True)
        async with dataset_lock(dataset):
            authorized = await get_authorized_existing_datasets(user=user, datasets=[dataset], permission_type='write')
            if not authorized:
                raise PolicyError('dataset_access_required', 403)
            rows = [row for row in await dataset_code_repo_rows(dataset) if code_repo_path(row) == repo_path]
            if len(rows) > 1:
                raise PolicyError('ambiguous_code_repository', 409)
            result = {'status': 'errored', 'dataset_id': str(dataset), 'pipeline_run_id': '', 'items_processed': 0}
            try:
                row = await _store_code_repository(authorized[0], user, repo_path, rows[0].id if rows else None)
                runs = await refresh_dataset_code_graph(authorized[0], user, known_repos=[(row, repo_path)])
            except Exception:
                logger.exception('Code graph indexing failed for dataset %s', dataset)
                return result

        completed = True
        for run in runs:
            pipeline_result = run.pipeline_result
            receipt = pipeline_result.get(dataset) if isinstance(pipeline_result, dict) else None
            run_id = _text(getattr(receipt, 'pipeline_run_id', None))
            ok = (run.error is None and run_id and getattr(receipt, 'status', '') in
                  ('PipelineRunCompleted', 'PipelineRunAlreadyCompleted'))
            completed = completed and bool(ok)
            if run.data.id == row.id and run.repo_path == repo_path:
                result.update(pipeline_run_id=run_id, items_processed=int(bool(ok)))
        if completed and result['items_processed']:
            result['status'] = 'completed'
        return result

def _code_manifest(repo_path, skipped, extensions, manifests, build):
    covered = []
    for root, dirs, files in os.walk(repo_path, followlinks=False):
        directory = Path(root)
        dirs[:] = [name for name in dirs if not skipped((directory / name).relative_to(repo_path))]
        for name in files:
            path = directory / name
            if (not skipped(path.relative_to(repo_path)) and not path.is_symlink() and path.is_file()
                    and (path.suffix.lstrip('.').lower() in extensions or path.name in manifests)):
                covered.append(path)
    return build(repo_path, sorted(covered)), len(covered)

async def _store_code_repository(dataset, user, repo_path, data_id=None):
    from cognee.api.v1.add import add
    from cognee.infrastructure.loaders.core.code_loader import SUPPORTED_CODE_EXTENSIONS
    from cognee.modules.data.methods import get_data, reset_data_pipeline_status
    from cognee.modules.data.methods.get_unique_data_id import get_unique_data_id
    from cognee.modules.pipelines.models.PipelineRunInfo import get_errored_run_info
    from cognee.tasks.code_graph.code_repo import PROJECT_MANIFEST_FILES, _is_skipped_path, build_repo_manifest
    from cognee.tasks.ingestion.data_item import DataItem

    # Match Cognee's local code_repo item identity and manifest. Only the
    # filesystem walk and hashing run off-loop, with ignored subtrees pruned.
    manifest, file_count = await asyncio.to_thread(
        _code_manifest, repo_path, _is_skipped_path, SUPPORTED_CODE_EXTENSIONS, PROJECT_MANIFEST_FILES, build_repo_manifest)
    if data_id is None:
        data_id = await get_unique_data_id(f'code_repo:{repo_path}', user, dataset.id)
    await reset_data_pipeline_status(data_id, dataset.id, pipeline_names=('add_pipeline',))
    item = DataItem(data=manifest, label=f'code_repo:{repo_path.name}', data_id=data_id,
                    system_metadata={'source': 'code_repo', 'repo_path': str(repo_path), 'file_count': file_count})
    added = await add(item, dataset_name=dataset.name, dataset_id=dataset.id, user=user, skip_connection_test=True)
    if error := get_errored_run_info(added):
        raise RuntimeError(error.error_message or error.error_class or 'Code manifest ingestion failed')
    row = await get_data(user.id, data_id, dataset.id)
    if row is None:
        raise RuntimeError('Code manifest registration did not produce a data row')
    return row

def _scope_result(**result) -> dict:
    return {'hits': [], 'entities': [], 'facts': [], 'conflicts': [], 'code_facts': [], 'degraded_to_chunks': False, **result}
def _text(value: Any) -> str:
    if value is None or isinstance(value, bool):
        return ''
    return str(value).strip() if isinstance(value, (str, int, float, UUID)) else ''
def _clean_strings(values: Any) -> list[str]:
    if not isinstance(values, (list, tuple, set)):
        return []
    return list(dict.fromkeys(text for value in values if (text := _text(value))))
def _as_dict(value: Any) -> dict | None:
    if isinstance(value, BaseModel):
        return value.model_dump()
    return value if isinstance(value, dict) else None
def _chunk_dict(chunk: Any) -> dict | None:
    raw = _as_dict(chunk)
    if raw is None:
        nested = getattr(chunk, 'payload', None)
        if isinstance(nested, dict):
            raw = {'id': getattr(chunk, 'id', None), 'score': getattr(chunk, 'score', None), 'payload': nested}
        else:
            return None
    nested = raw.get('payload')
    if isinstance(nested, dict):
        merged = dict(nested)
        if raw.get('score') is not None:
            merged['score'] = raw['score']
        if raw.get('id') is not None and not merged.get('id'):
            merged['id'] = raw['id']
        return merged
    return raw

def _read_json(value, fallback=None):
    try:
        return json.loads(value)
    except ValueError:
        return fallback

def _chunk_to_hit(chunk: Any, dataset_str: str, kind_filter: str | None,
                  evidence_by_chunk: dict[str, dict] | None = None) -> tuple[dict | None, list[dict]]:
    item = _chunk_dict(chunk)
    if item is None:
        return None, []
    metadata = item.get('external_metadata')
    if isinstance(metadata, str):
        metadata = _read_json(metadata)
    metadata = dict(metadata) if isinstance(metadata, dict) else dict(item.get('metadata') or {})
    if not metadata.get('node_set') and (belongs := _clean_strings(item.get('belongs_to_set'))):
        metadata['node_set'] = belongs
    kind = item.get('kind', metadata.get('kind', 'document'))
    if kind_filter is not None and kind != kind_filter:
        return None, []
    parent = item.get('is_part_of')
    if isinstance(parent, dict):
        parent = parent.get('id')
    elif not isinstance(parent, (str, UUID)):
        parent = None
    chunk_id = _text(item.get('id'))
    ev = (evidence_by_chunk or {}).get(chunk_id) if chunk_id else None
    document = (item.get('data_id') or item.get('document_id') or parent
                or (ev.get('data_id') if ev else None) or item.get('id'))
    chunk_conflicts = [{'dataset_id': dataset_str, 'text': text} for text in _clean_strings(item.get('conflicts'))]
    if not document:
        return None, chunk_conflicts
    title = item.get('document_name') or item.get('title') or (ev.get('document_name') if ev else '') or ''
    return ({'dataset_id': dataset_str, 'document_id': str(document), 'title': title,
             'snippet': item.get('text') or '', 'score': item.get('score'), 'metadata': metadata}, chunk_conflicts)

def _append_chunk_hits(hits, conflicts, chunks, dataset, kind_filter, evidence=None):
    for chunk in chunks:
        hit, chunk_conflicts = _chunk_to_hit(chunk, dataset, kind_filter, evidence)
        if hit is not None:
            hits.append(hit)
        conflicts.extend(chunk_conflicts)

def _parse_chunk_results(result: Any, dataset: UUID, kind_filter: str | None) -> tuple[list[dict], list[dict]]:
    hits, conflicts = [], []
    for value in result or []:
        if isinstance(value, dict):
            chunks, result_dataset = value.get('search_result', [value]), value.get('dataset_id')
        else:
            chunks, result_dataset = getattr(value, 'search_result', value), getattr(value, 'dataset_id', None)
        if isinstance(chunks, (dict, BaseModel)) or isinstance(getattr(chunks, 'payload', None), dict):
            chunks = [chunks]
        if not isinstance(chunks, list):
            continue
        dataset_str = str(result_dataset or dataset)
        _append_chunk_hits(hits, conflicts, chunks, dataset_str, kind_filter)
    return hits, conflicts

def _read_conflict_marks(attrs: dict) -> list[dict]:
    marks = attrs.get('conflict_marks')
    if marks is None:
        marks = attrs.get('conflict_marks_json')
    if isinstance(marks, str):
        marks = _read_json(marks)
    return [mark for mark in marks if isinstance(mark, dict)] if isinstance(marks, list) else []

def _edge_is_superseded(attrs: dict, text: str) -> bool:
    if (raw := attrs.get('superseded')) is not None:
        return bool(raw)
    if marks := _read_conflict_marks(attrs):
        if any(mark.get('resolution_source') == 'user' and mark.get('status') == 'current' for mark in marks):
            return False
        if any(mark.get('status') == 'superseded' for mark in marks):
            return True
    return bool(_SUPERSEDED_TAG_RE.search(text))

def _normalize_evidence(raw_evidence: Any) -> tuple[list[dict], dict[str, dict]]:
    items, by_chunk = [], {}
    for entry in raw_evidence or []:
        ev = entry.model_dump(mode='json') if isinstance(entry, BaseModel) else (entry if isinstance(entry, dict) else None)
        if ev is None:
            continue
        items.append(ev)
        if ev.get('kind') == 'segment':
            chunk_id = _text(ev.get('chunk_id') or ev.get('artifact_id'))
            if chunk_id and chunk_id not in by_chunk:
                by_chunk[chunk_id] = ev
    return items, by_chunk

def _evidence_to_hits(evidence_list: list[dict], dataset_str: str, kind_filter: str | None,
                      chunk_text_by_id: dict[str, str] | None = None) -> list[dict]:
    hits, seen = [], set()
    for ev in evidence_list:
        if ev.get('kind') != 'segment' and not (ev.get('data_id') or ev.get('document_id')):
            continue
        metadata = ev.get('metadata') if isinstance(ev.get('metadata'), dict) else {}
        if kind_filter is not None and metadata.get('kind', 'document') != kind_filter:
            continue
        ev_dataset = _text(ev.get('dataset_id')) or dataset_str
        chunk_id = _text(ev.get('chunk_id') or ev.get('artifact_id'))
        doc_id = _text(ev.get('data_id') or ev.get('document_id') or chunk_id)
        if not doc_id or (key := (ev_dataset, doc_id, chunk_id)) in seen:
            continue
        seen.add(key)
        hit_meta = dict(metadata)
        for field in ('chunk_id', 'chunk_index', 'role'):
            if ev.get(field) is not None and field not in hit_meta:
                hit_meta[field] = ev[field]
        score = ev.get('score') if isinstance(ev.get('score'), (int, float)) and not isinstance(ev.get('score'), bool) else None
        hits.append({'dataset_id': ev_dataset, 'document_id': doc_id, 'title': _text(ev.get('document_name') or ev.get('title')),
                     'snippet': _text(ev.get('text')) or (chunk_text_by_id or {}).get(chunk_id, ''), 'score': score, 'metadata': hit_meta})
    return hits

def _parse_context_conflicts(context_result: Any, dataset_str: str) -> list[dict]:
    if not isinstance(context_result, str) or '## Fact conflicts' not in context_result:
        return []
    conflicts = []
    for raw_line in context_result.split('## Fact conflicts', 1)[1].splitlines()[1:]:
        line = raw_line.strip()
        if line.startswith('## '):
            break
        if line.startswith('- ') and (item := line[2:].strip()):
            conflicts.append({'dataset_id': dataset_str, 'text': item})
    return conflicts

def _verbose_entry(value: Any, dataset: UUID) -> tuple[str, Any, list[dict], dict[str, dict], Any]:
    if not isinstance(value, dict):
        return str(dataset), None, [], {}, None
    ev_list, ev_by_chunk = _normalize_evidence(value.get('evidence'))
    return str(value.get('dataset_id') or dataset), value.get('objects_result'), ev_list, ev_by_chunk, value.get('context_result')


def _parse_verbose_results(result: Any, dataset: UUID, kind_filter: str | None, *, graph_only: bool) -> tuple[list[dict], list[dict], list[dict], list[dict]]:
    hits, entities, facts, conflicts = [], [], [], []
    for value in result or []:
        dataset_str, objects_result, evidence_list, evidence_by_chunk, context_result = _verbose_entry(value, dataset)
        if graph_only or not isinstance(objects_result, dict):
            graph = objects_result if graph_only or isinstance(objects_result, list) else None
            g_hits, g_entities, g_facts, g_conflicts = _parse_graph_objects(graph, evidence_list, context_result, dataset_str, kind_filter)
            hits.extend(g_hits); entities.extend(g_entities); facts.extend(g_facts); conflicts.extend(g_conflicts)
            continue
        raw_chunks = objects_result.get('chunks') or []
        _append_chunk_hits(hits, conflicts, raw_chunks, dataset_str, kind_filter, evidence_by_chunk)
        if not raw_chunks and evidence_list:
            hits.extend(_evidence_to_hits(evidence_list, dataset_str, kind_filter))
        for raw_entity in objects_result.get('entities') or []:
            entity = _as_dict(raw_entity)
            if entity is None or not (name := _text(entity.get('name'))):
                continue
            entity_edges = []
            for raw_edge in entity.get('edges') or []:
                if (edge := _as_dict(raw_edge)) is None:
                    continue
                source, target, relationship = _text(edge.get('source')), _text(edge.get('target')), _text(edge.get('relationship'))
                edge_text = _text(edge.get('text')) or (f'{source} -- {relationship} -- {target}' if source and relationship and target else '')
                if edge_text:
                    entity_edges.append({'text': edge_text, 'source': source, 'target': target, 'relationship': relationship,
                                         'superseded': _edge_is_superseded(edge, edge_text), 'authoritative': bool(edge.get('authoritative'))})
            entity_conflicts = _clean_strings(entity.get('conflicts'))
            conflicts.extend({'dataset_id': dataset_str, 'text': text} for text in entity_conflicts)
            entity_item = {'dataset_id': dataset_str, 'name': name, 'type': _text(entity.get('type')), 'edges': entity_edges}
            if entity_conflicts:
                entity_item['conflicts'] = entity_conflicts
            entities.append(entity_item)
        for raw_fact in objects_result.get('facts') or []:
            fact_text = raw_fact.strip() if isinstance(raw_fact, str) else _text(
                fact_dict.get('text') if (fact_dict := _as_dict(raw_fact)) is not None else getattr(raw_fact, 'text', None))
            if fact_text:
                facts.append({'dataset_id': dataset_str, 'text': fact_text})
        conflicts.extend(_parse_context_conflicts(context_result, dataset_str))
    return hits, entities, facts, conflicts

def _parse_graph_objects(objects_result: Any, evidence_list: list[dict], context_result: Any,
                         dataset_str: str, kind_filter: str | None) -> tuple[list[dict], list[dict], list[dict], list[dict]]:
    triplets = objects_result.get('triplets') if isinstance(objects_result, dict) else objects_result
    if not isinstance(triplets, (list, tuple)):
        triplets = []
    chunk_text_by_id: dict[str, str] = {}
    entities_by_name: OrderedDict[str, dict] = OrderedDict()
    facts: list[dict] = []
    for triplet in triplets:
        if isinstance(triplet, str):
            if edge_text := triplet.strip():
                facts.append({'dataset_id': dataset_str, 'text': edge_text})
            continue
        if not (hasattr(triplet, 'node1') and hasattr(triplet, 'node2')):
            continue
        n1, n2 = triplet.node1, triplet.node2
        n1_attrs, n2_attrs, attrs = getattr(n1, 'attributes', None) or {}, getattr(n2, 'attributes', None) or {}, getattr(triplet, 'attributes', None) or {}
        for node, node_attrs in ((n1, n1_attrs), (n2, n2_attrs)):
            if node_attrs.get('type') == 'DocumentChunk' and (chunk_text := _text(node_attrs.get('text'))):
                chunk_text_by_id[_text(getattr(node, 'id', None))] = chunk_text
        source_type, target_type = _text(n1_attrs.get('type')), _text(n2_attrs.get('type'))
        if source_type == 'DocumentChunk' or target_type == 'DocumentChunk':
            continue
        relationship = _text(attrs.get('relationship_name') or attrs.get('relationship_type'))
        edge_text, source_name = _text(attrs.get('edge_text')), _text(n1_attrs.get('name'))
        if relationship.lower() == 'contains' and (not source_name or edge_text.startswith('Document chunk mentions ')):
            continue
        source = source_name or _text(getattr(n1, 'id', None))
        target = _text(n2_attrs.get('name')) or _text(getattr(n2, 'id', None))
        if not edge_text and source and relationship and target:
            edge_text = f'{source} -- {relationship} -- {target}'
        if not edge_text:
            continue
        facts.append({'dataset_id': dataset_str, 'text': edge_text})
        if source:
            entity = entities_by_name.setdefault(source, {'dataset_id': dataset_str, 'name': source, 'type': source_type, 'edges': []})
            entity['edges'].append({'text': edge_text, 'source': source, 'target': target, 'relationship': relationship,
                                    'superseded': _edge_is_superseded(attrs, edge_text), 'authoritative': bool(attrs.get('authoritative'))})
    return _evidence_to_hits(evidence_list, dataset_str, kind_filter, chunk_text_by_id), list(entities_by_name.values()), facts, _parse_context_conflicts(context_result, dataset_str)

def _parse_code_results(result: Any, dataset: UUID, limit: int) -> list[dict]:
    code_facts, seen = [], set()
    for value in result or []:
        if isinstance(value, dict):
            result_dataset, body = value.get('dataset_id'), value.get('search_result')
            if body is None:
                body = value.get('objects_result', value)
        else:
            result_dataset = getattr(value, 'dataset_id', None)
            body = getattr(value, 'search_result', getattr(value, 'objects_result', value))
        dataset_str = str(result_dataset or dataset)
        body = body.model_dump() if isinstance(body, BaseModel) else body
        raw_facts, edges_by_source = [], {}
        if isinstance(body, dict):
            if body.get('seed_not_found'):
                continue
            neighborhood = body.get('neighborhood') if isinstance(body.get('neighborhood'), dict) else {}
            for edge in [*(body.get('edges') or []), *(neighborhood.get('edges') or [])]:
                edge_dict = _as_dict(edge)
                if edge_dict and (rel_type := _text(edge_dict.get('type'))) and (target_name := _text(edge_dict.get('target'))):
                    for src_key in (_text(edge_dict.get('source_id')), _text(edge_dict.get('source'))):
                        if src_key:
                            edges_by_source.setdefault(src_key, []).append({'type': rel_type, 'target': target_name})
            if isinstance(body.get('focus'), dict):
                raw_facts.append(body['focus'])
            for source_list in (body.get('facts'), body.get('seeds'), neighborhood.get('nodes'), body.get('nodes'), body.get('hits')):
                if isinstance(source_list, list):
                    raw_facts.extend(source_list)
        elif isinstance(body, list):
            raw_facts.extend(body)
        for raw in raw_facts:
            item = _as_dict(raw)
            if item is None or not (name := _text(item.get('name'))):
                continue
            file_path = _text(item.get('file') or item.get('file_path'))
            raw_line = item.get('line')
            line = raw_line if isinstance(raw_line, int) and not isinstance(raw_line, bool) else 0
            if (key := (dataset_str, name, file_path, line)) in seen:
                continue
            seen.add(key)
            raw_relations = item.get('relations') or edges_by_source.get(_text(item.get('id'))) or edges_by_source.get(name) or []
            relations = [{'type': rt, 'target': tn} for rel in raw_relations
                         if (rd := _as_dict(rel)) is not None and (rt := _text(rd.get('type'))) and (tn := _text(rd.get('target')))]
            fact = {'dataset_id': dataset_str, 'name': name}
            for k, v in (('kind', _text(item.get('kind') or item.get('type'))), ('file', file_path), ('line', line), ('relations', relations)):
                if v:
                    fact[k] = v
            code_facts.append(fact)
            if len(code_facts) >= limit:
                return code_facts
    return code_facts

def _json(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=False, separators=(',', ':'), allow_nan=False)
def _content_hash(content):
    return hashlib.sha256((content if isinstance(content, str) else _json(content)).encode()).hexdigest()

_NO_LLM_CONFIG = None

@contextmanager
def _no_llm_context():
    global _NO_LLM_CONFIG
    from cognee.context_global_variables import llm_config as llm_ctx
    from .llm_config import native_llm_configuration
    if _NO_LLM_CONFIG is None:
        _NO_LLM_CONFIG = native_llm_configuration({'LLM_PROVIDER': 'openai', 'LLM_API_KEY': ''})
    token = llm_ctx.set(_NO_LLM_CONFIG)
    try:
        yield
    finally:
        llm_ctx.reset(token)
def _capture_marker(payload, content_hash):
    base = [payload.scope.model_dump(), payload.source_meta.session_id or '', payload.kind, payload.idempotency_key]
    return {'id': hashlib.sha256(_json(base).encode()).hexdigest(), 'key': hashlib.sha256(_json([*base, content_hash]).encode()).hexdigest()}

def _extract_capture_marker(raw) -> dict | None:
    if isinstance(raw, str) and raw.startswith('{'):
        raw = _read_json(raw)
    marker = raw.get('_memlane_capture') if isinstance(raw, dict) else None
    return marker if isinstance(marker, dict) else None

def _embed_trace_marker(existing, marker: dict) -> str:
    if isinstance(existing, str) and (text := existing.strip()):
        if _extract_capture_marker(text) == marker and len(text) <= 1000:
            return text

        def encode(length):
            return _json({'_memlane_capture': marker, 'text': text[:length]})

        kept = bisect_right(range(len(text) + 1), 1000, key=lambda length: len(encode(length))) - 1
        if kept > 0:
            return encode(kept)
    return _json({'_memlane_capture': marker})
def _normalize_qa_context(context):
    if isinstance(context, str):
        context = _read_json(context, {'text': context})
    return context if isinstance(context, dict) else ({} if context is None else {'text': context})
def _capture_content(payload, content_hash):
    if payload.kind == 'document':
        return payload.content
    if not isinstance(payload.content, dict):
        raise PolicyError('invalid_capture_entry', 422)
    content = dict(payload.content)
    if payload.kind == 'capture_qa':
        context = _normalize_qa_context(content.get('context'))
        cd, existing = payload.source_meta.context_date, context.get('date')
        day = cd.isoformat() if cd is not None else (existing if isinstance(existing, str) and existing else date.today().isoformat())
        out_ctx = {**context, 'date': day}
        if payload.idempotency_key:
            out_ctx['_memlane_capture'] = _capture_marker(payload, content_hash)
        content['context'] = out_ctx
    else:
        if content.get('generate_feedback_with_llm') not in (False, None):
            raise PolicyError('capture_must_not_invoke_model', 422)
        content['generate_feedback_with_llm'] = False
        params = content.get('method_params')
        if params is not None and not isinstance(params, dict):
            raise PolicyError('invalid_capture_entry', 422)
        if payload.idempotency_key:
            content['memory_context'] = _embed_trace_marker(content.get('memory_context'), _capture_marker(payload, content_hash))
    return content

_INTERNAL_ERROR_RULES = cognee_adapter_rules()['engine_error_markers']

def _classify_internal_error(exc: BaseException) -> str:
    parts, seen, cur = [], set(), exc
    while cur is not None and id(cur) not in seen:
        seen.add(id(cur))
        parts.append(f'{type(cur).__name__}: {cur}')
        cur = cur.__cause__ if cur.__cause__ is not None else cur.__context__
    lower = '\n'.join(parts).lower()
    return next((category for category, markers in _INTERNAL_ERROR_RULES if any(marker in lower for marker in markers)), '')

class _InternalRoute(APIRoute):
    def get_route_handler(self):
        original = super().get_route_handler()
        async def handler(request):
            try:
                return await original(request)
            except (PolicyError, HTTPException, StarletteHTTPException, RequestValidationError):
                raise
            except Exception as exc:
                logger.exception('internal engine route failed: %s', request.url.path)
                category = _classify_internal_error(exc)
                return JSONResponse({'detail': 'engine_internal_error', 'category': category} if category else {'detail': 'engine_internal_error'}, status_code=500)
        return handler
def install_engine_api(app, *, handoff, store_path, token=None, token_file=None, backend=None):
    if token is None and token_file is not None:
        token = read_secret(token_file)
    if not isinstance(token, str) or not re.fullmatch(r'[A-Za-z0-9._~+/-]+=*', token):
        raise ValueError('valid internal bearer token required')
    secret, backend, receipts, locks = token.encode(), (CogneeBackend() if backend is None else backend), OrderedDict(), tuple(asyncio.Lock() for _ in range(64))
    async def authorize(authorization: str | None = Header(None)):
        match = re.fullmatch(r'Bearer ([A-Za-z0-9._~+/-]+=*)', authorization or '', flags=re.IGNORECASE | re.ASCII)
        if match is None:
            raise HTTPException(401, 'internal_bearer_required', headers={'WWW-Authenticate': 'Bearer'})
        if not hmac.compare_digest(match[1].encode(), secret):
            raise HTTPException(403, 'internal_bearer_invalid')
    @app.exception_handler(PolicyError)
    async def policy_error(_request, error):
        body = {'detail': error.code}
        if error.bridge_request_id:
            body['bridge_request_id'] = error.bridge_request_id
        return JSONResponse(body, status_code=error.status)
    router = APIRouter(prefix='/internal/v1', dependencies=[Depends(authorize)], route_class=_InternalRoute)
    @router.get('/health')
    async def health():
        return {'ok': True, 'engine': ENGINE_NAME, 'version': ENGINE_VERSION, 'mode': handoff.mode, 'model_digest': handoff.active_digest, 'store_path': str(store_path),
                'capabilities': {'tool_graph': True, 'language_egress': True, 'model_handoff': True, 'hybrid_recall': True, 'session_context': True, 'code_search': True, 'search_modes': list(cognee_adapter_rules()['search_modes'])}}
    @router.post('/ingest')
    async def ingest(payload: Ingest):
        try:
            content_hash = _content_hash(payload.content)
        except (ValueError, UnicodeError):
            raise PolicyError('invalid_ingest_content', 422) from None
        content = _capture_content(payload, content_hash)
        async def save():
            return {'deduplicated': False, **await backend.ingest(payload, content), 'ok': True, 'content_hash': content_hash}
        if not payload.idempotency_key:
            return await save()
        session_scope = (payload.source_meta.session_id or '') if payload.kind in ('capture_qa', 'capture_trace') else ''
        key = (payload.scope.dataset_id, payload.scope.user_id, session_scope, payload.kind, payload.idempotency_key)
        async with locks[hash(key) % len(locks)]:
            if key in receipts:
                receipt = receipts[key]
                if receipt['content_hash'] != content_hash:
                    raise PolicyError('idempotency_key_conflict', 409)
                receipts.move_to_end(key)
                return {**receipt, 'deduplicated': True}
            receipt = await save()
            receipts[key] = receipt
            if len(receipts) > 4096:
                receipts.popitem(last=False)
            return receipt
    async def _run_cancellable(request: Request, coro):
        task = asyncio.create_task(coro)
        async def watch():
            while not task.done():
                if await request.is_disconnected():
                    task.cancel(); return
                await asyncio.sleep(0.5)
        watcher = asyncio.create_task(watch())
        try:
            return await task
        finally:
            watcher.cancel()
            if not task.done():
                task.cancel()
            await asyncio.gather(watcher, task, return_exceptions=True)
    @router.post('/extract')
    async def extract(request: Request, payload: Extract):
        handoff.verify_expected_digest(payload.expected_model_digest)
        endpoint = handoff.environment.get('LLM_ENDPOINT', '').rstrip('/')
        bridge = handoff.profile.get('mode') == 'agent_bridge' and re.match(r'^http://(?:127\.0\.0\.1|\[::1\]):[0-9]+/', endpoint)
        observation = _EXTRACT_BRIDGE_REPLIES.set((endpoint + '/chat/completions', set()) if bridge else None)
        try:
            with scoped_output_language(payload.output_language):
                result = await _run_cancellable(request, backend.extract(payload))
            return {**result, 'ok': True, 'model_digest': payload.expected_model_digest}
        finally:
            _EXTRACT_BRIDGE_REPLIES.reset(observation)
            _EXTRACT_PROGRESS.pop(payload.attempt_id, None)
    @router.get('/extract/progress/{attempt_id}')
    async def extract_progress(attempt_id: str):
        return {'phase': _EXTRACT_PROGRESS.get(attempt_id, '')}
    @router.post('/extract/coverage')
    async def confirm_session_entry_coverage(payload: Extract):
        if payload.mode != 'sessions':
            raise PolicyError('invalid_argument', 422)
        return {'ok': True, 'covered_entry_ids': await backend.confirm_session_entry_coverage(payload)}

    @router.post('/search')
    async def search(payload: Search):
        result = await backend.search(payload, payload.limit or payload.filters.limit or 50)
        hits, graph_context = (result.get('hits', []), result.get('graph_context')) if isinstance(result, dict) else (result, None)
        return {'ok': True, 'hits': hits, **({'graph_context': graph_context} if graph_context else {})}
    @router.get('/items')
    async def list_items(dataset_id: str, user_id: str | None = None, limit: int = Query(50, ge=1, le=100), cursor: str | None = None):
        if cursor is not None and not re.fullmatch(r'[0-9]{1,10}', cursor):
            raise PolicyError('invalid_cursor', 422)
        offset = int(cursor) if cursor else 0
        items = await backend.list_items(Scope(dataset_id=dataset_id, user_id=user_id), limit + 1, offset)
        return {'ok': True, 'items': items[:limit], 'next_cursor': str(offset + limit) if len(items) > limit else None}
    @router.get('/items/{item_id}')
    async def get_item(item_id: str, dataset_id: str, user_id: str | None = None):
        return {'ok': True, 'item': await backend.get_item(Scope(dataset_id=dataset_id, user_id=user_id), item_id)}
    @router.delete('/items/{item_id}')
    async def delete_item(item_id: str, dataset_id: str, user_id: str | None = None):
        return {**await backend.delete_item(Scope(dataset_id=dataset_id, user_id=user_id), item_id), 'ok': True, 'item_id': item_id}
    @router.get('/graph')
    async def graph(dataset_id: str, filter: str | None = None):
        return {'ok': True, **await backend.graph(dataset_id, filter)}
    @router.post('/session-cache/delete')
    async def delete_session_cache(payload: SessionCacheDelete):
        await backend.delete_session_cache(payload)
        return {'ok': True}

    @router.post('/tool-graph/batch')
    async def tool_graph_batch(payload: ToolGraphBatch):
        return await backend.tool_graph_batch(payload)

    @router.post('/tool-graph/preview')
    async def preview_tool_graph(payload: ToolGraphPreview):
        return {'ok': True, **await backend.preview_tool_graph(payload)}
    @router.post('/model/apply')
    async def apply_model(payload: ModelApply):
        return await handoff.apply(payload.operation_id, payload.generation_config, output_language=payload.output_language)
    @router.get('/model/status')
    async def model_status():
        return handoff.status()
    @router.post('/datasets')
    async def ensure_dataset(payload: DatasetEnsure):
        return {'ok': True, **await backend.ensure_dataset(payload.name)}
    @router.post('/code-index')
    async def index_code(payload: CodeIndex):
        return {'ok': True, **await backend.index_code(payload)}
    app.include_router(router)
