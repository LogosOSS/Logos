package de.tum.cit.aet.logos.logoswebservice.gateway;

import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Duration;
import java.time.Instant;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.CompletionException;

import org.springframework.beans.factory.annotation.Value;
import org.springframework.http.HttpHeaders;
import org.springframework.http.ResponseEntity;
import org.springframework.stereotype.Service;
import org.springframework.web.servlet.mvc.method.annotation.StreamingResponseBody;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;

/**
 * Streams an authenticated request to a cloud upstream (JDK {@link HttpClient}).
 *
 * <p>Connection pool state in the shared {@link HttpClient} is the only process
 * state held here.
 */
@Service
public class GatewayCloudForwarder {

    /**
     * How long the upstream reader waits for the relay to start. A relay that
     * was rejected or cancelled before it ran never starts; the pump then
     * hands the upstream to the usage drain if request cleanup has not already.
     * Matches the default async request timeout, after which the relay is
     * gone anyway.
     */
    static final Duration RELAY_ATTACH_TIMEOUT = Duration.ofMinutes(30);

    @Value("${logos.gateway.stream-drain-timeout-seconds:120}")
    private double streamDrainTimeoutSeconds = 120;

    void setStreamDrainTimeout(Duration timeout) {
        streamDrainTimeoutSeconds = timeout.toNanos() / 1_000_000_000.0;
    }

    private Duration relayAttachTimeout = RELAY_ATTACH_TIMEOUT;

    void setRelayAttachTimeout(Duration timeout) {
        relayAttachTimeout = timeout;
    }

    private final HttpClient httpClient;
    private final ObjectMapper objectMapper;
    private final GatewayCloudAccounting cloudAccounting;

    public GatewayCloudForwarder(ObjectMapper objectMapper, GatewayCloudAccounting cloudAccounting) {
        this.objectMapper = objectMapper;
        this.cloudAccounting = cloudAccounting;
        // HTTP/1.1 only: default h2c Upgrade breaks body delivery to some
        // upstreams (same failure mode as GatewayOrchestratorProxy).
        this.httpClient = HttpClient.newBuilder()
            .version(HttpClient.Version.HTTP_1_1)
            .connectTimeout(Duration.ofSeconds(10))
            .followRedirects(HttpClient.Redirect.NEVER)
            .build();
    }

    /**
     * Forward to the chosen cloud deployment.
     *
     * @param inferencePath normalized path such as {@code /v1/chat/completions}
     * @param queryString   raw query string without leading {@code ?}, or null
     * @param method        HTTP method
     * @param body          request body bytes (may be empty)
     * @param inboundHeaders inbound request headers to selectively copy (Content-Type)
     * @param retainResponseBody keep the (non-streamed) response body for payload
     *                      logging; only set for a key that logs payloads
     * @param onSuccess     invoked once the body has been fully streamed, with the
     *                      response's canonical token usage and, when retained,
     *                      its body
     * @param onFailure     invoked when the upstream call or stream fails, with the
     *                      error, provider-reported usage and the instants the forward reached
     */
    public ResponseEntity<StreamingResponseBody> forward(
            GatewayDeployment deployment,
            String inferencePath,
            String queryString,
            String method,
            byte[] body,
            Map<String, List<String>> inboundHeaders,
            boolean retainResponseBody,
            java.util.function.Consumer<GatewayForwardResult> onSuccess,
            java.util.function.BiConsumer<String, GatewayForwardResult> onFailure) throws IOException {
        return forward(deployment, inferencePath, queryString, method, body, inboundHeaders, Map.of(),
            retainResponseBody, onSuccess, onFailure);
    }

