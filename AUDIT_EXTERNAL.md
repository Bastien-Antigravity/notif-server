I would approach notif-server as a production-readiness and architecture audit, rather than simply reviewing Go code for style or isolated bugs.

The important question is whether the notification server guarantees that a notification accepted by the system will actually be delivered, even when there are concurrent requests, provider failures, configuration changes, network interruptions or shutdowns.

There are several architectural points worth examining particularly closely:
1. Notification lifecycle: what happens between receiving a notification and successfully delivering it?
2. Concurrency: how workers, queues, goroutines and provider instances interact.
3. Reliability: whether notifications can disappear, be duplicated or remain stuck.
4. Provider abstraction: whether Telegram, Discord, Matrix and Gmail follow consistent contracts.
5. Configuration: whether hot-reloading can safely replace providers and workers.
6. Transport: how gRPC, TCP and serialization are separated from notification logic.
7. Maintainability: whether the same functionality can be implemented with fewer abstractions and less code.
I also want to distinguish between genuine architectural problems, implementation bugs and improvements that are merely stylistic. Simplifying code must not compromise delivery guarantees.
1. What this repository actually does
Current public develop branch · 21 November 2026

The repository is a Go-based centralized notification gateway. It is not simply an SMTP or Telegram wrapper.

Its role is to receive messages from the other microservices in the ecosystem, determine which destinations should receive them, and manage delivery independently for each destination.
Overall architecture
Fleet microservices

Trading services · Config server · Log server · Other agents


TCP

Cap'n Proto


gRPC

Protobuf




Ingress queue

Capacity 100 · asynchronous processing


Core Notifier / Router

Tag filtering · severity · destination selection · fallback


Independent provider queues
Telegram

Sequential worker


Discord

Sequential worker


Matrix

Sequential worker


Gmail

Sequential worker





External notification services


Conceptual representation of the architecture documented by the repository, not an independently verified execution trace.

The interesting design decision is the use of isolated sequential workers.

For example:
- Gmail can be slow without blocking Telegram.
- Discord can experience rate limits without blocking Matrix.
- Each configured provider instance has its own queue.
- Each worker processes its messages sequentially.
The documented queue capacity is 100 per provider, with a separate ingress queue of 100.
Bastien-Antigravity/notif-server · GitHub+1


This is a reasonable architecture. However, there are important distinctions between asynchronous delivery, reliable delivery and guaranteed delivery.
2. Understanding the repository's components
Directory	Responsibility
cmd/notif-server	Main daemon and initialization
cmd/libnotif	CGO shared library for other languages
src/server	TCP and gRPC server orchestration
src/core	Notification routing, queues, workers and lifecycle
src/notifiers	Telegram, Discord, Matrix and Gmail integrations
src/interfaces	Contracts between core and providers
src/schemas	Protobuf and Cap'n Proto definitions
src/sanitizer	Credential, filename, MIME and error sanitization
src/rest	REST management API and web interface
src/grpc_control	gRPC management and status API
src/telegram	Interactive remote-control menus

There are effectively three distinct subsystems:
1. Data plane: receives and dispatches notifications.
2. Provider layer: communicates with external notification platforms.
3. Control plane: configures, monitors and manages the service.
Keeping those responsibilities separated is a good decision. The next step is to verify that the boundaries are actually respected by the implementation.
3. The most important design decisions
A. One worker per provider
The documented implementation uses one goroutine and one buffered channel per configured provider.

For instance:
Telegram worker:
    message 1 -> send -> message 2 -> send -> message 3

Discord worker:
    message 1 -> send -> message 2 -> send

Gmail worker:
    message 1 -> send -> message 2 -> send


Advantages
- Predictable ordering within each provider.
- No concurrent requests to the same provider instance.
- Easier retry management.
- Natural isolation between providers.
- Simple concurrency model.
Potential disadvantages
- A slow Gmail request blocks subsequent Gmail messages.
- A provider with a full queue cannot accept more messages.
- Throughput is limited by the speed of one worker.
- One problematic message can delay every message behind it.
I would not immediately replace this architecture with a large worker pool.

For a notification service, predictable delivery and API rate-limit compliance are generally more valuable than maximizing throughput.

My recommendation is to retain sequential workers initially, but make queue saturation, delivery timeouts and backpressure explicit.
B. Retry and fallback mechanism
The documented retry policy is:
Exponential retry
1. First attempt

   Send notification immediately
2. Retry 1
   500 ms
3. Retry 2
   1 s
4. Retry 3
   2 s
