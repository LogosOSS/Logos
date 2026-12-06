package de.tum.cit.aet.logos.logoswebservice.gateway;

import java.io.IOException;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Enumeration;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.http.HttpStatus;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.RequestMapping;
import org.springframework.web.bind.annotation.RequestMethod;
import org.springframework.web.bind.annotation.RestController;
import org.springframework.web.server.ResponseStatusException;
import org.springframework.web.servlet.mvc.method.annotation.StreamingResponseBody;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

import jakarta.servlet.http.HttpServletRequest;
import jakarta.servlet.http.HttpServletResponse;

/**
 * Public inference gateway for {@code /v1/**}, {@code /openai/**}, {@code /jobs/**}.
 *
 * <p>Authenticates Logos API keys (not JWT) <em>before</em> buffering the body.
 * Pure-cloud named-model traffic on an allowlisted inference path is forwarded
 * straight to the cloud provider; everything else is reverse-proxied to the
 * orchestrator.
 *
 * <p><b>Remaining process state</b> (gateway is otherwise stateless per request):
 * <ul>
 *   <li>{@link GatewayBudgetService}'s short-TTL budget usage/limit cache</li>
 *   <li>{@link GatewayInFlightLimit} bounds owned request/provider I/O</li>
 *   <li>JDK {@link java.net.http.HttpClient} connection pools in the forwarders</li>
 * </ul>
 * Cloud RPM/TPM live in Valkey ({@link GatewayCloudRateLimiter}), shared by every
 * replica — not process state.
 *
 * <p>When {@code logos.gateway.enabled=false}, every request is proxied to the
 * orchestrator after API-key auth (safe fallback).
 */
@RestController
public class InferenceGatewayController {

    private static final Logger log = LoggerFactory.getLogger(InferenceGatewayController.class);

    private final boolean enabled;
    private final GatewayAuthService authService;
    private final GatewayCloudAccounting cloudAccounting;
    private final GatewayCloudForwarder cloudForwarder;
    private final GatewayCloudRateLimiter cloudRateLimiter;
    private final GatewayOrchestratorProxy orchestratorProxy;
    private final ObjectMapper objectMapper;
    private final GatewayInFlightLimit inFlightLimit;
    private final ProviderSpendCapService providerSpend;

    public InferenceGatewayController(
            @Value("${logos.gateway.enabled:true}") boolean enabled,
            GatewayAuthService authService,
            GatewayCloudAccounting cloudAccounting,
            GatewayCloudForwarder cloudForwarder,
            GatewayCloudRateLimiter cloudRateLimiter,
            GatewayOrchestratorProxy orchestratorProxy,
            ObjectMapper objectMapper, GatewayInFlightLimit inFlightLimit, ProviderSpendCapService providerSpend) {
        this.enabled = enabled;
        this.authService = authService;
        this.cloudAccounting = cloudAccounting;
        this.cloudForwarder = cloudForwarder;
        this.cloudRateLimiter = cloudRateLimiter;
        this.orchestratorProxy = orchestratorProxy;
        this.objectMapper = objectMapper;
        this.inFlightLimit = inFlightLimit;
        this.providerSpend = providerSpend;
    }

    @RequestMapping(
        value = {"/v1", "/v1/**", "/openai", "/openai/**", "/jobs", "/jobs/**"},
        method = {RequestMethod.GET, RequestMethod.HEAD, RequestMethod.POST, RequestMethod.PUT,
            RequestMethod.PATCH, RequestMethod.DELETE, RequestMethod.OPTIONS})
    public ResponseEntity<StreamingResponseBody> handle(HttpServletRequest request, HttpServletResponse response)
            throws IOException {
        GatewayRelayCleanup.Lifecycle lifecycle = GatewayRelayCleanup.begin(request, inFlightLimit.tryAcquire());
        try {
            ResponseEntity<StreamingResponseBody> routed = GatewayClientFlush.flushingTo(response, route(request));
            if (routed.getBody() == null) return routed;
            return ResponseEntity.status(routed.getStatusCode()).headers(routed.getHeaders())
                .body(lifecycle.relay(routed.getBody()));
        } catch (IOException | RuntimeException | Error failure) {
            lifecycle.close();
            throw failure;
        }
    }