    /**
     * {@link #forward(GatewayDeployment, String, String, String, byte[], Map, boolean,
     * java.util.function.Consumer, java.util.function.BiConsumer)} with headers the
     * upstream needs for this one request, such as the Azure image deployment of the
     * Responses {@code image_generation} tool.
     */
    public ResponseEntity<StreamingResponseBody> forward(
            GatewayDeployment deployment,
            String inferencePath,
            String queryString,
            String method,
            byte[] body,
            Map<String, List<String>> inboundHeaders,
            Map<String, String> upstreamHeaders,
            boolean retainResponseBody,
            java.util.function.Consumer<GatewayForwardResult> onSuccess,
            java.util.function.BiConsumer<String, GatewayForwardResult> onFailure) throws IOException {

        return forwardImage(deployment, inferencePath, queryString, method, body, inboundHeaders, upstreamHeaders,
            null, retainResponseBody, onSuccess, onFailure);
    }

    ResponseEntity<StreamingResponseBody> forwardImage(
            GatewayDeployment deployment, String inferencePath, String queryString, String method, byte[] body,
            Map<String, List<String>> inboundHeaders, Map<String, String> upstreamHeaders,
            GatewayImageUsage.Request imageRequest, boolean retainResponseBody,
            java.util.function.Consumer<GatewayForwardResult> onSuccess,
            java.util.function.BiConsumer<String, GatewayForwardResult> onFailure) throws IOException {

        String forwardUrl = CloudForwardUrlBuilder.build(
            deployment.baseUrl(), inferencePath, deployment.endpoint());

        Optional<CloudForwardUrlBuilder.AzureResponsesRewrite> responses =
            CloudForwardUrlBuilder.azureResponsesRewrite(forwardUrl);
        String azureDeploymentId = null;
        if (responses.isPresent()) {
            forwardUrl = responses.get().realUrl();
            azureDeploymentId = responses.get().deploymentId();
        }

        forwardUrl = GatewayQueryMerge.merge(forwardUrl, queryString);

        byte[] outboundBody = requestUsageOnStream(body, forwardUrl);
        if (azureDeploymentId != null && outboundBody != null && outboundBody.length > 0) {
            outboundBody = rewriteModelField(outboundBody, azureDeploymentId);
        }

        HttpRequest.Builder builder = HttpRequest.newBuilder(URI.create(forwardUrl))
            .timeout(Duration.ofMinutes(10));

        String contentType = firstHeader(inboundHeaders, "content-type");
        if (contentType != null) {
            builder.header("Content-Type", contentType);
        } else if (outboundBody != null && outboundBody.length > 0) {
            builder.header("Content-Type", "application/json");
        }

        CloudAuthHeaders.authHeader(
                deployment.authName(),
                deployment.authFormat(),
                deployment.apiKey(),
                deployment.cloudProviderType())
            .ifPresent(h -> builder.header(h.name(), h.value()));

        for (Map.Entry<String, String> h : CloudAuthHeaders.protocolHeaders(deployment.cloudProviderType()).entrySet()) {
            builder.header(h.getKey(), h.getValue());
        }

        String accept = firstHeader(inboundHeaders, "accept");
        if (accept != null) {
            builder.header("Accept", accept);
        }

        if (upstreamHeaders != null) {
            upstreamHeaders.forEach(builder::header);
        }

        HttpRequest.BodyPublisher publisher = (outboundBody == null || outboundBody.length == 0)
            ? HttpRequest.BodyPublishers.noBody()
            : HttpRequest.BodyPublishers.ofByteArray(outboundBody);
        builder.method(method.toUpperCase(Locale.ROOT), publisher);

        HttpResponse<InputStream> upstream;
        Instant providerCall = Instant.now();
        try {
            upstream = httpClient.send(builder.build(), HttpResponse.BodyHandlers.ofInputStream());
        } catch (InterruptedException e) {
            try {
                if (onFailure != null) {
                    notifyFailure(onFailure, "Interrupted while forwarding to cloud",
                        new GatewayForwardResult(Map.of(), null, null,
                            new GatewayForwardTimings(providerCall, null, Instant.now())));
                }
            } finally {
                Thread.currentThread().interrupt();
            }
            throw new IOException("Interrupted while forwarding to cloud", e);
        } catch (IOException e) {
            if (onFailure != null) {
                notifyFailure(onFailure, e.getMessage(), new GatewayForwardResult(Map.of(), null, null,
                        new GatewayForwardTimings(providerCall, null, Instant.now())));
            }
            throw e;
        }

        Instant headersAt = Instant.now();
        int status = upstream.statusCode();
        boolean upstreamOk = status >= 200 && status < 400;

        Set<String> exclude = GatewayHopByHop.responseExcludeNames(upstream.headers().map());
        HttpHeaders responseHeaders = new HttpHeaders();
        upstream.headers().map().forEach((name, values) -> {
            if (name == null || exclude.contains(name.toLowerCase(Locale.ROOT))) {
                return;
            }
            responseHeaders.put(name, values);
        });

        // A separate reader stamps each chunk as it arrives from the upstream,
        // so neither a client that is slow to take the bytes nor the wait for
        // an executor thread to run the relay shifts the provider's timestamps.
        // It starts here, not in the relay, for the second reason.
        String upstreamContentType = upstream.headers().firstValue("content-type").orElse(null);
        GatewayImageUsage.Pricer imagePricer = imageRequest == null || cloudAccounting == null ? null
            : (usage, tier) -> cloudAccounting.priceImageUsd(deployment, usage, tier);
        GatewayInFlightLimit.Owner providerOwner = GatewayRelayCleanup.retainProvider();
        UpstreamPump pump;
        try {
            pump = UpstreamPump.start(upstream.body(), headersAt, relayAttachTimeout, abandoned -> {
                try {
                    GatewayUsageCapture capture = new GatewayUsageCapture(OutputStream.nullOutputStream(),
                        objectMapper, upstreamContentType, retainResponseBody, abandoned::currentChunkAt);
                    if (upstreamOk) capture.captureImages(imageRequest, imagePricer);
                    drain(abandoned, capture, providerCall, body, status,
                        GatewayUsageCapture.isEventStream(upstreamContentType), onSuccess, onFailure, providerOwner);
                } catch (RuntimeException | Error failure) {
                    abandoned.close();
                    providerOwner.close();
                    throw failure;
                }
            });
        } catch (RuntimeException | Error failure) {
            try {
                upstream.body().close();
            } finally {
                providerOwner.close();
            }
            throw failure;
        }
        pump.drainOnClientEnd = upstreamOk && GatewayUsageCapture.isEventStream(upstreamContentType);
        GatewayRelayCleanup.closeWhenRequestEnds(pump);
        StreamingResponseBody stream = outputStream -> {
            // Claim ownership before creating capture or entering the settlement path.
            // A request-end drain may already own the buffered provider bytes.
            pump.attachRelay();
            boolean draining = false;
            try {
                IOException streamError = null;
                // The capture sits between the upstream and the client so the
                // reported token counts can be billed, and settled usage can carry
                // a live cost line. Without a pricer the bytes stay verbatim.
                GatewayCostPricer pricer = cloudAccounting == null ? null : cloudAccounting.costPricer(deployment);
                GatewayUsageCapture capture = new GatewayUsageCapture(
                    outputStream, objectMapper, upstreamContentType, retainResponseBody, pump::currentChunkAt,
                    pricer);
                if (upstreamOk) capture.captureImages(imageRequest, imagePricer);
                try {
                    pump.transferAttachedTo(capture);
                    capture.flush();
                } catch (GatewayUsageCapture.ClientDisconnectedException e) {
                    if (upstreamOk && GatewayUsageCapture.isEventStream(upstreamContentType)) {
                        drain(pump, capture, providerCall, body, status, true, onSuccess, onFailure, providerOwner);
                        draining = true;
                        throw e;
                    }
                    streamError = e;
                } catch (IOException e) {
                    streamError = e;
                } finally {
                    if (!draining) {
                        pump.close();
                        // Closing the servlet output is MVC's responsibility. Parsing
                        // the final buffered line must not flush to a disconnected client.
                        capture.detachClient();
                        capture.close();
                    }
                }
                GatewayForwardTimings timings = new GatewayForwardTimings(
                    providerCall, capture.firstTokenAt(), pump.endedAt());
                if (streamError != null) {
                    if (onFailure != null) {
                        notifyFailure(onFailure, streamError.getMessage(), new GatewayForwardResult(
                            capture.usage(), capture.capturedBody(), capture.serviceTier(), timings, capture.imageUsage()));
                    }
                    throw streamError;
                }
                if (capture.upstreamError() != null) {
                    if (onFailure != null) {
                        notifyFailure(onFailure, capture.upstreamError(), new GatewayForwardResult(
                            capture.usage(), capture.capturedBody(), capture.serviceTier(), timings, capture.imageUsage()));
                    }
                } else if (upstreamOk) {
                    if (onSuccess != null) {
                        notifySuccess(onSuccess, new GatewayForwardResult(
                            capture.usage(), capture.capturedBody(), capture.serviceTier(), timings, capture.imageUsage()));
                    }
                } else if (onFailure != null) {
                    notifyFailure(onFailure, "Upstream HTTP " + status, new GatewayForwardResult(
                        capture.usage(), capture.capturedBody(), capture.serviceTier(), timings, capture.imageUsage()));
                }
            } finally {
                if (!draining) {
                    try {
                        pump.close();
                    } finally {
                        providerOwner.close();
                    }
                }
            }
        };

        return ResponseEntity.status(status).headers(responseHeaders)
            .body(GatewayRelayOccupancy.track(stream));
    }

