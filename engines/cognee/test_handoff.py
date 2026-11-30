import asyncio
from contextvars import ContextVar
from copy import deepcopy
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import AsyncMock, patch

from fastapi import FastAPI
import httpx

from engines.cognee import PolicyError
from engines.cognee.capacity import EndpointCapacity
from engines.cognee.handoff import ModelHandoffController
from engines.cognee.language_egress import set_default_language
from engines.cognee.ollama_schema import receipt_for, register_verified_schema


CONFIG = {'provider': 'openai', 'model': 'openai/example', 'endpoint': 'http://localhost:45110/v1'}


def _start_background_run(started):
    async def run():
        started.set()
        await asyncio.Future()
    return asyncio.create_task(run())


class HandoffTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.enterContext(patch.dict(os.environ))
        self.addCleanup(set_default_language, 'zh-CN')

    def make_controller(self, **kwargs):
        return ModelHandoffController(factory=dict, background=kwargs.pop('background', lambda: ()), **kwargs)

    async def test_flat_ollama_applies_and_restores_schema_registration(self):
        self.enterContext(patch.dict(os.environ, {'LITELLM_LOCAL_MODEL_COST_MAP': 'true'}))
        import litellm

        endpoint = 'http://127.0.0.1:11434'
        bare = 'qwen3:8b'
        model = 'ollama_chat/' + bare
        evidence = receipt_for(model, endpoint)
        profile = {'provider': 'ollama', 'model': bare, 'endpoint': endpoint, 'ollama_schema_evidence': evidence}
        aliases = {model, bare, 'ollama/' + bare}
        before = deepcopy({key: litellm.model_cost[key] for key in aliases if key in litellm.model_cost})
        handoff = ModelHandoffController(background=lambda: ())
        self.addAsyncCleanup(handoff.close)
        with patch('engines.cognee.handoff.register_verified_schema', wraps=register_verified_schema) as register:
            applied = await handoff.apply('ollama', profile)
        register.assert_called_once_with(evidence, model, endpoint)
        self.assertTrue(applied['applied'])
        self.assertEqual(handoff.mode, 'ready')
        self.assertEqual(handoff.config.llm_model, model)
        self.assertEqual(handoff.config.llm_api_key, 'ollama')
        self.assertEqual(handoff.config.structured_output_framework, 'litellm_native')
        self.assertEqual(os.environ['OLLAMA_API_BASE'], endpoint)
        self.assertTrue(any(litellm.model_cost.get(key, {}).get('supports_response_schema') for key in (model, bare)))
        await handoff.close()
        self.assertEqual({key: litellm.model_cost[key] for key in aliases if key in litellm.model_cost}, before)

    async def test_digest_receipt_conflict_and_no_files(self):
        with tempfile.TemporaryDirectory() as directory:
            with patch.dict(os.environ, {'HOME': directory}):
                handoff = self.make_controller()
                for digest in (None, '', 'unconfirmed'):
                    with self.assertRaisesRegex(PolicyError, 'model_digest_mismatch') as caught:
                        handoff.verify_expected_digest(digest)
                    self.assertEqual(caught.exception.status, 409)
                result = await handoff.apply('first', CONFIG, output_language='en')
                self.assertTrue(result['applied'])
                self.assertEqual(await handoff.apply('first', CONFIG, output_language='en'), result)
                with self.assertRaisesRegex(PolicyError, 'operation_id_conflict') as caught:
                    await handoff.apply('first', CONFIG, output_language='fr')
                self.assertEqual(caught.exception.status, 409)
                handoff.verify_expected_digest(result['model_digest'])
                self.assertEqual(handoff.status()['output_language'], 'en')
                await handoff.close()
                self.assertEqual(list(Path(directory).iterdir()), [])

    async def test_missing_cancellation_receipt_blocks_later_attempts(self):
        started = asyncio.Event()
        task = _start_background_run(started)
        await started.wait()
        operation = SimpleNamespace(operation_id='root-operation', user_id='owner')
        verify = AsyncMock(return_value=False)
        handoff = self.make_controller(background=lambda: {task}, stop_timeout=1,
                                      operation_for=lambda _: operation, verify_terminal=verify)
        for attempt in ('first', 'retry'):
            with self.assertRaisesRegex(PolicyError, 'generation_stop_unconfirmed') as caught:
                await handoff.apply(attempt, CONFIG)
            self.assertEqual(caught.exception.status, 409)
            verify.assert_awaited_with([operation])
            self.assertTrue(task.cancelled())
            self.assertEqual(handoff.mode, 'setup_ready')
        verify.return_value = True
        await handoff.apply('retry', CONFIG)
        self.assertEqual(handoff.mode, 'ready')

    async def test_gate_reconfiguration_rolls_back_even_after_partial_mutation(self):
        gate = EndpointCapacity(None)
        handoff = self.make_controller(gate=gate)
        active = await handoff.apply('first', {**CONFIG, 'chunks_per_batch': 2})
        previous = gate.origin, gate.limit, gate.backend_kind
        original = gate.reconfigure

        def partially_fails(endpoint, limit, kind):
            original(endpoint, limit, kind)
            if limit == 6:
                raise RuntimeError('injected reconfigure failure')

        with patch.object(gate, 'reconfigure', side_effect=partially_fails):
            with self.assertRaisesRegex(RuntimeError, 'injected'):
                await handoff.apply('second', {**CONFIG, 'endpoint': 'http://localhost:45111',
                                               'chunks_per_batch': 3, 'max_concurrent_requests': 6})
        self.assertEqual((gate.origin, gate.limit, gate.backend_kind), previous)
        self.assertEqual(os.environ['CHUNKS_PER_BATCH'], '2')
        self.assertEqual(handoff.active_digest, active['model_digest'])
        self.assertFalse(handoff.switching)

    async def test_agent_bridge_concurrency_defaults_and_profile_override(self):
        from engines.cognee.capacity import DEFAULT_CONCURRENCY_LIMIT

        gate = EndpointCapacity(None)
        self.assertEqual(gate.limit, DEFAULT_CONCURRENCY_LIMIT)
        self.assertEqual(DEFAULT_CONCURRENCY_LIMIT, 4)
        handoff = self.make_controller(gate=gate)
        self.addAsyncCleanup(handoff.close)
        bridge_profile = {'mode': 'agent_bridge', 'bridge_kind': 'codex', 'model': 'gpt-5', 'endpoint': 'http://127.0.0.1:45110/v1'}
        await handoff.apply('bridge-default', bridge_profile)
        self.assertEqual(gate.limit, 4)
        self.assertEqual(os.environ['CHUNKS_PER_BATCH'], '4')
        await handoff.apply('bridge-override', {**bridge_profile, 'max_concurrent_requests': 6})
        self.assertEqual(gate.limit, 6)
        self.assertEqual(os.environ['CHUNKS_PER_BATCH'], '6')

    async def test_context_middleware_and_busy_guard(self):
        handoff = self.make_controller()
        await handoff.apply('first', CONFIG)
        context = ContextVar('test_model', default=None)
        app = FastAPI()

        @app.post('/work')
        async def work():
            return {'model': context.get()['LLM_MODEL'], 'active': len(handoff.requests)}

        handoff.install_context_middleware(app, config_context=context)
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app), base_url='http://runner') as client:
            self.assertEqual((await client.post('/work')).json(), {'model': CONFIG['model'], 'active': 1})
            self.assertIsNone(context.get())
            self.assertFalse(handoff.requests)
            handoff.switching = True
            response = await client.post('/work')
            self.assertEqual(response.status_code, 409)
            self.assertEqual(response.json(), {'detail': 'generation_handoff_in_progress'})
            with self.assertRaisesRegex(PolicyError, 'generation_handoff_busy'):
                await handoff.apply('second', CONFIG)