5. Final failure

   Fallback notification through the default Telegram provider
The documentation describes three delivery attempts in total, not three retries after the initial attempt.

This is a sensible starting point, but there is an important detail.

The documented HTTP client timeout is 15 seconds, whereas the worker context deadline is 30 seconds.

Three attempts could theoretically require:
\[
3 \times 15 + 0.5 + 1 + 2 = 48.5\text{ seconds}
\]

Consequently, a 30-second overall deadline can interrupt the retry sequence before all three attempts complete.

I would introduce two clearly separated parameters:
- AttemptTimeout: maximum time for one delivery attempt.
- DeliveryTimeout: maximum time for the complete delivery operation, including retries.
The retry function should calculate its remaining budget before starting another attempt.

There is another important distinction: not every failure should be retried.
Failure	Recommended behaviour
Connection timeout	Retry
Temporary network failure	Retry
HTTP 429	Respect Retry-After
HTTP 500 / 502 / 503	Retry with backoff
HTTP 400	Usually permanent failure
HTTP 401 / 403	Permanent configuration/authentication error
Invalid message	Reject without retry
Invalid recipient	Permanent failure

This prevents wasting resources retrying errors that cannot resolve themselves.
C. The default Telegram provider
This is an interesting architectural choice.

Telegram has several responsibilities:
1. Default destination for untagged notifications.
2. Destination for certain system-level errors.
3. Fallback destination when another provider fails.
4. Terminal destination that cannot recursively trigger another fallback.
This is effectively a circuit breaker against infinite fallback recursion.

I would preserve this behaviour.

However, the default provider should be treated as a critical dependency, not as an ordinary provider. Its health and failure conditions should be exposed separately.

The startup token verification is also sensible, although it introduces an availability dependency: a temporary Telegram outage could prevent the entire notification daemon from starting.

Whether that is desirable depends on whether the service must also accept and retain notifications while Telegram is unavailable.
4. Where I see the biggest reliability risks
This is where I would concentrate the refactoring effort.

Priority 1
 A. The queues are in memory, not durable

The architecture describes buffered Go channels.

That means:
Notification accepted
       |
       v
   Memory queue
       |
       v
    Worker
       |
       v
 External provider


Consider this situation:
- A service sends 50 notifications.
- The notification server accepts them.
- 30 are still waiting in provider queues.
- The process crashes or the machine restarts.
Those queued notifications are lost.

The documented zero-loss hot-reload mechanism protects against a particular situation: replacing providers while the process remains alive. It does not provide zero-loss delivery across process crashes.

This distinction is extremely important.

I would define two possible reliability levels:
Level	Behaviour
In-memory asynchronous	Fast, simple, but queued notifications can disappear after a crash
Durable asynchronous	Accepted notifications are persisted and recoverable after restart

For this ecosystem, I would seriously consider a lightweight persistent outbox rather than introducing a large external message broker.

A possible design:
Ingress
   |
   v
Validate notification
   |
   v
Persist notification
   |
   v
Return accepted
   |
   v
Dispatcher
   |
   +----> Telegram
   +----> Discord
   +----> Matrix
   +----> Gmail
   |
   v
Persist delivery result


This also makes it possible to inspect failed notifications and replay them.

There is a trade-off: persistent delivery introduces disk I/O, retention policies and recovery complexity. It should therefore be an explicit reliability option, not an automatic complication.

Priority 1
 B. What does successful ingestion actually mean?

There are three different events:
1. The server received the notification.
2. The server accepted responsibility for processing it.
3. The external provider successfully delivered it.
These must not be confused.

For example, a successful gRPC response must not imply successful Telegram delivery if the notification is still sitting in an asynchronous queue.

I recommend explicit delivery states:
RECEIVED
   |
   v
ACCEPTED
   |
   v
QUEUED
   |
   v
SENDING
   |
   +----> DELIVERED
   |
   +----> RETRYING
   |
   +----> FAILED


An acknowledgement should identify exactly which guarantee has been fulfilled.

If durable storage is implemented, ACCEPTED should only be returned after successful persistence.

If storage remains in memory, the response should explicitly communicate that weaker guarantee.

Priority 2
 C. Hot-reload and shutdown complexity

The current documented approach is quite sophisticated:
- Compare old and new configurations.
- Close replaced provider queues.
- Wait for old workers to drain.
- Create new sender instances.
- Reject new notifications during shutdown.
- Wait for all workers to terminate.
This is conceptually correct, but it introduces difficult concurrency situations.

Consider a queue containing 100 messages when a configuration reload happens.

