/** Exercise the installed pi loader against a loopback Go gateway contract. */
import assert from 'node:assert/strict';
import { cp, mkdir, mkdtemp, readFile, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const repository = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const packageRoot = process.argv[2];
if (!packageRoot) throw new Error('usage: node test_pi_extension.mjs <installed-pi-package>');
const root = await realpath(await mkdtemp(join(tmpdir(), 'memlane-pi-extension-')));
const calls = [];
let denied = false;
let emptyRecall = false;
const server = createServer(async (req, res) => {
  let raw = '';
  for await (const chunk of req) raw += chunk;
  calls.push({ path: req.url, token: req.headers['x-api-key'], ...JSON.parse(raw) });
  res.setHeader('Content-Type', 'application/json');
  if (req.url === '/recall') {
    res.statusCode = denied ? 403 : 200;
    res.end(JSON.stringify(emptyRecall
      ? { ok: true, hits: [], context: '' }
      : { ok: true, hits: [{ title: 'Project', snippet: 'synthetic lesson' }] }));
  } else if (req.url === '/ingest') {
    if (calls.at(-1).message_id === 'tool:low-signal') {
      res.statusCode = 200;
      res.end(JSON.stringify({ ok: true, accepted: false, status: 'skipped_low_signal_trace' }));
    } else {
      res.statusCode = 202;
      res.end(JSON.stringify({ status: 'queued' }));
    }
  } else {
    res.end(JSON.stringify({ jsonrpc: '2.0', id: 1, result: { structuredContent: { ok: true } } }));
  }
});
try {
  const listening = once(server, 'listening');
  server.listen(0, '127.0.0.1');
  await listening;
  for (const key of Object.keys(process.env)) {
    if (/^(COGNEE_|MEMLANE_|PI_|LLM_|EMBEDDING_|OPENAI_|ANTHROPIC_|GEMINI_)/.test(key)) delete process.env[key];
  }
  process.env.HOME = join(root, 'home');
  process.env.XDG_CACHE_HOME = join(root, 'cache');
  await mkdir(process.env.HOME);
  const extensionDir = join(root, 'extensions', 'memlane-cognee');
  await cp(join(repository, 'core/hooks/assets/pi'), extensionDir, { recursive: true });
  const tokenFile = join(root, 'agent.key');
  await writeFile(tokenFile, 'synthetic-key\n', { mode: 0o600 });
  await writeFile(join(extensionDir, 'host-binding.json'), JSON.stringify({
    gateway_url: `http://127.0.0.1:${server.address().port}`, token_file: tokenFile,
  }));
  for (const file of ['index.ts', 'tools.ts']) {
    assert.doesNotMatch(await readFile(join(extensionDir, file), 'utf8'), /child_process|\bspawn\b|agent_memory_adapter\.py/);
  }
  const { loadExtensions } = await import(pathToFileURL(join(packageRoot, 'dist/core/extensions/loader.js')).href);
  const loaded = await loadExtensions([join(extensionDir, 'index.ts')], process.env.HOME);
  assert.deepEqual(loaded.errors, []);
  assert.equal(loaded.extensions.length, 1);
  const extension = loaded.extensions[0];
  const declaredTypes = await readFile(join(packageRoot, 'dist/core/extensions/types.d.ts'), 'utf8');
  for (const event of extension.handlers.keys()) assert.ok(declaredTypes.includes(`on(event: "${event}"`), `undeclared pi event: ${event}`);
  assert.deepEqual([...extension.tools.keys()].sort(), ['cognee_health', 'cognee_recall', 'cognee_remember', 'memlane_read_archive']);
  const ctx = { cwd: root, sessionManager: { getSessionId: () => 'synthetic-session' } };
  const emit = async (name, value = {}) => {
    let result;
    for (const handler of extension.handlers.get(name) ?? []) result = await handler({ type: name, ...value }, ctx);
    return result;
  };
  await emit('session_start');
  await emit('before_agent_start', { prompt: 'synthetic question' });
  const stale = { role: 'custom', customType: 'memlane-cognee-context', content: 'stale memory', timestamp: 1, display: false };
  let context = await emit('context', { messages: [stale] });
  assert.equal(context.messages.length, 1);
  assert.equal(context.messages[0].content, '- Project: synthetic lesson');
  // RB-02: same-turn tool-use step & subsequent turn receive 200 empty from gateway
  // first-turn gate, and must re-attach the session's first-turn recalled context.
  emptyRecall = true;
  context = await emit('context', { messages: context.messages });
  assert.equal(context.messages.length, 1);
  assert.equal(context.messages[0].content, '- Project: synthetic lesson');
  await emit('agent_end');
  await emit('before_agent_start', { prompt: 'synthetic follow up' });
  context = await emit('context', { messages: context.messages });
  assert.equal(context.messages.length, 1);
  assert.equal(context.messages[0].content, '- Project: synthetic lesson');
  // ACL revocation (403) must immediately drop and clear the cached session context.
  denied = true;
  context = await emit('context', { messages: context.messages });
  assert.deepEqual(context.messages, []);
  denied = false;
  context = await emit('context', { messages: context.messages });
  assert.deepEqual(context.messages, []);
  emptyRecall = false;
  // Reset prompt back to Turn 1 question for the downstream capture_qa assertions.
  await emit('agent_end');
  await emit('before_agent_start', { prompt: 'synthetic question' });
  await emit('tool_execution_start', { toolCallId: 'low-signal', toolName: 'read', args: { path: 'README.md' } });
  await emit('tool_execution_end', { toolCallId: 'low-signal', toolName: 'read', result: { content: [{ type: 'text', text: 'file content' }] }, isError: false });
  await emit('tool_execution_start', { toolCallId: 'tool-1', toolName: 'bash', args: { command: 'synthetic' } });
  await emit('tool_execution_end', { toolCallId: 'tool-1', toolName: 'bash', result: { content: [{ type: 'text', text: 'x'.repeat(1100) + '\nfailed' }] }, isError: true });
  await emit('message_end', { message: { role: 'assistant', stopReason: 'toolUse', content: [{ type: 'text', text: 'intermediate tool commentary' }] } });
  await emit('message_end', { message: { role: 'assistant', stopReason: 'length', content: [{ type: 'text', text: 'truncated answer' }] } });
  await emit('message_end', { message: { role: 'assistant', stopReason: 'stop', content: [{ type: 'text', text: 'synthetic answer' }] } });
  await emit('tool_execution_end', { toolCallId: 'own-tool', toolName: 'cognee_recall', result: { text: 'memory' }, isError: false });
  await emit('agent_end');
  await emit('session_shutdown');
  const traces = calls.filter(c => c.path === '/ingest' && c.kind === 'capture_trace');
  assert.deepEqual(traces.map(trace => trace.message_id), ['tool:low-signal', 'tool:tool-1']);
  assert.equal(traces[1].content.status, 'error');
  assert.equal(traces[1].content.error_message.length, 1000);
  assert.ok(traces[1].content.error_message.endsWith('failed'));
  assert.deepEqual(traces[1].content.method_params, { command: 'synthetic' });
  const qa = calls.filter(c => c.path === '/ingest' && c.kind === 'capture_qa');
  assert.equal(qa.length, 1);
  assert.equal(qa[0].content.question, 'synthetic question');
  assert.equal(qa[0].content.answer, 'synthetic answer');
  assert.ok(qa[0].content.prompt_time);
  const recall = calls.filter(c => c.path === '/recall');
  assert.equal(recall.length, 5);
  assert.equal(recall[0].query, 'synthetic question');
  assert.equal(recall[0].mode, 'chunks');
  assert.equal(recall[2].query, 'synthetic follow up');
  assert.ok(calls.every(c => c.session_id === 'synthetic-session' && c.workspace === root));
  for (const [name, args] of Object.entries({ health: {}, remember: { data: 'note' } })) {
    const entry = extension.tools.get('cognee_' + name);
    const result = await (entry.definition ?? entry).execute('call', args, undefined, undefined, ctx);
    assert.equal(result.details.structuredContent.ok, true);
    assert.equal(calls.at(-1).path, '/mcp');
    assert.equal(calls.at(-1).method, 'tools/call');
    assert.equal(calls.at(-1).params.name, name);
    assert.equal(calls.at(-1).params.arguments.project_path, root);
  }
  const recallEntry = extension.tools.get('cognee_recall');
  const recallTool = recallEntry.definition ?? recallEntry;
  assert.deepEqual(recallTool.parameters.required, ['query']);
  assert.equal(recallTool.parameters.properties.query.type, 'string');
  assert.equal(recallTool.parameters.properties.query.maxLength, 16000);
  const queriesSchema = recallTool.parameters.properties.queries;
  assert.equal(queriesSchema.type, 'array');
  assert.equal(queriesSchema.maxItems, 4);
  assert.equal(queriesSchema.items.type, 'string');
  assert.equal(queriesSchema.items.maxLength, 512);
  assert.match(queriesSchema.description, /Optional 0–4 colloquial, symptom-oriented, or bilingual synonyms/);
  assert.ok(queriesSchema.description.includes('Example: query="包管理器", queries=["pnpm", "npm", "package manager", "依赖管理"]'));
  assert.equal(recallTool.parameters.properties.mode, undefined);
  const alternateQueries = ['pnpm', 'npm', 'package manager'];
  for (const [args, expected] of [
    [{ query: 'note' }, { query: 'note', project_path: root }],
    [{ query: 'note', queries: undefined }, { query: 'note', project_path: root }],
    [{ query: '包管理器', queries: alternateQueries }, { query: '包管理器', queries: alternateQueries, project_path: root }],
  ]) {
    const result = await recallTool.execute('call', args, undefined, undefined, ctx);
    assert.equal(result.details.structuredContent.ok, true);
    assert.equal(calls.at(-1).path, '/mcp');
    assert.equal(calls.at(-1).method, 'tools/call');
    assert.equal(calls.at(-1).params.name, 'recall');
    assert.deepEqual(calls.at(-1).params.arguments, expected);
  }
  const rememberEntry = extension.tools.get('cognee_remember');
  const firstRemember = calls.find(c => c.path === '/mcp' && c.params?.name === 'remember');
  assert.ok(typeof firstRemember.params.arguments.idempotency_key === 'string' && firstRemember.params.arguments.idempotency_key.startsWith('pi:'));
  await (rememberEntry.definition ?? rememberEntry).execute('call-retry', { data: 'note' }, undefined, undefined, ctx);
  assert.equal(calls.at(-1).params.arguments.idempotency_key, firstRemember.params.arguments.idempotency_key);
  await (rememberEntry.definition ?? rememberEntry).execute('call-explicit', { data: 'note', idempotency_key: 'explicit-pi-key' }, undefined, undefined, ctx);
  assert.equal(calls.at(-1).params.arguments.idempotency_key, 'explicit-pi-key');
  const memory = {
    kind: 'memory', title: 'Publication', statement: 'Publish atomically', why_learned: 'Observed rollback',
    lesson_type: 'state', state_key: 'publication', source_message_ids: ['synthetic-entry'], search_terms: ['commit barrier'],
  };
  await (rememberEntry.definition ?? rememberEntry).execute('reflect', memory, undefined, undefined, ctx);
  const reflected = calls.at(-1);
  assert.equal(reflected.params.name, 'remember');
  const { idempotency_key: reflectedKey, ...reflection } = reflected.params.arguments;
  assert.ok(reflectedKey.startsWith('pi:'));
  assert.deepEqual(reflection, { ...memory, session_id: 'synthetic-session', project_path: root });
  await (rememberEntry.definition ?? rememberEntry).execute('reflect-retry', memory, undefined, undefined, ctx);
  assert.equal(calls.at(-1).params.arguments.idempotency_key, reflectedKey);
  assert.ok(calls.every(c => c.token === 'synthetic-key'));
  const requests = calls.length;
  process.env.MEMLANE_PROCESSING_SESSION = '1';
  await emit('before_agent_start', { prompt: 'processing' });
  assert.deepEqual((await emit('context', { messages: [stale] })).messages, []);
  await emit('tool_execution_end', { toolCallId: 'internal', toolName: 'bash' });
  assert.equal(calls.length, requests);
  console.log(JSON.stringify({ status: 'passed', boundary: 'real_pi_loader_loopback_gateway', tools: extension.tools.size, trace: traces.length, qa: qa.length }));
} finally {
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
