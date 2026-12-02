"""LLM HTTP egress language policy for Cognee distillation requests.

Replaces source edits on upstream prompt ``.txt`` files by injecting
``knowledge_language_instructions()`` into matching distillation/extraction
system prompts on the outbound HTTP transport boundary.
"""
import json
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


def _rewrite_text(text):
    if is_distillation_prompt(text) and LANGUAGE_MARKER not in text:
        if instruction := knowledge_language_instructions():
            return text + instruction
    return text


def _rewrite_list(items, rewrite):
    updated = [rewrite(item) for item in items]
    return items if all(new is old for new, old in zip(updated, items)) else updated


def _rewrite_field(value, key, rewrite):
    if not isinstance(value, dict) or key not in value:
        return value
    old = value[key]
    new = rewrite(old)
    return value if new is old else {**value, key: new}


def _rewrite_blocks(value):
    if isinstance(value, list):
        return _rewrite_list(value, lambda block: _rewrite_field(block, 'text', _rewrite_text))
    return _rewrite_text(value)


def _rewrite_message(message):
    if isinstance(message, dict) and message.get('role') in ('system', 'developer'):
        return _rewrite_field(message, 'content', _rewrite_blocks)
    return message


def _rewrite_instruction(instruction):
    if isinstance(instruction, dict) and isinstance(instruction.get('parts'), list):
        return _rewrite_field(instruction, 'parts', _rewrite_blocks)
    return instruction


def inject_language_in_payload(payload):
    """Return ``(payload_or_copy, changed)`` after idempotent language injection."""
    if not isinstance(payload, dict):
        return payload, False
    updates = {}
    for key in ('messages', 'input'):
        if isinstance(items := payload.get(key), list) and (new := _rewrite_list(items, _rewrite_message)) is not items:
            updates[key] = new
    for key, rewrite in (('instructions', _rewrite_text), ('system', _rewrite_blocks),
                         ('systemInstruction', _rewrite_instruction), ('system_instruction', _rewrite_instruction)):
        if key in payload and (new := rewrite(payload[key])) is not payload[key]:
            updates[key] = new
    return ({**payload, **updates}, True) if updates else (payload, False)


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
