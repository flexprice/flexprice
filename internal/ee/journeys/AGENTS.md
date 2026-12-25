# Customer journeys

A journey follows one customer through the features they use together, across billing periods, and checks the amounts they see. It is where a combination of features is tested. A rule inside one feature belongs beside that feature's code.

## Before you write one

- Look for the journey that already has your customer in it and add a step. A new journey needs a customer who does something different, not a new value for an old step.
- Name the step in one sentence a customer or their finance team would recognise. If the sentence needs a timing window, a corrupted row or a caller that does not exist, do not write it here.
- Say which wrong amount or state the new check would catch. Put that mistake in the code, watch the journey fail at that check, then take it out.

## Rules

- **Act as the product does.** Every step goes through a service or a scheduled workflow. Do not write to a repository, call an unexported helper or set a status by hand. The exceptions are `use`, which stores usage the way the event consumer does, and the tenant and environment in `createEnvironment`.
- **Let time pass, do not simulate it.** `advanceTo` runs the production schedules and the workflows they start. Never call the renewal, finalization or expiry job directly.
- **Work the amounts out by hand** and write them as literals, with the arithmetic in the check's message when it is not obvious. An expected value computed with the code under test proves nothing.
- **Check what the customer sees:** the invoice, the balance, the usage page, the subscription. Where a journey shows one amount in two places, such as a preview and its invoice, compare the two and check that neither is empty.
- **Keep to about ten steps.** A journey that needs more is two customers.

## Traps

- Journeys share one process-wide Temporal service, so they do not run in parallel.
- Everything inside `journey` runs on a fake clock that starts at the given date. A goroutine that never exits hangs it; build such things before the bubble, as `BaseServiceTestSuite` is.
- A service that starts a workflow missing from `startableWorkflows` fails the journey. Add the real workflow and its activities, never a stub.
- The stores are in memory. Column types, constraints, replica lag and SQL filters need a `pgintegration` test.