If the provider is unavailable, the old worker must process or fail those messages before its termination signal completes.

If the reload waits for the worker, configuration replacement can take a long time.

The 30-second per-message deadline also means that a queue of many messages could take a substantial amount of time to drain.

I would investigate these questions:
- Can two simultaneous reloads interfere?
- Can a reload block indefinitely?
- Can shutdown interrupt a reload safely?
- What happens when the old provider is permanently unavailable?
- Can a notification be routed to both the old and new provider?
- Is there a race between accepting a notification and closing its queue?
My preferred solution would be a clearly defined lifecycle state machine, with ownership of queue closure and worker termination centralized in the Notifier.

Do not allow multiple parts of the application to independently manage channel closure.

Priority 2
 D. Backpressure and silent loss

The README describes zero backpressure and tracked load-shedding.

These are not equivalent to reliable ingestion.

A bounded channel of capacity 100 has to make a decision when full:
- Block the producer.
- Reject the notification.
- Drop the notification.
- Persist it elsewhere.
If the producer is not blocked and the notification is dropped, the system has deliberately sacrificed delivery to preserve ingestion availability.

That can be acceptable, but it must be explicit.

I would prefer:
Queue available?
    |
    +-- YES --> Accept
    |
    +-- NO  --> Return QUEUE_FULL


For durable mode, the dispatcher can instead persist the notification and schedule it for later.

Never silently discard a notification that the caller believes has been accepted.
5. Other important areas to investigate
E. Provider abstraction
The repository has an INotifSender interface, which is the correct direction.

I would aim for a minimal contract:
type INotifSender interface {
    Send(ctx context.Context, msg *Notification) error
}


Each provider should be responsible for only:
- Translating the common notification into its platform-specific format.
- Validating required parameters.
- Executing the external request.
- Returning a meaningful, classified error.
The core should own:
- Retries.
- Timeouts.
- Fallback.
- Queue management.
- Delivery status.
- Metrics.
This avoids implementing different retry and lifecycle mechanisms inside Telegram, Discord, Matrix and Gmail.

One important improvement: distinguish between transient and permanent errors. Returning only a generic error makes intelligent retry management difficult.
F. Security and credential management
The repository has made several good security-oriented design choices:
- Credentials decrypted at sender instantiation.
- Immutable sender configurations.
- Deny-by-default secret exposure.
- Centralized secret redaction.
- Gmail attachment confinement using os.OpenRoot.
- Attachment size limit of 10 MB.
I would investigate these details in the implementation:
Area	What I would verify
HTTP providers	HTTPS enforcement, redirect handling and TLS verification
Telegram	Token protection in URLs and error messages
Discord	Webhook URL validation and leakage
Matrix	Server URL validation and access-token protection
Gmail	Header injection, MIME validation and attachment limits
Attachments	Symlink/path traversal protection
REST	Authentication and authorization of management operations
gRPC	Authentication, TLS and access to administrative methods
Logs	No credential exposure through wrapped errors

A particularly important issue is endpoint validation. If provider URLs can be dynamically configured, they should not permit unintended access to internal services or cloud metadata endpoints.
G. Health monitoring
The current documented status system includes:
- Initialized
- Operational
- Degraded
- Unavailable
- Stopped
It also exposes queue depth, delivery counts, failure counts and drop counts.

I would add or verify:
- Last successful delivery timestamp.
- Last failed delivery timestamp.
- Consecutive failures.
- Average delivery latency.
- Maximum queue age.
- Retry count.
- Time spent waiting in queues.
- Provider-specific rate-limit status.
One particularly important distinction:

A provider can be operational even when the notification server is not delivering notifications quickly enough.

Provider health and dispatcher health should be separate concepts.
6. Dependency and ecosystem considerations
One thing caught my attention in go.mod.

The repository uses local replacement directives:
replace (
    github.com/Bastien-Antigravity/distributed-config => ../distributed-config
    github.com/Bastien-Antigravity/flexible-logger => ../flexible-logger
    github.com/Bastien-Antigravity/microservice-toolbox => ../microservice-toolbox
    github.com/Bastien-Antigravity/safe-socket => ../safe-socket
    github.com/Bastien-Antigravity/universal-logger => ../universal-logger
)


This is convenient when developing the entire ecosystem locally.

However, it means the repository is not independently buildable from a normal checkout unless those sibling repositories exist.

I would introduce two clearly separated development modes:
- Workspace mode: local replacements for simultaneous development.
- Standalone mode: versioned dependencies, without local replacement directives.
This would improve reproducibility, CI/CD and future deployment.
GitHub+1


