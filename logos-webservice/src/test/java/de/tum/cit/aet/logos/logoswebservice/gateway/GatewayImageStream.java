package de.tum.cit.aet.logos.logoswebservice.gateway;

import java.io.BufferedOutputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.util.function.Consumer;
import java.util.function.Function;
import java.util.OptionalDouble;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;

/** Frames JSON documents on the ordinary Images and Responses streaming surfaces. */
final class GatewayImageStream {
    private static final byte[] DATA = "data:".getBytes(StandardCharsets.US_ASCII);
    private final ObjectMapper mapper;
    private final Function<JsonNode, OptionalDouble> settle;
    private final Consumer<String> event;
    private final BufferedOutputStream output;
    private final boolean sse;
    private int prefix;
    private boolean dataLine;
    private boolean lastWasCR;
    private final ByteArrayOutputStream control = new ByteArrayOutputStream();
    private GatewayImageJson json;

    GatewayImageStream(OutputStream client, boolean sse, ObjectMapper mapper, Function<JsonNode, OptionalDouble> settle,
                       Consumer<String> event) {
        this.mapper = mapper;
        this.settle = settle;
        this.event = event;
        this.sse = sse;
        this.output = new BufferedOutputStream(client);
        if (!sse) json = new GatewayImageJson(output, mapper, settle, false);
    }

    void write(byte[] bytes, int off, int len) throws IOException {
        for (int i = off; i < off + len; i++) {
            int b = bytes[i] & 0xff;
            if (!sse) {
                json.write(b);
                continue;
            }
            if (b == '\n' || b == '\r') {
                output.write(b);
                if (b == '\r' || !lastWasCR) endLine();
                lastWasCR = b == '\r';
                continue;
            }
            lastWasCR = false;
            if (control.size() < 128) control.write(b);
            if (dataLine) {
                json.write(b);
            } else {
                output.write(b);
                if (prefix >= 0 && b == DATA[prefix]) {
                    if (++prefix == DATA.length) {
                        if (json == null) {
                            json = new GatewayImageJson(output, mapper, settle, true);
                        } else {
                            // SSE joins consecutive data fields with a newline.
                            // For JSON this is whitespace; a literal line break
                            // inside held usage would introduce a new SSE field.
                            json.write(' ');
                        }
                        dataLine = true;
                    }
                } else {
                    prefix = -1;
                }
            }
        }
        output.flush();
    }

    private void endLine() {
        if (control.size() == 0) json = null;
        else event.accept(control.toString(StandardCharsets.UTF_8));
        prefix = 0;
        dataLine = false;
        control.reset();
    }
}