    private static void notifyFailure(java.util.function.BiConsumer<String, GatewayForwardResult> callback,
                                      String error, GatewayForwardResult result) {
        settle(() -> callback.accept(error, result));
    }

    private static void notifySuccess(java.util.function.Consumer<GatewayForwardResult> callback,
                                      GatewayForwardResult result) {
        settle(() -> callback.accept(result));
    }

    // A second shutdown interrupt during JDBC can close the virtual thread's
    // socket. Keep settlement on its own thread and retain the relay owner
    // until the transaction finishes. join preserves the caller's interrupt.
    private static void settle(Runnable write) {
        try {
            CompletableFuture.runAsync(write, Thread::startVirtualThread).join();
        } catch (CompletionException failure) {
            if (failure.getCause() instanceof RuntimeException cause) throw cause;
            if (failure.getCause() instanceof Error cause) throw cause;
            throw failure;
        }
    }

    /** Transfers capture to a single background owner, independent of MVC's relay executor. */
    private void drain(UpstreamPump pump, GatewayUsageCapture capture, Instant providerCall, byte[] request,
                       int status, boolean eventStream, java.util.function.Consumer<GatewayForwardResult> onSuccess,
                       java.util.function.BiConsumer<String, GatewayForwardResult> onFailure,
                       GatewayInFlightLimit.Owner providerOwner) {
        capture.detachClient();
        pump.beginDrain();
        Thread.ofVirtual().name("gateway-usage-drain").start(() -> {
            try {
                boolean timedOut = false;
                IOException upstreamError = null;
                try {
                    pump.drainTo(capture, Duration.ofNanos((long) (Math.max(0, streamDrainTimeoutSeconds)
                        * 1_000_000_000)), capture::drainComplete);
                } catch (java.util.concurrent.TimeoutException timeout) {
                    timedOut = true;
                } catch (IOException failure) {
                    upstreamError = failure;
                } finally {
                    pump.close();
                    try {
                        capture.close();
                    } catch (IOException ignored) {
                        // The detached capture owns no client resources.
                    }
                }
                GatewayForwardTimings timings = new GatewayForwardTimings(
                    providerCall, capture.firstTokenAt(), pump.endedAt());
                String error = capture.upstreamError();
                if (error == null && upstreamError != null) {
                    error = upstreamError.getMessage();
                }
                if (error == null && (status < 200 || status >= 400)) {
                    error = "Upstream HTTP " + status;
                }
                // An empty body is an empty response only when the stream ended. A
                // provider still silent at the drain deadline may be processing the
                // prompt, so a successful stream is then billed by estimate.
                if (error == null && capture.firstByteAt() == null && !(timedOut && eventStream)) {
                    error = "Provider delivered no response body";
                }
                // The drain already runs independently of the servlet relay.
                if (error != null || upstreamError != null) {
                    if (onFailure != null) {
                        onFailure.accept(error, new GatewayForwardResult(capture.usage(), capture.capturedBody(),
                            capture.serviceTier(), timings, capture.imageUsage()));
                    }
                } else if (onSuccess != null) {
                    Map<String, Long> usage = eventStream
                        ? capture.disconnectedUsage(request, timedOut) : capture.usage();
                    onSuccess.accept(new GatewayForwardResult(usage, capture.capturedBody(),
                        capture.serviceTier(), timings, capture.imageUsage()));
                }
            } finally {
                providerOwner.close();
            }
        });
    }