    private ResponseEntity<StreamingResponseBody> route(HttpServletRequest request) throws IOException {
        // Taken before the key lookup: waiting for a database connection or a
        // budget refresh is part of what the caller waited for, and the log
        // row should show it.
        Instant arrivedAt = Instant.now();
        String apiKeyValue = GatewayApiKeyExtractor.extract(request);
        String path = pathWithinApp(request);

        // Authenticate before buffering the body so unauthenticated traffic
        // cannot force large heap allocations on permitAll routes.
        if (!enabled) {
            GatewayKey key = authService.requireActiveKey(apiKeyValue);
            byte[] body = GatewayBodyReader.read(request.getInputStream());
            log.debug("Gateway disabled — proxying {} {} keyId={} to orchestrator",
                request.getMethod(), path, key.id());
            return orchestratorProxy.proxy(request, path, body);
        }

        String contentType = request.getContentType();
        boolean multipart = contentType != null
            && contentType.toLowerCase(Locale.ROOT).startsWith("multipart/");

        // Multipart: auth then stream via proxy without a model peek.
        if (multipart || path.startsWith("/jobs")
                || GatewayRouteResolver.isListingOrWarmupPath(path, request.getMethod())) {
            authService.requireActiveKey(apiKeyValue);
            byte[] body = GatewayBodyReader.read(request.getInputStream());
            log.debug("Orchestrator proxy {} {} (listing/jobs/multipart)", request.getMethod(), path);
            return orchestratorProxy.proxy(request, path, body);
        }

        // Named-model path: key-only auth first, then body, then deployments.
        GatewayKey key = authService.requireActiveKey(apiKeyValue);
        byte[] body = GatewayBodyReader.read(request.getInputStream());
        JsonNode root = parseJsonBody(body, contentType);
        rejectStatefulReferences(root);
        String modelName = extractModelName(root);

        if (modelName != null
                && GatewayRouteResolver.isDirectCloudEligible(path, request.getMethod())
                && !GatewayRouteResolver.isMessagesPath(path)
                && !requiresOrchestratorPolicy(request, modelName)) {
            GatewayAuthContext ctx = new GatewayAuthContext(
                key, authService.deploymentsForModel(key, modelName));
            List<GatewayDeployment> privacyFiltered = filterByPrivacy(
                ctx.deploymentsForModel(), request, modelName);
            if (privacyFiltered.isEmpty()) {
                throw new ResponseStatusException(HttpStatus.NOT_FOUND, "No permitted deployment for this model");
            }
            GatewayRouteDecision decision = GatewayRouteResolver.decideFromDeployments(privacyFiltered);
            if (decision.route() == GatewayRoute.CLOUD && decision.deployment() != null) {
                String logLevel = GatewayLoggingLevel.resolve(request, ctx.key().logLevel());
                // Every request turned away between here and the forward is
                // recorded, whatever the reason — a request that fails must
                // never be missing from the request log.
                final Integer logId;
                final GatewayImagePlan image;
                String inferencePath = GatewayRouteResolver.normalizeInferencePath(path);
                try {
                    image = imagePlan(ctx.key(), decision.deployment(), root, inferencePath);
                    cloudRateLimiter.enforce(ctx.key(), body);
                    providerSpend.check(decision.deployment().providerId());
                    logId = cloudAccounting.admitAndReserve(
                        ctx.key(), decision.deployment(), body, logLevel, arrivedAt,
                        GatewayReasoningEffort.from(root));
                } catch (ResponseStatusException e) {
                    cloudAccounting.recordRejected(ctx.key(), decision.deployment(), logLevel,
                        "HTTP " + e.getStatusCode().value() + ": " + e.getReason(),
                        e.getStatusCode().value() == HttpStatus.TOO_MANY_REQUESTS.value());
                    throw e;
                } catch (RuntimeException e) {
                    cloudAccounting.recordRejected(ctx.key(), decision.deployment(), logLevel,
                        "Gateway error: " + e.getClass().getSimpleName(), false);
                    throw e;
                }
                log.debug("Cloud forward {} {} model={} reason={}",
                    request.getMethod(), path, modelName, decision.reason());
                java.util.function.Consumer<GatewayForwardResult> success = result -> {
                    if (result.imageUsage() == null) {
                        cloudAccounting.settleSuccess(logId, result.usage(), result.responseBody(),
                            result.serviceTier(), result.timings());
                    } else {
                        cloudAccounting.settleImage(logId, result, null);
                    }
                };
                if (image.request() != null) {
                    return cloudForwarder.forwardImage(decision.deployment(), inferencePath, request.getQueryString(),
                        request.getMethod(), body, copyHeaders(request), image.headers(), image.request(),
                        GatewayLoggingLevel.storesPayloads(logLevel), success,
                        (err, result) -> cloudAccounting.settleFailure(logId, err, result));
                }
                return cloudForwarder.forward(decision.deployment(), inferencePath, request.getQueryString(),
                    request.getMethod(), body, copyHeaders(request), image.headers(),
                    GatewayLoggingLevel.storesPayloads(logLevel), success,
                    (err, result) -> cloudAccounting.settleFailure(logId, err, result));
            }
            log.debug("Orchestrator proxy {} {} reason={}",
                request.getMethod(), path, decision.reason());
            return orchestratorProxy.proxy(request, path, body);
        }

        log.debug("Orchestrator proxy {} {} keyId={} (non-cloud-eligible path)",
            request.getMethod(), path, key.id());
        return orchestratorProxy.proxy(request, path, body);
    }

