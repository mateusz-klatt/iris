# ADR 058. Read unchanged shell reconciles

## Decision

In a combined shell reconcile, the writer normally renews the session and
stores its Git status in one transaction. Each shell command sends a before and
an after snapshot. On 1 January 2027, repeated registrations and reconciles took
most of the Iris writer's time during a burst of concurrent use. In a separate
Windows scratch run, 52 of 56 full reconciles left both Git status and claims
unchanged. This controlled workload does not establish a production hit rate.

A hook with a host-bound credential and a current generation can read an
unchanged full snapshot. Authorize the credential, host, execution and repository
rights in the same query-only transaction used to reply. Check the process
identity, canonical checkout, branch, aliases and full baseline in that snapshot.
Use the writer when the checkout is shared, a claim would change, a scope or
staged proof is involved, an execution needs recovery, or expiry work is due.
Any uncertainty takes the existing writer path, which also handles refusals and
credentials without a host binding.

The saved hook sighting, session sighting and monotonic lease renewal must all
be present and younger than five seconds. Require strictly more than half of the
ordinary lease to remain. A read does not extend the lease or move the expiry
clock. An opted-in reply reports the remaining lease, and every reply reports the
snapshot's current mail and claim-release attention. A read omits the generic
global change event. Actual changes still emit their events. Bearer accounting
and host mismatch diagnostics continue through the existing paths.