    /**
     * Reads the upstream body on its own thread and stamps each chunk with the
     * instant it arrived.
     *
     * <p>Relaying on one thread would date every chunk read after a blocked
     * client write too late, and dating by read time alone would drop provider
     * work that overlapped such a write. The reader keeps taking bytes while
     * the client is slow, so the stamps follow the upstream. It buffers up to
     * {@link #MAX_CHUNKS} chunks; past that it waits for the client like a
     * direct relay would.
     *
     * <p>The reader starts before the relay runs. A relay that never starts
     * (rejected or cancelled before it ran) must not leave the reader and the
     * upstream connection behind: request cleanup and the attachment watchdog
     * hand the pump to a bounded usage drain, whether or not the buffer is full.
     * Attachment and abandonment share a monitor so only one consumer can own
     * the capture and settlement callbacks.
     */
    static final class UpstreamPump implements AutoCloseable {

        static final int MAX_CHUNKS = 1024;
        private static final int CHUNK_BYTES = 8192;

        /** One queued read, the end marker, or a read error; queue items are never compared. */
        private static final class Chunk {

            private final byte[] bytes;
            private final Instant at;
            private final IOException error;

            Chunk(byte[] bytes, Instant at, IOException error) {
                this.bytes = bytes;
                this.at = at;
                this.error = error;
            }

