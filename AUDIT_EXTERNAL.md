
notif-server — repository audit
Repository: Bastien-Antigravity/notif-server · Branch: develop · Reviewed commit: ed7c0da · 24 November 2026

Strong architecture
 Control-plane security and delivery guarantees need hardening

This is one of the more interesting projects in the fleet. It has evolved from a relatively straightforward notification gateway into a reasonably sophisticated dispatch platform, with independent provider workers, live reconfiguration, retries, fallback routing, health telemetry and multiple ingestion protocols.

The latest work is substantial. In particular, the worker lifecycle, retry budget, secret sanitization and hot-reload behavior are considerably more developed than in a basic notification service.

My overall assessment: the architecture is strong, but the service is not yet ready to be trusted as a guaranteed-delivery or security-sensitive alerting platform.

The biggest gaps are access control on management operations, reliability when providers are reconfigured, and the difference between accepting a notification and actually delivering it.

1. Major findings
   P1 — Management interfaces have no visible application-level authorization
   This is my most important security concern.

The service exposes two distinct responsibilities:

- Data plane: accepting notifications from the fleet.
- Control plane: changing providers, credentials, routing and service configuration.
  The source currently registers both ingestion and administration services on the gRPC listener. The REST interface exposes equivalent management operations.

The REST handler configures:
w.Header().Set("Access-Control-Allow-Origin", "*")
w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, PUT, DELETE")
w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

I found no authentication middleware or authorization check in the REST handlers. Similarly, the management methods in grpc_control/service.go do not visibly validate the caller's service identity or permissions.

These operations include:

- Changing provider URLs and credentials.
- Adding and removing providers.
- Reloading configuration.
- Sending test notifications.
- Reading provider configuration, even though secrets are masked.
  The TCP ingestion handler also extracts SafeSocket identity, but I did not find an application-level allowlist authorizing which service identities are allowed to submit notifications.

The repository describes the interfaces as internal mesh services. That can provide useful network isolation, but it is not equivalent to application-level authentication and authorization.

Risk: if the management listeners are reachable from an untrusted host, an unauthorized caller could potentially change notification destinations or provider credentials.

Sources: rest_handler.go · grpc_control/service.go · server.go · connection.go

Recommendation: separate the data and control planes. Require authenticated service identity, preferably mTLS, and explicit authorization for administrative operations. Restrict the REST management listener to trusted interfaces or a properly authenticated reverse proxy. Do not rely on CORS or the assumption that the network is private.
P1 — Failed provider reconfiguration can destroy a working sender
The hot-reload architecture is good, but there is a significant failure-path problem in Notifier.Reload().

When a provider configuration changes, the current implementation effectively does this:

1. Stops the existing provider worker and closes its queue.
2. Removes the old sender.
3. Attempts to instantiate the replacement sender.
4. Stores the new configuration as the current configuration.
   The issue is step 3.

If the new credentials cannot be decrypted, the URL is invalid, or sender construction otherwise fails, the old sender has already been removed.

Furthermore, startSenderLocked() logs initialization errors but does not return them to Reload(). Reload() ultimately records the new configuration in currentConf anyway.

This creates an especially problematic follow-up scenario:

- An operator submits an invalid new credential.
- The old working provider is removed.
- The new provider fails to initialize.
- The new configuration is nevertheless recorded.
- The operator corrects nothing and triggers another identical reload.
- Because the configuration now compares equal to currentConf, the provider may not be instantiated again.
  The old working sender is gone, and the replacement may remain unavailable until its configuration changes again.

The control API makes this worse: Controller.SetAlertingConfig() calls Reload(), which returns no error, and then returns success to the caller. ControlServiceImpl can consequently report:

Alerting configuration updated successfully

even when the replacement provider was not created.

Recommendation: use a staged replacement:

1. Validate the new configuration.
2. Instantiate the new sender.
3. Confirm successful initialization.
4. Only then replace the old sender.
5. Return an explicit error if replacement fails.
   Keep the last known-good provider active until the replacement is ready. Also distinguish a provider intentionally configured but incomplete from a provider whose initialization unexpectedly failed.

Sources: notifier.go · controller.go · service.go
P1 — Telegram startup verification can expose the bot token in logs
The startup pre-flight verification contains a credential-handling issue.

verifyTelegramToken() constructs the API URL using the token:
apiURL := fmt.Sprintf(
    "%s/bot%s/getMe",
    strings.TrimRight(baseURL, "/"),
    trimmedToken,
)

If the HTTP request fails, it returns the underlying transport error. verifyTelegramConfig() subsequently logs that error.

