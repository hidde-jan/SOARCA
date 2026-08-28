# Redesigning Fin as an HTTP/JSON pull (GitLab-Runner-style) protocol

Context: no Fin implementation is mature/in production yet, so this treats the
transport and wire protocol as free to change. Goal: HTTP+JSON (implementable
in any language, no client library dependency), robust by default, no
external broker required.

**Update:** the original version of this proposal used a push model
(SOARCA calls a `callback_url` on the Fin to dispatch commands). On
reflection, a **pull model** — Fins periodically poll SOARCA for work,
mirroring how [GitLab Runner](https://docs.gitlab.com/runner/) fetches jobs
— is the better default and is what's described below. The wire-level
payload shapes (command context, result envelope) are unchanged from the
original proposal; only the *direction and mechanics* of dispatch change.
See §2.6 for a direct comparison of the two.

## 1. What to keep from the current protocol vs. drop

The current protocol (`docs/content/en/docs/soarca-extensions/fin-protocol.md`,
`pkg/models/fin/fin.go`) conflates two things: **message shapes** (mostly
fine, reuse CACAO types already) and **MQTT-specific plumbing** (topics,
ack/nack as distinct messages, pub/sub broadcast control). Split accordingly:

### Keep (concepts and data shapes are sound)
- **Capability as the unit of registration** — a Fin process can expose
  multiple named capabilities, each independently addressable. Keep
  `capability_id`, `name`, `version`, and the example `step`/`agent`
  structures (useful for a future "browse available capabilities" GUI/API).
- **`fin_id` separate from `capability_id`** — still useful: lets SOARCA
  group capabilities by owning process for control/health purposes.
- **`Context` (execution_id / playbook_id / step_id / timeout)** — keep as
  the correlation identifiers, but actually populate `timeout`/`delay` from
  the step instead of hardcoding `1` (see §3 — this is a pre-existing bug,
  independent of transport).
- **CACAO `Variables` dict** (`pkg/models/cacao/variables.go`) — already a
  faithful, complete representation (type/value/constant/external); reuse
  as-is for both command input and result output.
- **`state: success|failure` result envelope** — simple and sufficient; keep.
- **Protocol/version fields** (`protocol_version` on register) — keep, so
  breaking changes can be detected/rejected explicitly.

### Drop (MQTT-specific, not needed over HTTP)
- **Topics** — HTTP already gives you addressing (a URL) and 1:1
  request/response; there's no need to design a topic-naming scheme.
- **`ack` / `nack` as separate message types** — an HTTP response *is* the
  ack/nack: `2xx` = accepted, `4xx/5xx` = rejected, with a body explaining
  why. Removing these also removes the exact bug called out in the previous
  review (ack not correlated to the right `message_id`) because the
  acknowledgement is now inherent to the specific HTTP call, not a
  separately-matched async message.
- **`security.channel_security` protocol field** — replace with actual
  transport security (HTTPS/TLS) and a bearer token, not a self-reported
  string with only `"plaintext"` ever implemented.
- **Broadcast `pause`/`resume`/`stop`/`progress` control messages** — pub/sub
  broadcast doesn't map cleanly to point-to-point HTTP. Re-scope as direct,
  targeted calls SOARCA makes to a specific Fin's control endpoint (see §2.4),
  or explicitly defer them (they're not implemented meaningfully today either
  — no code path exercises them).
- **The dual "persistent controller connection" + "ephemeral per-command
  connection" architecture** — an HTTP design has no equivalent distinction;
  every call is already independent and stateless.

## 2. Proposed design — pull-based, GitLab-Runner-style

Core idea: **SOARCA is the only server.** Every Fin is a pure client: it
registers, then repeatedly polls SOARCA asking "do you have a job for one of
my capabilities?", executes what it's given, and posts the result back — all
outbound calls, no listener required on the Fin side at all. This is
strictly better than the push/webhook variant above for the stated goals: no
inbound connectivity requirement on Fins (works behind arbitrary NAT/
firewalls), and it removes an entire class of "is this really SOARCA calling
me" auth problems since Fins never accept inbound traffic in the first
place.

### 2.1 Registration and assignment model — mirroring `gitlab-runner register` / `run`

Two problems to solve here, both raised directly:

1. **Registration should be a distinct, one-time step from running**, with
   the resulting credential persisted locally — so a Fin process can be
   killed and restarted without re-registering, exactly like
   `gitlab-runner register` (once) followed by `gitlab-runner run` (every
   start, reading `config.toml`).
2. **Playbook authors should assign work by a stable, human-chosen name —
   not a Fin's internal UUID** — the same way a `.gitlab-ci.yml` job picks
   runners via `tags: [docker, linux]`, never a specific runner ID.

**Token model — a deliberate simplification, not a GitLab copy.**
GitLab's actual API turns out to have *two different auth conventions*
depending on which surface you're looking at: its human/admin-facing
runner-management API (`GET/PUT /api/v4/runners/:id`, used by a person
with a personal access token) uses `Authorization`/`PRIVATE-TOKEN`
headers, while the machine-facing runner-*agent* protocol that
`gitlab-runner` itself calls (`POST /api/v4/jobs/request`,
`PUT /api/v4/jobs/{id}`, `PATCH /api/v4/jobs/{id}/trace`) puts its `token`
in the JSON body instead, and additionally splits that body token into
three tiers (registration token → runner token → per-job token). Those
are two legitimately different problems (human admin access vs.
agent-to-server auth), and this proposal only needs to solve the second
one. There's no need to import GitLab's exact shape to get that right —
the goal here is a *simple, defensible* model, not a *matching* one.

Decisions for this protocol:

- **The `fin_token` travels as a standard `Authorization: Bearer` header**
  on every Fin-initiated call (poll, result, status ping, unregister) —
  not in the request body. This is the more idiomatic HTTP shape (every
  HTTP client, proxy, and log-scrubbing tool already knows to treat that
  header as a credential), and it means `fin_id` never needs to be sent at
  all: **the token itself identifies the Fin**, so SOARCA looks up
  `fin_id` server-side from the (hashed) token on every call instead of
  trusting a client-supplied `fin_id` field. That removes an entire class
  of bug (a Fin sending a `fin_token` that doesn't match the `fin_id` it
  also sent) by construction, and shrinks every request body below to
  just the fields that are actually call-specific.
- **Two token tiers, not three.** A `registration_token` (coarse,
  admin/instance-level shared secret, configured server-side as
  `FIN_REGISTRATION_TOKEN`) gates *creating* a new Fin identity, and a
  `fin_token` (per-Fin, returned at registration, persisted locally) is
  used for everything that Fin does afterwards — poll, result submission,
  status ping, unregister. GitLab additionally scopes a third, per-job
  token so a leaked credential can only touch one job; that's a real
  security benefit, but it's not worth the extra moving part for this
  proposal right now: every Fin is already gated behind the admin-issued
  `registration_token`, this is beta software with no untrusted or
  third-party Fin operators yet, and a leaked `fin_token` can be revoked
  immediately via unregister (§2.4). If SOARCA later needs to support
  less-trusted or third-party Fin operators, revisiting this and adding a
  per-job token is a small, additive change — not a reason to carry the
  complexity now.
- **Resource IDs that aren't credentials still go in the body or path as
  plain fields** — `job_id`, for instance, identifies *which* job a result
  or status ping is about, and is sent as an ordinary body field; only the
  credential itself moves to the header.

**Registration** (a one-time, admin-gated call — see the token note above):
```
POST /api/v1/fins/register
```
```json
{
  "registration_token": "shared secret, see below",
  "display_name": "Example Pong Fin",
  "protocol_version": "1.0.0",
  "capabilities": [
    {
      "type": "pong",
      "description": "Ping/Pong capability",
      "version": "0.1.0",
      "step_examples": [
        {
          "type": "action",
          "id": "action--8f5c1e3a-2b3d-4e6f-9a1b-0c2d4e6f8a1b",
          "name": "pong",
          "commands": [
            { "type": "manual", "command": "pong" }
          ]
        }
      ]
    },
    {
      "type": "ping",
      "description": "Ping capability (same Fin process, second capability)",
      "version": "0.1.0"
    }
  ]
}
```
`capabilities` is an array — **a single Fin process/registration can offer
more than one `type`** (e.g. a Fin that bundles several related executors,
or simply wants to serve more than one tag out of one running instance,
same as a GitLab Runner registered with multiple tags). Nothing in this
protocol assumes a 1:1 Fin-to-type relationship; it's N Fins : M types in
general, in both directions.
Response (`201 Created`):
```json
{
  "fin_id": "fin-9f2c1e3a",
  "fin_token": "opaque-per-fin-secret",
  "poll_interval_seconds": 5,
  "long_poll_timeout_seconds": 25,
  "job_lease_seconds": 60
}
```
- `fin_id` is server-assigned (not client-chosen), avoiding UUID collisions
  and the current design's implicit trust that a Fin picks a unique id.
- **`capabilities[].type` is the routing key** (see §2.1b — this
  deliberately mirrors the spec's `AgentTarget.type`, the actual
  identifying field; `type` being "open-vocab" means the suggested
  vocabulary values are non-binding, any string is a legal `type`) — a
  stable string the Fin's *operator* chooses (e.g. `"ssh-executor"`,
  `"sigma-scanner"`), analogous to a GitLab runner tag. Multiple Fins, from
  different processes/hosts, can register a capability with the same
  `type` — SOARCA treats them as one interchangeable pool (see §2.2). This
  is the piece that removes the need for playbook authors to know any
  Fin-specific UUID. `description` (per capability) and the top-level
  `display_name` are free text for humans/logs only, matching the spec's
  actual intended use of the display (`name`) field; they play no role in
  routing.
