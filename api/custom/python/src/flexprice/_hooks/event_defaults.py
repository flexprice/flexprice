import json
import uuid
import weakref
from datetime import datetime, timezone
from typing import Optional

import httpx

from .types import BeforeRequestContext, BeforeRequestHook

# Rewritten request per original request.
_rewritten = weakref.WeakKeyDictionary()


def _fill_event(event) -> bool:
    if not isinstance(event, dict):
        return False
    changed = False
    if event.get("event_id") in (None, ""):
        event["event_id"] = str(uuid.uuid4())
        changed = True
    if event.get("timestamp") in (None, ""):
        event["timestamp"] = (
            datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")
        )
        changed = True
    return changed


def _fill_body(path: str, data) -> bool:
    if path.endswith("/events/bulk"):
        events = data.get("events") if isinstance(data, dict) else None
        if not isinstance(events, list):
            return False
        return any([_fill_event(e) for e in events])
    return _fill_event(data)


def _rewrite(request: httpx.Request) -> httpx.Request:
    path = request.url.path.rstrip("/")
    if request.method != "POST" or not path.endswith(("/events", "/events/bulk")):
        return request
    try:
        data = json.loads(request.content)
    except ValueError:
        return request
    if not _fill_body(path, data):
        return request
    headers = httpx.Headers(request.headers)
    headers.pop("content-length", None)
    return httpx.Request(
        request.method,
        request.url,
        headers=headers,
        content=json.dumps(data).encode(),
        extensions=request.extensions,
    )


class EventDefaultsHook(BeforeRequestHook):
    """Fills event_id and timestamp once per call; retries reuse them."""

    def before_request(
        self, hook_ctx: BeforeRequestContext, request: httpx.Request
    ) -> Optional[httpx.Request]:
        rewritten = _rewritten.get(request)
        if rewritten is not None:
            return rewritten
        rewritten = _rewrite(request)
        if rewritten is not request:
            _rewritten[request] = rewritten
        return rewritten
