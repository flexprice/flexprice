import json
import re

import httpx

from flexprice._hooks.event_defaults import EventDefaultsHook, _rewritten


def run(url, body):
    req = httpx.Request("POST", url, json=body)
    hook = EventDefaultsHook()
    first = hook.before_request(None, req)
    second = hook.before_request(None, req)
    return req, first, second


def test_fills_and_reuses_across_attempts():
    req, first, second = run("https://api.test/v1/events?x=1", {"event_name": "a"})
    sent = json.loads(first.content)
    assert sent["event_id"]
    assert re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z", sent["timestamp"])
    assert first is second and first.content == second.content
    assert first.headers["content-length"] == str(len(first.content))


def test_caller_values_unchanged():
    body = {"event_id": "mine", "timestamp": "2020-01-01T00:00:00Z"}
    req, first, _ = run("https://api.test/v1/events", body)
    assert first is req
    assert req not in _rewritten


def test_bulk_fills_each_item():
    _, first, _ = run(
        "https://api.test/v1/events/bulk",
        {"events": [{"event_id": "mine"}, {"event_name": "b"}]},
    )
    events = json.loads(first.content)["events"]
    assert events[0]["event_id"] == "mine" and events[0]["timestamp"]
    assert events[1]["event_id"] and events[1]["timestamp"]


def test_other_endpoints_and_bad_bodies_untouched():
    req, first, _ = run("https://api.test/v1/customers", {"name": "x"})
    assert first is req
    bad = httpx.Request("POST", "https://api.test/v1/events", content=b"not json")
    assert EventDefaultsHook().before_request(None, bad) is bad
