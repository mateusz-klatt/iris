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
identity, canonical checkout, aliases and full baseline in that snapshot. The
branch is no condition of its own: the reply carries none, and an Execution keeps
the branch of its registration. A branch matters only where the writer would
record it on an automatic claim, and that is a claim change. Use the writer when
the checkout is shared, a claim would change, a scope or staged proof is
involved, an execution needs recovery, or expiry work is due.
Any uncertainty takes the existing writer path, which also handles refusals and
credentials without a host binding.

The saved hook sighting, session sighting and monotonic lease renewal must all
be present and younger than five seconds. Require strictly more than half of the
ordinary lease to remain. A read does not extend the lease or move the expiry
clock. An opted-in reply reports the remaining lease, and every reply reports the
snapshot's current mail and claim-release attention. A read omits the generic
global change event. Actual changes still emit their events. Bearer accounting
and host mismatch diagnostics continue through the existing paths.

## Counters

The hub counts every call of the plain reconcile operation once, as a `hit` or
under the first check that sent it to the writer. It logs the counts as one
`shell read summary` line with the writer summary, once a minute, and no line for
a minute without such a call. They live in memory and hold fixed names and
numbers only.

| Name | Why the call went to the writer |
|---|---|
| `request` | The read path never answers such a request: a first registration, retry or succession, a scope or staged proof, an Execution named by ID, a source other than a hook, a credential in the remote URL |
| `credential` | No host-bound credential, or the credential or its repository rights were refused |
| `no_session` | No active session in a repository has that name |
| `identity` | Another generation, process or single-session flag |
| `lease` | The session needs recovery, or at most half of its lease remains |
| `stale` | The hook sighting, session sighting or renewal is outside the five seconds |
| `checkout` | The checkout is not writable or not known yet, or its identity, root or aliases differ |
| `other_checkout` | The checkout is known and is not the session's own |
| `shared` | Another active session is registered in the checkout |
| `claim` | The writer may change a claim's branch or boot epoch |
| `baseline` | No snapshot is stored, or only a reduced one |
| `status` | The Git status changed |
| `path` | The status is unchanged and contains an unusable path |
| `expiry` | Expiry work is due somewhere in the hub |
| `read_error` | The snapshot failed, or the caller gave up during the read |

`status` is work that only the writer can do. Most other names mark a limit of the
read path, not proof that the writer had nothing else to change. A call counts
only under the first check that fails, in the order of the code, so removing that
check does not turn all its calls into hits: a later one can still stop them. The
counts name no session, host or repository. They do not include the scoped
operation, which always takes the writer and shares the writer summary's
`reconcile` group. That group also counts a call when it leaves the writer, which
can be an interval later, so the two lines need not add up.
