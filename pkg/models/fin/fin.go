// Package fin defines the data models for SOARCA's HTTP/JSON pull-based
// Fin protocol (see docs/adr/FIN-WEBHOOK-PROTOCOL-PROPOSAL.md). A Fin is an
// external, independently-deployed executor: it registers one or more
// capability types with SOARCA, then repeatedly polls for work, executes
// what it's given, and reports the result back — all outbound calls, no
// inbound connectivity required on the Fin side.
package fin

import (
	"fmt"
	"strings"
	"time"

	"soarca/pkg/core/capability"
	"soarca/pkg/models/cacao"

	"github.com/google/uuid"
)

// Capability is one executable capability a Fin offers, declared at
// registration time. A single Fin registration may declare more than one
// Capability (N Fins : M types in general, in both directions) — nothing in
// this protocol assumes a 1:1 Fin-to-type relationship.
type Capability struct {
	// Type is the routing key: the value playbook authors write into
	// agent_definitions[...].type to target this capability pool. Multiple
	// independently-deployed Fin processes may register the same Type;
	// SOARCA treats them as one interchangeable pool and load-balances/
	// fails over across them (see docs/adr/FIN-WEBHOOK-PROTOCOL-PROPOSAL.md
	// §2.1b).
	Type string `bson:"type" json:"type" validate:"required"`
	// Description is free text for humans (dashboards, logs) — it plays no
	// role in routing.
	Description string `bson:"description,omitempty" json:"description,omitempty"`
	// Version is the capability implementation's own version string, for
	// operator/debugging visibility only.
	Version string `bson:"version,omitempty" json:"version,omitempty"`
	// StepExamples are optional, illustrative CACAO action steps showing
	// how a playbook author would invoke this capability (agent, commands,
	// targets, ...), surfaced to help playbook authors — they are never
	// interpreted or validated by SOARCA. A capability may offer more than
	// one example (e.g. to illustrate different commands or target shapes).
	StepExamples []cacao.Step `bson:"step_examples,omitempty" json:"step_examples,omitempty"`
}

// Record is the persisted (MongoDB-backed) view of a registered Fin: its
// identity, credential, declared capabilities, and liveness. Fin
// registrations survive a SOARCA restart so a Fin process does not need to
// re-register every time SOARCA restarts/updates — unlike the (in-memory,
// non-persisted) job queue, which is cheap to rebuild since execution state
// itself is not persisted/resumed across a SOARCA restart either.
type Record struct {
	// FinId is server-assigned at registration (never client-chosen),
	// avoiding id collisions and any implicit trust that a Fin picks a
	// unique id for itself.
	FinId string `bson:"_id" json:"fin_id"`
	// FinTokenHash is a one-way hash of the per-Fin credential (fin_token)
	// returned once at registration. The plaintext token is never
	// persisted: SOARCA hashes an incoming Authorization: Bearer token the
	// same way and compares hashes, so a database read/leak alone cannot
	// recover a usable credential.
	FinTokenHash string `bson:"fin_token_hash" json:"-"`
	// DisplayName is free text for humans/logs only; it plays no role in
	// routing or identity.
	DisplayName     string       `bson:"display_name,omitempty" json:"display_name,omitempty"`
	ProtocolVersion string       `bson:"protocol_version,omitempty" json:"protocol_version,omitempty"`
	Capabilities    []Capability `bson:"capabilities" json:"capabilities"`
	RegisteredAt    time.Time    `bson:"registered_at" json:"registered_at"`
	// LastSeen is updated on every /poll call (whether or not a job was
	// returned), every job result submission, and every status ping (the
	// heartbeat for a long-running job, §2.5) — so a Fin busy working a
	// job via status pings is not wrongly treated as gone dark just
	// because it isn't polling. Surfaced via List/Get for operator/
	// dashboard visibility into which registered Fins are actually still
	// alive, and used to derive Stale below. A Fin that stops all of the
	// above is never actively
	// expired or removed from routing (see
	// docs/adr/FIN-WEBHOOK-PROTOCOL-PROPOSAL.md §2.4): its registration
	// stays in place, but pkg/core/capability/fin.Capability's fail-fast
	// liveness check uses LastSeen to decide whether a step should even
	// bother enqueuing a job for it - once every Fin declaring a given
	// capability type is stale, new jobs of that type are failed
	// immediately instead of being enqueued to wait out the step's own
	// timeout unclaimed.
	LastSeen time.Time `bson:"last_seen" json:"last_seen"`
	// Stale is computed (never persisted - bson:"-") by pkg/api/fin's
	// List/Get handlers, using the same staleness threshold as
	// pkg/core/capability/fin.Capability's fail-fast liveness check: true
	// once this Fin hasn't been seen (via /poll) in longer than that
	// threshold, so a dashboard can flag it as likely no longer running
	// without SOARCA having to actively expire or hide the registration
	// itself.
	Stale bool `bson:"-" json:"stale"`
}

