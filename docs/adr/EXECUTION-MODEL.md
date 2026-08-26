# SOARCA's execution model: flow, routing, dispatch, and identifiers

This document describes how SOARCA currently executes a CACAO playbook,
end to end: the control-flow loop that walks the workflow graph, how a
step is routed to the capability that runs it, what "one step, one
dispatch" means and why it's the chosen granularity, and what identifiers
exist (and don't yet exist) to distinguish one visit to a step from
another. It exists to record decisions made in a series of small,
reviewable fixes/refactors (see git history on the `feature/rethink-fins`
branch) so they can be referenced later without re-deriving the reasoning
— in particular ahead of the new HTTP/JSON Fin protocol
(`FIN-WEBHOOK-PROTOCOL-PROPOSAL.md`), which reuses this same execution
model for externally-implemented capabilities.

## 1. The control-flow loop (decomposer)

`pkg/core/decomposer/decomposer.go` walks a playbook's `workflow` graph
one step at a time, single-threaded, per execution:

```
Decomposer.Execute(playbook)
  -> mints a fresh ExecutionId (uuid), stored in ExecutionDetails
  -> ReportWorkflowStart
  -> ExecuteBranch(playbook.WorkflowStart, variables)
       loop:
         look up currentStep by stepId in playbook.Workflow
         if type == "end": stop
         determine onCompletionStepId (on_completion, else on_success, else on_failure)
         ExecuteStep(currentStep, variables)   // dispatches by step type, see §3
         on success: stepId = onCompletionStepId; merge returned variables; continue loop
         on error: abort the whole execution
  -> ReportWorkflowEnd
```

Two constructs cause the **same step id to be visited more than once**
within a single execution, both already present in the code:

- **`while-condition` loops** (`executeLoop`) call `ExecuteBranch` again
  for the loop body every time the condition still holds — so every step
  in that body is re-executed once per iteration.
- **Cyclic `on_completion`/`on_success`/`on_failure` graphs** — nothing in
  `ExecuteBranch` prevents a step id from appearing again later in the
  same branch walk (there's no visited-set), so a playbook author can
  construct a loop this way even without `while-condition`.

`cacao.StepTypeParallel` is defined in the model
(`pkg/models/cacao/cacao.go`) but **`ExecuteStep`'s switch statement does
not implement it** — it falls into a silent no-op `default:` case. So
today, "the same step running twice" can only happen **sequentially**
(one call completes before the next starts); true concurrent execution of
one step is not yet possible. This matters for §4 below.

## 2. Step dispatch: one step = one call to one capability

`ExecuteStep` dispatches on `step.Type` to one of three executors:

| `step.Type`            | Executor                                     |
|------------------------|-----------------------------------------------|
| `action`                | `executors/action` (`Executor.Execute`)      |
| `playbook-action`       | `executors/playbook_action`                  |
| `if-condition`          | `executors/condition` (branch decision only) |
| `while-condition`       | `executors/condition` (loop condition only)  |
| *(anything else)*       | silently no-ops — see §1                     |

For an `action` step, the **entire step** — its full `commands[]` and
`targets[]` arrays — is handed to the resolved capability in **one call**:

```go
// capability.Context, pkg/core/capability/capability.go
type Context struct {
    Commands  []cacao.Command
    Targets   []ResolvedTarget
    Step      cacao.Step
    Variables cacao.Variables
}
```

A capability's `Execute(metadata, context)` is responsible for iterating
over its own commands/targets (and any further parallelism) internally.
SOARCA does **not** fan out one call per `(command, target)` pair — that
was the old, since-replaced model (see §5), which had a real bug: with
zero targets (legal per the CACAO spec — targets on an action step are
optional), the old nested loop ran zero iterations and the step's
commands never executed at all.

**Why one call per step, not per command or per target:** this matches
the granularity the new Fin protocol adopts (`FIN-WEBHOOK-PROTOCOL-
PROPOSAL.md` §"Job granularity"): CACAO/SOARCA only understand a single
outcome (`state`, `variables`) per step for `on_completion` branching and
downstream interpolation — there is no per-command or per-target result
in the model. Splitting the *dispatch* granularity finer than the
*outcome* granularity only adds bookkeeping without adding real
parallelism the capability itself couldn't already do.

## 3. Routing: how a step's agent picks a capability

`AgentTarget` (the CACAO agent referenced by `step.Agent`) has two fields
relevant to routing:

- **`type`** (open-vocab) — the actual identifying/classifying value.
  Per spec, this is the field meant to carry an implementation- or
  deployment-specific identifier.
- **`name`** — explicitly documented as **display-only** ("meant to be
  displayed in a user interface or captured in a log message"), not
  something to parse or match on.

**Current, corrected behavior: `executor.capabilities[agent.Type]`.**
Each capability (builtin or, later, Fin-backed) registers under a
distinct type string:

| Capability   | Registered type      |
|--------------|-----------------------|
| ssh          | `soarca-ssh`          |
| http-api     | `soarca-http-api`     |
| openc2-http  | `soarca-openc2-http`  |
| powershell   | `soarca-powershell`   |
| manual       | `soarca-manual`       |

This used to be backwards: the executor originally routed on
`agent.Name`, leaving `agent.Type` validated as required but never read —
which is exactly why example playbooks had inconsistent, functionally
inert values in it. This was fixed by routing on `Type` instead.

**A follow-up idea was tried and reverted.** For one commit, all builtins
were collapsed onto a single shared `type: "soarca"`, with the *specific*
capability then chosen internally by inspecting `commands[].type`
(requiring — and enforcing via an error — that every command in such a
step share one command type). The intent was "one agent, N command types"
authoring convenience. This was undone once it was clear it didn't fit
the *chosen step-dispatch granularity* (see §2/§6): if a step is only
ever going to carry one command type anyway, `agent.Type` alone already
fully determines the capability, and the internal command-type dispatch
plus its homogeneity guard is a second, redundant routing mechanism that
exists only to protect itself. Reverting it means builtins and (future)
Fin-backed capability pools follow the **exact same rule**,
`capabilities[agent.Type]`, with no special-casing anywhere.

**Design conclusion carried forward:** a step selects exactly one
capability, via its agent's `type`. If a workflow genuinely needs to run
two different command types as part of one logical operation, that
should be modeled as two steps (chained via `on_completion`), not as one
step with mixed command types routed by internal dispatch.

## 4. Identifiers: `ExecutionId` / `StepId` / `StepExecutionId`

`execution.Metadata` (`pkg/models/execution/execution.go`) is threaded
through nearly every executor/capability call:

```go
type Metadata struct {
    ExecutionId     uuid.UUID // fresh per Decomposer.Execute call
    PlaybookId      string    // static, from the playbook document
    StepId          string    // static, from the workflow graph
    StepExecutionId uuid.UUID // fresh per step *invocation* (dispatch)
}
```

`ExecutionId` is freshly minted (uuid) per playbook execution — safe,
never collides across executions. `StepId` identifies **a position in
the workflow graph**, not a particular visit/attempt of it. Given §1
(sequential re-execution of the same step is real and already possible
today, via loops or cycles), several subsystems that key state on the
tuple `(ExecutionId, StepId)` have to treat that tuple as if it uniquely
identified one invocation — which it does not.

`StepExecutionId` closes that gap: a fresh UUID is minted once per step
*invocation*, not once per graph position. The decomposer's
`newStepMetadata(stepId)` helper (`pkg/core/decomposer/decomposer.go`) is
the single mint point, called on every step dispatch — including each
iteration of a `while-condition` loop body, so a step that runs three
times in one execution gets three distinct `StepExecutionId` values
sharing the same `StepId`.

**Concretely affected, found and fixed (or noted) in this series:**

- **Manual capability's pending-interaction registry**
  (`pkg/core/capability/manual/interaction`). `ManualCapability.Execute()`
  registered a pending interaction keyed by `(ExecutionId, StepId)` and
  blocked on user input, while the entry's *removal* happened in a
  separate goroutine reacting to `ctx.Done()` — with nothing guaranteeing
  that removal completed before `Execute()` returned. A step re-executed
  quickly after the previous invocation returned (e.g. the next iteration
  of a `while-condition` loop body) could then collide with its own
  predecessor's not-yet-finished cleanup, failing with a spurious
  `"a manual step is already pending..."` error. Reproduced empirically
  (~50% failure rate over rapid repeated re-executions of one step
  before the fix). **Fixed** by adding a synchronous `Deregister()` call
  right after the blocking wait resolves, instead of relying solely on
  the async cleanup goroutine (kept as an idempotent backstop for a test
  that exercises it directly). This treated the *symptom* (races on
  cleanup ordering) for the key scheme at the time; the key itself was
  later changed to `StepExecutionId` (see below), which removes the
  underlying "one pending command per `StepId`" restriction altogether.
- **Reporting cache** (`pkg/reporting/reporter/downstream_reporter/cache`).
  `ExecutionEntry.StepResults` was `map[string]StepResult`, keyed only by
  `StepId` — one slot per step **for the whole execution**. A step's
  second start-report was rejected outright (`addStartExecutionStep`
  errored if the key already existed) rather than overwritten, and its
  second end-report was likewise rejected once the first had already
  transitioned out of `Ongoing` status. Net effect: **re-execution of a
  step was invisible in reports** — the API (`GET /reports/:id`) kept
  showing only the first iteration's stale data forever, silently
  dropping every subsequent attempt.

**Fixed: `StepExecutionId` is now implemented.** A fresh uuid, minted
once per step *invocation* by `newStepMetadata()`, carried alongside the
existing static `StepId` in `execution.Metadata`, threaded through
`IStepReporter`/`IDownStreamReporter` (`ReportStepStart`/`ReportStepEnd`
now take the whole `execution.Metadata`, not a bare `executionId`). This
fixes the reporting cache at the root instead of patching around it:

- `StepResults` is now `map[string]StepResult` keyed by
  `StepExecutionId.String()` instead of `StepId`. Every invocation of a
  step gets its own entry; nothing is rejected or silently dropped on
  re-execution. Each `StepResult` retains `StepId` (and the new
  `StepExecutionId` field) so "all attempts of step X" is still a simple
  filter over the map's values.
- The public API mirrors this: `pkg/models/api/reporter.go`'s
  `StepExecutionReport` gained a `step_execution_id` field, and
  `pkg/api/reporter/reporter_parser.go`'s `parseCacheStepEntries` keys
  its output map by `StepExecutionId` — clients of `GET /reports/:id` now
  see one entry per step *invocation* instead of one (possibly stale)
  entry per step position.
- It also future-proofs `cacao.StepTypeParallel` (unimplemented today,
  §1): concurrent branches of the same step would each mint their own
  `StepExecutionId`, so there is no shared mutable key to race on even
  once true parallel execution exists.
- The planned Fin job queue (`FIN-WEBHOOK-PROTOCOL-PROPOSAL.md`) can now
  be designed against `StepExecutionId` from the start, avoiding the
  same class of bug under Fin network/poll latencies (which would make
  the race window larger, not smaller).

**Also rekeyed onto `StepExecutionId`:** the manual capability's
pending-interaction registry (`pkg/core/capability/manual/interaction`)
used to key pending commands on `(ExecutionId, StepId)`, enforcing "only
one pending manual command per step" as a side effect of that key being
the only one available. That constraint was an accident of
implementation, not a deliberate spec requirement — nothing says two
sequential-in-time re-executions (or, once implemented, concurrent
parallel branches) can't legitimately both have their own outstanding
manual command for the same `StepId`. The registry (and the
`GET /manual/{exec_id}/{step_execution_id}` /
`PUT /manual/{exec_id}/{step_execution_id}` API) is now keyed on
`StepExecutionId` instead: multiple pending commands may share a
`StepId`, each tracked and resolved independently by its own
`StepExecutionId`, and it's up to the UI/integrator to disambiguate
between them when more than one is pending for the same `StepId`
(`GET /manual/` lists all of them).

**Also, `POST /manual/continue` became `PUT /manual/{exec_id}/{step_execution_id}`:**
resolving a pending command is now a `PUT` on the same resource the `GET`
identifies, instead of a generic RPC-style endpoint carrying its own
`execution_id`/`step_id`/`step_execution_id` in the body. The path is
the sole source of truth for which command is being resolved; the body
(`api.ManualOutArgsUpdatePayload`) now only carries `type`,
`response_status`, and `response_out_args`.

## 5. What changed from the old model, and why

The previous execution model was pairwise (command × target), MQTT-based
for external Fins, and routed on `agent.Name`. In order:

1. **Pairwise → stepwise dispatch** (§2): one call per step (full
   `commands[]`/`targets[]` arrays), not one call per `(command, target)`
   pair — fixing the zero-targets-means-nothing-runs bug and matching the
   CACAO model's single per-step outcome.
2. **MQTT removal**: the old push-based, broker-mediated Fin protocol was
   stripped; see `FIN-EXTERNAL-INTEGRATION-ANALYSIS.md` for why, and
   `FIN-WEBHOOK-PROTOCOL-PROPOSAL.md` for the pull-based HTTP/JSON
   replacement design (not yet implemented — planned as the next stage).
3. **Routing fixed to use `agent.Type`, not `agent.Name`** (§3) —
   correct per spec, but briefly over-corrected into a builtin-capability
   collapse (dispatch by `commands[].type` under one shared `"soarca"`
   type), which was reverted once it was clear it fought the chosen
   one-command-type-per-step granularity rather than complementing it.
4. **Generic pending-work registry primitive**
   (`pkg/core/registry`) — extracted the `(outerKey -> innerKey -> value)`
   pattern shared by the manual interaction queue and the (future) Fin
   job queue into one generic, tested type, and refactored the manual
   capability onto it.
5. **Manual capability re-execution race** (§4) — fixed as described
   above.
6. **`StepExecutionId` introduced** (§4) — fixed the reporting cache's
   re-execution data loss at the root: `execution.Metadata` gained a
   `StepExecutionId` field minted fresh per step invocation, and the
   reporting cache/API were rekeyed on it instead of `StepId`.
7. **Manual capability rekeyed onto `StepExecutionId`, `POST /manual/continue`
   became `PUT /manual/{exec_id}/{step_execution_id}`** (§4) — removed
   the accidental "one pending command per `StepId`" restriction; the
   pending-interaction registry and its API now key on `StepExecutionId`,
   allowing multiple pending commands to share a `StepId`, disambiguated
   by the caller. Resolving a pending command also moved from a generic
   `POST /manual/continue` (with its own ids in the body) to a `PUT` on
   the same resource identified by `GET /manual/{exec_id}/{step_execution_id}`.

## 6. Open questions / deliberately deferred

- **Mixed command types within one step remain unsupported by design**
  (§2/§3): a step routes to exactly one capability via its agent's type.
  If a real use case for heterogeneous-type steps emerges, that is a
  distinct feature (effectively: what does "one job" mean for a step
  whose commands need different Fin pools?) and should get its own design
  discussion rather than being folded back into routing.
- **Manual capability: multiple commands in one step are one ticket, not
  independent approvals.** The manual capability's "one pending
  interaction per step invocation" model treats multiple `commands[]`
  entries in a single manual step invocation as multi-part instructions
  for one human response, not as separately-answerable parallel requests.
  If independently-resolvable multi-command manual steps are ever wanted,
  that is a distinct, larger feature (per-command interaction tracking),
  not implied by anything in the current code. (This is unrelated to §4's
  `StepExecutionId` rekeying, which is about distinguishing *invocations*
  of a step, not commands *within* one invocation.)
- **`cacao.StepTypeParallel` is unimplemented** (§1) — the model defines
  it, the decomposer silently ignores it. Implementing it is out of
  scope here; `StepExecutionId` (§4) is now in place and removes the
  keying hazard that would otherwise block doing so safely, but the
  control-flow work itself (fan-out/fan-in in the decomposer) is
  separate, un-started work.