            byte[] bytes() {
                return bytes;
            }

            Instant at() {
                return at;
            }

            IOException error() {
                return error;
            }
        }

        private static final Chunk END = new Chunk(null, null, null);

        private final InputStream in;
        private final java.util.concurrent.BlockingQueue<Chunk> chunks =
            new java.util.concurrent.ArrayBlockingQueue<>(MAX_CHUNKS);
        private final Thread reader;
        private final Thread watchdog;
        private final java.util.function.Consumer<UpstreamPump> onAbandoned;
        private final java.util.concurrent.atomic.AtomicBoolean closed =
            new java.util.concurrent.atomic.AtomicBoolean();
        private volatile Instant endedAt;
        private volatile boolean attached;
        private volatile boolean draining;
        private volatile boolean drainOnClientEnd;
        private volatile boolean clientEnded;
        private volatile Thread relayThread;
        private Instant currentChunkAt;

        private UpstreamPump(InputStream in, Instant headersAt, Duration attachTimeout,
                             java.util.function.Consumer<UpstreamPump> onAbandoned) {
            this.in = in;
            this.onAbandoned = onAbandoned;
            this.currentChunkAt = headersAt;
            this.endedAt = headersAt;
            this.reader = Thread.ofVirtual().name("gateway-upstream-reader").unstarted(this::pump);
            this.watchdog = Thread.ofVirtual().name("gateway-upstream-watchdog").unstarted(() -> {
                try {
                    Thread.sleep(attachTimeout);
                } catch (InterruptedException e) {
                    // A relay attached and stopped the watchdog.
                    Thread.currentThread().interrupt();
                    return;
                }
                abandonBeforeAttachment();
            });
        }

