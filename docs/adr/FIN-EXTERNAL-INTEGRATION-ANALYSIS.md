# External integrations in SOARCA: the "Fin" mechanism

This document investigates how SOARCA lets external processes execute playbook
steps — the **Fin** ("SOARCA-fin") mechanism — critiques the current
implementation, and proposes simplifications/alternatives.

Naming note: the codebase is inconsistent between `FIN`, `Fin` and `fin`. There
is no acronym expansion anywhere in the repo/docs; it appears to just be a
product name ("a Fin capability"). This write-up uses `Fin` for the concept and
`fin` when referring to code identifiers.

## 1. How it currently works

### 1.1 Transport: MQTT, two independent client populations

External capability providers ("Fins", e.g. the
[SOARCA-FIN-python-library](https://github.com/COSSAS/SOARCA-FIN-python-library))
and SOARCA itself both connect to a shared MQTT broker. Two separate pieces of
code own two separate sets of MQTT connections on the SOARCA side:

- **`pkg/core/capability/fin/controller`** (`FinController`) — one **persistent**
  connection (`clientId = "soarca"`), created once at startup
  (`internal/controller/controller.go`, gated by `ENABLE_FINS=true`). It
  subscribes to the fixed topic `"soarca"` and only handles `register` /
  `ack` / `nack` messages (see 2.3 — `unregister` is a defined message type
  that is **never handled**).
- **`pkg/core/capability/fin/protocol`** (`FinProtocol`) — a **new, short-lived**
  connection created **per command execution**, with a **hardcoded, non-unique**
  `clientId = "soarca-fin-capability"` for every single instance
  (`protocol.go`). It connects, subscribes to the capability's topic, publishes
  the command, waits for ack+result (or times out), then disconnects.

### 1.2 Registration ("fin registration")

A Fin sends a `register` message on the well-known `soarca` topic containing:
- `fin_id` (an identifier for the Fin process)
- one or more `capabilities[]`, each with a `capability_id`, a `name`,
  and example `step`/`agent` structures.

`FinController.HandleRegister` stores each capability in an in-memory map
keyed by `capability_id` (`registeredCapabilities map[string]CapabilityDetails`),
subscribes the **persistent** client to `capability_id` as an MQTT topic, and
ACKs back to the Fin on the `fin_id` topic. There is no persistence — the
registry lives only in server memory and is wiped on every SOARCA restart, at
which point every Fin must re-register (this part does work, since Fins
register proactively; there is no expiry/heartbeat on the SOARCA side either).

### 1.3 "Fin selection" (routing a playbook step to a Fin)

This is the confusing part, and the answer is: **there is no selection
logic** beyond a plain string match.

- The action executor (`pkg/core/executors/action/action.go:185`) resolves the
  step's capability purely via `executor.capabilities[data.agent.Name]` — i.e.
  the playbook author must set the CACAO `agent` field's `name` to a string
  that exactly matches a capability key.
- For Fins, that map is rebuilt from scratch on **every playbook trigger**
  (`Controller.NewDecomposer`, called in `pkg/api/trigger/trigger_api.go` and
  `playbook_action.go`): it iterates `finController.GetRegisteredCapabilities()`
  and does `capabilities[key] = fin` where `key` is the **raw `capability_id`
  string** that a Fin chose at registration time.
- So playbook authors have to know, out of band, the exact `capability_id`
  string a live Fin registered with (e.g.
  `soarca-fin-pong-f896bb3b-bb37-429e-8ece-2d4286cf326d`, see
  `examples/fin-playbook.json`), and hardcode it into `agent_definitions`.
  There's no discovery API — `GetRegisteredCapabilities()` is only consumed
  internally; it is not exposed over the REST API (`pkg/api/...`) so an author
  or GUI cannot list "what Fins/capabilities are currently online" without
  reading MQTT traffic directly.
- If no Fin with that exact id is currently registered, the step just fails
  with "capability ... is not available in soarca" (generic, same error path
  as any other unknown agent name).

### 1.4 Command / result exchange

`FinCapability.Execute` (`pkg/core/capability/fin/fin.go`) builds a `fin.Command`
from the CACAO step (command string, authentication, variables, execution
context) and calls `FinProtocol.SendCommand`, which:
1. Opens a **new** MQTT connection (username/password taken from the CACAO
   step's `authentication` — reused as MQTT credentials, an odd conflation of
   concerns).
2. Subscribes to the capability's topic.
3. Publishes the `command` message on the same topic.
4. Blocks on a size-1 channel until a matching `result` arrives or a timer
   fires. Default timeout is **1 second** if the playbook doesn't set one
   (`fin.NewCommand()`).
5. Disconnects, regardless of outcome.

The ack/result handshake in `AwaitResultOrTimeout` has a comment in the code
itself admitting a known defect: *"This now accepts any ack, should be
changed"* — i.e. it doesn't verify the `ack`'s `message_id` matches the
command it just sent before treating `ackReceived = true`.

## 2. Critique

### 2.1 Fragile, string-based routing with no discovery
Routing a step to a Fin is a bare dictionary lookup on an opaque string chosen
by the Fin at registration time, with no schema/format enforcement (docs
suggest a `soarca-fin-<name>-<uuid>` convention, but nothing checks it) and no
API to enumerate what's currently available. Authoring a Fin-based playbook
step requires out-of-band knowledge (reading logs/MQTT traffic) of exactly
which Fin instance is up, and playbooks silently break the moment that Fin's
process restarts and gets a new random UUID in its id (registration examples
suggest the id is regenerated per process instance).

### 2.2 Connection-per-command overhead and a serious concurrency bug
`FinProtocol.SendCommand` opens a full MQTT TCP+CONNECT+SUBSCRIBE handshake for
every single action step, then tears it down — expensive and slow compared to
reusing the already-open, persistent `FinController` connection.

Worse: **every** such ephemeral connection uses the exact same hardcoded
`clientId = "soarca-fin-capability"`. Per the MQTT spec, a broker permits only
one live session per client id — a second `CONNECT` with the same id causes
the broker to disconnect the first session. Two playbook steps targeting Fins
concurrently (either the same or different Fins) will race and can kick each
other's connections, causing spurious timeouts/failures. This will get worse,
not better, under load.

### 2.3 No unregister / liveness handling
`unregister` is a defined message type in the protocol and the Python Fin
library, but `FinController.Handle`'s switch only handles `ack`, `register`,
`nack` — there is **no `case fin.MessageTypeUnregister`**. A crashed or
intentionally stopped Fin is never removed from `registeredCapabilities`.
SOARCA will keep advertising it as available indefinitely (until restart),
so playbooks will keep trying to reach it and only fail via the 1-second (or
playbook-specified) timeout, with no clear error distinguishing "capability
never existed" from "capability is currently offline."

### 2.4 Security
- MQTT credentials for the persistent controller connection are hardcoded in
  source (`NewClient`: `SetUsername("soarca")` / `SetPassword("password")`),
  not read from configuration/environment, and the official Fin library's
  example/docs repeat the same default `password` — this is effectively a
  publicly known credential for anyone who can reach the broker.
- The protocol doc states `channel_security: "plaintext"` is the *only*
  supported option — no transport encryption, message signing, or per-Fin
  authorization is designed in. Any MQTT client that can reach the broker can
  register arbitrary capabilities (potentially shadowing/hijacking a
  `capability_id` a real Fin would use) or spoof `result` messages for a
  running execution, since results are matched only by `execution_id`
  correlation, not any signature/token proving the sender is who it claims.
- Reusing the CACAO step's `authentication` block as MQTT broker credentials
  (`Connect(authenticationInformation)`) conflates "credentials to use inside
  the command being executed" with "credentials to reach the message bus,"
  which is a confusing and risky mixing of concerns.

### 2.5 Operational fragility
- `ENABLE_FINS` is a single global toggle; if the broker is unreachable at
  startup the whole feature silently no-ops rather than failing fast or
  retrying/backing off.
- No reconnect/retry logic is visible for either the persistent controller
  connection or ephemeral ones — a broker blip requires a SOARCA restart (for
  the controller) or simply causes the next command to fail (ephemeral case).
- The in-memory-only registry means horizontal scaling (multiple SOARCA
  instances behind a load balancer) isn't supported — each instance has its
  own, inconsistent view of which Fins are registered.
- Default 1-second execution timeout is unrealistically short for anything
  beyond trivial commands; it's easy for a playbook author to forget to set
  `context.timeout` in `agent_definitions`/commands and get silent failures.

### 2.6 Duplication and naming
Two parallel implementations of "connect to MQTT and speak this protocol"
exist (`fin/controller` and `fin/protocol`) with overlapping but
inconsistently-implemented message handling (e.g. ack/nack sending exists in
both). The `FIN`/`Fin`/`fin` casing inconsistency throughout code, tests, and
docs is minor but adds to the sense that this subsystem was built
incrementally without a settled design.

## 3. Suggested improvements

### 3.1 Keep MQTT, but fix the implementation (least effort)
If MQTT is a hard requirement (e.g. because of the existing Fin library and
its users), the current design can be substantially improved without a
transport change:
1. **Reuse the persistent connection** for command/result traffic instead of
   opening one connection per command; multiplex by `message_id`/topic in a
   single client, with per-request response channels (a map keyed by
   `message_id` instead of one shared channel).
2. **Fix the client id bug** — generate a unique client id per connection
   (e.g. `soarca-fin-<uuid>`), or better, don't open new connections at all
   (see point 1).
3. **Implement `unregister` handling** and add a **heartbeat/liveness check**
   (periodic ping or MQTT Last Will and Testament message per Fin) so stale
   capabilities are pruned automatically.
4. **Expose a `GET /fins` (or `/capabilities`) REST endpoint** so playbook
   authors and the SOARCA GUI can discover currently-registered Fins and
   their capability ids instead of having to know them out of band.
5. **Fix the ack/message-id correlation bug** in `AwaitResultOrTimeout`, and
   pull MQTT broker credentials out of the CACAO `authentication` step field
   into dedicated SOARCA configuration.
6. Load broker credentials from configuration/secrets, not hardcoded
   defaults, and document/support TLS (`mqtts://`) as a first-class option.

This is the lowest-risk path (no protocol/ecosystem break) but doesn't fix
the fundamental "opaque string routing, no discovery" problem — items 3–4
help but don't remove the need for some kind of stable, human-meaningful
capability naming scheme.

### 3.2 Replace MQTT with webhooks (HTTP callbacks)
Given SOARCA already has an HTTP capability and an HTTP API server, a
webhook-based design would:
- Have Fins **register via a REST call** (`POST /fins` with a callback URL,
  supported commands/capabilities, and an auth token) instead of an MQTT
  `register` message. Registration becomes explicit, synchronous, and easy to
  authenticate (mTLS or bearer token over HTTPS, instead of shared MQTT
  broker credentials).
- SOARCA **calls the Fin's URL directly** (`POST {callback_url}/execute`) with
  the command payload and gets the result synchronously in the HTTP response
  (or a `202 Accepted` + the Fin later calls back `POST /fins/{id}/results` for
  long-running work).
- This removes the broker as a dependency and single point of failure,
  removes the "shared plaintext channel" security concern, and reuses
  infrastructure SOARCA already has (the existing `http` capability and Gin
  API layer) instead of maintaining a bespoke pub/sub protocol.
- Trade-offs: Fins now need an inbound-reachable HTTP endpoint (harder in
  NAT'd/firewalled environments than an outbound MQTT connection), and you
  lose MQTT's natural fan-out/pub-sub semantics (broadcast control messages
  like `pause`/`resume`/`stop` to many Fins) — those would need to become
  per-Fin HTTP calls or a lightweight SSE/long-poll channel for
  server-to-Fin push.

### 3.3 Replace MQTT with NATS (recommended if a message bus is still wanted)
NATS keeps the "Fins connect outbound to a broker" model (good for NAT'd
Fins) while fixing most of the concrete problems above:
- **Request-Reply** is a first-class NATS primitive: `nc.Request(subject,
  payload, timeout)` gives you the ack-or-response-with-timeout pattern
  SOARCA is manually reimplementing over MQTT pub/sub, for free, with correct
  matching (NATS uses a unique inbox subject per request, eliminating the
  "any ack matches" bug by construction).
- **Built-in service discovery** via subject hierarchies and NATS's own
  `$SYS` introspection, or simpler: Fins can each expose a NATS *service*
  (via the `micro` package) that responds to a `soarca.fins.discover` ping,
  giving SOARCA a live, on-demand view of available capabilities instead of
  a stale in-memory cache — this directly solves the discovery/selection
  problem in §2.1 and §2.3.
- **JetStream** (NATS's persistence layer) can back a durable capability
  registry and command queue, so a SOARCA restart doesn't lose registered
  Fins, and commands aren't silently dropped if no Fin is connected at the
  exact moment — they can be queued and consumed once a matching Fin
  reconnects.
- Native **TLS + NKey/JWT-based auth and authorization** per client, avoiding
  hardcoded broker-wide credentials, and allowing per-Fin, least-privilege
  subject permissions instead of "anyone on the broker can subscribe/publish
  anywhere."
- One connection per process (reused for all requests) is the idiomatic
  pattern in every NATS client library, removing the connection-per-command
  and client-id-collision issues in §2.2 by design.

### 3.4 Overall recommendation
- **Short term**: apply the fixes in §3.1 (points 2, 3, 5 especially) — they
  are small, low-risk changes that remove an active concurrency bug and a
  silent-failure mode, and can ship without touching the wire protocol or
  the external Fin library.
- **Medium term**: expose the `/fins` discovery endpoint (§3.1.4) so playbook
  authoring stops depending on tribal knowledge of live capability ids.
- **Longer term**: if the project is willing to revisit the transport,
  migrating to **NATS** is the better fit of the two alternatives — it keeps
  the "Fins dial out to SOARCA" deployment model that MQTT offers (important
  for Fins behind NAT/firewalls) while directly solving request/response
  correlation, discovery, persistence, and per-client auth, which are exactly
  the areas where the current bespoke MQTT protocol is weakest. Webhooks are
  worth considering only if Fins can be guaranteed reachable by inbound HTTP
  (e.g. all Fins run in the same cluster as SOARCA) and pub/sub-style control
  messages are dropped or reworked as periodic polling.