// JobState is the single, aggregated outcome of one job — matching CACAO's
// actual model, which has no notion of per-target outcomes: a step's
// on_completion branching and downstream variable interpolation only ever
// see one state, computed by the Fin using a fail-if-any policy across
// whatever targets it processed.
type JobState string

const (
	JobStateSuccess JobState = "success"
	JobStateFailure JobState = "failure"
)

// Job is one unit of poll-able work: one CACAO step, handed to whichever
// Fin (registered under CapabilityType) claims it first. Commands and
// Targets are both plain arrays (0, 1, or many) — SOARCA never splits a
// step across multiple jobs; it is entirely the claiming Fin's decision how
// to execute across its targets (sequentially, or fanned out internally).
// An empty Targets slice is a valid, spec-permitted shape — the Fin still
// runs Commands once, without a resolved target/auth context, rather than
// SOARCA treating "no targets" as "nothing to do."
type Job struct {
	// JobId identifies this specific poll-able unit of work (== the lease
	// handle used for result submission and status pings).
	JobId uuid.UUID `bson:"_id" json:"job_id"`
	// ExecutionId/PlaybookId/StepId/StepExecutionId identify which
	// execution/playbook/step invocation this job belongs to.
	// StepExecutionId disambiguates concurrent/repeated invocations of the
	// same StepId within one execution (e.g. while-loop iterations),
	// matching how the rest of the execution model is keyed.
	ExecutionId     uuid.UUID `bson:"execution_id" json:"execution_id"`
	PlaybookId      string    `bson:"playbook_id" json:"playbook_id"`
	StepId          string    `bson:"step_id" json:"step_id"`
	StepExecutionId uuid.UUID `bson:"step_execution_id" json:"step_execution_id"`
	// CapabilityType is the routing key this job was queued under — it
	// matches Capability.Type of whichever Fin ultimately claims it.
	CapabilityType string `bson:"capability_type" json:"capability_type"`
	// LeaseExpiresInSeconds mirrors a queue visibility timeout: sized off
	// the step's own timeout, and expected to cover however many targets
	// the claiming Fin ends up processing. If no result or status ping
	// arrives before it elapses, the job is requeued for any other Fin
	// registered under the same CapabilityType.
	LeaseExpiresInSeconds int                         `bson:"lease_expires_in_seconds" json:"lease_expires_in_seconds"`
	Step                  StepInfo                    `bson:"step" json:"step"`
	Commands              []Command                   `bson:"commands" json:"commands"`
	Targets               []capability.ResolvedTarget `bson:"targets" json:"targets"`
	Variables             cacao.Variables             `bson:"variables" json:"variables"`
}

// StepInfo is the subset of a CACAO step's own metadata a Fin needs to log/
// audit and to know how long it's allowed to take — none of this is
// forwarded by the current MQTT-based Fin implementation, which hardcodes a
// 1-second timeout regardless of the playbook.
type StepInfo struct {
	Name        string `bson:"name,omitempty" json:"name,omitempty"`
	Description string `bson:"description,omitempty" json:"description,omitempty"`
	Timeout     int    `bson:"timeout,omitempty" json:"timeout,omitempty"`
	Delay       int    `bson:"delay,omitempty" json:"delay,omitempty"`
}

// Command is one command in the step's ordered commands[] array, carrying
// everything a capability needs to interpret and run it.
type Command struct {
	Type       string              `bson:"type" json:"type"`
	Command    string              `bson:"command,omitempty" json:"command,omitempty"`
	CommandB64 string              `bson:"command_b64,omitempty" json:"command_b64,omitempty"`
	Content    string              `bson:"content,omitempty" json:"content,omitempty"`
	ContentB64 string              `bson:"content_b64,omitempty" json:"content_b64,omitempty"`
	Headers    map[string][]string `bson:"headers,omitempty" json:"headers,omitempty"`
}