Go HTTP transport errors can contain the request URL. Since the Telegram token is embedded in the URL path, a connection failure can result in the token being exposed in logs.

The regular Telegram sender has a redaction mechanism, but this startup verification path does not consistently use it.

There is another subtle issue: a connection failure during verification causes a warning and return, rather than preventing startup. An invalid token rejected by Telegram causes an exit, but a token whose validity cannot be confirmed due to connectivity does not.

That may be an intentional availability trade-off, but the service should expose its unverified state rather than implying the provider is operational.

Recommendation: redact the token before propagating any pre-flight error, enforce HTTPS for production Telegram API endpoints, and explicitly distinguish VALID, INVALID and UNVERIFIED startup states.

Source: main.go
P1 — A successful ingestion response does not mean the notification was delivered
The notification API is asynchronous.

For gRPC, SendNotification() returns success once the message has been accepted into the in-memory ingestion channel.

That is reasonable for throughput, but it does not mean Telegram, Discord, Matrix or Gmail received the message.

The response protocol currently contains only:
message NotifResponse {
    bool success = 1;
}

It does not provide a notification ID, durable acceptance status or delivery status.

The TCP ingestion path has an additional weakness: when Notifier.Notify() fails because the ingestion buffer is full, connection.go logs a warning. It does not return a message-specific acknowledgement to the TCP producer.

The producer therefore cannot reliably distinguish accepted notifications from dropped notifications.

Recommendation: formalize the notification lifecycle:

1. RECEIVED

   The server received the message.
2. ACCEPTED

   The server accepted responsibility for processing it. Specify whether this is memory-only or durable.
3. QUEUED

   The message entered the relevant provider queue.
4. DELIVERED / FAILED / DROPPED

   The eventual delivery outcome is known.

Add a message ID and an explicit acknowledgement on TCP. For critical notifications, consider an optional persistent outbox with recovery and replay.
P1 — The advertised zero-loss queue draining has a backpressure limitation
The new implementation is considerably better at handling worker lifecycle transitions.

However, there is an important distinction between draining a queue and guaranteeing that every message is retained during draining.

In dispatchMessage(), provider queue insertion is non-blocking:
select {
case queue <- &msgCopy:
default:
    // Record drop
}

This is sensible for normal ingestion because it prevents one slow provider from blocking the entire service.

But Stop() drains NotifChan using the same dispatch path. If a provider queue becomes full during shutdown, remaining messages are still dropped.

The same issue can occur during provider replacement: the old queue is draining while the new worker waits for the old worker to finish. The queue remains bounded, and messages can still be shed under saturation.

The README has improved its wording by clarifying that the service is stateless and that zero-loss refers to hot-reload and shutdown draining of in-memory queues. That transparency is good. However, the implementation does not guarantee that all accepted messages survive those transitions under every load condition.

Recommendation: separate normal load-shedding from lifecycle draining. During controlled shutdown or replacement, use bounded blocking, a spillover queue or durable storage. If the drain deadline expires, report exactly how many messages were not delivered.

Source: notifier.go
P1/P2 — Provider fallback bypasses the default provider's sequential worker
The single-worker-per-provider architecture is one of the strongest parts of the design.

However, the fallback path bypasses it.

When an auxiliary provider fails, startSenderWorker() calls DefaultSender.SendMessage() directly from the auxiliary worker goroutine.

That means several different provider workers can independently send fallback alerts to Telegram at the same time.

This breaks the documented assumption that Telegram has one sequential worker responsible for its delivery order and rate limiting.

It can also create concurrency between regular Telegram alerts and fallback alerts.

Recommendation: convert fallback notifications into ordinary internal queue messages and enqueue them into the default provider's worker. Include a fallback marker to prevent recursive fallback. If that queue is full, increment a separate fallback-drop counter and expose the failure.

Source: notifier.go
P2 — Concurrent configuration operations can overwrite each other
There is another consistency problem in Controller.

SetAlertingConfig(), AddProvider() and RemoveProvider() clone the current configuration while holding notifier.mu, but release the lock before calling Reload().

Consider two concurrent operations:

- Operation A changes the Discord webhook URL.
- Operation B changes the Gmail recipient.
- Both clone the same original configuration.
- A reloads its snapshot.
- B reloads its own snapshot afterward.
  The second reload may overwrite the first change, even though the updates affected different providers.

Notifier.Reload() itself is serialized, but the full read-modify-write sequence in the controller is not atomic.

