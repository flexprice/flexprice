---
name: discover
description: Use before introducing a type, helper, query, dependency or validation rule to find the Flexprice code and tests that already own the behaviour.
---

# Find the owner

Search for the wire value or error hint as well as the Go name. Trace a neighbouring feature from its caller to the code that decides the behaviour and the test that proves it.

Before adding a symbol, identify the closest existing one and the concrete reason it cannot serve this caller. Check its other callers before extending it. Keep this in working notes unless the tradeoff matters to a reviewer.