        /**
         * Starts reading {@code in} at once. If no relay starts taking chunks
         * within {@code attachTimeout}, the abandonment handler takes ownership
         * and a late relay fails. Without a handler the upstream is closed.
         */
        static UpstreamPump start(InputStream in, Instant headersAt, Duration attachTimeout) {
            return start(in, headersAt, attachTimeout, null);
        }

        static UpstreamPump start(InputStream in, Instant headersAt, Duration attachTimeout,
                                  java.util.function.Consumer<UpstreamPump> onAbandoned) {
            UpstreamPump pump = new UpstreamPump(in, headersAt, attachTimeout, onAbandoned);
            try {
                pump.reader.start();
                pump.watchdog.start();
                return pump;
            } catch (RuntimeException | Error failure) {
                pump.close();
                throw failure;
            }
        }

        private void pump() {
            Chunk last = END;
            try {
                byte[] buf = new byte[CHUNK_BYTES];
                int n;
                while ((n = in.read(buf)) != -1) {
                    Instant at = Instant.now();
                    endedAt = at;
                    if (n > 0) {
                        chunks.put(new Chunk(java.util.Arrays.copyOf(buf, n), at, null));
                    }
                }
                endedAt = Instant.now();
            } catch (IOException e) {
                endedAt = Instant.now();
                last = new Chunk(null, null, e);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                return;
            }
            if (!closed.get()) {
                try {
                    chunks.put(last);
                } catch (InterruptedException e) {
                    // Closed meanwhile; close() leaves its own end marker.
                    Thread.currentThread().interrupt();
                }
            }
        }

        /**
         * Relays every chunk to {@code out}, in order, until the upstream ends,
         * flushing whenever it has caught up with the upstream.
         */
        void transferTo(OutputStream out) throws IOException {
            attachRelay();
            transferAttachedTo(out);
        }

        private synchronized void attachRelay() throws IOException {
            if (attached || draining || closed.get()) {
                throw new IOException("The upstream body is no longer available to the relay");
            }
            relayThread = Thread.currentThread();
            attached = true;
            watchdog.interrupt();
        }

        private void transferAttachedTo(OutputStream out) throws IOException {
            while (true) {
                if (clientEnded) {
                    throw new GatewayUsageCapture.ClientDisconnectedException(new IOException("Client request ended"));
                }
                Chunk chunk;
                try {
                    chunk = chunks.take();
                } catch (InterruptedException e) {
                    if (drainOnClientEnd) {
                        throw new GatewayUsageCapture.ClientDisconnectedException(
                            new java.io.InterruptedIOException("Client relay interrupted"));
                    }
                    Thread.currentThread().interrupt();
                    throw new java.io.InterruptedIOException("Relay interrupted");
                }
                if (chunk.error() != null) {
                    throw chunk.error();
                }
                if (chunk.bytes() == null) {
                    return;
                }
                currentChunkAt = chunk.at();
                out.write(chunk.bytes());
                if (chunks.isEmpty()) {
                    // Nothing else has arrived: send this chunk now rather than
                    // leave it in the response buffer until more follows.
                    out.flush();
                }
            }
        }

        synchronized void beginDrain() {
            draining = true;
            relayThread = null;
            watchdog.interrupt();
        }

        private synchronized void abandonBeforeAttachment() {
            if (attached || draining || closed.get()) {
                return;
            }
            if (onAbandoned == null) {
                close();
            } else {
                beginDrain();
                onAbandoned.accept(this);
            }
        }

        synchronized void closeClientRequest() {
            if (draining || closed.get()) {
                return;
            }
            if (!attached) {
                abandonBeforeAttachment();
            } else if (drainOnClientEnd) {
                clientEnded = true;
                // Wake a relay waiting for provider bytes so its catch block
                // can hand capture and pump ownership to the bounded drain.
                relayThread.interrupt();
            } else {
                close();
            }
        }