Recommendation: centralize provider configuration mutations into one transactional operation that owns the lock through snapshot creation, modification, validation and commit. A revision/CAS mechanism would also make concurrent updates easier to reason about.

Source: controller.go
P2 — Custom provider URLs allow plaintext and potentially unsafe destinations
Telegram, Discord and Matrix sender constructors accept URLs beginning with either http:// or https://.

This means a configuration mistake can send a bot token or webhook request over plaintext HTTP.

The URL is also not constrained to a known provider domain. Because the URLs are configurable at runtime, the service can make outbound requests to arbitrary destinations.

Depending on how management access is secured, this also creates a potential server-side request forgery (SSRF) surface.

Recommendation: require HTTPS outside an explicitly enabled development mode. Validate URL scheme, hostname and destination IP. Block loopback, link-local, private and cloud-metadata addresses by default unless specifically allowed. Revalidate redirects and apply egress restrictions.

Sources: telegram.go · discord.go · matrix.go
P2 — Startup listener failures can leave the daemon partially operational
The main entry point launches REST and the combined TCP/gRPC server in goroutines.

If one listener fails to bind, the error is logged, but there is no clear readiness barrier or lifecycle failure propagation to the main process.

The service can also publish its service specification before all its listeners have successfully started.

This creates a risk of a partially initialized daemon remaining alive and being discoverable even though one of its expected interfaces is unavailable.

Recommendation: establish a readiness phase. Bind all required listeners, verify their success and only then publish the service as operational. A failure to start a required listener should cause startup to fail or expose a clearly degraded state.

Sources: main.go · server.go

2. Other observations
   These are less urgent, but worth including in the next hardening cycle.
   Area	Observation	Recommendation
   Retry policy	HTTP 429 is retried with fixed backoff, without honoring Retry-After	Respect provider rate-limit instructions and add jitter
   Health reporting	Configured providers that fail initialization may disappear from GetActiveNotifiers()	Report configured-but-unavailable providers separately
   Metrics	Provider counters are reset when a sender is replaced	Preserve cumulative counters and expose worker-generation metrics
   Runtime configuration	Management API updates Notifier.currentConf locally; persistence to distributed-config is not visible in this code path	Clarify runtime-only versus fleet-wide configuration semantics
   REST API	Reload route is documented as POST but does not enforce POST in its handler	Enforce method restrictions consistently
   Request parsing	JSON management requests have no explicit body-size limit	Apply request-size limits and validation
   TCP lifecycle	Connection handler goroutines are not tracked by an explicit server wait group	Verify accepted connections terminate cleanly during shutdown

A particularly important point is the distinction between Initialized and Operational.

GetActiveNotifiers() initially reports a mounted provider as healthy and initialized, even before a successful delivery. That is reasonable as an initial state, but it should not be confused with proof that the external endpoint is working.

I would add separate indicators for configured state, initialization state and observed delivery health.
3. What is particularly good
There is a lot I would preserve.

Independent sequential workers. One queue and one worker per provider is a good balance between predictable ordering, rate-limit management and isolation. I would not replace this with a large generic worker pool without measurable evidence that throughput requires it.

Immutable sender instances. Decrypting credentials during construction and keeping sender instances immutable makes the hot dispatch path easier to reason about.

Hot-reload design. Closing old queues and waiting for their workers before starting the replacement is a good approach to avoiding concurrent use of old and new sender instances.

Retry budget alignment. The latest changes reduce HTTP client timeouts to eight seconds and use a separate 20-second fallback context. This is an improvement over the earlier mismatch between per-attempt timeouts and the overall worker deadline.

Centralized sanitizer. The deny-by-default configuration allowlist, secret redaction and header/filename sanitization provide a much better security foundation than ad hoc redaction in every handler.

Gmail attachment confinement. os.OpenRoot, the 10 MB size limit and MIME formatting/sanitization are valuable defensive measures.

Observable backpressure. The ingestion and provider drop counters, queue depths and degraded health states make overload visible instead of silently pretending everything is working.

Testing has improved. There are tests for hot reload, same-platform multiple senders, backpressure, fallback after a context timeout, secret masking and targeted provider testing.

Sources: notifier.go · sanitizer.go · gmail.go · notifier_test.go · REST tests
4. Score
Overall engineering quality
7.0/10

Qualitative source-level assessment, not a runtime benchmark or security certification.

Dimension	Score
Architecture	8.7
Code organization	8.4
Provider abstraction	7.8
Concurrency and worker design	7.8
Observability	7.8
Testing strategy	7.7
Retry and fallback	7.3
Hot reload and lifecycle	7.3
Error handling	6.8
General reliability	6.5
Delivery durability	5.5
Security	5.5
CI and reproducibility	7.0
Production readiness	6.3

