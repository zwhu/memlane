import asyncio
from contextvars import ContextVar
from datetime import date
import hashlib
import os
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock, Mock, patch
from uuid import uuid4

from fastapi import FastAPI
import httpx
from pydantic import BaseModel

from engines.cognee import PolicyError
from engines.cognee.engine_api import (
    CogneeBackend, Extract, Ingest, Scope, Search, SearchFilters, SessionCacheDelete, SourceMeta, ToolGraphPreview, install_engine_api,
)
from engines.cognee.handoff import ModelHandoffController
from engines.cognee.language_egress import current_output_language, set_default_language
from engines.cognee.runner import SetupOnlyMiddleware


class Backend:
    def __init__(self):
        self.received = []
        self.items = [{'id': 'one'}, {'id': 'two'}, {'id': 'three'}]

    async def ingest(self, payload, content):
        await asyncio.sleep(0)
        self.received.append((payload.kind, content))
        return {'entry_id': 'entry', 'document_id': 'one' if payload.kind == 'document' else None}

    async def extract(self, payload):
        return {'touched_doc_ids': payload.doc_ids or payload.session_ids or [],
                'pipeline_run_id': f'{payload.mode}-{current_output_language()}'}

    async def search(self, payload, limit):
        hits = [{'dataset_id': scope.dataset_id, 'document_id': 'one', 'title': 'title',
                 'snippet': payload.query, 'score': .1, 'metadata': {'limit': limit, 'kind': payload.filters.kind}}
                for scope in payload.scopes]
        if payload.mode == 'hybrid':
            return {
                'hits': hits,
                'graph_context': {
                    'facts': [{'dataset_id': payload.scopes[0].dataset_id, 'text': 'fact-1'}],
                    'session_guidance': f'session:{payload.filters.session_id}' if payload.filters.include_session_context else '',
                },
            }
        return hits

    async def list_items(self, scope, limit, offset):
        return self.items[offset:offset + limit]

    async def get_item(self, scope, item_id):
        for item in self.items:
            if item['id'] == item_id:
                return item
        raise PolicyError('item_not_found', 404)

    async def delete_item(self, scope, item_id):
        self.items.remove(await self.get_item(scope, item_id))
        return {'deleted': True}

    async def graph(self, dataset_id, filter_text):
        return {'nodes': [{'id': dataset_id, 'label': filter_text}], 'edges': [], 'color_maps': {'entity_type': {'Entity': '#2563eb'}}}

    async def preview_tool_graph(self, payload):
        sids = [s for s in payload.session_ids if s]
        return {
            'session_count': len(sids),
            'tool_steps': len(sids) * 2,
            'sessions': [{'session_id': s, 'total': 2, 'persisted': 0, 'pending': 2} for s in sids],
        }

    async def ensure_dataset(self, name):
        return {'id': 'ds-ensured', 'name': name, 'created_at': '2026-11-27T00:00:00Z'}

    async def index_code(self, payload):
        return {'status': 'completed', 'dataset_id': payload.dataset_id, 'pipeline_run_id': 'run-1', 'items_processed': 3}


class CogneeBackendTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.enterContext(patch.dict(os.environ, {'LITELLM_LOCAL_MODEL_COST_MAP': 'true'}))
        self.backend = CogneeBackend()
        self.dataset = uuid4()
        self.scope = Scope(dataset_id=str(self.dataset))
        self.user = object()
        self.enterContext(patch.object(self.backend, '_dataset', return_value=(self.user, self.dataset)))

    def dataset_access(self, *, existing=None, authorization=None):
        owner = SimpleNamespace(id=uuid4(), tenant_id=uuid4())
        default = self.enterContext(patch(
            'cognee.modules.users.methods.get_default_user.get_default_user', return_value=owner))
        authorize = self.enterContext(patch(
            'cognee.modules.data.methods.get_authorized_existing_datasets', new_callable=AsyncMock))
        authorize.return_value = []
        if authorization is not None:
            authorize.side_effect = authorization
        relational = self.enterContext(patch('cognee.infrastructure.databases.relational.get_relational_engine'))
        session = relational.return_value.get_async_session.return_value.__aenter__.return_value
        session.get = AsyncMock(return_value=existing)
        session.add = Mock()
        session.commit = AsyncMock()
        session.rollback = AsyncMock()
        grant = self.enterContext(patch('cognee.modules.users.permissions.methods.give_permission_on_dataset'))
        return CogneeBackend(), owner, default, authorize, session, grant

    async def test_owner_ingest_provisions_a_fresh_dataset(self):
        from cognee.modules.data.models import Dataset
        from cognee.modules.users.exceptions import PermissionDeniedError

        backend, owner, default, authorize, session, grant = self.dataset_access()
        with (patch('cognee.remember', return_value=SimpleNamespace(status='session_stored', entry_id='qa')) as remember,
              patch('cognee.add', return_value=SimpleNamespace(data_ids=['doc'])) as add):
            for user_id, kind in ((None, 'capture_qa'), ('', 'document'), ('  ', 'document')):
                with self.subTest(user_id=user_id):
                    default.reset_mock()
                    authorize.reset_mock()
                    session.add.reset_mock()
                    session.commit.reset_mock()
                    grant.reset_mock()
                    def check_acl(**_):
                        if not grant.await_count:
                            raise PermissionDeniedError()
                        self.assertEqual(grant.await_count, 4)
                        return [self.dataset]

                    authorize.side_effect = check_acl
                    content = {'question': 'Q', 'answer': 'A', 'context': {}} if kind == 'capture_qa' else 'note'
                    payload = Ingest(scope=Scope(dataset_id=str(self.dataset), user_id=user_id),
                                     kind=kind, content=content, source_meta={'session_id': 'session'})
                    result = await backend.ingest(payload, content)
                    self.assertEqual(result['entry_id'], 'qa' if kind == 'capture_qa' else 'doc')
                    default.assert_awaited_once()
                    row = session.add.call_args.args[0]
                    self.assertIsInstance(row, Dataset)
                    self.assertEqual((row.id, row.name, row.owner_id, row.tenant_id),
                                     (self.dataset, str(self.dataset), owner.id, owner.tenant_id))
                    session.commit.assert_awaited_once()
                    self.assertEqual([c.args for c in grant.await_args_list],
                                     [(owner, self.dataset, p) for p in ('read', 'write', 'delete', 'share')])
                    self.assertEqual(authorize.await_count, 2)
                    downstream = remember if kind == 'capture_qa' else add
                    self.assertEqual(downstream.call_args.kwargs['dataset_id'], self.dataset)
                    self.assertIs(downstream.call_args.kwargs['user'], owner)

    async def test_existing_unauthorized_dataset_is_never_granted(self):
        backend, _, _, _, session, grant = self.dataset_access(existing=object())
        with self.assertRaises(PolicyError) as raised:
            await backend._dataset(self.scope, 'write', allow_provision=True)
        self.assertEqual((raised.exception.code, raised.exception.status), ('dataset_access_required', 403))
        session.get.assert_awaited_once()
        session.add.assert_not_called()
        session.commit.assert_not_awaited()
        grant.assert_not_awaited()

    async def test_non_owner_cannot_provision(self):
        backend, _, _, _, session, grant = self.dataset_access()
        other = SimpleNamespace(id=uuid4())
        scope = Scope(dataset_id=str(self.dataset), user_id=str(other.id))
        with patch('cognee.modules.users.methods.get_user.get_user', return_value=other) as get_user:
            with self.assertRaises(PolicyError) as raised:
                await backend._dataset(scope, 'write', allow_provision=True)
            get_user.assert_awaited_once_with(other.id)
        self.assertEqual((raised.exception.code, raised.exception.status), ('dataset_access_required', 403))
        session.get.assert_not_awaited()
        grant.assert_not_awaited()

    async def test_missing_dataset_is_denied_for_read_and_delete(self):
        backend, _, _, _, session, grant = self.dataset_access()
        for operation, args in (
            (backend.search, (Search(scopes=[self.scope], query='test'), 1)),
            (backend.list_items, (self.scope, 1, 0)),
            (backend.get_item, (self.scope, str(uuid4()))),
            (backend.delete_item, (self.scope, str(uuid4()))),
            (backend.graph, (str(self.dataset), None)),
        ):
            with self.subTest(operation=operation.__name__):
                with self.assertRaises(PolicyError) as raised:
                    await operation(*args)
                self.assertEqual((raised.exception.code, raised.exception.status), ('dataset_not_provisioned', 404))
        self.assertEqual(session.get.await_count, 5)
        grant.assert_not_awaited()

    async def test_existing_dataset_without_permission_returns_403(self):
        backend, _, _, _, session, grant = self.dataset_access(existing=object())
        with self.assertRaises(PolicyError) as raised:
            await backend.search(Search(scopes=[self.scope], query='test'), 1)
        self.assertEqual((raised.exception.code, raised.exception.status), ('dataset_access_required', 403))
        session.get.assert_awaited_once()
        grant.assert_not_awaited()

    async def test_database_not_created_on_read_returns_dataset_not_provisioned(self):
        from cognee.infrastructure.databases.exceptions import DatabaseNotCreatedError

        backend, _, default, _, _, _ = self.dataset_access()
        default.side_effect = DatabaseNotCreatedError()
        with self.assertRaises(PolicyError) as raised:
            await backend.search(Search(scopes=[self.scope], query='test'), 1)
        self.assertEqual((raised.exception.code, raised.exception.status), ('dataset_not_provisioned', 404))

    async def test_ensure_dataset_and_index_code(self):
        import tempfile
        from engines.cognee.engine_api import CodeIndex

        backend, owner, _, _, _, _ = self.dataset_access()
        created_ds = SimpleNamespace(id=self.dataset, name='proj-code', created_at='2026-11-27T00:00:00Z')
        with patch('cognee.modules.data.methods.create_authorized_dataset.create_authorized_dataset',
                   new_callable=AsyncMock, return_value=created_ds) as create_ds:
            res_ds = await backend.ensure_dataset('proj-code')
        self.assertEqual(res_ds, {'id': str(self.dataset), 'name': 'proj-code', 'created_at': '2026-11-27T00:00:00Z'})
        create_ds.assert_awaited_once_with('proj-code', owner)

        for bad_path in ('https://example.com/repo.git', 'git@github.com:org/repo.git', 'relative/path', '/nonexistent/path/xyz'):
            with self.assertRaises(PolicyError) as raised:
                await backend.index_code(CodeIndex(dataset_id=str(self.dataset), repo_path=bad_path))
            self.assertEqual((raised.exception.code, raised.exception.status), ('invalid_repo_path', 422))

        with tempfile.TemporaryDirectory() as tmpdir:
            link_path = os.path.join(tmpdir, 'sym')
            os.symlink(tmpdir, link_path)
            with self.assertRaises(PolicyError) as raised:
                await backend.index_code(CodeIndex(dataset_id=str(self.dataset), repo_path=link_path))
            self.assertEqual((raised.exception.code, raised.exception.status), ('invalid_repo_path', 422))

            with (patch.object(backend, '_dataset', return_value=(owner, self.dataset)),
                  patch('cognee.remember', new_callable=AsyncMock,
                        return_value=SimpleNamespace(status='completed', pipeline_run_id='run-42', items_processed=7)) as remember):
                res = await backend.index_code(CodeIndex(dataset_id=str(self.dataset), repo_path=tmpdir))
            self.assertEqual(res, {'status': 'completed', 'dataset_id': str(self.dataset), 'pipeline_run_id': 'run-42', 'items_processed': 7})
            remember.assert_awaited_once_with(
                [tmpdir], dataset_id=self.dataset, user=owner, content_type='code',
                run_in_background=False, index_vectors=False, self_improvement=False, raise_on_error=False,
            )

    async def test_insert_race_rolls_back_and_rechecks_acl(self):
        from sqlalchemy.exc import IntegrityError

        backend, owner, _, _, session, grant = self.dataset_access(authorization=[[], [self.dataset]])
        session.commit.side_effect = IntegrityError('insert dataset', {}, ValueError('duplicate id'))
        self.assertEqual(await backend._dataset(self.scope, 'write', allow_provision=True), (owner, self.dataset))
        session.rollback.assert_awaited_once()
        grant.assert_not_awaited()

    async def test_search_unwraps_sdk_results_and_resolves_document_ids(self):
        from cognee import SearchType
        from cognee.modules.search.types.SearchResult import SearchResult

        class Chunk(BaseModel):
            is_part_of: dict[str, str] | None = None
            id: str

        parent = uuid4()
        sdk_dataset = uuid4()
        results = [
            SearchResult(dataset_id=self.dataset, dataset_name='project', search_result=[
                {'data_id': 'data', 'document_id': 'other', 'is_part_of': 'parent', 'id': 'chunk'},
                {'document_id': 'doc', 'is_part_of': 'parent', 'id': 'chunk'},
                Chunk(is_part_of={'id': 'nested-parent'}, id='chunk'),
                {'is_part_of': parent, 'id': 'chunk'},
                {'is_part_of': 'string-parent', 'id': 'chunk'},
                {'is_part_of': '', 'id': 'id-only'},
                {'is_part_of': ['invalid-parent']},
                'ignored',
            ]),
            SearchResult(dataset_id=sdk_dataset, dataset_name='project', search_result={'id': 'single-dict'}),
            SearchResult(dataset_id=None, dataset_name=None, search_result=Chunk(id='single-model')),
            SearchResult(dataset_id=None, dataset_name=None, search_result='ignored'),
            {'dataset_id': sdk_dataset, 'search_result': [{'id': 'wrapped-dict'}]},
            {'id': 'plain-dict'},
        ]
        with patch('cognee.search', return_value=results) as search:
            reply = await self.backend.search(Search(scopes=[self.scope], query='match'), limit=20)
        search.assert_awaited_once_with(query_text='match', query_type=SearchType.CHUNKS,
                                        user=self.user, dataset_ids=[self.dataset], top_k=20)
        expected = [
            ('data', self.dataset), ('doc', self.dataset), ('nested-parent', self.dataset),
            (str(parent), self.dataset), ('string-parent', self.dataset), ('id-only', self.dataset),
            ('single-dict', sdk_dataset), ('single-model', self.dataset),
            ('wrapped-dict', sdk_dataset), ('plain-dict', self.dataset),
        ]
        self.assertIsNone(reply['graph_context'])
        self.assertEqual([(hit['document_id'], hit['dataset_id']) for hit in reply['hits']],
                         [(doc, str(dataset)) for doc, dataset in expected])

    async def test_search_filters_sdk_chunks_by_kind(self):
        from cognee.modules.search.types.SearchResult import SearchResult

        result = SearchResult(dataset_id=None, dataset_name=None, search_result=[
            {'data_id': 'source', 'external_metadata': '{"kind":"capture_qa"}', 'text': 'snippet', 'score': 0.3},
            {'data_id': 'document'},
            {'data_id': 'trace', 'kind': 'capture_trace', 'metadata': {'kind': 'capture_qa'}},
        ])
        with patch('cognee.search', return_value=[result]):
            reply = await self.backend.search(
                Search(scopes=[self.scope], query='match', filters=SearchFilters(kind='capture_qa')), limit=10)
        self.assertIsNone(reply['graph_context'])
        self.assertEqual(reply['hits'], [{'dataset_id': str(self.dataset), 'document_id': 'source', 'title': '',
                                          'snippet': 'snippet', 'score': 0.3, 'metadata': {'kind': 'capture_qa'}}])

    async def test_search_chunks_passes_node_sets_and_collects_conflicts(self):
        from cognee import SearchType

        results = [{
            'dataset_id': self.dataset,
            'search_result': [
                {'data_id': 'doc-1', 'text': 'passage', 'score': 0.2,
                 'conflicts': ['Port changed from 8080 to 9090', 'Port changed from 8080 to 9090']},
            ],
        }]
        with patch('cognee.search', return_value=results) as search:
            reply = await self.backend.search(
                Search(scopes=[self.scope], query='port', mode='chunks',
                       filters=SearchFilters(node_sets=['infra', '  '])),
                limit=5,
            )
        search.assert_awaited_once_with(
            query_text='port', query_type=SearchType.CHUNKS,
            user=self.user, dataset_ids=[self.dataset], top_k=5, node_name=['infra'],
        )
        self.assertEqual(len(reply['hits']), 1)
        self.assertEqual(reply['graph_context'], {
            'conflicts': [{'dataset_id': str(self.dataset), 'text': 'Port changed from 8080 to 9090'}],
        })

    async def test_search_hybrid_parses_scored_results_entities_facts_conflicts_and_zero_llm(self):
        from cognee import SearchType
        from cognee.infrastructure.databases.vector.models.ScoredResult import ScoredResult
        from cognee.modules.retrieval.hybrid.external_metadata import project_external_metadata

        chunk_id = uuid4()

        async def fake_hybrid_search(**kwargs):
            chunks = [
                ScoredResult(
                    id=chunk_id,
                    score=0.11,
                    payload={
                        'id': str(chunk_id),
                        'document_id': 'doc-auth',
                        'document_name': 'auth.md',
                        'text': 'JWT verification uses RS256',
                        'external_metadata': '{"kind":"document","lesson_type":"architecture","session_id":"s-1","unlisted":"drop-me"}',
                        'belongs_to_set': ['auth', 'security'],
                        'conflicts': ['Shared conflict', 'Chunk-only conflict'],
                    },
                ),
                {
                    'data_id': 'doc-skipped',
                    'text': 'filtered out',
                    'external_metadata': '{"kind":"capture_trace"}',
                    'score': 0.05,
                    'conflicts': ['Filtered conflict'],
                },
                {
                    'id': 'chunk-ev',
                    'text': 'Matched via evidence doc id',
                    'score': 0.25,
                },
            ]
            cfg = kwargs.get('retriever_specific_config') or {}
            # Run real Cognee 1.6.7 project_external_metadata so tests never mask stripping.
            project_external_metadata(
                chunks,
                bool(cfg.get('include_external_metadata', False)),
                cfg.get('external_metadata_keys'),
            )
            return [{
                'dataset_id': self.dataset,
                'objects_result': {
                    'chunks': chunks,
                    'entities': [
                        {
                            'id': 'ent-1',
                            'name': 'AuthService',
                            'type': 'Service',
                            'edges': [
                                {
                                    'text': 'AuthService validates JWT (authoritative source)',
                                    'source': 'AuthService',
                                    'target': 'JWT',
                                    'relationship': 'validates',
                                    'authoritative': True,
                                },
                                {
                                    'text': 'AuthService uses HS256 [superseded; as of 2025-01-01]',
                                    'source': 'AuthService',
                                    'target': 'HS256',
                                    'relationship': 'uses',
                                    'authoritative': False,
                                },
                            ],
                            'conflicts': ['Shared conflict', 'Entity-only conflict'],
                        }
                    ],
                    'facts': [
                        {'id': 'f-1', 'text': 'Refresh tokens rotate on every use'},
                    ],
                },
                'evidence': [
                    {
                        'kind': 'segment',
                        'artifact_id': 'chunk-ev',
                        'chunk_id': 'chunk-ev',
                        'data_id': 'doc-from-evidence',
                        'document_name': 'ev.md',
                    }
                ],
            }]

        with patch('cognee.search', side_effect=fake_hybrid_search) as search:
            reply = await self.backend.search(
                Search(
                    scopes=[self.scope],
                    query='jwt verification',
                    mode='hybrid',
                    filters=SearchFilters(kind='document', node_sets=['auth'], session_id='sess-1'),
                ),
                limit=8,
            )
        search.assert_awaited_once_with(
            query_text='jwt verification',
            query_type=SearchType.HYBRID_COMPLETION,
            user=self.user,
            dataset_ids=[self.dataset],
            top_k=8,
            node_name=['auth'],
            only_context=True,
            verbose=True,
            include_references=True,
            retriever_specific_config={
                'include_external_metadata': True,
                'external_metadata_keys': [
                    'kind', 'memlane_kind', 'lesson_type', 'state_key',
                    'category', 'common_category', 'session_id', 'session_date', 'node_set',
                ],
            },
        )
        self.assertNotIn('session_id', search.call_args.kwargs)
        self.assertEqual(reply['hits'], [
            {
                'dataset_id': str(self.dataset),
                'document_id': 'doc-auth',
                'title': 'auth.md',
                'snippet': 'JWT verification uses RS256',
                'score': 0.11,
                'metadata': {
                    'kind': 'document',
                    'lesson_type': 'architecture',
                    'session_id': 's-1',
                    'node_set': ['auth', 'security'],
                },
            },
            {
                'dataset_id': str(self.dataset),
                'document_id': 'doc-from-evidence',
                'title': 'ev.md',
                'snippet': 'Matched via evidence doc id',
                'score': 0.25,
                'metadata': {},
            },
        ])
        self.assertEqual(reply['graph_context'], {
            'entities': [{
                'dataset_id': str(self.dataset),
                'name': 'AuthService',
                'type': 'Service',
                'edges': [
                    {
                        'text': 'AuthService validates JWT (authoritative source)',
                        'source': 'AuthService',
                        'target': 'JWT',
                        'relationship': 'validates',
                        'superseded': False,
                        'authoritative': True,
                    },
                    {
                        'text': 'AuthService uses HS256 [superseded; as of 2025-01-01]',
                        'source': 'AuthService',
                        'target': 'HS256',
                        'relationship': 'uses',
                        'superseded': True,
                        'authoritative': False,
                    },
                ],
                'conflicts': ['Shared conflict', 'Entity-only conflict'],
            }],
            'facts': [{'dataset_id': str(self.dataset), 'text': 'Refresh tokens rotate on every use'}],
            'conflicts': [
                {'dataset_id': str(self.dataset), 'text': 'Shared conflict'},
                {'dataset_id': str(self.dataset), 'text': 'Chunk-only conflict'},
                {'dataset_id': str(self.dataset), 'text': 'Entity-only conflict'},
            ],
        })

    async def test_search_hybrid_degrades_to_chunks_on_no_data_error(self):
        from cognee import SearchType
        from cognee.modules.retrieval.exceptions.exceptions import NoDataError

        with patch('cognee.search', side_effect=[
            NoDataError('empty graph'),
            [{'dataset_id': self.dataset, 'search_result': [{'data_id': 'doc-1', 'text': 'chunk fallback', 'score': 0.2}]}],
        ]) as search:
            reply = await self.backend.search(Search(scopes=[self.scope], query='fresh', mode='hybrid'), limit=5)
        self.assertEqual(search.await_count, 2)
        self.assertEqual(search.await_args_list[0].kwargs['query_type'], SearchType.HYBRID_COMPLETION)
        self.assertEqual(search.await_args_list[1].kwargs['query_type'], SearchType.CHUNKS)
        self.assertEqual(reply['hits'][0]['document_id'], 'doc-1')
        self.assertEqual(reply['graph_context'], {'degraded_to_chunks': True})

        with patch('cognee.search', side_effect=[NoDataError('empty graph'), NoDataError('empty chunks')]):
            empty = await self.backend.search(Search(scopes=[self.scope], query='fresh', mode='hybrid'), limit=5)
        self.assertEqual(empty, {'hits': [], 'graph_context': None})

    async def test_search_runs_multiple_scopes_concurrently(self):
        ds1, ds2 = uuid4(), uuid4()
        scope1, scope2 = Scope(dataset_id=str(ds1)), Scope(dataset_id=str(ds2))
        both_started = asyncio.Event()
        in_flight = 0

        async def resolve_dataset(scope, *_args, **_kwargs):
            return self.user, ds1 if scope.dataset_id == str(ds1) else ds2

        async def fake_search(*, dataset_ids, **_kwargs):
            nonlocal in_flight
            in_flight += 1
            if in_flight == 2:
                both_started.set()
            await asyncio.wait_for(both_started.wait(), timeout=1.0)
            ds = dataset_ids[0]
            score = 0.3 if ds == ds1 else 0.1
            return [{
                'dataset_id': ds,
                'objects_result': {
                    'chunks': [{'data_id': f'doc-{ds}', 'text': 'hit', 'score': score, 'conflicts': [f'conflict-{ds}']}],
                    'entities': [],
                    'facts': [{'id': f'f-{ds}', 'text': f'fact-{ds}'}],
                },
                'evidence': [],
            }]

        with (patch.object(self.backend, '_dataset', side_effect=resolve_dataset),
              patch('cognee.search', side_effect=fake_search)):
            reply = await self.backend.search(
                Search(scopes=[scope1, scope2], query='concurrent', mode='hybrid'), limit=5)
        self.assertEqual([hit['dataset_id'] for hit in reply['hits']], [str(ds2), str(ds1)])
        self.assertEqual(reply['graph_context']['facts'], [
            {'dataset_id': str(ds1), 'text': f'fact-{ds1}'},
            {'dataset_id': str(ds2), 'text': f'fact-{ds2}'},
        ])
        self.assertEqual(reply['graph_context']['conflicts'], [
            {'dataset_id': str(ds1), 'text': f'conflict-{ds1}'},
            {'dataset_id': str(ds2), 'text': f'conflict-{ds2}'},
        ])

    async def test_search_graph_mode_filters_document_chunks_reads_conflict_marks_json_and_degrades(self):
        from cognee import SearchType
        from cognee.modules.graph.cognee_graph.CogneeGraphElements import Edge, Node
        from cognee.modules.retrieval.exceptions.exceptions import NoDataError

        chunk_node = Node('chunk-1', {'type': 'DocumentChunk', 'text': 'Gateway uses SQLite WAL.'})
        svc_node = Node('n-svc', {'name': 'Gateway', 'type': 'Service'})
        db_node = Node('n-db', {'name': 'SQLite', 'type': 'Database'})
        edge_entity = Edge(svc_node, db_node, {
            'relationship_name': 'uses',
            'edge_text': 'Gateway uses SQLite',
            'authoritative': True,
            'conflict_marks_json': '[{"status":"superseded"}]',
        })
        edge_chunk = Edge(chunk_node, svc_node, {'relationship_name': 'contains'})
        edge_untyped_contains = Edge(Node('raw-chunk-uuid', {}), svc_node, {'relationship_name': 'contains'})
        verbose_results = [{
            'dataset_id': self.dataset,
            'objects_result': [edge_entity, edge_chunk, edge_untyped_contains],
            'context_result': 'Connections:\n...\n\n## Fact conflicts\n- Older graph claimed Postgres\n',
            'evidence': [
                {'kind': 'graph_edge', 'artifact_id': 'e1'},
                {
                    'kind': 'segment',
                    'artifact_id': 'chunk-1',
                    'chunk_id': 'chunk-1',
                    'data_id': 'doc-gw',
                    'document_name': 'gateway.md',
                    'role': 'supports_assertion',
                },
            ],
        }]
        with patch('cognee.search', return_value=verbose_results) as search:
            reply = await self.backend.search(
                Search(scopes=[self.scope], query='storage', mode='graph',
                       filters=SearchFilters(session_id='sess-ignored')),
                limit=5,
            )
        search.assert_awaited_once_with(
            query_text='storage',
            query_type=SearchType.GRAPH_COMPLETION,
            user=self.user,
            dataset_ids=[self.dataset],
            top_k=5,
            node_name=None,
            only_context=True,
            verbose=True,
            include_references=True,
        )
        self.assertNotIn('session_id', search.call_args.kwargs)
        self.assertEqual(reply['hits'], [{
            'dataset_id': str(self.dataset),
            'document_id': 'doc-gw',
            'title': 'gateway.md',
            'snippet': 'Gateway uses SQLite WAL.',
            'score': None,
            'metadata': {'chunk_id': 'chunk-1', 'role': 'supports_assertion'},
        }])
        self.assertEqual(reply['graph_context']['entities'], [{
            'dataset_id': str(self.dataset),
            'name': 'Gateway',
            'type': 'Service',
            'edges': [{
                'text': 'Gateway uses SQLite',
                'source': 'Gateway',
                'target': 'SQLite',
                'relationship': 'uses',
                'superseded': True,
                'authoritative': True,
            }],
        }])
        self.assertEqual(reply['graph_context']['facts'], [
            {'dataset_id': str(self.dataset), 'text': 'Gateway uses SQLite'},
        ])
        self.assertEqual(reply['graph_context']['conflicts'], [
            {'dataset_id': str(self.dataset), 'text': 'Older graph claimed Postgres'},
        ])

        with patch('cognee.search', side_effect=[
            NoDataError('empty graph'),
            [{'dataset_id': self.dataset, 'search_result': [{'data_id': 'fallback-doc', 'text': 'chunk', 'score': 0.4}]}],
        ]):
            degraded = await self.backend.search(Search(scopes=[self.scope], query='storage', mode='graph'), limit=5)
        self.assertEqual(degraded['hits'][0]['document_id'], 'fallback-doc')
        self.assertEqual(degraded['graph_context'], {'degraded_to_chunks': True})

    async def test_search_code_mode_uses_ask_parses_neighborhood_and_handles_missing_graph(self):
        from cognee import SearchType
        from cognee.modules.retrieval.code_retriever import CodeGraphUnavailableError, CodeSeedNotFoundError
        from cognee.modules.retrieval.exceptions.exceptions import NoDataError

        ask_results = [{
            'dataset_id': self.dataset,
            'search_result': {
                'operation': 'ask',
                'question': 'where are tokens validated?',
                'seeds': [
                    {'id': 'sym-1', 'name': 'AuthService.Verify', 'kind': 'symbol', 'file': 'auth/service.go', 'line': 42},
                ],
                'neighborhood': {
                    'nodes': [
                        {'id': 'sym-1', 'name': 'AuthService.Verify', 'kind': 'symbol', 'file': 'auth/service.go', 'line': 42, 'role': 'seed'},
                        {'id': 'sym-2', 'name': 'jwt.Parse', 'kind': 'symbol', 'file': 'jwt/parse.go', 'line': 10, 'role': 'callee'},
                    ],
                    'edges': [
                        {'source_id': 'sym-1', 'source': 'AuthService.Verify', 'target': 'jwt.Parse', 'type': 'calls'},
                        {'source_id': 'sym-2', 'source': 'jwt.Parse', 'target': 'crypto.Verify', 'type': 'calls'},
                    ],
                },
            },
        }]
        with patch('cognee.search', return_value=ask_results) as search:
            reply = await self.backend.search(
                Search(scopes=[self.scope], query='where are tokens validated?', mode='code'), limit=5)
        search.assert_awaited_once_with(
            query_text='where are tokens validated?',
            query_type=SearchType.CODE,
            user=self.user,
            dataset_ids=[self.dataset],
            top_k=5,
            retriever_specific_config={
                'operation': 'ask',
                'question': 'where are tokens validated?',
                'max_seeds': 5,
                'max_nodes': 20,
            },
        )
        self.assertEqual(reply['hits'], [])
        self.assertEqual(reply['graph_context'], {
            'code_facts': [
                {
                    'dataset_id': str(self.dataset),
                    'name': 'AuthService.Verify',
                    'kind': 'symbol',
                    'file': 'auth/service.go',
                    'line': 42,
                    'relations': [{'type': 'calls', 'target': 'jwt.Parse'}],
                },
                {
                    'dataset_id': str(self.dataset),
                    'name': 'jwt.Parse',
                    'kind': 'symbol',
                    'file': 'jwt/parse.go',
                    'line': 10,
                    'relations': [{'type': 'calls', 'target': 'crypto.Verify'}],
                },
            ],
        })

        for err_or_result in (
            CodeSeedNotFoundError('not found'),
            CodeGraphUnavailableError('no code graph'),
            NoDataError('empty'),
        ):
            with patch('cognee.search', side_effect=err_or_result):
                empty = await self.backend.search(Search(scopes=[self.scope], query='missing', mode='code'), limit=5)
            self.assertEqual(empty, {'hits': [], 'graph_context': None})

    async def test_search_does_not_read_engine_recent_session_context(self):
        from cognee.modules.retrieval.exceptions.exceptions import NoDataError
        with (patch('cognee.search', side_effect=NoDataError),
              patch('cognee.infrastructure.session.session_context_builder.build_active_context_block',
                    new_callable=AsyncMock) as read):
            await self.backend.search(Search(
                scopes=[self.scope], query='q', mode='chunks',
                filters=SearchFilters(session_id='session', include_session_context=True)), 8)
        read.assert_not_awaited()

    @staticmethod
    def _empty_session_manager():
        class _EmptySM:
            is_available = True
            async def get_session(self, **_kwargs):
                return []
            async def get_session_context_entries(self, **_kwargs):
                return []
        return _EmptySM()

    async def test_extract_includes_unique_improve_stage_data_ids(self):
        user_with_id = SimpleNamespace(id=uuid4())
        doc, lesson, first, second = (str(uuid4()) for _ in range(4))
        stages = [
            SimpleNamespace(run=None),
            SimpleNamespace(run=SimpleNamespace(data_ids=[doc, lesson, lesson], pipeline_run_id='improve')),
            SimpleNamespace(run=SimpleNamespace(pipeline_run_id='finalize')),
        ]
        with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)),
              patch.object(self.backend, '_find_data', new_callable=AsyncMock, return_value=True) as find_data,
              patch('cognee.infrastructure.session.get_session_manager.get_session_manager', return_value=self._empty_session_manager()),
              patch('cognee.cognify', new_callable=AsyncMock) as cognify,
              patch('cognee.datasets.delete_data', new_callable=AsyncMock) as delete_data,
              patch('cognee.improve', new_callable=AsyncMock, return_value=SimpleNamespace(status='completed', stages=stages)) as improve):
            result = await self.backend.extract(Extract(scope=self.scope, mode='sessions', session_ids=[first, first, second]))
        self.assertEqual(result, {'touched_doc_ids': [first, second, doc, lesson], 'pipeline_run_id': 'improve'})
        improve.assert_awaited_once_with(dataset=self.dataset, user=user_with_id, session_ids=[first, second],
                                        run_in_background=False, review_conflicts=False)
        delete_data.assert_not_awaited()
        find_data.assert_not_awaited()
        cognify.assert_not_awaited()

    async def test_extract_documents_checks_existence_without_falling_back_to_sessions(self):
        user = SimpleNamespace(id=uuid4())
        doc = str(uuid4())
        completed = SimpleNamespace(data_ids=[doc], pipeline_run_id='cognify')
        with (patch.object(self.backend, '_dataset', return_value=(user, self.dataset)) as dataset,
              patch.object(self.backend, '_find_data', new_callable=AsyncMock, side_effect=[True, None]) as find_data,
              patch('cognee.cognify', new_callable=AsyncMock, return_value=completed) as cognify,
              patch('cognee.improve', new_callable=AsyncMock) as improve):
            payload = Extract(scope=self.scope, mode='documents', doc_ids=[doc, doc])
            result = await self.backend.extract(payload)
            self.assertEqual(result, {'touched_doc_ids': [doc], 'pipeline_run_id': 'cognify'})
            find_data.assert_awaited_once_with(user, self.dataset, doc)
            dataset.assert_awaited_once_with(self.scope, 'write', allow_provision=False)
            cognify.assert_awaited_once_with(datasets=[self.dataset], user=user, data_per_batch=1, run_in_background=False)
            with self.assertRaises(PolicyError) as missing:
                await self.backend.extract(payload)
            self.assertEqual((missing.exception.code, missing.exception.status), ('item_not_found', 404))
            self.assertEqual(cognify.await_count, 1)
            improve.assert_not_awaited()

    async def test_extract_conflict_review_mode_runs_only_conflict_stage_and_skips_watermarks(self):
        from cognee.exceptions import CogneeSystemError
        from cognee.infrastructure.llm.exceptions import LLMPaymentRequiredError
        from cognee.modules.improve.capabilities import GraphCapabilities
        from cognee.modules.improve.config import ImproveConfig
        from cognee.modules.improve.inputs import ImproveRunInputs
        from cognee.modules.improve.registry import DEFAULT_STAGES
        from cognee.modules.improve.result import ImproveResult, StageResult
        from cognee.modules.improve.stage import evaluate_gate
        from cognee.modules.pipelines.models import PipelineRunCompleted
        from pydantic import ValidationError

        user_with_id = SimpleNamespace(id=uuid4())
        run_id = uuid4()
        completed_run = PipelineRunCompleted(pipeline_run_id=run_id, pipeline_name='review_conflicts', dataset_id=self.dataset, dataset_name='ds')
        completed_result = ImproveResult(dataset_id=self.dataset, stages=[
            StageResult.skipped('persist_session_qa', 'no_session_ids'),
            StageResult(stage='review_conflicts', status='completed', counts={'entities_failed': 0, 'entities_skipped': 0}, run=completed_run),
            StageResult.skipped('global_context_index', 'turned_off'),
        ])
        with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)) as resolve_ds,
              patch.object(self.backend, '_snapshot_session_targets', new_callable=AsyncMock) as snap,
              patch.object(self.backend, '_verify_session_watermarks', new_callable=AsyncMock) as verify,
              patch('cognee.cognify', new_callable=AsyncMock) as cognify,
              patch('cognee.improve', new_callable=AsyncMock, return_value=completed_result) as improve):
            payload = Extract(scope=self.scope, doc_ids=None, mode='conflict_review')
            self.assertIsNone(payload.doc_ids)
            self.assertIsNone(payload.session_ids)
            reply = await self.backend.extract(payload)
        self.assertEqual(reply, {'touched_doc_ids': [], 'pipeline_run_id': str(run_id)})
        resolve_ds.assert_awaited_once_with(self.scope, 'write', allow_provision=False)
        improve.assert_awaited_once_with(
            dataset=self.dataset, user=user_with_id, session_ids=None,
            run_in_background=False, review_conflicts=True, build_global_context_index=False,
        )
        snap.assert_not_awaited()
        verify.assert_not_awaited()
        cognify.assert_not_awaited()

        # Legitimate no-new-facts run: top-level ImproveResult.status == 'completed', StageResult.status == 'already_completed'.
        noop_result = ImproveResult(dataset_id=self.dataset, stages=[
            StageResult.skipped('persist_session_qa', 'no_session_ids'),
            StageResult(stage='review_conflicts', status='already_completed', reason='no_new_facts'),
            StageResult.skipped('global_context_index', 'turned_off'),
        ])
        self.assertEqual(noop_result.status, 'completed')
        with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)),
              patch('cognee.improve', new_callable=AsyncMock, return_value=noop_result)):
            noop_reply = await self.backend.extract(Extract(scope=self.scope, mode='conflict_review'))
        self.assertEqual(noop_reply, {'touched_doc_ids': [], 'pipeline_run_id': None})

        # Partial entity failure (Stage 8 status=='completed' but entities_failed > 0) MUST fail closed with 503!
        partial_fail = ImproveResult(dataset_id=self.dataset, stages=[
            StageResult.skipped('persist_session_qa', 'no_session_ids'),
            StageResult(stage='review_conflicts', status='completed', counts={'entities_failed': 2, 'entities_skipped': 0}, run=completed_run),
            StageResult.skipped('global_context_index', 'turned_off'),
        ])
        self.assertEqual(partial_fail.status, 'completed')
        with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)),
              patch('cognee.improve', new_callable=AsyncMock, return_value=partial_fail)):
            with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as raised:
                await self.backend.extract(Extract(scope=self.scope, mode='conflict_review'))
            self.assertEqual(raised.exception.status, 503)

        # Gate-skipped Stage 8 (e.g. no_llm_configured / edge_evidence_disabled) MUST fail closed with 503!
        gated_skip = ImproveResult(dataset_id=self.dataset, stages=[
            StageResult.skipped('persist_session_qa', 'no_session_ids'),
            StageResult.skipped('review_conflicts', 'no_llm_configured'),
            StageResult.skipped('global_context_index', 'turned_off'),
        ])
        self.assertEqual(gated_skip.status, 'skipped')
        with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)),
              patch('cognee.improve', new_callable=AsyncMock, return_value=gated_skip)):
            with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as raised:
                await self.backend.extract(Extract(scope=self.scope, mode='conflict_review'))
            self.assertEqual(raised.exception.status, 503)

        # Errored Stage 8 fails closed with 503.
        errored_result = ImproveResult(dataset_id=self.dataset, stages=[
            StageResult.errored('review_conflicts', 'boom'),
        ])
        with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)),
              patch('cognee.improve', new_callable=AsyncMock, return_value=errored_result)):
            with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as raised:
                await self.backend.extract(Extract(scope=self.scope, mode='conflict_review'))
            self.assertEqual(raised.exception.status, 503)

        # Direct improve() exceptions (CogneeSystemError, LLMPaymentRequiredError, fatal-stage exception with improve_result) map to 503.
        from cognee.exceptions import CogneeValidationError
        from cognee.modules.users.exceptions import PermissionDeniedError

        fatal_exc = RuntimeError('fatal qa failure')
        fatal_exc.improve_result = errored_result
        for exc in (CogneeSystemError('system failure', log=False), LLMPaymentRequiredError('budget exhausted'), fatal_exc):
            with self.subTest(exc=type(exc).__name__):
                with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)),
                      patch('cognee.improve', new_callable=AsyncMock, side_effect=exc)):
                    with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as raised:
                        await self.backend.extract(Extract(scope=self.scope, mode='conflict_review'))
                    self.assertEqual(raised.exception.status, 503)

        # Auth/validation CogneeApiError preserve their HTTP status even when improve_result is attached.
        perm_with_result = PermissionDeniedError('no write permission')
        perm_with_result.improve_result = errored_result
        for exc, expected_code, expected_status in (
            (perm_with_result, 'dataset_access_required', 403),
            (CogneeValidationError('bad params', log=False), 'invalid_extract_request', 422),
        ):
            with self.subTest(preserved=type(exc).__name__):
                with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)),
                      patch('cognee.improve', new_callable=AsyncMock, side_effect=exc)):
                    with self.assertRaises(PolicyError) as raised:
                        await self.backend.extract(Extract(scope=self.scope, mode='conflict_review'))
                    self.assertEqual((raised.exception.code, raised.exception.status), (expected_code, expected_status))

        # Unexpected non-Cognee RuntimeError without improve_result stays unclassified for 500 handler; CancelledError propagates.
        for passthrough in (RuntimeError('unexpected wal bug'), asyncio.CancelledError()):
            with (patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)),
                  patch('cognee.improve', new_callable=AsyncMock, side_effect=passthrough)):
                with self.assertRaises(type(passthrough)):
                    await self.backend.extract(Extract(scope=self.scope, mode='conflict_review'))

        # S2-F5: explicit targets are required. Empty arrays check access without provisioning.
        for mode, field in (('documents', 'doc_ids'), ('sessions', 'session_ids'), ('tool_graph', 'session_ids')):
            for bad in ({'scope': self.scope, 'mode': mode}, {'scope': self.scope, 'mode': mode, field: None}):
                with self.assertRaises(ValidationError):
                    Extract(**bad)
            with patch.object(self.backend, '_dataset', return_value=(user_with_id, self.dataset)) as resolve_empty:
                empty_reply = await self.backend.extract(Extract(scope=self.scope, mode=mode, **{field: []}))
            self.assertEqual(empty_reply, {'touched_doc_ids': [], 'pipeline_run_id': None})
            resolve_empty.assert_awaited_once_with(self.scope, 'write', allow_provision=False)

        # Missing dataset in conflict_review raises 404 dataset_not_provisioned and NEVER auto-provisions.
        real_backend, _, _, _, session, grant = self.dataset_access(existing=None)
        with self.assertRaises(PolicyError) as missing_err:
            await real_backend.extract(Extract(scope=self.scope, mode='conflict_review'))
        self.assertEqual((missing_err.exception.code, missing_err.exception.status), ('dataset_not_provisioned', 404))
        session.add.assert_not_called()
        grant.assert_not_awaited()

        # Pin real Cognee 1.6.7 DEFAULT_STAGES gating:
        # 1) Hot path (session_ids=['s1'], review_conflicts=False) skips review_conflicts with 'turned_off'.
        # 2) Idle batch (session_ids=(), review_conflicts=True, build_global_context_index=False) skips
        #    all 7 session stages + global_context_index and opens ONLY review_conflicts!
        cfg = ImproveConfig(stages_disabled=['persist_agent_traces'])
        with patch('cognee.modules.improve.stages.llm_available', return_value=True):
            hot_inputs = ImproveRunInputs(
                user=user_with_id, dataset_id=self.dataset, dataset=SimpleNamespace(id=self.dataset),
                improve_operation_id=uuid4(), session_ids=('s1',), config=cfg,
                capabilities=GraphCapabilities.assume_supported(), feedback_alpha=0.1,
                build_global_context_index=True, build_truth_subspace=False, review_conflicts=False,
            )
            hot_gates = {st.name: evaluate_gate(st, hot_inputs) for st in DEFAULT_STAGES}
            self.assertEqual(hot_gates['review_conflicts'], 'turned_off')
            self.assertIsNone(hot_gates['persist_session_qa'])
            self.assertIsNone(hot_gates['distill_sessions'])
            self.assertIsNone(hot_gates['global_context_index'])

            idle_inputs = ImproveRunInputs(
                user=user_with_id, dataset_id=self.dataset, dataset=SimpleNamespace(id=self.dataset),
                improve_operation_id=uuid4(), session_ids=(), config=cfg,
                capabilities=GraphCapabilities.assume_supported(), feedback_alpha=0.1,
                build_global_context_index=False, build_truth_subspace=False, review_conflicts=True,
            )
            idle_gates = {st.name: evaluate_gate(st, idle_inputs) for st in DEFAULT_STAGES}
            open_stages = [name for name, reason in idle_gates.items() if reason is None]
            self.assertEqual(open_stages, ['review_conflicts'])
            self.assertEqual(idle_gates['global_context_index'], 'turned_off')
            for sess_stage in ('feedback_weights', 'persist_session_qa', 'extract_agent_context',
                               'distill_sessions', 'update_user_preferences', 'build_truth_subspace'):
                self.assertEqual(idle_gates[sess_stage], 'no_session_ids')

    async def test_ingest_durable_idempotency_across_restarts_qa_and_trace(self):
        import tempfile
        from cognee.infrastructure.databases.cache.sql.SqlCacheAdapter import SqlCacheAdapter
        from cognee.infrastructure.session.session_manager import SessionManager
        from cognee.memory import QAEntry, TraceEntry
        from engines.cognee.engine_api import SourceMeta

        with tempfile.TemporaryDirectory() as tmpdir:
            adapter = SqlCacheAdapter(f'sqlite+aiosqlite:///{tmpdir}/idem_cache.db')
            sm = SessionManager(cache_engine=adapter)
            user_with_id = SimpleNamespace(id=uuid4())
            remember_calls = []

            async def real_session_remember(entry, dataset_id, user, session_id, node_set=None):
                remember_calls.append(entry)
                if isinstance(entry, QAEntry):
                    eid = await sm.add_qa(user_id=str(user.id), question=entry.question, context=entry.context,
                                          answer=entry.answer, session_id=session_id)
                else:
                    assert isinstance(entry, TraceEntry)
                    eid = await sm.add_agent_trace_step(
                        user_id=str(user.id), session_id=session_id, origin_function=entry.origin_function,
                        status=entry.status, memory_query=entry.memory_query, memory_context=entry.memory_context,
                        method_params=entry.method_params, method_return_value=entry.method_return_value,
                        error_message=entry.error_message, generate_feedback_with_llm=False,
                    )
                return SimpleNamespace(status='session_stored', entry_id=eid)

            big_params = {f'k{i:02d}': f'v{i:02d}' for i in range(25)}
            try:
                with (patch.object(self.backend, '_dataset', new_callable=AsyncMock, return_value=(user_with_id, self.dataset)),
                      patch('cognee.infrastructure.session.get_session_manager.get_session_manager', return_value=sm),
                      patch('cognee.remember', side_effect=real_session_remember)):
                    # 1. QA durable idempotency (3x replay -> 1 row in real SqlCacheAdapter).
                    qa_payload = Ingest(
                        scope=self.scope, kind='capture_qa', idempotency_key='idem-qa-1',
                        content={'question': 'Q1', 'answer': 'A1', 'context': {'date': '2026-11-28'}},
                        source_meta=SourceMeta(session_id='sess-idem'),
                    )
                    qa_res = [await self.backend.ingest(qa_payload, dict(qa_payload.content)) for _ in range(3)]
                    self.assertEqual(len({r['entry_id'] for r in qa_res}), 1)
                    self.assertEqual([r.get('deduplicated', False) for r in qa_res], [False, True, True])
                    qa_id = qa_res[0]['entry_id']

                    # 2. Trace with 25 top-level method_params keys (exceeds MAX_TRACE_CONTAINER_ITEMS=20)
                    # AND a 1,560-char escaped multi-line JSON memory_context (exceeds MAX_SERIALIZED_VALUE_LENGTH=1000):
                    # serialized JSON length stays <= 1000 so Cognee truncate_text NEVER truncates the marker!
                    from engines.cognee.engine_api import _extract_capture_marker
                    escaped_ctx = ('{"line":"a\\\\b\\n\\"quoted\\""}\n' * 60)
                    self.assertGreaterEqual(len(escaped_ctx), 1540)
                    trace_payload = Ingest(
                        scope=self.scope, kind='capture_trace', idempotency_key='idem-trace-25',
                        content={'origin_function': 'BigTool', 'method_params': dict(big_params),
                                 'memory_context': escaped_ctx, 'generate_feedback_with_llm': False},
                        source_meta=SourceMeta(session_id='sess-idem'),
                    )
                    tr_res = [await self.backend.ingest(trace_payload, dict(trace_payload.content)) for _ in range(3)]
                    self.assertEqual(len({r['entry_id'] for r in tr_res}), 1)
                    self.assertEqual([r.get('deduplicated', False) for r in tr_res], [False, True, True])
                    trace_id = tr_res[0]['entry_id']
                    stored_traces = await sm.get_agent_trace_session(user_id=str(user_with_id.id), session_id='sess-idem')
                    self.assertEqual(len(stored_traces), 1)
                    self.assertNotIn('_memlane_capture', stored_traces[0].method_params)
                    self.assertEqual(len(stored_traces[0].method_params), 20)
                    self.assertLessEqual(len(stored_traces[0].memory_context), 1000)
                    self.assertIsNotNone(_extract_capture_marker(stored_traces[0].memory_context))

                    # 3. Same idempotency_key in a DIFFERENT session stores a separate entry (no cross-session collision).
                    other_sess_trace = Ingest(
                        scope=self.scope, kind='capture_trace', idempotency_key='idem-trace-25',
                        content={'origin_function': 'BigTool', 'method_params': dict(big_params), 'generate_feedback_with_llm': False},
                        source_meta=SourceMeta(session_id='sess-other'),
                    )
                    other_res = await self.backend.ingest(other_sess_trace, dict(other_sess_trace.content))
                    self.assertFalse(other_res.get('deduplicated', False))
                    self.assertNotEqual(other_res['entry_id'], trace_id)
                    self.assertEqual(len(remember_calls), 3)

                    # 4. Simulated runner restart (fresh FastAPI app + empty in-memory receipts):
                    # BOTH QA and 25-key trace replay deduplicate and reject changed payloads with 409!
                    fresh_app = FastAPI()
                    handoff = ModelHandoffController(factory=dict, background=lambda: ())
                    install_engine_api(fresh_app, handoff=handoff, store_path='/isolated/store', token='local-secret', backend=self.backend)
                    async with httpx.AsyncClient(transport=httpx.ASGITransport(fresh_app), base_url='http://runner/internal/v1/',
                                                 headers={'Authorization': 'Bearer local-secret'}) as client:
                        qa_replay = await client.post('ingest', json={
                            'scope': self.scope.model_dump(), 'kind': 'capture_qa', 'idempotency_key': 'idem-qa-1',
                            'content': {'question': 'Q1', 'answer': 'A1', 'context': {'date': '2026-11-28'}},
                            'source_meta': {'session_id': 'sess-idem'},
                        })
                        self.assertEqual((qa_replay.status_code, qa_replay.json()['entry_id'], qa_replay.json()['deduplicated']),
                                         (200, qa_id, True))

                        tr_replay = await client.post('ingest', json={
                            'scope': self.scope.model_dump(), 'kind': 'capture_trace', 'idempotency_key': 'idem-trace-25',
                            'content': {'origin_function': 'BigTool', 'method_params': dict(big_params),
                                        'memory_context': escaped_ctx, 'generate_feedback_with_llm': False},
                            'source_meta': {'session_id': 'sess-idem'},
                        })
                        self.assertEqual((tr_replay.status_code, tr_replay.json()['entry_id'], tr_replay.json()['deduplicated']),
                                         (200, trace_id, True))

                        tr_conflict = await client.post('ingest', json={
                            'scope': self.scope.model_dump(), 'kind': 'capture_trace', 'idempotency_key': 'idem-trace-25',
                            'content': {'origin_function': 'BigTool', 'method_params': {**big_params, 'k00': 'CHANGED'},
                                        'memory_context': escaped_ctx, 'generate_feedback_with_llm': False},
                            'source_meta': {'session_id': 'sess-idem'},
                        })
                        self.assertEqual((tr_conflict.status_code, tr_conflict.json()['detail']), (409, 'idempotency_key_conflict'))

                        # Cross-session same key in-memory on the fresh HTTP app also stays isolated.
                        cross_sess = await client.post('ingest', json={
                            'scope': self.scope.model_dump(), 'kind': 'capture_trace', 'idempotency_key': 'idem-trace-25',
                            'content': {'origin_function': 'BigTool', 'method_params': {'k00': 'different'},
                                        'generate_feedback_with_llm': False},
                            'source_meta': {'session_id': 'sess-third'},
                        })
                        self.assertEqual(cross_sess.status_code, 200)
                        self.assertFalse(cross_sess.json()['deduplicated'])
                    self.assertEqual(len(remember_calls), 4)
            finally:
                await adapter.engine.dispose()

    async def test_ingest_ten_plus_traces_invokes_zero_llm_while_improve_retains_extract_agent_context(self):
        import tempfile
        from cognee.context_global_variables import llm_config as llm_ctx
        from cognee.infrastructure.databases.cache.sql.SqlCacheAdapter import SqlCacheAdapter
        from cognee.infrastructure.session.session_manager import SessionManager
        from cognee.modules.improve.stages import ExtractAgentContextStage
        from engines.cognee.engine_api import SourceMeta
        from engines.cognee.llm_config import native_llm_configuration

        with tempfile.TemporaryDirectory() as tmpdir:
            adapter = SqlCacheAdapter(f'sqlite+aiosqlite:///{tmpdir}/trace_zero_llm.db')
            sm = SessionManager(cache_engine=adapter)
            user_with_id = SimpleNamespace(id=uuid4())

            try:
                for provider_name, cfg in (
                    ('openai', native_llm_configuration({'LLM_PROVIDER': 'openai', 'LLM_API_KEY': 'sk-live-test'})),
                    ('ollama', native_llm_configuration({
                        'LLM_PROVIDER': 'ollama', 'LLM_MODEL': 'ollama_chat/qwen2.5',
                        'LLM_ENDPOINT': 'http://127.0.0.1:11434/v1', 'LLM_API_KEY': 'ollama',
                    })),
                ):
                    with self.subTest(provider=provider_name):
                        tok = llm_ctx.set(cfg)
                        try:
                            with (patch.dict(os.environ, {'CACHING': 'true', 'AUTO_FEEDBACK': 'true'}, clear=False),
                                  patch.object(self.backend, '_dataset', new_callable=AsyncMock, return_value=(user_with_id, self.dataset)),
                                  patch('cognee.infrastructure.session.get_session_manager.get_session_manager', return_value=sm),
                                  patch('cognee.api.v1.remember.remember._resolve_entry_dataset',
                                        new_callable=AsyncMock,
                                        return_value=(user_with_id, SimpleNamespace(id=self.dataset, name='project'), True)),
                                  patch('cognee.modules.session_lifecycle.metrics.ensure_and_touch_session',
                                        new_callable=AsyncMock),
                                  patch('cognee.infrastructure.llm.LLMGateway.LLMGateway.acreate_structured_output',
                                        new_callable=AsyncMock, side_effect=AssertionError('LLM invoked during fast trace ingest!')) as llm_call):
                                for i in range(12):
                                    payload = Ingest(
                                        scope=self.scope, kind='capture_trace', idempotency_key=f'tr-{provider_name}-{i}',
                                        content={'origin_function': 'Read', 'status': 'success',
                                                 'method_params': {'idx': i}, 'generate_feedback_with_llm': False},
                                        source_meta=SourceMeta(session_id=f'sess-12-{provider_name}'),
                                    )
                                    res = await self.backend.ingest(payload, dict(payload.content))
                                    self.assertTrue(res['entry_id'])
                                llm_call.assert_not_awaited()
                                # Outside ingest(), explicit improve()'s ExtractAgentContextStage gate stays open!
                                self.assertIsNone(ExtractAgentContextStage().gate(SimpleNamespace()))
                        finally:
                            llm_ctx.reset(tok)
            finally:
                await adapter.engine.dispose()

    async def test_extract_dual_watermark_convergence_and_half_completed_recovery(self):
        user_with_id = SimpleNamespace(id=uuid4())
        entry1, entry_late = SimpleNamespace(id='ctx-1'), SimpleNamespace(id='ctx-late')
        state = {'qa_wm': 2, 'distilled': set(), 'ctx_rows': [entry1], 'ctx_err': False, 'fail_sid': None}

        class FakeWatermarkSM:
            is_available = True
            async def get_session(self, user_id, session_id, formatted=False):
                if session_id == state['fail_sid']:
                    raise RuntimeError('cache busy')
                return [SimpleNamespace(question='q1', answer='a1'), SimpleNamespace(question='q2', answer='a2')]
            async def get_session_context_entries(self, user_id, session_id, raise_on_error=False):
                if state['ctx_err']:
                    if raise_on_error:
                        raise RuntimeError('context cache unreadable')
                    return []
                return list(state['ctx_rows'])

        fake_sm = FakeWatermarkSM()
        fake_wm = SimpleNamespace(read_count=AsyncMock(side_effect=lambda *_: state['qa_wm']))
        with (patch.object(self.backend, '_dataset', new_callable=AsyncMock, return_value=(user_with_id, self.dataset)),
              patch('cognee.infrastructure.session.get_session_manager.get_session_manager', return_value=fake_sm),
              patch('cognee.infrastructure.session.session_persist_watermark.SESSION_PERSIST_WATERMARK', fake_wm),
              patch('cognee.infrastructure.session.session_context_builder.coerce_active_context_entries', side_effect=lambda rows: rows),
              patch('cognee.modules.session_distillation.distill.is_entry_distillable', return_value=True),
              patch('cognee.infrastructure.session.session_persist_watermark.get_distilled_entry_ids',
                    new_callable=AsyncMock, side_effect=lambda *_: set(state['distilled']))):
            # 1. QA watermark flat (2/2) while distill watermark missing pre-run ctx-1 -> 503.
            with patch('cognee.improve', new_callable=AsyncMock, return_value=SimpleNamespace(status='completed', stages=[])):
                with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as caught:
                    await self.backend.extract(Extract(scope=self.scope, mode='sessions', session_ids=['sess-half']))
                self.assertEqual(caught.exception.status, 503)

            # 2. Stage 4 generates a new distillable entry (pre-run had none), while Stage 5 fails open
            # leaving it undistilled -> MUST fail closed with 503; succeeds only once distilled!
            state['ctx_rows'] = []
            state['distilled'] = set()

            async def improve_stage4_adds_but_stage5_fails_open(**_kwargs):
                state['ctx_rows'].append(entry_late)
                return SimpleNamespace(status='completed', stages=[])

            with patch('cognee.improve', side_effect=improve_stage4_adds_but_stage5_fails_open):
                with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as caught_s4:
                    await self.backend.extract(Extract(scope=self.scope, mode='sessions', session_ids=['sess-half']))
                self.assertEqual(caught_s4.exception.status, 503)

            async def improve_seals_all(**_kwargs):
                state['distilled'].add('ctx-late')
                return SimpleNamespace(status='completed', stages=[])

            with patch('cognee.improve', side_effect=improve_seals_all):
                ok = await self.backend.extract(Extract(scope=self.scope, mode='sessions', session_ids=['sess-half']))
            self.assertEqual(ok['touched_doc_ids'], ['sess-half'])

            # 3. Cache read failure during verification MUST fail closed with 503 (raise_on_error=True), never fail-open 200!
            async def improve_then_break_cache(**_kwargs):
                state['ctx_err'] = True
                return SimpleNamespace(status='completed', stages=[])

            state['ctx_rows'] = [entry1]
            state['distilled'] = {'ctx-1'}
            with patch('cognee.improve', side_effect=improve_then_break_cache):
                with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as caught_err:
                    await self.backend.extract(Extract(scope=self.scope, mode='sessions', session_ids=['sess-half']))
                self.assertEqual(caught_err.exception.status, 503)

            # 4. Single-session snapshot error preserves sibling session targets and fails closed with 503.
            state['ctx_err'] = False
            state['fail_sid'] = 'sess-bad'
            qa_targets, _, read_errors = await self.backend._snapshot_session_targets(user_with_id, ['sess-ok', 'sess-bad'])
            self.assertEqual(qa_targets, {'sess-ok': 2})
            self.assertEqual(read_errors, {'sess-bad'})
            with patch('cognee.improve', new_callable=AsyncMock, return_value=SimpleNamespace(status='completed', stages=[])):
                with self.assertRaisesRegex(PolicyError, 'official_extract_failed'):
                    await self.backend.extract(Extract(scope=self.scope, mode='sessions', session_ids=['sess-ok', 'sess-bad']))

            # 5. Silent persist_session_qa failure (qa_wm < pre_qa_count despite completed status) -> 503.
            state['fail_sid'] = None
            state['qa_wm'] = 1
            with patch('cognee.improve', new_callable=AsyncMock, return_value=SimpleNamespace(status='completed', stages=[])):
                with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as caught2:
                    await self.backend.extract(Extract(scope=self.scope, mode='sessions', session_ids=['sess-half']))
                self.assertEqual(caught2.exception.status, 503)

        # 6. Unavailable session manager (sm is None) MUST fail closed with 503, never fail-open 200!
        with (patch.object(self.backend, '_dataset', new_callable=AsyncMock, return_value=(user_with_id, self.dataset)),
              patch('cognee.infrastructure.session.get_session_manager.get_session_manager',
                    return_value=SimpleNamespace(is_available=False)),
              patch('cognee.improve', new_callable=AsyncMock, return_value=SimpleNamespace(status='completed', stages=[]))):
            with self.assertRaisesRegex(PolicyError, 'official_extract_failed') as caught_unavail:
                await self.backend.extract(Extract(scope=self.scope, mode='sessions', session_ids=['sess-half']))
            self.assertEqual(caught_unavail.exception.status, 503)

    async def test_graph_uses_official_visualizer_compact_accumulator_and_color_maps(self):
        long_desc = 'D' * 500
        nodes_data = [
            ('ent-1', {
                'name': 'Gateway', 'type': 'Entity', 'entity_type': 'Service',
                'description': long_desc, 'document_id': 'doc-1', 'text': 'HUGE_TEXT' * 500,
                'belongs_to_set': ['backend'],
            }),
            ('ent-1', {'name': 'Gateway', 'type': 'Entity', 'entity_type': 'Service'}),
            ('ent-2', {'name': 'SQLite', 'type': 'Entity', 'entity_type': 'Database', 'data_id': 'data-2'}),
            ('chunk-1', {'name': 'chunk-1', 'type': 'DocumentChunk', 'text': 'RAW_CHUNK_BODY' * 200}),
        ]
        edges_data = [
            ('ent-1', 'ent-2', 'uses', {}),
            ('ent-1', 'missing-node', 'dangling', {}),
            ('chunk-1', 'ent-1', 'contains', {}),
        ]
        with patch('cognee.api.v1.visualize.visualize.fetch_visualization_data',
                   new_callable=AsyncMock, return_value=((nodes_data, edges_data), {'total_nodes': 3})) as fetch_vis:
            reply = await self.backend.graph(str(self.dataset), '  gateway  ')
        fetch_vis.assert_awaited_once_with(
            user=self.user, dataset=self.dataset, query='gateway', max_nodes=500, include_session_events=False)
        node_ids = [n['id'] for n in reply['nodes']]
        self.assertEqual(len(node_ids), len(set(node_ids)))
        self.assertIn('ent-1', node_ids)
        self.assertIn('ent-2', node_ids)
        ent1 = next(n for n in reply['nodes'] if n['id'] == 'ent-1')
        self.assertEqual(ent1['label'], 'Gateway')
        self.assertEqual(ent1['properties']['stage'], 'entity')
        self.assertEqual(ent1['properties']['document_id'], 'doc-1')
        self.assertEqual(len(ent1['properties']['description']), 400)
        self.assertNotIn('text', ent1['properties'])
        self.assertIn('importance', ent1['properties'])
        edge_pairs = {(e['source'], e['target']) for e in reply['edges']}
        self.assertIn(('ent-1', 'ent-2'), edge_pairs)
        self.assertNotIn(('ent-1', 'missing-node'), edge_pairs)
        uses_edge = next(e for e in reply['edges'] if e['source'] == 'ent-1' and e['target'] == 'ent-2')
        self.assertEqual(uses_edge['properties']['edge_class'], 'semantic')
        self.assertIsInstance(reply['color_maps'], dict)
        self.assertTrue(reply['color_maps'])

    async def test_session_extraction_rejects_missing_expected_trace_before_improve(self):
        request = Extract(scope=self.scope, mode='sessions', session_ids=['s'], expected_entry_ids=['qa', 'expired-trace'])
        with (patch.object(CogneeBackend, '_session_qa_ids', new_callable=AsyncMock, return_value={'s': ['qa']}),
              patch('engines.cognee.engine_api.session_trace_state', new_callable=AsyncMock, return_value=([], 0)),
              patch('cognee.improve', new_callable=AsyncMock) as improve):
            with self.assertRaisesRegex(PolicyError, 'session_materials_expired'):
                await self.backend.extract(request)
        improve.assert_not_awaited()

    async def test_session_extraction_reports_only_sealed_expected_trace_prefix(self):
        from cognee.infrastructure.session.session_persist_watermark import StateRowWatermark

        request = Extract(scope=self.scope, mode='sessions', session_ids=['s'],
                          expected_entry_ids=['qa', 'paired', 'unsealed'])
        with (patch.object(CogneeBackend, '_session_qa_ids', new_callable=AsyncMock, return_value={'s': ['qa']}),
              patch.object(CogneeBackend, '_session_manager_for', return_value=('u', object())),
              patch.object(self.backend, '_snapshot_session_targets', new_callable=AsyncMock, return_value=({}, {}, set())),
              patch.object(self.backend, '_verify_session_watermarks', new_callable=AsyncMock),
              patch.object(StateRowWatermark, 'read_count', new_callable=AsyncMock, return_value=1),
              patch('engines.cognee.engine_api.session_trace_state', new_callable=AsyncMock,
                    side_effect=[(['paired', 'unsealed'], 0), (['paired', 'unsealed', 'late'], 1)]),
              patch('cognee.improve', new_callable=AsyncMock, return_value=SimpleNamespace(status='completed', stages=[]))):
            result = await self.backend.extract(request)
        self.assertEqual(result['covered_entry_ids'], ['paired', 'qa'])

    async def test_delete_session_cache_allows_missing_but_rejects_other_dataset(self):
        user = SimpleNamespace(id=uuid4())
        payload = SessionCacheDelete(scope=self.scope, session_id='s')
        from cognee.modules.session_lifecycle import metrics

        with (patch.object(self.backend, '_dataset', return_value=(user, self.dataset)),
              patch.object(metrics, 'get_session_row', new_callable=AsyncMock,
                    side_effect=[None, SimpleNamespace(dataset_id=uuid4())]),
              patch('cognee.api.v1.session.session.delete_session', new_callable=AsyncMock, return_value=False) as erase):
            await self.backend.delete_session_cache(payload)
            with self.assertRaisesRegex(PolicyError, 'session_cache_scope_unverified'):
                await self.backend.delete_session_cache(payload)
        erase.assert_awaited_once_with('s', user=user)

    async def test_improve_error_code_separates_context_schema_rate_and_timeout(self):
        cases = [
            (type('ContextWindowExceededError', (RuntimeError,), {})(), 'model_context_window_exceeded', 422),
            (type('ValidationError', (RuntimeError,), {})(), 'schema_validation_failed', 422),
            (SimpleNamespace(status_code=429), 'rate_or_quota_limit', 429),
            (TimeoutError(), 'provider_timeout', 504),
        ]
        for error, code, status in cases:
            if not isinstance(error, BaseException):
                rate = RuntimeError()
                rate.status_code = error.status_code
                error = rate
            wrapped = RuntimeError('opaque wrapper')
            wrapped.__cause__ = error
            stage = SimpleNamespace(status='errored', exception=None)
            for stages in ([], [stage], [stage, stage],
                           [SimpleNamespace(status='errored', counts={'sessions_failed': 2})]):
                wrapped.improve_result = SimpleNamespace(stages=stages)
                with self.subTest(code=code, stages=stages), self.assertRaises(PolicyError) as raised:
                    await self.backend._run_official_extraction(AsyncMock(side_effect=wrapped))
                self.assertEqual((raised.exception.code, raised.exception.status), (code, status))
                self.assertEqual(raised.exception.bridge_request_id, '')

    async def test_tool_graph_unknown_scope_proof_requires_prefix_and_watermark(self):
        from engines.cognee.tool_graph import trace_prefix

        reviewed = [
            {'session_id': 's', 'total': 1, 'prefix': trace_prefix(['a'])},
            {'session_id': 's', 'total': 1, 'prefix': trace_prefix(['other'])},
            {'session_id': 's', 'total': 2, 'prefix': trace_prefix(['a', 'b'])},
        ]
        with (patch('engines.cognee.engine_api.session_in_dataset', new_callable=AsyncMock, return_value=True),
              patch('engines.cognee.engine_api.session_trace_state', new_callable=AsyncMock, return_value=(['a', 'b'], 1))):
            reply = await self.backend.preview_tool_graph(ToolGraphPreview(scope=self.scope, session_ids=['s'], reviewed_scope=reviewed))
        self.assertEqual(reply['covered_reviewed'], [{**reviewed[0], 'persisted': 0}])
        self.assertEqual(reply['sessions'][0]['pending'], 1)

    async def test_coverage_reconciliation_refuses_distillation_inferences_without_waiting(self):
        from cognee.infrastructure.session.session_persist_watermark import distill_watermark

        user = SimpleNamespace(id=uuid4())
        distilled = distill_watermark(self.dataset)
        request = Extract(scope=self.scope, mode='sessions', session_ids=['s'], expected_entry_ids=['receipt'])
        for scenario in ('no_proposed_lesson', 'writer_failed_after_watermark', 'new_source_on_old_lesson'):
            with self.subTest(scenario=scenario):
                rows = [
                    {'id': distilled.state_id, distilled.field: ['lesson']},
                    {'id': 'lesson', 'kind': 'context', 'source_trace_ids': ['receipt']},
                ]
                manager = SimpleNamespace(is_available=True, get_session_context_entries=AsyncMock(return_value=rows))
                with (patch.object(self.backend, '_dataset', return_value=(user, self.dataset)) as authorize,
                      patch('cognee.infrastructure.session.get_session_manager.get_session_manager', return_value=manager) as get_manager):
                    async with self.backend._dataset_lock(self.dataset), self.backend._session_lock(str(user.id), 's'):
                        self.assertEqual(await asyncio.wait_for(self.backend.confirm_session_entry_coverage(request), 2), [])
                authorize.assert_awaited_once_with(self.scope, 'write', allow_provision=False)
                get_manager.assert_not_called()
                manager.get_session_context_entries.assert_not_awaited()

    async def test_tool_graph_captures_only_reviewed_snapshot_while_ingest_continues(self):
        from datetime import datetime, timedelta, timezone
        from tempfile import TemporaryDirectory

        from cognee.infrastructure.databases.cache.sql.SqlCacheAdapter import SqlCacheAdapter
        from cognee.infrastructure.session.session_manager import SessionManager
        from cognee.infrastructure.session.session_persist_watermark import TRACE_PERSIST_WATERMARK
        from cognee.memory import QAEntry
        from cognee.modules.pipelines.exceptions import AfterRunHookError
        from cognee.modules.pipelines.models import PipelineRunCompleted, PipelineRunErrored
        from engines.cognee.tool_graph import session_trace_state, trace_prefix

        user = SimpleNamespace(id=uuid4())
        uid = str(user.id)
        sid = 'active'
        clock = datetime.now(timezone.utc)
        async def remember(entry, dataset_id, user, session_id, node_set=None):
            if isinstance(entry, QAEntry):
                entry_id = await manager.add_qa(user_id=uid, session_id=session_id, question=entry.question,
                                                answer=entry.answer, context=entry.context)
            else:
                entry_id = await manager.add_agent_trace_step(
                    user_id=uid, session_id=session_id, origin_function=entry.origin_function, status=entry.status,
                    method_return_value=entry.method_return_value, memory_context=entry.memory_context,
                    generate_feedback_with_llm=False)
            return SimpleNamespace(status='session_stored', entry_id=entry_id)

        async def capture(kind, key, content, session=sid):
            return await self.backend.ingest(
                Ingest(scope=self.scope, kind=kind, idempotency_key=key, content=content,
                       source_meta=SourceMeta(session_id=session)), content)

        async def trace(key):
            return (await capture('capture_trace', key, {
                'origin_function': 'tool', 'status': 'success', 'method_return_value': key,
            }))['entry_id']

        for scenario in ('append', 'expired_before_snapshot', 'expired_during_build', 'watermark_lost',
                         'after_run_hook_failed', 'write_access_revoked', 'empty_add', 'failed_add',
                         'missing_cognify', 'failed_cognify'):
            with self.subTest(scenario=scenario), TemporaryDirectory() as tmpdir:
                adapter = SqlCacheAdapter(f'sqlite+aiosqlite:///{tmpdir}/trace.db', session_ttl_seconds=600)
                manager = SessionManager(cache_engine=adapter)
                entered, release = asyncio.Event(), asyncio.Event()
                task = deletion = document = None
                graph_run = dict(dataset_id=self.dataset, dataset_name='dataset', pipeline_run_id=uuid4())

                async def stage(*args, **kwargs):
                    entered.set()
                    await release.wait()
                    if scenario == 'failed_add':
                        return PipelineRunErrored(**graph_run)
                    return SimpleNamespace(data_ids=[] if scenario == 'empty_add' else ['added-data'])

                try:
                    with (patch.object(adapter, '_now', side_effect=lambda: clock),
                          patch.object(self.backend, '_dataset', return_value=(user, self.dataset)) as authorize,
                          patch('cognee.infrastructure.session.get_session_manager.get_session_manager', return_value=manager),
                          patch('cognee.infrastructure.session.session_manager.index_session_qa'),
                          patch('cognee.infrastructure.session.session_manager.record_session_activity'),
                          patch('engines.cognee.tool_graph.session_in_dataset', return_value=True),
                          patch('engines.cognee.engine_api.session_in_dataset', return_value=True),
                          patch('cognee.remember', side_effect=remember),
                          patch('cognee.api.v1.session.session.delete_session') as erase,
                          patch('cognee.add', side_effect=stage) as add,
                          patch('cognee.cognify', return_value={self.dataset: PipelineRunCompleted(**graph_run)}) as cognify):
                        a, b = await trace('reviewed-a'), await trace('reviewed-b')
                        reviewed = {'session_id': sid, 'total': 2, 'prefix': trace_prefix([a, b])}
                        if scenario == 'watermark_lost':
                            reviewed['persisted'] = 1
                        request = Extract(scope=self.scope, mode='tool_graph', session_ids=[sid], tool_graph_scope=[reviewed])
                        if scenario == 'write_access_revoked':
                            async with self.backend._dataset_lock(self.dataset):
                                authorize.reset_mock()
                                task = asyncio.create_task(self.backend.extract(request))
                                await asyncio.sleep(0)
                                authorize.assert_not_awaited()
                                authorize.side_effect = PolicyError('dataset_access_required', 403)
                            with self.assertRaisesRegex(PolicyError, 'dataset_access_required'):
                                await task
                            add.assert_not_awaited()
                            self.assertEqual(await TRACE_PERSIST_WATERMARK.read_count(manager, uid, sid), 0)
                            continue
                        if scenario == 'expired_before_snapshot':
                            clock += timedelta(seconds=601)
                            await trace('replacement-c')
                            await trace('replacement-d')
                        if scenario in ('expired_before_snapshot', 'watermark_lost'):
                            with self.assertRaisesRegex(PolicyError, 'tool_graph_source_changed'):
                                await self.backend.extract(request)
                            add.assert_not_awaited()
                            continue
                        if scenario in ('empty_add', 'failed_add', 'missing_cognify', 'failed_cognify'):
                            if scenario == 'missing_cognify':
                                cognify.return_value = {}
                            elif scenario == 'failed_cognify':
                                cognify.return_value = {self.dataset: PipelineRunErrored(**graph_run)}
                            release.set()
                            with self.assertRaisesRegex(PolicyError, 'official_tool_graph_failed'):
                                await self.backend.extract(request)
                            if scenario in ('empty_add', 'failed_add'):
                                cognify.assert_not_awaited()
                            self.assertEqual(await TRACE_PERSIST_WATERMARK.read_count(manager, uid, sid), 0)
                            continue

                        task = asyncio.create_task(self.backend.extract(request))
                        await asyncio.wait_for(entered.wait(), 3)
                        if scenario == 'expired_during_build':
                            clock += timedelta(seconds=601)
                        late = await asyncio.wait_for(trace('replacement-c'), 3)
                        same, replay = await asyncio.wait_for(asyncio.gather(
                            capture('capture_qa', 'same-qa', {'question': 'new question', 'answer': 'new answer'}),
                            capture('capture_qa', 'same-qa', {'question': 'new question', 'answer': 'new answer'}),
                        ), 3)
                        self.assertEqual(same['entry_id'], replay['entry_id'])
                        self.assertEqual(len(await manager.get_session(user_id=uid, session_id=sid, formatted=False)), 1)
                        self.assertFalse(task.done())
                        if scenario == 'expired_during_build':
                            last = await asyncio.wait_for(trace('replacement-d'), 3)
                        elif scenario == 'append':
                            deletion = asyncio.create_task(self.backend.delete_session_cache(
                                SessionCacheDelete(scope=self.scope, session_id=sid)))
                            document = asyncio.create_task(capture('document', 'new-document', 'outside graph'))
                            await asyncio.sleep(0)
                            erase.assert_not_awaited()
                            self.assertFalse(deletion.done())
                            self.assertFalse(document.done())
                            add.assert_awaited_once()
                        elif scenario == 'after_run_hook_failed':
                            cognify.side_effect = AfterRunHookError([(self.dataset, 'dataset', 'compaction failed')])
                        release.set()
                        if scenario == 'expired_during_build':
                            with self.assertRaisesRegex(PolicyError, 'official_tool_graph_unverified'):
                                await task
                            self.assertEqual(await session_trace_state(user, sid), ([late, last], 0))
                        elif scenario == 'after_run_hook_failed':
                            with self.assertRaises(AfterRunHookError):
                                await task
                            self.assertEqual(await session_trace_state(user, sid), ([a, b, late], 2))
                        else:
                            self.assertEqual(await task, {'touched_doc_ids': [sid],
                                                          'pipeline_run_id': str(graph_run['pipeline_run_id'])})
                            self.assertEqual(await TRACE_PERSIST_WATERMARK.read_count(manager, uid, sid), 2)
                            self.assertEqual(await session_trace_state(user, sid), ([a, b, late], 2))
                            await deletion
                            erase.assert_awaited_once_with(sid, user=user)
                            self.assertEqual((await document)['document_id'], 'added-data')
                        self.assertEqual(add.await_count, 2 if document is not None else 1)
                        text = add.await_args_list[0].args[0]
                        self.assertIn('reviewed-a', text)
                        self.assertIn('reviewed-b', text)
                        self.assertNotIn('replacement', text)
                        self.assertNotIn('new answer', text)
                        cognify.assert_awaited_once_with(datasets=[self.dataset], user=user)
                finally:
                    for background in (task, deletion, document):
                        if background is not None:
                            if not background.done():
                                background.cancel()
                            await asyncio.gather(background, return_exceptions=True)
                    await adapter.engine.dispose()

    async def test_preview_tool_graph_uses_only_pending_sessions_in_dataset(self):
        from engines.cognee.tool_graph import trace_prefix

        with (patch('engines.cognee.engine_api.session_in_dataset', new_callable=AsyncMock,
                    side_effect=[True, True, False]),
              patch('engines.cognee.engine_api.session_trace_state', new_callable=AsyncMock,
                    side_effect=[(['a', 'b', 'c'], 1), (['done'], 1)]) as read):
            reply = await self.backend.preview_tool_graph(ToolGraphPreview(
                scope=self.scope, session_ids=['s-new', 's-done', 'other-project', '']))
        self.assertEqual([call.args[1] for call in read.await_args_list], ['s-new', 's-done'])
        self.assertEqual(reply, {'session_count': 1, 'tool_steps': 2, 'sessions': [
            {'session_id': 's-new', 'total': 3, 'persisted': 1, 'pending': 2,
             'prefix': trace_prefix(['a', 'b', 'c'])},
        ]})