- `POST /register` requires a coarse-grained **`registration_token`** (a
  single shared secret configured on the SOARCA side as
  `FIN_REGISTRATION_TOKEN`, distributed out-of-band to whoever is allowed
  to add Fins), sent as a plain body field — registration is the one call
  that happens *before* a Fin has any credential of its own, so there's no
  header to put it in yet. This closes a gap in the earlier version of
  this proposal: without gating registration itself, anyone reaching the
  SOARCA API could register a capability under a common `type` like
  `"ssh-executor"` and start receiving real commands and credentials meant
  for a legitimate Fin. `fin_token` (returned above) is a separate,
  finer-grained, per-Fin credential sent as an `Authorization: Bearer`
  header on every subsequent Fin-level call (poll, result submission,
  status ping, unregister) — never resent as a body field, and `fin_id`
  itself is never sent by the Fin again after registration, since SOARCA
  derives it from the token.

**Local persistence (Fin side).** The reference/first-party Fin
implementation should, on `register`, write `{soarca_url, fin_id,
fin_token, capability_types}` to a local file (e.g. `~/.soarca-fin/config.json`,
mirroring `config.toml`). `capability_types` here is purely for the Fin
process's own bookkeeping/logging (SOARCA already has the authoritative
copy server-side against `fin_id`, so it's never resent on `/poll` — see
§2.2). A separate `run` step simply reads that file and starts the poll
loop — no network call to "become known" is needed on every restart, and
no UUID ever has to be typed into a playbook or re-entered by an operator.
Losing/rotating a token is then a local, file-level concern: revoke it
server-side (an admin-triggered revoke, or the Fin's own `DELETE /api/v1/fins/{fin_id}`, §2.4) and the Fin re-registers to
obtain a new one.

### 2.1b Assigning steps to Fins — route on `type` (the identifier), keep `name` display-only

**This is a pre-existing modeling bug, not something introduced by the pull
redesign — worth fixing regardless of transport.** Per the CACAO spec,
`AgentTarget` has two *required* fields with clearly distinct jobs:
- `type` (open-vocab): the actual identifying/classifying value for this
  agent. "Open-vocab" here means the listed `agent-target-type-ov` values
  (`individual`, `organization`, `ai`, `aiagent`, ...) are a suggestion,
  not a closed enum — any string is valid, and in practice this is exactly
  the field meant to carry an implementation- or deployment-specific
  identifier like `"soarca-ssh"` or `"ssh-executor"`.
- `name` (string): explicitly documented as "meant to be displayed in a
  user interface or captured in a log message" — a human-readable label,
  not something meant to be parsed or matched on for routing.

SOARCA's executor currently routes on `data.agent.Name` instead
(`executor.capabilities[agent.name]`, `pkg/core/executors/action/action.go`)
— exactly backwards from the spec's intent, using the display field as the
identifier and leaving the actual identifier field (`type`) validated as
required but **never read**. This has already led to inconsistent values
in practice: built-in example playbooks all set `type: "soarca"` (a
reasonable-looking but functionally inert constant, since it's ignored),
while `examples/fin-playbook.json` sets `type: "net-address"` — a value
from the *target*-type vocabulary, not agent-type at all. Once a field
carries no executable meaning, nothing stops it from drifting into
whatever seems locally reasonable, which is exactly the confusing,
surprising state flagged here.

There's a second problem layered on top: **today's built-in capabilities
each register under a distinct `name` string** (`soarca-ssh`,
`soarca-http-api`, `soarca-openc2-http`, `soarca-powershell`,
`soarca-manual`) even though they're all just command handlers inside the
*same* SOARCA process/agent — there is exactly one SOARCA agent, not five.
Playbook authors currently have to memorize which name maps to which
capability module, which is unnecessary friction for something that's
really just "SOARCA, please run this ssh/http/openc2/powershell/manual
command" — the command's own `commands[].type` (the CACAO
`command-type-ov` value: `ssh`, `http-api`, `bash`, ...) *already*
disambiguates which handler should run it.

**Proposed fix, in two parts:**

1. **Routing key is `type`, matching the spec's intent — `name` is never
   read by the executor, only stored/displayed.** A Fin's
   `capabilities[].type` in the register payload (§2.1) *is* the string
   playbook authors put in `agent_definitions[...].type`; `name` on that
   same entry is free text for humans (dashboards, logs) and carries no
   routing meaning. This corrects an earlier draft of this section, which
   had proposed routing on `name` instead — that was backwards for the
   same reason SOARCA's current code is backwards: it's the field
   documented as display-only, not the identifier field.
2. **Collapse built-in agent routing to one SOARCA agent, disambiguated by
   command type, not by agent type.** Since SOARCA-hosted capabilities are
   all the same agent, a single `agent_definitions` entry (`type:
   "soarca"`) should suffice for *all* built-in command execution; the
   executor should dispatch internally based on `commands[].type` (already
   present on every command, already required, already exactly the CACAO
   `command-type-ov` value that names ssh/http-api/bash/etc.) instead of
   forcing playbook authors to also pick the right agent per capability.
   This removes the "extra friction and knowledge requirement" directly:
   authoring a playbook against SOARCA becomes "one agent, N command
   types" instead of "N agents, each secretly a proxy for a command type."
   A Fin-backed job, by contrast, still needs its own distinct `type` to
   route on, because unlike built-ins, multiple independent Fin processes
   may all claim to run e.g. `ssh` commands and something has to say which
   pool of them a given step is willing to use.

Concretely, an `agent_definitions` block simplifies from this...
```json
"agent_definitions": {
  "soarca--...": { "type": "soarca-ssh", "name": "SOARCA (ssh capability)" },
  "soarca--...": { "type": "soarca-http-api", "name": "SOARCA (http-api capability)" }
}
```
...to this — one built-in agent, disambiguated by the command's own type,
with `name` now doing only what it's meant to (a display label):
```json
"agent_definitions": {
  "soarca--...": { "type": "soarca", "name": "SOARCA" }
}
```
while a Fin pool keeps needing its own distinct `type`, because it's a
genuinely different, independently-scaled executor, not just another
command type SOARCA itself understands:
```json
"agent_definitions": {
  "ssh-executor--...": { "type": "ssh-executor", "name": "SSH execution pool" }
}
```
Playbook authors write `"ssh-executor"` in `type` exactly as they'd write
any built-in agent type (`soarca-ssh`, `soarca-http-api` today, or just
`soarca` after the collapse above) — no UUID, no knowledge of which
specific Fin process is currently alive, and `name` stays free to be
whatever's most useful in a UI (`"SSH execution pool (EU region)"`)
without touching routing at all. At dispatch time, SOARCA enqueues the job
under that `type` (not a specific `fin_id`); whichever currently-polling
Fin registered a capability with that `type` claims it first. This gives
you, for free:
- **Failover** — if one Fin instance serving `type: "ssh-executor"` dies,
  any other Fin registered with the same `type` keeps the playbook
  working, with zero playbook changes.
- **Load spreading** — multiple replicas of the same Fin capability
  naturally share load, same as a GitLab runner pool with shared tags.
- **No coupling between playbook authoring and Fin deployment/lifecycle** —
  a Fin can be redeployed, restarted, or replaced entirely as long as
  something keeps registering the same `type`.

If a playbook references a `type` with **no currently-live Fin**, don't
fail the step instantly (today's behavior) — queue it and surface a clear
"waiting for available capability: ssh-executor" status (bounded by the
step's own timeout, so it still fails eventually rather than hanging
forever). This matches the CI mental model of "job pending, no runner
available yet" rather than an immediate hard error, which is a more honest
reflection of a pull-based system where availability is inherently dynamic.

(Pinning to one *specific* Fin instance, e.g. a genuinely unique air-gapped
host, can still be supported as an edge case — allow the registered
capability `type` to optionally be the literal `fin_id` — but this should
not be the primary/documented path for playbook authors.)

### 2.2 Polling for work (replaces push dispatch)
```
POST /api/v1/fins/poll
Authorization: Bearer <fin_token>
```
```json
{ "concurrency_available": 1 }
```
The `fin_token` in the `Authorization` header is how SOARCA identifies
*and* authenticates the caller — it looks up `fin_id` server-side from the
token, so the Fin never needs to send `fin_id` itself (see §2.1). This
also keeps the credential out of application logs/request bodies that
might get dumped for debugging, and matches the conventional HTTP
credential shape any client library, proxy, or API gateway already
understands.

No `capability_types` here — that was redundant. Capabilities are declared
once, at `/register`, and stored server-side against `fin_id`; since the
`Authorization` header already identifies the calling Fin, SOARCA already
knows exactly which `type`(s) it serves without the Fin re-declaring them
on every call — the set only changes via an explicit `PATCH`/re-register,
not implicitly per-poll. (GitLab Runner works the same way: tags are fixed
at `gitlab-runner register`, not resent on every `jobs/request` poll.)

What *is* legitimately per-poll, and worth sending instead, is **the Fin's
current state/capacity** — this is the thing that actually changes
call-to-call and that GitLab Runner does report on every job request
(`system_id`, executor concurrency, etc.). `concurrency_available` (an
optional hint: "how many more jobs could I take on right now") lets SOARCA
prefer idle Fins in a `type` pool over busy ones, and gives an operator a
real signal on a Fin's dashboard beyond just "seen `N` seconds ago." A Fin
that only ever runs one job at a time can omit it or always send `1`/`0`.

SOARCA implements this as a **long poll**: if a job is already queued for
the calling Fin's registered type(s), respond immediately with it;
otherwise hold the request open (server-side, e.g. up to
`long_poll_timeout_seconds`) and respond as soon as one arrives, or with
`204 No Content` on timeout. Long polling avoids both the "short poll =
added latency" and "tight poll loop = wasted load" failure modes of naive
fixed-interval polling.
```json
// 200 OK when a job is available
{
  "job_id": "uuid",            // == message_id / lease handle
  "execution_id": "uuid",
  "playbook_id": "playbook--uuid",
  "step_id": "action--uuid",
  "capability_type": "ssh-executor",
  "lease_expires_in_seconds": 60,
  "step": { "name": "string", "description": "string", "timeout": 30, "delay": 0 },
  "commands": [
    { "type": "bash", "command": "string", "content": "string", "headers": {} },
    { "type": "bash", "command": "string (second command in this step, run after the first)" }
  ],
  "targets": [
    { "target": { "type": "net-address", "address": { "ipv4": ["..."] }, "port": "22" }, "authentication": { "...": "resolved cacao.AuthenticationInformation for this target" } }
  ],
  "variables": { "...": "cacao.Variables dict" }
}
```
This response body is exactly the context payload from §3 — nothing about
switching from push to pull, or from Fin-instance-routing to
type/tag-routing, changes what a Fin needs to know to execute a job, only
how the job reaches it.

**Job granularity: one job = one step, always — `commands[]` and
`targets[]` are both arrays in the same job, and SOARCA does not split by
target.** Earlier drafts of this section reasoned that per-target fan-out
should happen at the *job* boundary (one poll-able job per target) so that
independent targets could be picked up by different Fin instances in a
pool. That's wrong: **parallelism across targets doesn't require SOARCA to
split jobs at all** — it's entirely something a single Fin can do
internally (its own goroutines/threads/worker pool, with whatever
concurrency or rate limits it knows apply to its own environment) while
still executing each target's commands in the required order. Splitting by
target only added bookkeeping (per-target leases, per-target results,
deciding how many jobs a step produces) without buying anything a
capability author couldn't already do on their own side. So: **one job per
step, `targets` is just an array field on it (0, 1, or many), and the Fin
decides how to execute across those targets.**

This also incidentally fixes a real bug in the current executor. CACAO's
`targets[]` on an action step is optional, and the spec's only requirement
is fan-out semantics *if* multiple targets are given — it says nothing
about requiring at least one target to execute anything. SOARCA's current
code, though, uses a bare loop over `step.Targets` as its only execution
trigger:
```go
for _, command := range metadata.Step.Commands {
    for _, target := range metadata.Step.Targets {   // 0 targets => 0 iterations
        ...                                            // commands never run
    }
}
```
With an empty `targets` list — legal per spec, and true of
`examples/fin-playbook.json` as written, since it has no `targets` field at
all — this loop runs zero times and the step's commands never execute.
Making `targets` a plain (possibly empty) array on a single, always-created
job sidesteps that bug entirely: there's no loop whose iteration count
happens to determine whether anything runs.

Failure/result reporting needs to account for potentially many targets in
one job, but **SOARCA/CACAO only understand a single outcome per step** —
one `state` and one `variables` dict feed `on_completion` branching and
downstream interpolation; there is no per-target branching in the model.
So the result payload (§2.3) carries per-target detail *for reporting
only*, alongside the single aggregated `state`/`variables` that is what
SOARCA's step machinery actually consumes.

**Execution is isolated per target; the reported outcome is not — this is
a deliberate aggregation policy, since CACAO doesn't define one.** Within a
single target's command sequence, the first failing command still aborts
the rest of *that target's* sequence (matching today's abort-on-error
behavior for a single command chain), but a failure on one target should
not stop the Fin from still executing the others in the same job — today's
executor aborts the entire step on the very first error across *any*
target, which, on inspection, is itself just a side effect of the same
early-`return`-inside-a-nested-loop shortcut discussed above, not a
deliberate or spec-required behavior, and isn't worth preserving.
Concretely, the redesign adopts:
- **State: fail-if-any.** The step is reported `failure` if any target's
  sequence failed, `success` only if all of them succeeded. (The
  alternative, "succeed if any target succeeded," would silently hide
  partial failures from playbook authors — worse for a security
  orchestration tool where "did this actually run everywhere it needed
  to" matters.)
- **Variables: merge in `targets[]` array order, last write wins.** This
  is not a new ambiguity — it's exactly `cacao.Variables.Merge`'s existing
  `InsertOrReplace` behavior, which today's executor already relies on
  when merging variables across its per-command/per-target loop. Two
  targets producing the same variable name was already an unresolved
  question before this redesign; we're not making it worse, just making
  the (existing) ordering rule explicit.
- **Per-target detail is additive, not authoritative** — useful for the
  reporter/GUI/audit log ("target 3 of 5 failed with X"), but a playbook's
  `on_completion`/variable references only ever see the single aggregated
  result, exactly as today.

Implementation note: delivering the whole per-target command list to a
capability, instead of looping per-command outside it, is a change to the
`ICapability` interface itself (`Context.Commands []cacao.Command` and
`Context.Targets []cacao.AgentTarget` instead of singular `Command`/
`Target`), not something special-cased for Fin — built-ins adapt by moving
their existing per-command-per-target logic into an internal loop and
applying the same fail-if-any / last-write-wins aggregation described
above when they return their single `(state, variables)` result, giving
every capability consistent semantics, not just Fin.

**Job leasing.** When SOARCA hands out a job via poll, it marks that job
"claimed" with an expiry (`lease_expires_in_seconds`, mirrors a queue
visibility timeout, sized off the step's own `timeout` and expected to
cover however many targets the Fin ends up processing — sequentially or in
parallel is the Fin's call). If no result (or status ping, see §2.5)
arrives before the lease expires, SOARCA requeues the job — available to be
claimed again by any Fin registered under the same capability `type` —
or fails the step after
a configured number of retries. This directly replaces the old hardcoded
1-second timeout with an explicit, configurable lease, and it's what makes
a crashed Fin mid-execution a recoverable event instead of a silently stuck
step.

### 2.3 Submitting a result
```
PUT /api/v1/fins/jobs/{job_id}
Authorization: Bearer <fin_token>
```
```json
{
  "state": "success | failure",
  "variables": { "...": "cacao.Variables dict — the single, aggregated step outcome SOARCA consumes" },
  "error": "string, optional — populated on failure",
  "target_results": [
    {
      "target_index": 0,
      "state": "success | failure",
      "failed_command_index": 1,
      "variables": { "...": "cacao.Variables dict produced for this target" },
      "error": "string, optional"
    }
  ]
}
```
`job_id` (identifying *which* job this result belongs to) is now a path
parameter, not a body field — this is an update to a specific job
resource, so `PUT` on `/jobs/{job_id}` is the proper REST shape, matching
GitLab's own `PUT /api/v4/jobs/{id}`. The `fin_token` in the `Authorization`
header identifies/authenticates *who* is submitting it; SOARCA additionally
checks that the job being reported on was actually leased to this
`fin_id`, so a valid `fin_token` alone can't be used to submit a result
for someone else's job.
`state`/`variables`/`error` at the top level are the **only** fields
SOARCA's step machinery (`on_completion` branching, downstream variable
interpolation) reads — a Fin computes these using the fail-if-any /
last-write-wins rules from §2.2 before submitting. `target_results[]` is
optional, additive detail (one entry per target, or omitted/empty when
`targets` was empty) for the reporter/GUI/audit trail — it's not consumed
by playbook control flow, only by observability tooling, exactly mirroring
how CACAO itself only defines a single per-step outcome.

### 2.4 Liveness — the poll loop *is* the heartbeat
No separate heartbeat endpoint needed: SOARCA updates `last_seen` for a
`fin_id` on every `/poll` call, whether or not a job was returned. If a Fin
stops polling for longer than a configured threshold (a few multiples of
`poll_interval_seconds`), SOARCA does **not** remove its registration or
capabilities from the routing table — a stale registration is left in
place for operator visibility (surfaced as `stale: true` on
`GET /api/v1/fins[/{fin_id}]`) rather than silently disappearing. What
staleness *does* affect is new job dispatch: if every Fin currently
registered for a job's capability `type` is stale, SOARCA fails that step
immediately instead of enqueuing the job to wait out its own timeout
unclaimed. A crashed Fin (which by definition can't send a graceful
unregister) is therefore never mistaken for a live one, without any extra
protocol surface or background reaper needed. This is simpler than the
heartbeat-plus-TTL design in the push variant, because polling for work
and reporting liveness are the same call.


Important implementation note for Fin authors: **the poll loop must run
independently of job execution** (its own thread/task, on its own
schedule), the same way `gitlab-runner`'s "request job" loop is decoupled
from its executor slots. Otherwise a single long-running job blocks the
next poll and the Fin looks dead (or genuinely can't pick up further work)
until it finishes.

Explicit graceful shutdown still gets a fast path — and this one *is* a
genuine REST resource action (a Fin deleting its own registration), so
`DELETE` on the resource path is the idiomatic shape here, unlike
poll/result/status which are one-shot RPC-style actions:
```
DELETE /api/v1/fins/{fin_id}
Authorization: Bearer <fin_token>
```
(no body — `fin_id` is known to the Fin from the registration response
and identifies which registration to delete; SOARCA checks the header
token matches the `fin_id` in the path before deleting)
And expose read access for discovery/observability (missing entirely
today) — these *are* plain resource reads for admins/dashboards, not
Fin-authenticated self-service calls, so a path-addressed `GET` is the
right shape here:
```
GET /api/v1/fins                          -> list of live fins + capabilities
GET /api/v1/fins/{fin_id}
```

### 2.5 Cancellation only — via in-flight status pings, GitLab-trace-style
No pause/resume for now (dropped from scope, matching your note), and even
**cancel** is optional/future work. When it is needed, don't reintroduce a
push channel for it — use the same mechanism GitLab Runner uses: cancellation
piggybacks on a status update the Fin *itself* initiates while a job is
running, rather than a server-initiated push.

Add one more Fin-initiated call, used only for jobs that run longer than a
few seconds:
```
PATCH /api/v1/fins/jobs/{job_id}/status
Authorization: Bearer <fin_token>
{ "progress": "running" }
```
This serves two purposes at once:
- it **extends the job's lease** (§2.2), so a legitimately long-running job
  doesn't get requeued out from under the Fin still working on it — a
  long-running job without any status pings simply lets its lease expire
  and gets treated as dead/requeued, which is a reasonable default without
  cancellation support at all;
- the **response body** is where SOARCA piggybacks a pending instruction,
  e.g. `{"action": "cancel"}`, if a user/admin requested cancellation of
  that execution in the meantime. The Fin checks this on every status ping
  and stops if told to.

This avoids building any inbound-facing control channel on the Fin side —
consistent with the rest of this design — and only needs to exist once you
actually want cancel; until then, a Fin can simply not implement the
status-ping call at all and rely on the job lease timeout as its only
"stop" signal.

### 2.6 Push vs. pull, and where NATS fits
| | Push (webhook, §2 in the original proposal) | Pull (this section) |
|---|---|---|
| Inbound connectivity needed on Fin | Yes (`callback_url` reachable from SOARCA) | **No** |
| Inbound connectivity needed on SOARCA | No | No (SOARCA is the only server) |
| Liveness mechanism | Separate heartbeat call | **Free — the poll loop itself** |
| Dispatch latency | Immediate (SOARCA calls when ready) | Bounded by long-poll timeout (tunable, low with long polling) |
| Load model | SOARCA fans out to N Fins directly | Fins pull at their own pace — naturally load-balances multiple replicas of the same capability |
| Auth surface | Both directions need to authenticate the caller | Only one direction (Fin → SOARCA) |

Pull is the better default here given NAT-friendliness and the simpler
liveness/auth story, and it's what's recommended.

If, later, you want the efficiency of a held-open connection instead of
repeated HTTP long-poll requests (less connection churn, lower latency
under high job volume), **NATS request/reply from the Fin side, or a NATS
JetStream pull consumer**, is a natural next step that keeps the same
"Fin dials out, never accepts inbound" property — a JetStream pull consumer
is directly analogous to the `/poll` endpoint above (subscriber asks for
the next message on its own schedule), and `nats-server` can be **embedded
in the SOARCA process itself** so no separate broker needs to be deployed.
None of the JSON payload shapes here would need to change — only the
transport envelope (HTTP long-poll vs. a NATS pull-consumer fetch) would.
Given the current goals (simplicity, any-language implementability, no
operational broker), plain HTTPS/JSON long-polling is the right starting
point; move to NATS only if poll volume/latency actually becomes a
measured problem.

## 3. Context audit: do Fins get enough to do anything non-trivial?

**No — today's payload is missing exactly the fields that matter for any
capability beyond a hardcoded string match.** Tracing the actual data flow
(`action.go:executeCommands` builds a full `capability.Context`, but
`fin.go:Execute` only forwards a subset of it into `fin.Command`):

| Field on `capability.Context` | Forwarded to Fin today? | Needed for non-trivial commands? |
|---|---|---|
| `Command.Command` (raw string) | ✅ yes | ✅ |
| `Command.Type` (bash/http-api/ssh/etc.) | ❌ **no** | ✅ — a capability can't know how to interpret the command without knowing its declared type |
| `Command.Content` / `ContentB64` | ❌ **no** | ✅ — scripts/payload bodies live here for several command types; currently unreachable by a Fin |
| `Command.Headers` | ❌ **no** | only for HTTP-shaped commands, but currently dropped unconditionally |
| `Command.Description` | ❌ no | nice-to-have (logging) |
| `Target` (resolved+interpolated `AgentTarget`: address(es), port, target type) | ❌ **no, at all** | ✅ **critical** — a Fin cannot act *against* anything (no host/IP/URL) unless this is embedded manually inside the free-text command string as a workaround |
| `Authentication` (resolved credential for the target) | ✅ yes | ✅ — this part is fine |
| `Variables` (full CACAO dict) | ✅ yes | ✅ — this part is fine and complete |
| `Step.Name` / `Description` / `Type` | ❌ no | useful for logging/audit trails on the Fin side |
| `Step.Timeout` / `Delay` | ❌ **no — hardcoded to 1s regardless of the playbook** | ✅ — a Fin has no way to know how long it's allowed to take, and today's default silently makes almost any real command time out |
| Playbook name / id | id only | name would help human-readable logs, low priority |

Concretely, the current design only works because the one shipped example
(`pong`) needs no target and completes instantly. Anything realistic — "run
this script against this host using this credential, and you have 30
seconds" — is not expressible today.

### What the new payload should carry
`commands` is an ordered array, run once per job (see §2.2); `targets` is
also an array — 0, 1, or many — and it's the Fin's decision how to execute
across them (sequentially, or in parallel across its own worker pool):
```json
{
  "message_id": "uuid",
  "execution_id": "uuid",
  "playbook_id": "playbook--uuid",
  "step_id": "action--uuid",
  "step": {
    "name": "string",
    "description": "string",
    "timeout": 30,
    "delay": 0
  },
  "commands": [
    {
      "type": "bash | http-api | ssh | ... ",
      "command": "string",
      "command_b64": "string, optional (base64, e.g. for PowerShell -EncodedCommand-style commands)",
      "content": "string, optional",
      "content_b64": "string, optional",
      "headers": { "Header-Name": ["value"] }
    }
  ],
  "targets": [
    {
      "target": {
        "type": "net-address | http-api | ...",
        "name": "string",
        "address": { "ipv4": ["..."], "url": ["..."] },
        "port": "string"
      },
      "authentication": { "...": "resolved cacao.AuthenticationInformation for this target" }
    }
  ],
  "variables": { "...": "full cacao.Variables dict, as today" }
}
```
An empty `targets: []` is a valid, spec-permitted shape (see §2.2) — the
Fin still runs `commands[]` once, just without a resolved target/auth
context, rather than SOARCA treating "no targets" as "nothing to do."
Result callback (sync body or async POST) mirrors §2.3's shape — a single
aggregated outcome plus optional per-target diagnostic detail:
```json
{
  "message_id": "uuid",
  "execution_id": "uuid",
  "state": "success | failure",
  "variables": { "...": "cacao.Variables dict — the single, aggregated step outcome" },
  "error": "string, optional — populated on failure",
  "target_results": [
    {
      "target_index": "int or omitted (no targets in the job)",
      "state": "success | failure",
      "failed_command_index": "int, optional — which command in the sequence failed",
      "variables": { "...": "cacao.Variables dict produced for this target" },
      "error": "string, optional"
    }
  ]
}
```

### One more thing to fix regardless of transport
`authentication` is now nested per-target (each entry in `targets[]`
carries its own resolved credential), rather than a single top-level field
— matching that different targets in the same job may legitimately use
different auth. Keep this hard separation from the SOARCA↔Fin channel
credentials (`FIN_REGISTRATION_TOKEN` for the one-time register call,
`fin_token` for everything after, §2.1). The current MQTT implementation
blurs this by literally reusing the CACAO `authentication` block as MQTT
broker connect credentials (`protocol.go: Connect(...)`) — don't repeat
that in the new design; channel auth and target auth must stay unrelated
secrets.

## 4. Summary of recommendation
- Transport: plain HTTPS + JSON, **pull-based** (Fins poll SOARCA, SOARCA
  never dials out), matching "easy to implement in any language," "works
  behind NAT," and "no operational broker" goals simultaneously — this is
  strictly better on those axes than the push/webhook variant.
- **Registration/run split mirrors `gitlab-runner register`/`run`**: a
  one-time, gated (`FIN_REGISTRATION_TOKEN`) registration call returns a
  server-assigned `fin_id` + persistable `fin_token`; the Fin process
  writes these to local config and simply reads them on every subsequent
  start — no re-registration, no UUIDs to hand-manage.
- **Assignment is by capability `type` (tag), not Fin instance/UUID, and not
  the CACAO `name` field** — playbook authors reference a stable value
  like `"ssh-executor"` in `agent_definitions[...].type`, exactly like any
  built-in agent; any live Fin registered under that `type` can claim the
  job. This also fixes a pre-existing bug where SOARCA routes on
  `agent.Name` — the field the spec designates purely for
  display/logging — while requiring (and effectively ignoring)
  `agent.Type`, the field actually meant to identify/classify the agent
  ("open-vocab" only means the listed vocabulary values are suggestions,
  not that the field itself is decorative). That had already led to
  inconsistent/meaningless values for `type` across example playbooks
  (see §2.1b). Built-in capabilities are simplified too: since they're all
  the same SOARCA agent, one `agent_definitions` entry (`type: "soarca"`)
  suffices, with the command's own `type` (`command-type-ov`)
  disambiguating ssh/http/bash/etc. internally — authors no longer need to
  know which of five capability-specific agent types to write, and `name`
  is freed up to actually be a display label. This gives failover and load
  spreading across multiple Fin replicas for free, and fully decouples
  playbook authoring from which specific Fin process happens to be
  running.
- **Fin-authenticated calls (`poll`, result submission, status ping) carry
  the credential as an `Authorization: Bearer <fin_token>` header, not a
  body field** — SOARCA derives `fin_id` from the token server-side, so
  the Fin never resends its own id. Unregister is the one exception: it's
  a genuine REST resource deletion (`DELETE /api/v1/fins/{fin_id}`, still
  header-authenticated), since the Fin already knows its own `fin_id`
  from the registration response. Only the admin-facing discovery reads
  (`GET /api/v1/fins[/{fin_id}]`) are otherwise path-addressed, since
  those are genuine resource lookups, not credentialed Fin actions. This
  keeps credentials out of request bodies/logs and matches conventional
  HTTP practice that any client library or gateway already understands.
- **A single Fin registration can offer multiple capability `type`s** —
  `capabilities` is an array from day one; there's no assumption anywhere
  in this protocol that one Fin process maps to exactly one `type`, same
  as a GitLab Runner can be registered with several tags.
- Liveness is **free** — every `/poll` call updates `last_seen`, so a
  crashed Fin is flagged `stale` (never silently removed) and steps fail
  fast instead of waiting on a job nothing will ever claim. This fixes
  the "dead Fins never leave the registry" gap without a separate
  heartbeat mechanism.
- Job dispatch uses **long polling** with an explicit **lease/visibility
  timeout** per job, replacing today's hardcoded 1-second timeout with a
  configurable, per-job deadline that allows safe requeueing if a Fin
  disappears mid-execution.
- **No pause/resume.** Cancel, if/when added, piggybacks on an optional,
  Fin-initiated in-flight status ping (which doubles as lease renewal for
  long jobs) — never a server-to-Fin push.
- Add a `GET /api/v1/fins` discovery endpoint so playbook authors and the
  GUI can see what's actually live, instead of needing out-of-band
  knowledge of a running Fin's chosen id.
- Fix the payload to include the resolved `targets[]`, the full
  `commands[]` structure (type/content/headers), and the real step
  `timeout`/`delay` — none of which are forwarded today, and without which
  a Fin cannot do anything beyond a hardcoded response. This is unaffected
  by the push→pull change; it's carried in the poll response either way.
- **Job granularity is one job per step, always** — `commands[]` and
  `targets[]` are both plain arrays on that one job (0, 1, or many
  targets), and SOARCA does not split work by target: parallelizing across
  targets is entirely the Fin's own decision (it can run them sequentially
  or fan out internally), not something the protocol needs to orchestrate.
  This also **fixes a real bug in the current executor**, which uses a bare
  loop over `step.Targets` as its only execution trigger: with zero targets
  (spec-legal, and true of `examples/fin-playbook.json` as written), that
  loop runs zero times and the step's commands never execute at all. An
  empty `targets: []` is an explicit, valid job shape, not an omission to
  work around.
- **The reported result is a single, aggregated `(state, variables)` pair
  per step — matching CACAO's actual model, which has no notion of
  per-target outcomes.** Execution can still be isolated per target
  internally, but the contract SOARCA's step machinery consumes is always
  one outcome, computed with an explicit (spec-silent, deliberately chosen)
  policy: fail the step if *any* target failed, merge variables across
  targets in array order with last-write-wins (matching
  `cacao.Variables.Merge`'s existing semantics, not a new ambiguity).
  Per-target detail is carried as optional, additive `target_results[]` for
  reporting/audit only — never consulted by playbook control flow.
- Keep channel auth (`fin_token`) and target/command auth
  (`cacao.AuthenticationInformation`, now nested per-target) as separate
  secrets, never reuse one as the other.
- If poll volume/latency ever becomes a measured problem, a NATS
  JetStream pull consumer is a drop-in replacement for the `/poll`
  endpoint's mechanics (same "Fin dials out" property, optionally embedded
  in the SOARCA process so no broker needs deploying) — none of the JSON
  payload shapes above would need to change.