7. My proposed refactoring priorities
I would not rewrite the entire project. The existing architecture is sufficiently well structured to improve incrementally.

Here is the order I would use:
Refactoring roadmap
1. Delivery semantics and queue management
   Critical
   Define accepted/delivered guarantees, queue-full behaviour, error classification and delivery states.
2. Worker lifecycle
   Critical
   Simplify ownership of workers, queues, reload and shutdown. Verify race-free behaviour.
3. Retry engine
   Critical
   Separate attempt timeout from overall deadline. Handle HTTP 429 and permanent errors correctly.
4. Durability
   High
   Evaluate a persistent outbox, recovery and replay without introducing unnecessary infrastructure.
5. Provider abstraction
   High
   Standardize error contracts, validation and delivery responsibilities.
6. Security
   High
   Verify transport security, endpoint validation, credentials and attachment isolation.
7. Observability and testing
   Medium
   Add deterministic concurrency, reload, shutdown, saturation and provider failure tests.
8. Build and dependency management
   Medium
   Make local workspace and standalone builds reproducible.

8. The tests I would consider mandatory
The most useful tests are not ordinary happy-path tests. They are tests that deliberately create difficult situations.
Test scenario	Expected result
1,000 concurrent notifications	No races or unexpected loss
Provider unavailable	Bounded retries and correct fallback
Queue reaches capacity	Explicit rejection or durable acceptance
Reload during delivery	No duplicate or lost accepted messages
Two simultaneous reloads	Consistent provider configuration
Shutdown with full queues	Deterministic termination
Telegram unavailable	No recursive fallback
Invalid credentials	Clear, sanitized error
Process crash with queued messages	Recovery if durable mode is enabled
Same notification submitted twice	Defined deduplication behaviour

I would also run:
go test -race ./...
go vet ./...
go test -count=100 ./src/core/...


The repeated tests are particularly useful for exposing intermittent concurrency problems, although they do not replace dedicated stress and fault-injection tests.

9. My overall assessment
notif-server
Good architectural foundation
What I like
- Clear separation of networking, core and providers.
- Independent provider workers.
- Immutable sender configuration.
- Centralized security sanitization.
- Explicit fallback strategy.
- Lifecycle management is treated as an architectural concern.

What concerns me
- Volatile queues versus the zero-loss terminology.
- Complex queue draining during reload.
- Potential mismatch between retry and timeout budgets.
- Backpressure semantics.
- Unclear delivery acknowledgement guarantees.
- Dependency on a local multi-repository workspace.

  My architectural recommendation
Keep the architecture, simplify the internal concurrency model, formalize delivery guarantees and only introduce persistence where its benefits justify its complexity.

One qualification: I have inspected the current public repository structure, README, architecture overview, development instructions and dependency manifest. The detailed implementation claims above are therefore a combination of documented behaviour, architectural analysis and findings from the earlier review. I have not independently re-executed the current source or verified that every previously identified defect has been fixed. In particular, the current documentation now claims improvements to shutdown, hot-reload, provider immutability and telemetry, which deserve source-level verification.
Bastien-Antigravity/notif-server · GitHub+2

10. What I would do next
I suggest a more granular source-code audit, following the actual execution path rather than reading files in arbitrary order.

My preferred order:
1. src/interfaces/ — understand the contracts.
2. src/core/ — understand the Notifier, routing, queue ownership and lifecycle.
3. src/notifiers/ — examine each provider's implementation.
4. src/server/ — understand TCP/gRPC ingestion and acknowledgement.
5. src/sanitizer/ — verify security boundaries.
6. src/rest/ and src/grpc_control/ — inspect management and monitoring.
7. cmd/notif-server/ — verify initialization and shutdown orchestration.
One thing I particularly want to investigate is whether the current Notifier implementation is more complicated than necessary. The worker lifecycle, queue management, retries, fallback and hot-reload should ideally be understandable without having to follow synchronization logic scattered across many methods.

I would produce a file-by-file review with:
- What each file does.
- How its methods interact.
- Actual execution and data flow.
- Identified bugs and concurrency risks.
- What can be removed or simplified.
- Proposed replacement design.
- Concrete Go code changes.
- Tests required to validate each change.
The objective would be to get to a smaller, more deterministic and easier-to-maintain notification engine, without losing the useful features already developed.

My recommendation is to start with src/core/. That is where the most consequential architectural decisions live, and where improving a relatively small amount of code could improve the reliability of the entire service.