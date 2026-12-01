import asyncio
from types import SimpleNamespace
from unittest import IsolatedAsyncioTestCase
from unittest.mock import patch
from uuid import uuid4

from engines.cognee import PolicyError
from engines.cognee.engine_api import CogneeBackend, Extract, Ingest, Scope, ToolGraphBatch, ToolGraphPreview, ToolGraphTraceScope
from engines.cognee.runner import setup_request_allowed
from engines.cognee.tool_graph import read_tool_graph_trace, trace_prefix


class ToolGraphBatchTests(IsolatedAsyncioTestCase):
    async def test_source_page_keeps_reviewed_prefix_and_sdk_text(self):
        user, dataset = SimpleNamespace(id=uuid4()), uuid4()
        contents = ['short'] * 100 + ['unreviewed']
        ids = [str(i) for i in range(len(contents))]
        review = ToolGraphTraceScope(session_id='session', total=100, prefix=trace_prefix(ids[:100]))
        with (patch('engines.cognee.tool_graph.session_in_dataset', return_value=True),
              patch('engines.cognee.tool_graph._trace_snapshot', return_value=(contents, ids, 0, [])),
              patch('cognee.infrastructure.session.get_session_manager.get_session_manager'),
              patch('cognee.tasks.memify.extract_agent_trace_feedbacks._effective_feedback', side_effect=lambda x: x)):
            page = await read_tool_graph_trace(user, dataset, review, 0, 0)
            self.assertEqual(len(page['traces']), 100)
            self.assertEqual(page['traces'][99], {'text': 'short', 'more': False, 'prefix': review.prefix})
            self.assertIn('agent_trace_feedbacks', page['node_set'])
            review.prefix = 'stale'
            with self.assertRaisesRegex(PolicyError, 'tool_graph_source_changed'):
                await read_tool_graph_trace(user, dataset, review, 0, 0)

    async def test_lost_add_reply_fences_dataset_and_late_retry(self):
        user, dataset, document_id = SimpleNamespace(id=uuid4()), uuid4(), uuid4()
        scope = Scope(dataset_id=str(dataset))
        backend = CogneeBackend()
        common = dict(scope=scope, token='intent', review=dict(session_id='session', total=1, prefix='review'),
                      document_id=document_id, content_md5='md5', content_sha256='sha')
        attempt = Ingest(scope=scope, kind='document', content='body',
                         source_meta={'document_id': document_id, 'tool_graph_token': 'intent'})
        normal = Extract(scope=scope, mode='sessions', session_ids=['qa'])
        row = SimpleNamespace(id=document_id, content_hash='md5', pipeline_status={}, external_metadata={
            'memlane_tool_graph_owner': 'intent', 'memlane_tool_graph_sha256': 'sha',
        })
        with (patch.object(backend, '_dataset', return_value=(user, dataset)),
              patch.object(backend, '_find_data', return_value=row),
              patch.object(backend, 'delete_item', return_value={'deleted': True}),
              patch('cognee.add', side_effect=RuntimeError('add reply lost')) as add):
            with self.assertRaisesRegex(RuntimeError, 'add reply lost'):
                await backend.ingest(attempt, 'body')
            with self.assertRaisesRegex(PolicyError, 'tool_graph_cleanup_pending'):
                await backend.extract(normal)
            observed = await backend.tool_graph_batch(ToolGraphBatch(action='check', **common))
            self.assertEqual(observed['document_id'], str(document_id))
            self.assertFalse(observed['completed'])
            await backend.tool_graph_batch(ToolGraphBatch(action='finish', cleanup=True, **common))
            with self.assertRaisesRegex(PolicyError, 'tool_graph_batch_stopped'):
                await backend.ingest(attempt, 'body')
            add.assert_awaited_once()
        self.assertFalse(setup_request_allowed('POST', '/internal/v1/tool-graph/batch'))

    async def test_finish_revalidates_after_owner_replaced_and_old_replays_never_reclaim_slot(self):
        user, dataset, document_id = SimpleNamespace(id=uuid4()), uuid4(), uuid4()
        scope = Scope(dataset_id=str(dataset))
        prior = dict(scope=scope, token='prior', review=dict(session_id='session', total=1, prefix='review'),
                     document_id=document_id, content_md5='old-md5', content_sha256='old-sha')
        row = SimpleNamespace(id=document_id, content_hash='old-md5', pipeline_status={}, external_metadata={
            'memlane_tool_graph_owner': 'prior', 'memlane_tool_graph_sha256': 'old-sha',
        })
        backend = CogneeBackend()
        lock = backend._dataset_lock(dataset)
        normal = Extract(scope=scope, mode='sessions', session_ids=['qa'])
        with (patch.object(backend, '_dataset', return_value=(user, dataset)),
              patch.object(backend, '_find_data', return_value=row),
              patch.object(backend, 'delete_item') as delete):
            self.assertTrue((await backend.tool_graph_batch(ToolGraphBatch(action='check', **prior)))['owned'])
            # The replacement wins the lock before the delayed cleanup reads the row.
            async with lock:
                replay = asyncio.create_task(backend.tool_graph_batch(ToolGraphBatch(action='finish', cleanup=True, **prior)))
                await asyncio.sleep(0)
                self.assertFalse(replay.done())
                row.content_hash = 'new-md5'
                row.external_metadata.update(memlane_tool_graph_owner='new', memlane_tool_graph_sha256='new-sha')
            preserved = await replay
            self.assertFalse(preserved['owned'])
            delete.assert_not_awaited()

            new = dict(prior, token='new', content_md5='new-md5', content_sha256='new-sha')
            await backend.tool_graph_batch(ToolGraphBatch(action='check', **new))
            for action in ('observe', 'finish'):
                self.assertEqual(preserved, await backend.tool_graph_batch(ToolGraphBatch(action=action, cleanup=True, **prior)))
            self.assertEqual(backend._tool_graph_dirty[dataset], 'new')

            async def delete_in_slot(*_):
                self.assertTrue(lock.locked())
                return {'deleted': True, 'receipt': {'status': 'success'}}

            delete.side_effect = delete_in_slot
            removed = await backend.tool_graph_batch(ToolGraphBatch(action='finish', cleanup=True, **new))
            self.assertTrue(removed['deleted'])
            delete.assert_awaited_once_with(scope, str(document_id))
            for action in ('observe', 'finish'):
                await backend.tool_graph_batch(ToolGraphBatch(action=action, cleanup=True, **prior))
            async with backend._extract_slot(dataset, normal):
                self.assertNotIn(dataset, backend._tool_graph_dirty)

    async def test_finish_retains_owned_document_if_hash_changed_or_already_completed(self):
        from cognee.modules.pipelines.models.DataItemStatus import DataItemStatus

        user, dataset, document_id = SimpleNamespace(id=uuid4()), uuid4(), uuid4()
        scope = Scope(dataset_id=str(dataset))
        request = ToolGraphBatch(scope=scope, token='intent', action='finish', cleanup=True,
                                 review=dict(session_id='session', total=1, prefix='review'),
                                 document_id=document_id, content_md5='expected', content_sha256='sha')
        row = SimpleNamespace(id=document_id, content_hash='changed', pipeline_status={}, external_metadata={
            'memlane_tool_graph_owner': 'intent', 'memlane_tool_graph_sha256': 'sha',
        })
        backend = CogneeBackend()
        with (patch.object(backend, '_dataset', return_value=(user, dataset)),
              patch.object(backend, '_find_data', return_value=row),
              patch.object(backend, 'delete_item') as delete):
            with self.assertRaisesRegex(PolicyError, 'tool_graph_batch_identity_unverified'):
                await backend.tool_graph_batch(request)
            row.content_hash = 'expected'
            row.pipeline_status = {'cognify_pipeline': {str(dataset): DataItemStatus.DATA_ITEM_PROCESSING_COMPLETED}}
            receipt = await backend.tool_graph_batch(request)
            self.assertTrue(receipt['completed'])
            delete.assert_not_awaited()

    async def test_strict_preview_distinguishes_complete_missing_and_wrong_scope(self):
        user, dataset = SimpleNamespace(id=uuid4()), uuid4()
        backend = CogneeBackend()
        scope = Scope(dataset_id=str(dataset))
        with (patch.object(backend, '_dataset', return_value=(user, dataset)),
              patch('engines.cognee.engine_api.session_in_dataset', side_effect=[True, True, False, True]),
              patch('engines.cognee.engine_api.session_trace_state', side_effect=[(['trace'], 1), ([], 0), (['trace'], 1)])):
            strict = await backend.preview_tool_graph(ToolGraphPreview(
                scope=scope, session_ids=['completed', 'expired', 'other-dataset'], require_sources=True))
            self.assertEqual([(row['session_id'], row['pending']) for row in strict['sessions']], [('completed', 0)])
            public = await backend.preview_tool_graph(ToolGraphPreview(scope=scope, session_ids=['completed']))
            self.assertEqual(public['sessions'], [])

    async def test_historical_trace_reports_only_exact_ids_covered_by_watermark(self):
        user, dataset = SimpleNamespace(id=uuid4()), uuid4()
        backend = CogneeBackend()
        scope = Scope(dataset_id=str(dataset))
        with (patch.object(backend, '_dataset', return_value=(user, dataset)),
              patch('engines.cognee.engine_api.session_in_dataset', return_value=True),
              patch('engines.cognee.engine_api.session_trace_state', side_effect=[(['Y'], 1), (['Y', 'X'], 1), (['Y', 'X'], 2)])):
            request = ToolGraphPreview(scope=scope, session_ids=['s'], require_sources=True, expected_entry_ids=['X', 'Y'])
            self.assertEqual((await backend.preview_tool_graph(request))['entry_coverage'], {'Y': True})
            self.assertEqual((await backend.preview_tool_graph(request))['entry_coverage'], {'Y': True, 'X': False})
            self.assertEqual((await backend.preview_tool_graph(request))['entry_coverage'], {'Y': True, 'X': True})
