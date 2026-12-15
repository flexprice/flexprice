---
name: api-endpoint
description: Use when adding or changing a public API endpoint, request or response DTO, or route.
---

# Change a public endpoint

Read [handler conventions](../../../internal/api/v1/AGENTS.md) and use [discover](../discover/SKILL.md) to trace the closest endpoint. For expansion, check the registry in `internal/types/expand.go`.

Work outward through the affected layers.

1. Start with the domain model and repository contract. For storage changes follow the [schema](../../../ent/schema/AGENTS.md) and [repository](../../../internal/repository/ent/AGENTS.md) instructions.
2. Implement the operation in the owning service. Check how the neighbouring endpoint wires its dependencies.
3. In the DTO, use `Validate()` and the existing `To<Entity>()` or `From<Entity>()` conversion pattern. Keep decimals as strings on the wire.
4. Match the handler and Swagger annotations to the route in `internal/api/router.go`. After `make swagger`, inspect the generated operation, scope and schemas for unintended contract changes.

Use [self-review](../self-review/SKILL.md) to check the other entry points and verification evidence.