class CapacityTests(unittest.IsolatedAsyncioTestCase):
    async def test_cancelled_waiter_releases_and_stream_retains_slot(self):
        from engines.cognee.capacity import CapacityAsyncTransport

        request = httpx.Request('POST', CONFIG['endpoint'])
        gate = EndpointCapacity(CONFIG['endpoint'], limit=1)
        upstream = httpx.MockTransport(lambda received: httpx.Response(
            200, stream=httpx.ByteStream(received.headers['x-memlane-request-id'].encode())))
        transport = CapacityAsyncTransport(gate, upstream)
        response = await transport.handle_async_request(request)
        self.assertEqual(gate.active, 1)
        waiting = asyncio.create_task(gate.acquire_async(request))
        await asyncio.sleep(0)
        self.assertFalse(waiting.done())
        waiting.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await waiting
        with self.assertRaisesRegex(RuntimeError, 'generation_capacity_busy'):
            gate.reconfigure('http://other', 2, 'other')
        self.assertEqual(await response.aread(), request.headers['x-memlane-request-id'].encode())
        self.assertEqual(gate.active, 0)
        gate.reconfigure('http://other', 2, 'other')
        self.assertIsNone(await gate.acquire_async(request, matching_only=True))

    async def test_wait_timeout_extends_while_slots_make_progress_and_fails_when_stalled(self):
        request = httpx.Request('POST', CONFIG['endpoint'])
        gate = EndpointCapacity(CONFIG['endpoint'], limit=1, wait_timeout=0.06)

        # 1. Active progress keeps queued waiters alive beyond 1x wait_timeout.
        first = await gate.acquire_async(request)
        waiters = [asyncio.create_task(gate.acquire_async(request)) for _ in range(3)]
        await asyncio.sleep(0.01)

        async def drain(current):
            for w in waiters:
                await asyncio.sleep(0.035)
                gate.release(current)
                current = await w
            gate.release(current)

        await drain(first)
        self.assertEqual(gate.active, 0)

        # 2. Failed/5xx releases and prematurely closed unread 200 streams must NEVER forge progress.
        from engines.cognee.capacity import CapacityAsyncTransport, CapacityTransport

        gate2 = EndpointCapacity(CONFIG['endpoint'], limit=1, wait_timeout=0.05)
        h1 = await gate2.acquire_async(request)
        p0 = gate2._progress
        gate2.release(h1, succeeded=False)
        self.assertEqual(gate2._progress, p0)

        class _UnreadStream(httpx.AsyncByteStream, httpx.SyncByteStream):
            async def __aiter__(self):
                yield b'chunk'
            def __iter__(self):
                yield b'chunk'

        async_t = CapacityAsyncTransport(gate2, httpx.MockTransport(lambda _: httpx.Response(200, stream=_UnreadStream())))
        resp_a = await async_t.handle_async_request(request)
        await resp_a.aclose()
        self.assertEqual((gate2.active, gate2._progress), (0, p0))

        sync_t = CapacityTransport(gate2, httpx.MockTransport(lambda _: httpx.Response(200, stream=_UnreadStream())))
        resp_s = sync_t.handle_request(request)
        resp_s.close()
        self.assertEqual((gate2.active, gate2._progress), (0, p0))

        # Fully reading a 200 stream DOES advance progress.
        resp_ok = await async_t.handle_async_request(request)
        self.assertEqual(await resp_ok.aread(), b'chunk')
        self.assertEqual((gate2.active, gate2._progress), (0, p0 + 1))

        # 3. Zero successful completions for wait_timeout still fails fast (async + sync).
        stuck = await gate.acquire_async(request)
        with self.assertRaisesRegex(httpx.PoolTimeout, 'generation_capacity_wait_timeout'):
            await gate.acquire_async(request)
        with self.assertRaisesRegex(httpx.PoolTimeout, 'generation_capacity_wait_timeout'):
            await asyncio.to_thread(gate.acquire, request)
        self.assertEqual(len(gate._waiting), 0)
        gate.release(stuck)
        self.assertEqual(gate.active, 0)

    async def test_managed_loopback_bypasses_ambient_proxies(self):
        import litellm
        from engines.cognee.http_policy import generation_http_policy

        with patch.dict(os.environ, {'ALL_PROXY': 'http://proxy.invalid:9090'}, clear=True):
            async with generation_http_policy(endpoint='http://127.0.0.1:7777/v1'):
                for client in (litellm.aclient_session, litellm.client_session):
                    for endpoint in ('http://127.0.0.1:7777/v1', 'http://[::1]:7777/v1'):
                        self.assertIs(client._transport_for_url(httpx.URL(endpoint)), client._transport)
                    self.assertIsNot(client._transport_for_url(httpx.URL('https://provider.invalid/v1')), client._transport)

    async def test_wait_timeout_strictly_below_single_llm_request_timeout(self):
        import openai
        from engines.cognee.capacity import DEFAULT_CONCURRENCY_LIMIT, DEFAULT_WAIT_TIMEOUT, SINGLE_LLM_REQUEST_TIMEOUT
        from engines.cognee.http_policy import generation_http_policy

        self.assertGreater(DEFAULT_WAIT_TIMEOUT, 0)
        self.assertLess(DEFAULT_WAIT_TIMEOUT, SINGLE_LLM_REQUEST_TIMEOUT)
        self.assertLess(DEFAULT_WAIT_TIMEOUT, openai.DEFAULT_TIMEOUT.read)
        gate = EndpointCapacity(None)
        self.assertEqual(gate.limit, DEFAULT_CONCURRENCY_LIMIT)
        self.assertEqual(gate.wait_timeout, DEFAULT_WAIT_TIMEOUT)
        async with generation_http_policy(endpoint=CONFIG['endpoint']) as policy_gate:
            self.assertEqual(policy_gate.limit, 4)
            self.assertEqual(policy_gate.wait_timeout, DEFAULT_WAIT_TIMEOUT)
            self.assertLess(policy_gate.wait_timeout, SINGLE_LLM_REQUEST_TIMEOUT)