The score reflects good engineering foundations, not guaranteed delivery or a verified security boundary. The security and durability weaknesses materially affect production readiness.
5. Priority remediation plan
I would not refactor the whole project. The current architecture is suitable for targeted hardening.
Priority	Work	Expected result
P0	Add authentication and authorization to REST and gRPC administration	Protect provider credentials and configuration
P0	Fix Telegram startup error redaction	Prevent credential leakage in startup logs
P1	Stage and validate providers before replacing working senders	Failed configuration changes cannot destroy healthy providers
P1	Make reload errors observable to REST/gRPC callers	Management success means the change was actually applied
P1	Define accepted-versus-delivered notification semantics	Producers know what guarantee they received
P1	Add explicit TCP message acknowledgements	TCP producers can detect dropped notifications
P1	Separate lifecycle draining from normal load-shedding	Avoid queue drops during controlled shutdown/reload
P1	Route fallback messages through the default worker queue	Preserve sequential ordering and rate limiting
P2	Make control-plane updates transactional	Prevent concurrent configuration changes from overwriting one another
P2	Enforce HTTPS and validate provider destinations	Reduce credential exposure and SSRF risk
P2	Coordinate listener startup and readiness	Avoid partially running service instances
P2	Respect Retry-After and add jitter	Better API rate-limit behavior
P2	Add optional persistent outbox for critical notifications	Recovery across process crashes
P3	Pin shared CI workflows and Docker dependency revisions	Reproducible releases

Tests I would make mandatory
Beyond the current happy-path and basic stress tests, these would provide much more confidence:

1. Invalid hot reload: a working sender remains active when replacement credentials are invalid.
2. Concurrent updates: simultaneous changes to different provider configurations are both preserved.
3. Saturated shutdown: stopping the service with full ingress and provider queues has a deterministic outcome and accurate drop accounting.
4. Fallback concurrency: many providers fail simultaneously while Telegram still respects its configured serialization policy.
5. Security: unauthenticated REST and gRPC callers cannot access control operations; plaintext external URLs are rejected in production.
6. Startup failures: failure to bind any required listener prevents service readiness.
7. Credential redaction: simulated network errors containing full Telegram request URLs never expose tokens.
8. Crash recovery: if a durable outbox is implemented, restart recovers every message previously acknowledged as durable.
9. Comparison with the other audited repositories
   Using the same qualitative approach:
   Repository	Overall score	Main strength	Main weakness
   tele-remote	7.8	Operational control architecture	Authorization and execution guarantees
   flexible-logger	7.2	Modular sinks and memory ownership	Audit durability and failure visibility
   distributed-config	7.0	RCU and configuration architecture	Offline writes and transport security
   notif-server	7.0	Isolated dispatch and provider lifecycle	Control-plane security and delivery guarantees

There is a recurring theme across these projects.

The developer is good at building modular architectures, interfaces and concurrency mechanisms. The remaining weaknesses tend to appear at system boundaries:

- Is the caller authorized?
- Did the remote operation really happen?
- Was the message durably accepted?
- What happens when replacement fails?
- Can an old response or concurrent update corrupt newer state?
- Does shutdown preserve the guarantees advertised by the API?
  These are now more important than adding further architectural abstractions.

7. Final verdict
   Good engineering foundation — retain the architecture
   I would classify notif-server as a well-structured notification platform approaching production maturity for ordinary observability workloads, but not yet a fully hardened critical alert-delivery system.

The most important distinction is that its delivery architecture is asynchronous and deliberately in-memory. That is a legitimate design choice, but it must not be confused with guaranteed delivery.

For routine notifications and operational alerts, the current architecture is promising.

For critical trading alerts, infrastructure failure notifications or events where missing a notification has material consequences, I would address the P0 and P1 issues before relying on it.

My main recommendation: keep the one-worker-per-provider architecture. Concentrate the next engineering cycle on management authorization, transactional provider replacement, explicit delivery acknowledgements and well-defined behavior when queues are full.

Those improvements will make the existing architecture substantially more trustworthy without requiring a rewrite.

One limitation: this review examined the latest source, tests, documentation and shared CI workflow, but I did not execute go test -race, run load tests, inject provider failures or perform a penetration test. The shared CI workflow is configured to run Go tests with the race detector, but I could not verify a successful run attached to the reviewed commit. The scores therefore represent source-level engineering assessments, not independently verified runtime results.