// TargetResult is optional, additive per-target diagnostic detail on a job
// result — useful for the reporter/GUI/audit log, but never consulted by
// playbook control flow, which only ever sees the single aggregated
// (State, Variables) pair on JobResult.
type TargetResult struct {
	// TargetIndex identifies which entry in the job's Targets this result
	// is for. Nil when the job had no targets at all.
	TargetIndex *int     `bson:"target_index,omitempty" json:"target_index,omitempty"`
	State       JobState `bson:"state" json:"state"`
	// FailedCommandIndex identifies which command in Commands aborted this
	// target's sequence, if any.
	FailedCommandIndex *int            `bson:"failed_command_index,omitempty" json:"failed_command_index,omitempty"`
	Variables          cacao.Variables `bson:"variables,omitempty" json:"variables,omitempty"`
	Error              string          `bson:"error,omitempty" json:"error,omitempty"`
}

// JobResult is what a Fin submits once it has finished (or given up on) a
// job. State/Variables/Error are the only fields SOARCA's step machinery
// (on_completion branching, downstream variable interpolation) reads; the
// Fin computes them using a fail-if-any / last-write-wins aggregation
// policy across whatever targets it processed before submitting.
// TargetResults is optional, additive detail for reporting/audit only.
type JobResult struct {
	State         JobState        `bson:"state" json:"state" validate:"required"`
	Variables     cacao.Variables `bson:"variables,omitempty" json:"variables,omitempty"`
	Error         string          `bson:"error,omitempty" json:"error,omitempty"`
	TargetResults []TargetResult  `bson:"target_results,omitempty" json:"target_results,omitempty"`
}

// Errors ######################################################################

// ErrRegistrationTokenInvalid indicates a /register call presented a
// registration token that does not match the configured
// FIN_REGISTRATION_TOKEN.
type ErrRegistrationTokenInvalid struct{}

func (e ErrRegistrationTokenInvalid) Error() string {
	return "invalid or missing registration token"
}

// ErrFinTokenInvalid indicates a Fin-authenticated call (poll, result,
// status ping, unregister) presented a fin_token that does not resolve to
// any registered Fin.
type ErrFinTokenInvalid struct{}

func (e ErrFinTokenInvalid) Error() string {
	return "invalid or unknown fin token"
}

// ErrFinNotFound indicates no Fin is registered under the given FinId.
type ErrFinNotFound struct {
	FinId string
}

func (e ErrFinNotFound) Error() string {
	return "no fin registered with id " + e.FinId
}

// ErrAlreadyRegistered indicates a Register call presented a FinId that is
// already registered. FinId is server-assigned, so this is only reachable
// via an id-generation collision or a repository implementation bug, not
// normal client behavior.
type ErrAlreadyRegistered struct {
	FinId string
}

func (e ErrAlreadyRegistered) Error() string {
	return "a fin is already registered with id " + e.FinId
}

// ErrJobNotFound indicates no job is registered/leased under the given
// JobId.
type ErrJobNotFound struct {
	JobId string
}

func (e ErrJobNotFound) Error() string {
	return "no job found with id " + e.JobId
}

// ErrJobNotLeasedToFin indicates a Fin attempted to submit a result or
// status ping for a job that either isn't currently leased, or is leased to
// a different Fin than the one presenting the credential — a valid
// fin_token alone must not be usable to act on someone else's job.
type ErrJobNotLeasedToFin struct {
	JobId string
	FinId string
}

func (e ErrJobNotLeasedToFin) Error() string {
	return "job " + e.JobId + " is not leased to fin " + e.FinId
}

// ErrNoCapableFin indicates a step was routed to the Fin fallback
// capability, but no currently-registered Fin declares CapabilityType at
// all - so waiting on the job queue (up to the step's own timeout) could
// never possibly succeed. Returned immediately instead, without enqueuing.
type ErrNoCapableFin struct {
	CapabilityType string
}

func (e ErrNoCapableFin) Error() string {
	return "no fin is registered for capability type " + e.CapabilityType
}

// ErrOnlyStaleCapableFins indicates at least one Fin declares
// CapabilityType, but every one of them has not been seen (via /poll)
// since well before StaleAfter - none of them is likely to still be
// running to claim the job, so it is failed fast rather than left to
// wait out the step's own timeout on a queue nothing is really polling.
type ErrOnlyStaleCapableFins struct {
	CapabilityType string
	FinIds         []string
	StaleAfter     time.Duration
}

func (e ErrOnlyStaleCapableFins) Error() string {
	return fmt.Sprintf(
		"every fin registered for capability type %s has not been seen in over %s (fin ids: %s); assuming none are still running",
		e.CapabilityType, e.StaleAfter, strings.Join(e.FinIds, ", "),
	)
}