class EngineAPITests(unittest.IsolatedAsyncioTestCase):
    prefix = '/internal/v1'
    scope = {'dataset_id': 'dataset', 'user_id': 'owner'}
    profile = {'provider': 'openai', 'model': 'openai/example', 'endpoint': 'http://localhost:44321/v1'}

    async def asyncSetUp(self):
        self.enterContext(patch.dict(os.environ))
        self.addCleanup(set_default_language, 'zh-CN')
        self.handoff = ModelHandoffController(factory=dict, background=lambda: ())
        self.backend = Backend()
        app = FastAPI()
        install_engine_api(app, handoff=self.handoff, store_path='/isolated/store', token='local-secret',
                           backend=self.backend)
        self.handoff.install_context_middleware(app, config_context=ContextVar('test_llm_config', default=None))
        app.add_middleware(SetupOnlyMiddleware, is_setup_only=lambda: self.handoff.mode == 'setup_ready')
        self.client = await self.enterAsyncContext(httpx.AsyncClient(
            transport=httpx.ASGITransport(app), base_url=f'http://runner{self.prefix}/',
            headers={'Authorization': 'Bearer local-secret'}))

    async def apply(self, operation_id='activate'):
        response = await self.client.post('model/apply', json={
            'operation_id': operation_id, 'generation_config': self.profile, 'output_language': 'es'})
        self.assertEqual(response.status_code, 200, response.text)
        return response.json()

    async def test_extract_bridge_failure_requires_the_exact_terminal_request(self):
        from cognee.modules.operations import scrub_error_message
        from openai import AsyncOpenAI, APIStatusError
        from engines.cognee.engine_api import _extract_failure, observe_extraction_bridge_reply

        self.profile = {**self.profile, 'mode': 'agent_bridge', 'endpoint': 'http://127.0.0.1:44321/v1'}
        digest = (await self.apply())['model_digest']
        ids = ['0123abcd1234abcd' * 2, '89ef456789ab4567' * 2, 'abcd123489ef1234' * 2]
        codes = ['codex_unexpected_tool_execution', 'codex_event_unrecognized', 'codex_event_unrecognized']

        def message(index):
            ref = '.'.join(ids[index][start:start + 4] for start in range(0, 32, 4))
            return f'memlane-bridge {codes[index]} ref:{ref}'

        def response(request):
            marker = request.read().decode()
            index = next(index for index, name in enumerate(('first', 'second', 'sibling')) if f'"{name}"' in marker)
            return httpx.Response(502, headers={'X-Memlane-Bridge-Receipt': message(index)},
                json={'error': {'message': message(index), 'code': codes[index], 'type': 'completion_error'}})

        http = httpx.AsyncClient(transport=httpx.MockTransport(response),
            event_hooks={'response': [observe_extraction_bridge_reply]})
        async with AsyncOpenAI(base_url=self.profile['endpoint'], api_key='synthetic', max_retries=0, http_client=http) as sdk:
            async def failed_call(text):
                try:
                    await sdk.chat.completions.create(model='synthetic', messages=[{'role': 'user', 'content': text}])
                except APIStatusError as error:
                    return scrub_error_message(error)
                self.fail('synthetic bridge error was unexpectedly successful')

            async def extract(payload):
                session = payload.session_ids[0]
                detail = await failed_call('first' if session != 'sibling' else 'sibling')
                if session == 'retry':
                    detail = await failed_call('second')
                elif session == 'unattributed':
                    detail = message(2)  # A marker observed only in a sibling attempt.
                elif session == 'forged':
                    detail = detail.replace(codes[0], codes[1])
                elif session == 'succeeded':
                    return {'touched_doc_ids': ['succeeded']}
                raise _extract_failure([SimpleNamespace(status='errored', error=detail)])

            async def request(session):
                return await self.client.post('extract', json={
                    'scope': self.scope, 'mode': 'sessions', 'session_ids': [session], 'attempt_id': session, 'expected_model_digest': digest})

            with patch.object(self.backend, 'extract', side_effect=extract):
                retry, sibling, unattributed, forged, succeeded = await asyncio.gather(
                    *(request(name) for name in ('retry', 'sibling', 'unattributed', 'forged', 'succeeded')))

        for index, reply in enumerate((retry, sibling), start=1):
            self.assertEqual((reply.status_code, reply.json()),
                (502, {'detail': codes[index], 'bridge_request_id': ids[index]}))
        for reply in (unattributed, forged):
            self.assertEqual((reply.status_code, reply.json()), (503, {'detail': 'official_extract_failed'}))
        self.assertEqual(succeeded.status_code, 200)

    async def test_direct_provider_extract_context_limit_and_structured_reply(self):
        from openai import AsyncOpenAI
        from engines.cognee.engine_api import observe_extraction_bridge_reply

        digest = (await self.apply())['model_digest']

        class Result(BaseModel):
            rule: str

        def response(request):
            if b'"too long"' in request.read():
                return httpx.Response(400, json={'error': {
                    'message': 'provider private test marker', 'code': 'context_length_exceeded',
                    'type': 'invalid_request_error',
                }})
            return httpx.Response(200, json={
                'id': 'synthetic', 'object': 'chat.completion', 'created': 1, 'model': 'synthetic',
                'choices': [{'index': 0, 'finish_reason': 'stop', 'message': {
                    'role': 'assistant', 'content': '{"rule":"pnpm"}',
                }}],
            })

        http = httpx.AsyncClient(transport=httpx.MockTransport(response),
            event_hooks={'response': [observe_extraction_bridge_reply]})
        async with AsyncOpenAI(base_url=self.profile['endpoint'], api_key='synthetic', max_retries=0, http_client=http) as sdk:
            async def extract(payload):
                reply = await CogneeBackend._run_official_extraction(
                    sdk.chat.completions.parse, model='synthetic', response_format=Result,
                    messages=[{'role': 'user', 'content': payload.session_ids[0]}])
                return {'touched_doc_ids': [reply.choices[0].message.parsed.rule]}

            with patch.object(self.backend, 'extract', side_effect=extract):
                failed, succeeded = [await self.client.post('extract', json={
                    'scope': self.scope, 'mode': 'sessions', 'session_ids': [name], 'expected_model_digest': digest,
                }) for name in ('too long', 'valid')]

        self.assertEqual((failed.status_code, failed.json()), (422, {'detail': 'model_context_window_exceeded'}))
        self.assertEqual((succeeded.status_code, succeeded.json()['touched_doc_ids']), (200, ['pnpm']))

    async def test_health_auth_and_model_transition(self):
        for authorization, code in (('', 401), ('Bearer', 401), ('Basic local-secret', 401),
                                    ('Bearer wrong', 403)):
            response = await self.client.get('health', headers={'Authorization': authorization})
            self.assertEqual(response.status_code, code)
        response = await self.client.get('health')
        self.assertEqual(response.json(), {
            'ok': True, 'engine': 'cognee', 'version': '1.6.7', 'mode': 'setup_ready',
            'model_digest': '', 'store_path': '/isolated/store',
            'capabilities': {
                'tool_graph': True, 'language_egress': True, 'model_handoff': True,
                'hybrid_recall': True, 'session_context': True, 'code_search': True,
                'search_modes': ['hybrid', 'graph', 'chunks', 'code'],
            }})
        self.assertEqual((await self.client.get('items', params=self.scope)).status_code, 503)
        self.assertEqual((await self.client.get('model/status')).json()['mode'], 'setup_ready')
        applied = await self.apply()
        self.assertEqual(set(applied), {'ok', 'applied', 'model_digest', 'operation_id'})
        self.assertEqual(await self.apply(), applied)
        self.assertEqual((await self.client.get('model/status')).json(), {
            'ok': True, 'mode': 'ready', 'model_digest': applied['model_digest'],
            'output_language': 'es', 'active_tasks': 0})
        self.assertEqual((await self.client.get('health')).json()['mode'], 'ready')
        self.assertEqual((await self.client.get('items', params=self.scope)).status_code, 200)

    async def test_ingest_concurrent_dedup_conflict_and_capture(self):
        await self.apply()
        document = {'kind': 'document', 'content': 'hello', 'scope': self.scope, 'idempotency_key': 'abc'}
        first, retry = await asyncio.gather(*(self.client.post('ingest', json=document) for _ in range(2)))
        for response in (first, retry):
            self.assertEqual(response.status_code, 200)
            self.assertEqual(response.json()['content_hash'], hashlib.sha256(b'hello').hexdigest())
            self.assertEqual(response.json()['document_id'], 'one')
        self.assertEqual(sorted(response.json()['deduplicated'] for response in (first, retry)), [False, True])
        self.assertEqual(len(self.backend.received), 1)
        conflict = await self.client.post('ingest', json={**document, 'content': 'changed'})
        self.assertEqual((conflict.status_code, conflict.json()['detail']), (409, 'idempotency_key_conflict'))
        # Document idempotency is scoped to (dataset, user, kind, key) and ignores session_id.
        doc_s1 = await self.client.post('ingest', json={
            'kind': 'document', 'content': 'doc-a', 'scope': self.scope,
            'idempotency_key': 'doc-cross-sess', 'source_meta': {'session_id': 's-doc-1'},
        })
        self.assertEqual((doc_s1.status_code, doc_s1.json()['deduplicated']), (200, False))
        doc_s2_conflict = await self.client.post('ingest', json={
            'kind': 'document', 'content': 'doc-b', 'scope': self.scope,
            'idempotency_key': 'doc-cross-sess', 'source_meta': {'session_id': 's-doc-2'},
        })
        self.assertEqual((doc_s2_conflict.status_code, doc_s2_conflict.json()['detail']), (409, 'idempotency_key_conflict'))

        qa = {'scope': self.scope, 'kind': 'capture_qa', 'content': {'question': 'Q', 'answer': 'A', 'context': 'note'}}
        for source, day in (({'context_date': '2026-11-26'}, '2026-11-26'), ({}, date.today().isoformat())):
            self.assertEqual((await self.client.post('ingest', json={**qa, 'source_meta': source})).status_code, 200)
            self.assertEqual(self.backend.received[-1][1]['context'], {'date': day, 'text': 'note'})

        trace = {'scope': self.scope, 'kind': 'capture_trace', 'idempotency_key': 'trace',
                 'source_meta': {'session_id': 's-a'},
                 'content': {'origin_function': 'check', 'generate_feedback_with_llm': True}}
        self.assertEqual((await self.client.post('ingest', json=trace)).status_code, 422)
        trace['content']['generate_feedback_with_llm'] = False
        self.assertEqual((await self.client.post('ingest', json=trace)).status_code, 200)
        self.assertIn('_memlane_capture', self.backend.received[-1][1]['memory_context'])
        self.assertNotIn('method_params', self.backend.received[-1][1])
        # Same idempotency_key in a different session is NOT deduplicated or conflicted.
        other_trace = {**trace, 'source_meta': {'session_id': 's-b'},
                       'content': {'origin_function': 'other', 'generate_feedback_with_llm': False}}
        other_resp = await self.client.post('ingest', json=other_trace)
        self.assertEqual(other_resp.status_code, 200)
        self.assertFalse(other_resp.json()['deduplicated'])

    async def test_capture_qa_context_date_precedence(self):
        await self.apply()
        qa = {'scope': self.scope, 'kind': 'capture_qa', 'content': {
            'question': 'Q', 'answer': 'A', 'context': {'date': '2026-11-10', 'text': 'note'}}}
        for extra, expected in (({}, '2026-11-10'), ({'source_meta': {'context_date': '2026-11-26'}}, '2026-11-26')):
            with self.subTest(extra=extra):
                response = await self.client.post('ingest', json={**qa, **extra})
                self.assertEqual(response.status_code, 200)
                self.assertEqual(self.backend.received[-1][1]['context'], {'date': expected, 'text': 'note'})

    async def test_digest_and_extract_scoped_language(self):
        applied = await self.apply()
        base = {'scope': self.scope, 'output_language': 'de'}
        for wrong in ({}, {'expected_model_digest': 'wrong'}, {'expected_model_digest': ''}):
            response = await self.client.post('extract', json={**base, 'mode': 'documents', 'doc_ids': ['one'], **wrong})
            self.assertEqual((response.status_code, response.json()), (409, {'detail': 'model_digest_mismatch'}))
        for mode, field in (('documents', 'doc_ids'), ('sessions', 'session_ids'), ('tool_graph', 'session_ids')):
            response = await self.client.post('extract', json={**base, 'mode': mode, field: ['one'],
                'expected_model_digest': applied['model_digest']})
            self.assertEqual(response.json(), {'ok': True, 'touched_doc_ids': ['one'],
                              'pipeline_run_id': f'{mode}-de', 'model_digest': applied['model_digest']})
            other_field = 'session_ids' if field == 'doc_ids' else 'doc_ids'
            for bad_targets in ({}, {field: None}, {other_field: ['one']}, {field: ['one'], other_field: ['one']}):
                bad_resp = await self.client.post('extract', json={
                    'scope': self.scope, 'mode': mode, 'output_language': 'de',
                    'expected_model_digest': applied['model_digest'], **bad_targets,
                })
                self.assertEqual(bad_resp.status_code, 422)
        for doc_ids_field in ({'doc_ids': None}, {'doc_ids': []}, {}):
            response = await self.client.post('extract', json={
                'scope': self.scope, 'mode': 'conflict_review', 'output_language': 'de',
                'expected_model_digest': applied['model_digest'], **doc_ids_field,
            })
            self.assertEqual(response.status_code, 200, response.text)
            self.assertEqual(response.json(), {'ok': True, 'touched_doc_ids': [],
                              'pipeline_run_id': 'conflict_review-de', 'model_digest': applied['model_digest']})
        self.assertEqual(current_output_language(), 'es')

    async def test_search_items_pagination_delete_and_graph(self):
        await self.apply()
        response = await self.client.post('search', json={'query': 'needle', 'scopes': [self.scope],
                                          'filters': {'kind': 'document', 'limit': 2}})
        self.assertEqual(response.json(), {'ok': True, 'hits': [{
            'dataset_id': 'dataset', 'document_id': 'one', 'title': 'title', 'snippet': 'needle',
            'score': .1, 'metadata': {'limit': 2, 'kind': 'document'}}]})
        first = (await self.client.get('items', params={**self.scope, 'limit': 2})).json()
        self.assertEqual(first['items'], [{'id': 'one'}, {'id': 'two'}])
        next_page = (await self.client.get('items', params={**self.scope, 'cursor': first['next_cursor']})).json()
        self.assertEqual(next_page, {'ok': True, 'items': [{'id': 'three'}], 'next_cursor': None})
        for params in ({'limit': 101}, {'cursor': 'nope'}):
            self.assertEqual((await self.client.get('items', params={**self.scope, **params})).status_code, 422)
        self.assertEqual((await self.client.get('items/one', params=self.scope)).json(),
                         {'ok': True, 'item': {'id': 'one'}})
        self.assertEqual((await self.client.delete('items/one', params=self.scope)).json(),
                         {'ok': True, 'deleted': True, 'item_id': 'one'})
        self.assertEqual((await self.client.get('items/one', params=self.scope)).status_code, 404)
        self.assertEqual((await self.client.get('graph', params={'dataset_id': 'dataset', 'filter': 'n'})).json(),
                         {'ok': True, 'nodes': [{'id': 'dataset', 'label': 'n'}], 'edges': [], 'color_maps': {'entity_type': {'Entity': '#2563eb'}}})
        tg_resp = await self.client.post('tool-graph/preview', json={'scope': self.scope, 'session_ids': ['s1', 's2']})
        self.assertEqual(tg_resp.status_code, 200)
        self.assertEqual(tg_resp.json(), {
            'ok': True,
            'session_count': 2,
            'tool_steps': 4,
            'sessions': [
                {'session_id': 's1', 'total': 2, 'persisted': 0, 'pending': 2},
                {'session_id': 's2', 'total': 2, 'persisted': 0, 'pending': 2},
            ],
        })

    async def test_search_route_hybrid_graph_context_and_mode_validation(self):
        await self.apply()
        hybrid_resp = await self.client.post('search', json={
            'query': 'auth',
            'mode': 'hybrid',
            'scopes': [self.scope],
            'filters': {'kind': 'document', 'node_sets': ['auth'], 'session_id': 'sess-7', 'include_session_context': True},
            'limit': 4,
        })
        self.assertEqual(hybrid_resp.status_code, 200)
        self.assertEqual(hybrid_resp.json(), {
            'ok': True,
            'hits': [{
                'dataset_id': 'dataset', 'document_id': 'one', 'title': 'title', 'snippet': 'auth',
                'score': .1, 'metadata': {'limit': 4, 'kind': 'document'},
            }],
            'graph_context': {
                'facts': [{'dataset_id': 'dataset', 'text': 'fact-1'}],
                'session_guidance': 'session:sess-7',
            },
        })
        invalid_mode = await self.client.post('search', json={'query': 'auth', 'mode': 'bogus', 'scopes': [self.scope]})
        self.assertEqual(invalid_mode.status_code, 422)

    async def test_datasets_and_code_index_routes(self):
        await self.apply()
        ds_resp = await self.client.post('datasets', json={'name': 'demo-code'})
        self.assertEqual(ds_resp.status_code, 200)
        self.assertEqual(ds_resp.json(), {'ok': True, 'id': 'ds-ensured', 'name': 'demo-code', 'created_at': '2026-11-27T00:00:00Z'})
        idx_resp = await self.client.post('code-index', json={'dataset_id': 'ds-ensured', 'repo_path': '/tmp/demo'})
        self.assertEqual(idx_resp.status_code, 200)
        self.assertEqual(idx_resp.json(), {'ok': True, 'status': 'completed', 'dataset_id': 'ds-ensured', 'pipeline_run_id': 'run-1', 'items_processed': 3})

    async def test_internal_route_classifies_unhandled_500_without_leaking_secrets(self):
        applied = await self.apply()
        cases = [
            (RuntimeError('Runtime exception: Corrupted wal file. Read out invalid WAL record type. /Users/alice/sk-secret-123'), 'graph_wal_corrupted'),
            (RuntimeError('Buffer manager exception: Maximum database size of 34359738368 bytes has been reached. Reopen with larger max_db_size /Users/alice'), 'graph_db_size_limit'),
            (OSError(24, 'Too many open files: /Users/alice/secret.key'), 'fd_limit_exceeded'),
            (RuntimeError('unexpected boom sk-secret-123 /Users/alice/private'), None),
        ]
        for exc, expected_category in cases:
            with self.subTest(expected_category=expected_category):
                with patch.object(self.backend, 'extract', new_callable=AsyncMock, side_effect=exc):
                    response = await self.client.post('extract', json={
                        'scope': self.scope, 'mode': 'documents', 'doc_ids': ['one'], 'expected_model_digest': applied['model_digest'],
                    })
                self.assertEqual(response.status_code, 500)
                body = response.json()
                self.assertEqual(body['detail'], 'engine_internal_error')
                self.assertEqual(body.get('category'), expected_category)
                raw = response.text
                for secret in ('/Users/alice', 'sk-secret-123', 'unexpected boom'):
                    self.assertNotIn(secret, raw)

    async def test_extract_cancels_in_flight_task_on_client_disconnect(self):
        from fastapi import Request

        # Exercise the REAL CogneeBackend.extract and its production per-dataset lock!
        real_backend = CogneeBackend()
        handoff = ModelHandoffController(factory=dict, background=lambda: ())
        app = FastAPI()
        install_engine_api(app, handoff=handoff, store_path='/isolated/store', token='local-secret', backend=real_backend)
        handoff.install_context_middleware(app, config_context=ContextVar('test_cancel_llm', default=None))
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app), base_url=f'http://runner{self.prefix}/',
            headers={'Authorization': 'Bearer local-secret'},
        ) as client:
            applied = (await client.post('model/apply', json={
                'operation_id': 'cancel-op', 'generation_config': self.profile, 'output_language': 'en',
            })).json()
            ds_id, user = uuid4(), SimpleNamespace(id=uuid4())
            scope = {'dataset_id': str(ds_id), 'user_id': str(user.id)}
            started = asyncio.Event()
            cancelled = asyncio.Event()
            disconnected = False
            call_num = 0

            async def slow_improve(dataset, user, session_ids, run_in_background=False, review_conflicts=False):
                self.assertFalse(review_conflicts)
                nonlocal call_num
                call_num += 1
                if call_num <= 2:
                    started.set()
                    try:
                        await asyncio.Future()
                    except asyncio.CancelledError:
                        cancelled.set()
                        raise
                return SimpleNamespace(status='completed', stages=[
                    SimpleNamespace(run=SimpleNamespace(pipeline_run_id='after-cancel', data_ids=[]))])

            async def fake_is_disconnected(_self):
                return disconnected

            async def trigger_disconnect():
                nonlocal disconnected
                await started.wait()
                disconnected = True

            with (patch.object(real_backend, '_dataset', new_callable=AsyncMock, return_value=(user, ds_id)),
                  patch('cognee.infrastructure.session.get_session_manager.get_session_manager',
                        return_value=CogneeBackendTests._empty_session_manager()),
                  patch('cognee.improve', side_effect=slow_improve),
                  patch.object(Request, 'is_disconnected', fake_is_disconnected)):
                # 1. Disconnect watcher cancels call #1 and releases real_backend._dataset_lock(ds_id).
                trig = asyncio.create_task(trigger_disconnect())
                with self.assertRaises(asyncio.CancelledError):
                    await asyncio.wait_for(client.post('extract', json={
                        'scope': scope, 'mode': 'sessions', 'session_ids': ['sess-1'], 'expected_model_digest': applied['model_digest'],
                    }), timeout=3.0)
                await trig
                self.assertTrue(cancelled.is_set())
                self.assertFalse(real_backend._dataset_lock(ds_id).locked())

                # 2. Outer request task cancellation also cancels inner task and releases production lock.
                disconnected = False
                started.clear()
                cancelled.clear()
                req_task = asyncio.create_task(client.post('extract', json={
                    'scope': scope, 'mode': 'sessions', 'session_ids': ['sess-2'], 'expected_model_digest': applied['model_digest'],
                }))
                await asyncio.wait_for(started.wait(), timeout=2.0)
                req_task.cancel()
                with self.assertRaises(asyncio.CancelledError):
                    await req_task
                self.assertTrue(cancelled.is_set())
                self.assertFalse(real_backend._dataset_lock(ds_id).locked())

                # 3. Follow-up extract on the same dataset immediately acquires production lock and succeeds.
                resp = await asyncio.wait_for(client.post('extract', json={
                    'scope': scope, 'mode': 'sessions', 'session_ids': ['sess-3'], 'expected_model_digest': applied['model_digest'],
                }), timeout=2.0)
                self.assertEqual(resp.status_code, 200)
                self.assertEqual(resp.json()['pipeline_run_id'], 'after-cancel')
