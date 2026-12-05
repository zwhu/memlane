/** Adapted from @kerryhatcher/pi-cognee 0.1.0, src/tools.ts.
 * Upstream commit: 5807e9e5e8231db8b04c0d1d7fb4c5dd3a28dd9b.
 * MIT, Copyright (c) 2026 Kerry Hatcher; see LICENSE.pi-cognee.
 * Memlane: retain three tool names (delete is desktop-only), constrain targets, replace backend.
 */
import { createHash } from "node:crypto";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

export type MemoryCall = (path: string, payload: Record<string, unknown>, signal?: AbortSignal) =>
  Promise<Record<string, unknown>>;

function deterministicRememberKey(cwd: string, data: string, explicit?: string): string {
  const trimmed = typeof explicit === "string" ? explicit.trim() : "";
  if (trimmed) return trimmed;
  return "pi:" + createHash("sha256").update(JSON.stringify([cwd, data])).digest("hex");
}

export function registerTools(pi: ExtensionAPI, call: MemoryCall) {
  const tool = async (ctx: ExtensionContext, name: string, args: Record<string, unknown>, signal?: AbortSignal) => {
    const reply = await call("/mcp", { jsonrpc: "2.0", id: 1, method: "tools/call",
      params: { name, arguments: { ...args, project_path: ctx.cwd } } }, signal);
    const result = reply.result ?? reply.error ?? reply;
    return { content: [{ type: "text" as const, text: JSON.stringify(result) }], details: result };
  };
  pi.registerTool({
    name: "cognee_health", label: "Cognee Health",
    description: "Check this managed connection and current project permissions.",
    parameters: Type.Object({}),
    async execute(_id, _params, signal, _update, ctx) { return tool(ctx, "health", {}, signal); },
  });
  pi.registerTool({
    name: "cognee_remember", label: "Remember (Store Memory)",
    description: "Store text or submit a reflected memory with source entry IDs from the current session.",
    parameters: Type.Object({
      data: Type.Optional(Type.String({ maxLength: 32000, description: "Text content to store." })),
      kind: Type.Optional(Type.Union([Type.Literal("document"), Type.Literal("capture_qa"), Type.Literal("capture_trace"), Type.Literal("memory")])),
      title: Type.Optional(Type.String()),
      statement: Type.Optional(Type.String()),
      why_learned: Type.Optional(Type.String()),
      lesson_type: Type.Optional(Type.String()),
      state_key: Type.Optional(Type.String()),
      source_message_ids: Type.Optional(Type.Array(Type.String())),
      search_terms: Type.Optional(Type.Array(Type.String())),
      idempotency_key: Type.Optional(Type.String({ maxLength: 256, description: "Optional idempotency key for safe retries." })),
    }),
    async execute(_id, params, signal, _update, ctx) {
      const { data, idempotency_key: explicit, ...fields } = params;
      if (fields.kind === "memory") {
        const { kind, title, statement, why_learned, lesson_type, state_key, source_message_ids, search_terms } = fields;
        const payload = {
          kind, session_id: ctx.sessionManager.getSessionId(),
          title, statement, why_learned, lesson_type, state_key, source_message_ids, search_terms,
        };
        const idempotency_key = deterministicRememberKey(ctx.cwd, JSON.stringify(payload), explicit);
        return tool(ctx, "remember", { ...payload, idempotency_key }, signal);
      }
      const idempotency_key = deterministicRememberKey(ctx.cwd, data ?? "", explicit);
      return tool(ctx, "remember", { ...fields, content: data, idempotency_key }, signal);
    },
  });
  pi.registerTool({
    name: "cognee_recall", label: "Recall Memory",
    description: "Recall authorized current project and common knowledge; project conventions take priority. Include queries to improve lexical and graph recall with alternate terms. Call memlane_read_archive to inspect exact original wording/context.",
    parameters: Type.Object({
      query: Type.String({ maxLength: 16000, description: "Natural-language query." }),
      mode: Type.Optional(Type.Union([Type.Literal("hybrid"), Type.Literal("graph"), Type.Literal("chunks")])),
      queries: Type.Optional(Type.Array(Type.String({ maxLength: 512 }), {
        maxItems: 4,
        description: 'Provide 1–4 synonyms, bilingual variants, or specific tool or symbol names for lexical and graph recall. Example: query="包管理器", queries=["pnpm", "npm", "package manager", "依赖管理"].',
      })),
    }),
    async execute(_id, params, signal, _update, ctx) {
      const args = Array.isArray(params.queries) ? { query: params.query, queries: params.queries } : { query: params.query };
      return tool(ctx, "recall", { ...args, mode: params.mode }, signal);
    },
  });
  pi.registerTool({
    name: "memlane_read_archive", label: "Read Archived Conversation",
    description: "Read exact archived QA turns or tool traces by archive_id, entry_id, document_id, or session_id within authorized projects.",
    parameters: Type.Object({
      archive_id: Type.Optional(Type.String()),
      entry_id: Type.Optional(Type.String()),
      document_id: Type.Optional(Type.String()),
      session_id: Type.Optional(Type.String()),
      context_turns: Type.Optional(Type.Integer({ minimum: 0, maximum: 5 })),
      limit: Type.Optional(Type.Integer({ minimum: 1, maximum: 10 })),
      before_archive_id: Type.Optional(Type.String()),
      after_archive_id: Type.Optional(Type.String()),
      include_traces: Type.Optional(Type.String()),
      contains: Type.Optional(Type.String({ maxLength: 200 })),
    }),
    async execute(_id, params, signal, _update, ctx) {
      return tool(ctx, "read_archive", params as Record<string, unknown>, signal);
    },
  });
}