    /**
     * Headers the upstream needs for the Responses {@code image_generation} tool.
     *
     * <p>Empty, and without any lookup, when the body asks for no image tool. The
     * image model is a second model the request runs, so the key must be allowed
     * to use it; otherwise the request is refused before admission. The Azure
     * header is only added for an Azure deployment that has the image model on
     * the same resource ({@link GatewayImageGenerationTool#azureHeaders}).
     */
    private record GatewayImagePlan(Map<String, String> headers, GatewayImageUsage.Request request) {}

    private GatewayImagePlan imagePlan(GatewayKey key, GatewayDeployment chat, JsonNode root, String path) {
        if (path.startsWith("/v1/images/")) {
            return new GatewayImagePlan(Map.of(), new GatewayImageUsage.Request(true, null, chat.modelName(), root.path("size").asText("")));
        }
        List<String> imageModels = GatewayImageGenerationTool.requestedImageModels(root);
        if (imageModels.isEmpty()) {
            return new GatewayImagePlan(Map.of(), null);
        }
        if (imageModels.size() > 1) {
            throw new ResponseStatusException(HttpStatus.BAD_REQUEST,
                "A request may use one image model in its image_generation tools; this one names "
                    + String.join(", ", imageModels) + ".");
        }
        List<GatewayDeployment> imageDeployments = authService.deploymentsForModel(key, imageModels.get(0));
        if (imageDeployments.isEmpty()) {
            throw new ResponseStatusException(HttpStatus.FORBIDDEN,
                "The image_generation tool uses '" + imageModels.get(0) + "', which this key may not use.");
        }
        Map<String, String> headers = GatewayImageGenerationTool.azureHeaders(chat, imageDeployments);
        Integer toolModel = imageDeployments.stream().filter(d -> chat.providerId().equals(d.providerId()))
            .map(GatewayDeployment::modelId).findFirst().orElse(null);
        String size = "";
        for (JsonNode t : root.path("tools")) {
            if (GatewayImageGenerationTool.TOOL_TYPE.equals(t.path("type").asText())) {
                size = t.path("size").asText("");
                break;
            }
        }
        return new GatewayImagePlan(headers, new GatewayImageUsage.Request(false, toolModel, imageModels.getFirst(), size));
    }

    /**
     * Policy-bearing requests stay on the orchestrator so threshold_privacy and
     * stored policies apply. Direct cloud uses the default cloud threshold only.
     * Requests naming a reuse context (logos-context) stay there too: the
     * orchestrator holds the answer cache, and a direct cloud call would
     * bypass it.
     */
    static boolean requiresOrchestratorPolicy(HttpServletRequest request, String modelName) {
        if (headerPresent(request, "policy")
                || headerPresent(request, "logos-context")
                || headerPresent(request, "logos_context")) {
            return true;
        }
        return modelName != null && modelName.regionMatches(true, 0, "logos-v", 0, 7);
    }

