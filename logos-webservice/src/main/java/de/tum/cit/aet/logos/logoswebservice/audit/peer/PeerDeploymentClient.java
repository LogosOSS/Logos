package de.tum.cit.aet.logos.logoswebservice.audit.peer;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.net.URI;
import java.net.http.HttpClient;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.regex.Pattern;

import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpStatusCode;
import org.springframework.http.MediaType;
import org.springframework.http.client.JdkClientHttpRequestFactory;
import org.springframework.stereotype.Component;
import org.springframework.web.client.RestClient;
import org.springframework.web.client.RestClientException;
import org.springframework.web.util.UriComponentsBuilder;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

/**
 * Asks another environment for its deployments. The token goes only to the address that was set for that environment:
 * redirects are not followed, and an address without https is refused before it gets here ({@link AuditPeers}). An
 * answer is read to a fixed size, so an environment that sends too much cannot fill the memory of this one. Every
 * failure is a {@link PeerException} with a short text that is safe to show: it names no address and no token.
 */
@Component
public class PeerDeploymentClient {

    static final int MAX_BODY_BYTES = 2 * 1024 * 1024;
    private static final Pattern CURSOR = Pattern.compile("[0-9]{1,18}_[0-9a-f-]{36}");
    private static final String INVALID = "The answer was not valid.";

    /** The other environment could not be read. The message says why, in words for the Audit Log. */
    public static final class PeerException extends RuntimeException {

        PeerException(String message) {
            super(message);
        }

        PeerException(String message, Throwable cause) {
            super(message, cause);
        }
    }

    /** One page of the feed, as the other environment sent it. Nothing in it is checked yet. */
    public record Page(List<JsonNode> deployments, String nextCursor) {
    }

    private final RestClient http;
    private final ObjectMapper json;

    @Autowired
    public PeerDeploymentClient(ObjectMapper json) {
        this(defaultClient(), json);
    }

    PeerDeploymentClient(RestClient http, ObjectMapper json) {
        this.http = http;
        this.json = json;
    }

    private static RestClient defaultClient() {
        JdkClientHttpRequestFactory factory = new JdkClientHttpRequestFactory(HttpClient.newBuilder()
            .connectTimeout(Duration.ofSeconds(5))
            .followRedirects(HttpClient.Redirect.NEVER)
            .build());
        factory.setReadTimeout(Duration.ofSeconds(15));
        return RestClient.builder().requestFactory(factory).build();
    }

    /**
     * One page of the deployments that changed at or after {@code since}.
     *
     * @param since  the earliest last activity, or null for all
     * @param cursor the cursor of the previous page, or null for the first
     */
    public Page fetch(AuditPeers.Peer peer, Instant since, String cursor, int limit) {
        UriComponentsBuilder uri = UriComponentsBuilder.fromUri(peer.base())
            .path("/admin/audit-feed/deployments")
            .queryParam("limit", limit);
        if (since != null) {
            uri.queryParam("since", since.toString());
        }
        if (cursor != null) {
            uri.queryParam("cursor", cursor);
        }
        byte[] body;
        try {
            body = http.get()
                .uri(uri.build().encode().toUri())
                .header(HttpHeaders.AUTHORIZATION, "Bearer " + peer.token())
                .accept(MediaType.APPLICATION_JSON)
                .exchange((request, response) -> {
                    HttpStatusCode status = response.getStatusCode();
                    if (!status.is2xxSuccessful()) {
                        throw new PeerException(describe(status.value()));
                    }
                    return readBounded(response.getBody());
                });
        } catch (PeerException e) {
            throw e;
        } catch (RestClientException e) {
            throw new PeerException("No answer from the other environment.", e);
        } catch (IllegalArgumentException e) {
            // The HTTP client refuses a header value that it cannot send, and its message holds the header, token
            // included. The cause stays out, so that no log can show it.
            throw new PeerException("The request to the other environment could not be made.");
        }
        return read(body, limit);
    }

    private Page read(byte[] body, int limit) {
        JsonNode root;
        try {
            root = json.readTree(body);
        } catch (IOException e) {
            throw new PeerException(INVALID, e);
        }
        JsonNode list = root == null ? null : root.get("deployments");
        if (list == null || !list.isArray() || list.size() > limit) {
            throw new PeerException(INVALID);
        }
        List<JsonNode> deployments = new ArrayList<>(list.size());
        list.forEach(deployments::add);
        JsonNode next = root.get("next_cursor");
        String nextCursor = next != null && next.isTextual() ? next.asText() : null;
        if (nextCursor != null && !CURSOR.matcher(nextCursor).matches()) {
            throw new PeerException(INVALID);
        }
        return new Page(deployments, nextCursor);
    }

    private static byte[] readBounded(InputStream in) throws IOException {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        byte[] chunk = new byte[8192];
        int read;
        while ((read = in.read(chunk)) != -1) {
            if (out.size() + read > MAX_BODY_BYTES) {
                throw new PeerException("The answer was too large.");
            }
            out.write(chunk, 0, read);
        }
        return out.toByteArray();
    }

    private static String describe(int status) {
        if (status == 401 || status == 403) {
            return "The other environment refused the token (" + status + ").";
        }
        if (status == 404) {
            return "The other environment has no audit feed (404).";
        }
        return status >= 500
            ? "The other environment failed (" + status + ")."
            : "The other environment answered " + status + ".";
    }
}
