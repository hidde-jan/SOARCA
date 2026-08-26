package fin

// RegisterRequest is the body of POST /api/v1/fins/register — a one-time,
// admin-gated call (see RegistrationToken) that creates a new Fin identity
// and returns its credential (RegisterResponse). Capabilities is an array
// from day one: a single Fin registration can declare more than one
// capability type.
type RegisterRequest struct {
	// RegistrationToken gates *creating* a new Fin identity. It is a
	// coarse, admin/instance-level shared secret (configured server-side as
	// FIN_REGISTRATION_TOKEN, distributed out-of-band), sent as a plain
	// body field because registration is the one call that happens before
	// a Fin has any credential of its own to put in a header.
	RegistrationToken string       `json:"registration_token" validate:"required"`
	DisplayName       string       `json:"display_name,omitempty"`
	ProtocolVersion   string       `json:"protocol_version,omitempty"`
	Capabilities      []Capability `json:"capabilities" validate:"required"`
}

// RegisterResponse is returned once, at registration. The reference Fin
// implementation persists this locally (e.g. ~/.soarca-fin/config.json) so
// a restarted Fin process can simply read it and start polling — no
// network call to "become known" is needed on every start.
type RegisterResponse struct {
	FinId    string `json:"fin_id"`
	FinToken string `json:"fin_token"`
	// PollIntervalSeconds/LongPollTimeoutSeconds/JobLeaseSeconds are
	// server-chosen operational defaults, echoed back so a Fin doesn't need
	// its own hardcoded copy of them.
	PollIntervalSeconds    int `json:"poll_interval_seconds"`
	LongPollTimeoutSeconds int `json:"long_poll_timeout_seconds"`
	JobLeaseSeconds        int `json:"job_lease_seconds"`
}

// PollRequest is the body of POST /api/v1/fins/poll. The calling Fin is
// identified and authenticated by its Authorization: Bearer fin_token
// header — fin_id and capability types are never resent here; SOARCA
// already knows both server-side, keyed off the token.
type PollRequest struct {
	// ConcurrencyAvailable is an optional hint: how many more jobs this Fin
	// could take on right now. Lets SOARCA prefer idle Fins in a capability
	// pool over busy ones. A Fin that only ever runs one job at a time can
	// omit it or always send 1/0.
	ConcurrencyAvailable int `json:"concurrency_available,omitempty"`
}

// PollResponse is returned with 200 OK when a job is available (SOARCA
// long-polls: it holds the request open until a job arrives or
// long_poll_timeout_seconds elapses, in which case it responds 204 No
// Content instead — callers should treat an empty PollResponse plus 204 as
// "no work available right now, poll again").
type PollResponse struct {
	Job Job `json:"job"`
}

// ResultRequest is the body of PUT /api/v1/fins/jobs/{job_id}. job_id is a
// path parameter (identifying which job resource this updates), not
// repeated in the body.
type ResultRequest struct {
	JobResult
}

// StatusPingRequest is the body of PATCH /api/v1/fins/jobs/{job_id}/status
// — a Fin-initiated, optional call used only for jobs that run longer than
// a few seconds. It both extends the job's lease (so a legitimately
// long-running job isn't requeued out from under the Fin still working on
// it) and gives SOARCA a place to piggyback a pending instruction (see
// StatusPingResponse) without any inbound-facing channel on the Fin side.
type StatusPingRequest struct {
	Progress string `json:"progress,omitempty"`
}

// StatusPingResponse piggybacks any pending instruction for the job's Fin
// to act on, e.g. Action: "cancel" if a user/admin requested cancellation
// of the execution in the meantime. The Fin checks this on every status
// ping and stops if told to; there is no other, server-initiated channel
// for this.
type StatusPingResponse struct {
	Action string `json:"action,omitempty"`
}

// ListResponse is returned by GET /api/v1/fins — read-only
// discovery/observability for admins and dashboards, so playbook authors
// and operators can see what capability types are actually live instead of
// needing out-of-band knowledge of a running Fin's id.
type ListResponse struct {
	Fins []Record `json:"fins"`
}