    private static boolean headerPresent(HttpServletRequest request, String name) {
        Enumeration<String> values = request.getHeaders(name);
        return values != null && values.hasMoreElements();
    }

    private static List<GatewayDeployment> filterByPrivacy(
            List<GatewayDeployment> deployments, HttpServletRequest request, String modelName) {
        if (deployments == null || deployments.isEmpty()) {
            return List.of();
        }
        String threshold = GatewayPrivacy.DEFAULT_THRESHOLD;
        // logos-v* already diverted; keep default threshold for plain named models.
        List<GatewayDeployment> out = new ArrayList<>();
        for (GatewayDeployment d : deployments) {
            if (GatewayPrivacy.privacyOk(threshold, d.privacyLevel())) {
                out.add(d);
            }
        }
        if (out.isEmpty()) {
            logPrivacyDivert(modelName, threshold, deployments.size());
        }
        return out;
    }

    private static void logPrivacyDivert(String modelName, String threshold, int before) {
        LoggerFactory.getLogger(InferenceGatewayController.class)
            .debug("Privacy filter removed all {} deployments for model={} threshold={}",
                before, modelName, threshold);
    }

    /** The JSON body, parsed once for the model name and the reasoning effort; null when it is none. */
    private JsonNode parseJsonBody(byte[] body, String contentType) {
        if (body == null || body.length == 0) {
            return null;
        }
        if (contentType != null && contentType.toLowerCase(Locale.ROOT).startsWith("multipart/")) {
            return null;
        }
        try {
            return objectMapper.readTree(body);
        } catch (Exception e) {
            return null;
        }
    }

    /**
     * Responses API fields that point at state the provider keeps. Providers
     * are reached with one shared account, so the provider cannot tell teams
     * apart: a reference would load whatever response or conversation it
     * names, also another team's. Requests carry their full history instead.
     * The orchestrator applies the same rule to the requests proxied to it.
     */
    static final List<String> STATEFUL_REFERENCE_FIELDS = List.of("previous_response_id", "conversation");

    static void rejectStatefulReferences(JsonNode root) {
        if (root == null || !root.isObject()) {
            return;
        }
        for (String field : STATEFUL_REFERENCE_FIELDS) {
            JsonNode value = root.get(field);
            if (value != null && !value.isNull()) {
                throw statefulReferenceRejected("'" + field + "'");
            }
        }
        // An input item of this type loads a stored item by its ID instead of
        // carrying the content, so it reaches provider state in the same way.
        JsonNode input = root.get("input");
        if (input != null && input.isArray()) {
            for (JsonNode item : input) {
                if (item.isObject() && "item_reference".equals(item.path("type").asText(null))) {
                    throw statefulReferenceRejected("An input item of type 'item_reference'");
                }
            }
        }
    }

    private static ResponseStatusException statefulReferenceRejected(String what) {
        return new ResponseStatusException(HttpStatus.BAD_REQUEST, what
            + " is not supported: Logos does not keep conversation state at the provider. "
            + "Send the full conversation in 'input' instead.");
    }

    private static String extractModelName(JsonNode root) {
        if (root == null) {
            return null;
        }
        JsonNode model = root.get("model");
        if (model == null || model.isNull()) {
            return null;
        }
        String value = model.asText(null);
        return value == null || value.isBlank() ? null : value.strip();
    }

    private static String pathWithinApp(HttpServletRequest request) {
        String uri = request.getRequestURI();
        String context = request.getContextPath();
        if (context != null && !context.isEmpty() && uri.startsWith(context)) {
            uri = uri.substring(context.length());
        }
        return uri.isEmpty() ? "/" : uri;
    }

    private static Map<String, List<String>> copyHeaders(HttpServletRequest request) {
        Map<String, List<String>> headers = new LinkedHashMap<>();
        Enumeration<String> names = request.getHeaderNames();
        if (names == null) {
            return headers;
        }
        while (names.hasMoreElements()) {
            String name = names.nextElement();
            headers.put(name, Collections.list(request.getHeaders(name)));
        }
        return headers;
    }
}