        /** Drain on the background owner, bounded even when the provider is silent. */
        void drainTo(OutputStream out, Duration timeout, java.util.function.BooleanSupplier complete)
                throws IOException, java.util.concurrent.TimeoutException {
            long deadline = System.nanoTime() + timeout.toNanos();
            while (!complete.getAsBoolean()) {
                long remaining = deadline - System.nanoTime();
                if (remaining <= 0) {
                    throw new java.util.concurrent.TimeoutException();
                }
                Chunk chunk;
                try {
                    chunk = chunks.poll(remaining, java.util.concurrent.TimeUnit.NANOSECONDS);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                    throw new java.io.InterruptedIOException("Usage drain interrupted");
                }
                if (chunk == null) {
                    throw new java.util.concurrent.TimeoutException();
                }
                if (chunk.error() != null) {
                    throw chunk.error();
                }
                if (chunk.bytes() == null) {
                    return;
                }
                currentChunkAt = chunk.at();
                out.write(chunk.bytes());
            }
        }

        /** When the chunk being relayed arrived from the upstream. */
        Instant currentChunkAt() {
            return currentChunkAt;
        }

        /** When the upstream body ended, or the last chunk so far arrived. */
        Instant endedAt() {
            return endedAt;
        }

        boolean isClosed() {
            return closed.get();
        }

        /** Stops the reader and releases the upstream; safe to call more than once. */
        @Override
        public void close() {
            if (!closed.compareAndSet(false, true)) {
                return;
            }
            watchdog.interrupt();
            reader.interrupt();
            chunks.clear();
            // A relay blocked on take() ends instead of waiting forever.
            chunks.offer(new Chunk(null, null, new IOException("The upstream body was released")));
            try {
                in.close();
            } catch (IOException ignored) {
                // Closing only releases the connection; nothing waits on it.
            }
        }
    }

    /**
     * Ask a streaming Chat Completions upstream to report usage.
     *
     * <p>A stream otherwise ends without any token counts, leaving the request
     * unbillable. This mirrors what the orchestrator sends on its own streaming
     * path, including passing the terminal usage chunk through to the client.
     *
     * <p>Only the Chat Completions surfaces take the parameter. Everything else
     * the direct-cloud path allows — the Responses API, images, audio,
     * embeddings — either reports usage by itself or rejects the parameter as
     * unknown, so those are named out rather than assumed compatible.
     */
    private byte[] requestUsageOnStream(byte[] body, String forwardUrl) throws IOException {
        if (body == null || body.length == 0 || !acceptsStreamOptions(forwardUrl)) {
            return body;
        }
        JsonNode root;
        try {
            root = objectMapper.readTree(body);
        } catch (IOException e) {
            // Not JSON (or not parseable): forward it untouched.
            return body;
        }
        if (!(root instanceof ObjectNode obj) || !obj.path("stream").asBoolean(false)) {
            return body;
        }
        ObjectNode streamOptions = obj.withObject("/stream_options");
        streamOptions.put("include_usage", true);
        return objectMapper.writeValueAsBytes(obj);
    }

    /** Whether this upstream surface accepts {@code stream_options}. */
    static boolean acceptsStreamOptions(String forwardUrl) {
        String path = (forwardUrl == null ? "" : forwardUrl).split("\\?", 2)[0];
        while (path.endsWith("/")) {
            path = path.substring(0, path.length() - 1);
        }
        return path.endsWith("/chat/completions") || path.endsWith("/completions");
    }

    private byte[] rewriteModelField(byte[] body, String deploymentId) throws IOException {
        JsonNode root = objectMapper.readTree(body);
        if (root instanceof ObjectNode obj) {
            obj.put("model", deploymentId);
            return objectMapper.writeValueAsBytes(obj);
        }
        return body;
    }

    private static String firstHeader(Map<String, List<String>> headers, String name) {
        if (headers == null) {
            return null;
        }
        for (Map.Entry<String, List<String>> e : headers.entrySet()) {
            if (e.getKey() != null && e.getKey().equalsIgnoreCase(name)
                && e.getValue() != null && !e.getValue().isEmpty()) {
                return e.getValue().get(0);
            }
        }
        return null;
    }
}
