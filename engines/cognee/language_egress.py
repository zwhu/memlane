"""LLM HTTP egress language policy for Cognee distillation requests.

Replaces source edits on upstream prompt ``.txt`` files by injecting
``knowledge_language_instructions()`` into matching distillation/extraction
system prompts on the outbound HTTP transport boundary.
"""
import copy, json
from contextlib import contextmanager
from contextvars import ContextVar

import httpx

from . import COMPONENT_MANIFEST, cognee_adapter_rules

LANGUAGE_MARKER = 'MEMLANE DEFAULT LANGUAGE ('
DISTILLATION_PROMPT_SIGNATURES = tuple(cognee_adapter_rules()['distillation_prompt_signatures'])
_KNOWLEDGE_LANGUAGE_PROMPT = (COMPONENT_MANIFEST.parent / 'prompts' / 'cognee-knowledge-language.txt').read_text(encoding='utf-8')
DEFAULT_LANGUAGE = 'zh-CN'
_default_language = DEFAULT_LANGUAGE
_language = ContextVar('memlane_output_language', default=None)

def set_default_language(lang):
    global _default_language
    _default_language = lang if lang else DEFAULT_LANGUAGE

def current_output_language():
    selected = _language.get()
    return _default_language if selected is None else selected

@contextmanager
def scoped_output_language(lang):
    token = _language.set(current_output_language() if lang is None else lang)
    try:
        yield
    finally:
        _language.reset(token)


def knowledge_language_instructions(language=None):
    language = current_output_language() if language is None else language
    if not language or language in ('passthrough', 'none'):
        return ''
    if language == DEFAULT_LANGUAGE:
        return _KNOWLEDGE_LANGUAGE_PROMPT
    return (_KNOWLEDGE_LANGUAGE_PROMPT.replace('(zh-CN)', f'({language})')
            .replace('Simplified Chinese (简体中文)', language)
            .replace('concise Chinese', f'concise {language}'))


def is_distillation_prompt(text):
    """Return True when *text* contains an official distillation/extraction prompt."""
    return isinstance(text, str) and any(sig in text for sig in DISTILLATION_PROMPT_SIGNATURES)


def _append_instruction(text):
    if not is_distillation_prompt(text) or LANGUAGE_MARKER in text:
        return text, False
    instruction = knowledge_language_instructions()
    return text + instruction, bool(instruction)


def _rewrite_blocks(value, *, text_key='text'):
    if isinstance(value, str):
        return _append_instruction(value)
    if isinstance(value, list):
        changed = False
        out = []
        for item in value:
            if isinstance(item, dict) and isinstance(item.get(text_key), str):
                updated, hit = _append_instruction(item[text_key])
                if hit:
                    changed = True
                    out.append({**item, text_key: updated})
                    continue
            out.append(item)
        return (out if changed else value), changed
    return value, False


def inject_language_in_payload(payload):
    """Return ``(payload_or_copy, changed)`` after idempotent language injection."""
    if not isinstance(payload, dict):
        return payload, False
    changed = False
    updated = None

    def ensure_copy():
        nonlocal updated
        if updated is None:
            updated = copy.copy(payload)
        return updated

    for key in ('messages', 'input'):
        msgs = payload.get(key)
        if isinstance(msgs, list):
            new_msgs = []
            list_changed = False
            for msg in msgs:
                if isinstance(msg, dict) and msg.get('role') in ('system', 'developer') and 'content' in msg:
                    new_content, hit = _rewrite_blocks(msg['content'])
                    if hit:
                        list_changed = True
                        new_msgs.append({**msg, 'content': new_content})
                        continue
                new_msgs.append(msg)
            if list_changed:
                changed = True
                ensure_copy()[key] = new_msgs

    if isinstance(payload.get('instructions'), str):
        new_inst, hit = _append_instruction(payload['instructions'])
        if hit:
            changed = True
            ensure_copy()['instructions'] = new_inst

    if 'system' in payload:
        new_sys, hit = _rewrite_blocks(payload['system'])
        if hit:
            changed = True
            ensure_copy()['system'] = new_sys

    for key in ('systemInstruction', 'system_instruction'):
        inst = payload.get(key)
        if isinstance(inst, dict) and isinstance(inst.get('parts'), list):
            new_parts, hit = _rewrite_blocks(inst['parts'], text_key='text')
            if hit:
                changed = True
                ensure_copy()[key] = {**inst, 'parts': new_parts}

    return (updated if changed else payload), changed


def rewrite_llm_request(request):
    """Rewrite an ``httpx.Request`` in-flight if it carries a matching distillation prompt."""
    ctype = (request.headers.get('content-type') or '').split(';', 1)[0].strip().lower()
    if request.method.upper() != 'POST' or ctype != 'application/json':
        return request
    try:
        raw = request.content
        payload = json.loads(raw) if raw else None
    except (httpx.RequestNotRead, ValueError):
        return request
    rewritten, changed = inject_language_in_payload(payload)
    if not changed:
        return request
    headers = httpx.Headers(request.headers)
    headers.pop('content-length', None)
    return httpx.Request(method=request.method, url=request.url, headers=headers,
                         content=json.dumps(rewritten, ensure_ascii=False).encode('utf-8'),
                         extensions=dict(request.extensions) if request.extensions else None)
