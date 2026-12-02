package de.tum.cit.aet.logos.logoswebservice.gateway;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.util.function.Function;
import java.util.OptionalDouble;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

/**
 * Forwards an image response without materializing its Base64 strings. A bounded
 * metadata copy retains JSON structure and short strings for usage extraction.
 * The usage property is emitted last so even a provider that puts it before the
 * generated image can receive a price computed from the complete response.
 */
final class GatewayImageJson {
    private static final int MAX_METADATA = GatewayUsageCapture.JSON_CAPTURE_LIMIT_BYTES;
    private static final int MAX_METADATA_STRING = 1024;
    private static final byte[] USAGE_PROPERTY = "\"usage\":".getBytes(StandardCharsets.US_ASCII);

    private enum State { START, KEY, NAME, LONG_NAME, COLON, VALUE, PASSTHROUGH }
    private final OutputStream client;
    private final ObjectMapper mapper;
    private final Function<JsonNode, OptionalDouble> settle;
    private final boolean allowEnvelope;
    private static final class Projection extends ByteArrayOutputStream {
        void replaceString(int start) {
            count = start;
            write('_');
        }
    }

    private final Projection metadata = new Projection();
    private final ByteArrayOutputStream name = new ByteArrayOutputStream();
    private final ByteArrayOutputStream heldUsage = new ByteArrayOutputStream();
    private State state = State.START;
    private boolean metadataString;
    private boolean metadataEscape;
    private int stringStart;
    private boolean elided;
    private boolean noMetadata;
    private boolean escaped;
    private boolean quoted;
    private int nesting;
    private boolean hasFields;
    private boolean hold;
    private boolean usagePassthrough;
    private boolean envelope;
    private GatewayImageJson nested;

    GatewayImageJson(OutputStream client, ObjectMapper mapper, Function<JsonNode, OptionalDouble> settle, boolean allowEnvelope) {
        this.client = client;
        this.mapper = mapper;
        this.settle = settle;
        this.allowEnvelope = allowEnvelope;
    }

    void write(int b) throws IOException {
        project(b);
        switch (state) {
            case START -> {
                client.write(b);
                if (b == '{') state = State.KEY;
                else if (b > ' ') state = State.PASSTHROUGH;
            }
            case KEY -> {
                if (b == '}') { finishObject(); return; }
                if (b == ',' || b <= ' ') return;
                name.reset();
                name.write(b);
                state = State.NAME;
                escaped = false;
            }
            case NAME -> {
                name.write(b);
                if (!escaped && b == '"') {
                    String key = name.toString(StandardCharsets.UTF_8);
                    if (key.indexOf('\\') >= 0) {
                        JsonNode decoded = GatewayUsageExtractor.parseJsonBody(mapper, name.toByteArray());
                        if (decoded != null) key = '"' + decoded.asText() + '"';
                    }
                    hold = key.equals("\"usage\"");
                    envelope = allowEnvelope && key.equals("\"response\"");
                    if (!hold) {
                        nextField();
                        name.writeTo(client);
                    } else {
                        heldUsage.reset();
                    }
                    state = State.COLON;
                } else if (name.size() >= MAX_METADATA) {
                    nextField();
                    name.writeTo(client);
                    name.reset();
                    hold = false;
                    envelope = false;
                    state = State.LONG_NAME;
                }
                escaped = b == '\\' && !escaped;
            }
            case LONG_NAME -> {
                client.write(b);
                if (!escaped && b == '"') state = State.COLON;
                escaped = b == '\\' && !escaped;
            }
            case COLON -> {
                if (b == ':') {
                    if (!hold) client.write(':');
                    state = State.VALUE;
                    quoted = false;
                    escaped = false;
                    nesting = 0;
                    nested = null;
                }
            }
            case VALUE -> value(b);
            case PASSTHROUGH -> client.write(b);
        }
    }

    private void nextField() throws IOException {
        if (hasFields) client.write(',');
        hasFields = true;
    }

    private void value(int b) throws IOException {
        if (!quoted && nesting == 0 && (b == ',' || b == '}')) {
            state = State.KEY;
            if (b == '}') finishObject();
            return;
        }
        if (envelope && nested == null && b > ' ') {
            if (b == '{') nested = new GatewayImageJson(client, mapper, settle, false);
            envelope = false;
        }
        if (nested != null) {
            nested.write(b);
        } else if (hold) {
            heldUsage.write(b);
            if (heldUsage.size() >= MAX_METADATA) {
                nextField();
                client.write(USAGE_PROPERTY);
                heldUsage.writeTo(client);
                hold = false;
                usagePassthrough = true;
                heldUsage.reset();
            }
        } else {
            client.write(b);
        }
        if (quoted) {
            if (!escaped && b == '"') quoted = false;
            escaped = b == '\\' && !escaped;
        } else if (b == '"') {
            quoted = true;
            escaped = false;
        } else if (b == '{' || b == '[') {
            nesting++;
        } else if (b == '}' || b == ']') {
            nesting--;
        }
    }

    private void finishObject() throws IOException {
        JsonNode node = noMetadata ? null : GatewayUsageExtractor.parseJsonBody(mapper, metadata.toByteArray());
        OptionalDouble price = node == null ? OptionalDouble.empty() : settle.apply(node);
        byte[] priced = null;
        if (!usagePassthrough && price.isPresent()) {
            JsonNode original = heldUsage.size() == 0 ? mapper.createObjectNode()
                : GatewayUsageExtractor.parseJsonBody(mapper, heldUsage.toByteArray());
            if (original instanceof com.fasterxml.jackson.databind.node.ObjectNode usage) {
                usage.put("cost", price.getAsDouble());
                usage.put("cost_currency", "USD");
                priced = mapper.writeValueAsBytes(usage);
            }
        }
        if (heldUsage.size() > 0) {
            nextField();
            client.write(USAGE_PROPERTY);
            if (priced == null) heldUsage.writeTo(client);
            else client.write(priced);
            heldUsage.reset();
        } else if (priced != null) {
            nextField();
            client.write(USAGE_PROPERTY);
            client.write(priced);
        }
        client.write('}');
        state = State.PASSTHROUGH;
    }

    /** Once a string is long, only its bounded prefix remains in the projection. */
    private void project(int b) {
        if (noMetadata) return;
        if (metadata.size() >= MAX_METADATA) {
            noMetadata = true;
            metadata.reset();
            return;
        }
        if (!metadataString) {
            metadata.write(b);
            if (b == '"') {
                metadataString = true;
                stringStart = metadata.size();
                elided = false;
                metadataEscape = false;
            }
            return;
        }
        if (!metadataEscape && b == '"') {
            metadata.write('"');
            metadataString = false;
            return;
        }
        if (!elided && metadata.size() - stringStart >= MAX_METADATA_STRING) {
            metadata.replaceString(stringStart);
            elided = true;
        }
        if (!elided) metadata.write(b);
        metadataEscape = b == '\\' && !metadataEscape;
    }
}
