package de.tum.cit.aet.logos.logoswebservice.gateway;

import static org.assertj.core.api.Assertions.assertThat;

import java.io.ByteArrayOutputStream;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.OptionalDouble;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import org.junit.jupiter.api.Test;

class GatewayImageUsageTest {
    private final ObjectMapper json = new ObjectMapper();
    private final ByteArrayOutputStream wire = new ByteArrayOutputStream();
    private final String large = "AQBC".repeat(300_000);
    private final GatewayImageUsage.Request direct = new GatewayImageUsage.Request(true, null, "gpt-image-1.5");
    private final GatewayImageUsage.Request tool = new GatewayImageUsage.Request(false, 23, "gpt-image-1.5");

    private GatewayUsageCapture send(String doc, boolean sse, GatewayImageUsage.Request request,
                                     GatewayImageUsage.Pricer pricer) throws Exception {
        var capture = new GatewayUsageCapture(wire, json, sse ? "text/event-stream" : "application/json",
            true, Instant::now, (counts, tier) -> OptionalDouble.of(0.001));
        capture.captureImages(request, pricer);
        byte[] bytes = doc.getBytes(StandardCharsets.UTF_8);
        for (int i = 0; i < bytes.length; i += 1171) {
            capture.write(bytes, i, Math.min(1171, bytes.length - i));
        }
        capture.close();
        return capture;
    }

    @Test
    void largeDirectImagesGetPricedEvenWhenUsagePrecedesTheImage() throws Exception {
        String body = """
            {"usage":{"input_tokens":19,"input_tokens_details":{"text_tokens":19},"output_tokens":272},
             "data":[{"b64_json":"%s"}]}
            """.formatted(large);
        var capture = send(body, false, direct, (image, tier) -> OptionalDouble.of(0.014));
        assertThat(capture.usage()).containsEntry("prompt_tokens", 19L).containsEntry("completion_image_tokens", 272L)
            .containsEntry("billed_output_images", 1L);
        assertThat(capture.imageUsage().tool()).isNull();
        assertThat(capture.capturedBody()).isNull();
        JsonNode response = json.readTree(wire.toByteArray());
        assertThat(response.path("data").get(0).path("b64_json").asText()).isEqualTo(large);
        assertThat(response.path("usage").path("cost").asDouble()).isEqualTo(0.014);
    }

    @Test
    void responsesPriceTheToolAndChatSeparatelyOnALargeStreamingEvent() throws Exception {
        String document = """
            {"type":"response.completed","response":{"usage":{"input_tokens":515,"output_tokens":96},
            "output":[{"type":"image_generation_call","result":"%s"},{"type":"message"}],
            "tool_usage":{"image_gen":{"input_tokens":57,"input_tokens_details":{"text_tokens":57,"image_tokens":0},
            "output_tokens":458,"output_tokens_details":{"image_tokens":272,"text_tokens":186},"total_tokens":515}}}}
            """.formatted(large).replace("\n", "");
        var capture = send("event: response.completed\r\ndata: " + document + "\r\n\r\ndata: [DONE]\n\n",
            true, tool, (image, tier) -> {
                assertThat(image.toolModelId()).isEqualTo(23);
                assertThat(image.main()).containsEntry("prompt_tokens", 515L).containsEntry("completion_tokens", 96L);
                assertThat(image.tool()).containsEntry("prompt_tokens", 57L).containsEntry("completion_tokens", 458L)
                    .containsEntry("completion_image_tokens", 272L).containsEntry("completion_text_tokens", 186L)
                    .containsEntry("billed_output_images", 1L);
                return OptionalDouble.of(0.4);
            });
        assertThat(capture.drainComplete()).isTrue();
        String line = wire.toString(StandardCharsets.UTF_8).lines().filter(s -> s.startsWith("data: {")).findFirst().orElseThrow();
        JsonNode response = json.readTree(line.substring(6)).path("response");
        assertThat(response.path("usage").path("cost").asDouble()).isEqualTo(0.4);
        assertThat(response.path("output").get(0).path("result").asText()).isEqualTo(large);
    }

    @Test
    void failedResponsesRetainReportedUsageWithoutEnrichingTheError() throws Exception {
        String body = """
            {"type":"response.failed","response":{"status":"failed","error":{"message":"generation stopped"},
            "usage":{"input_tokens":11,"output_tokens":4},"tool_usage":{"image_gen":{"output_tokens":2}}}}
            """.replace("\n", "");
        var capture = send("event: response.failed\ndata: " + body + "\n\n", true, tool,
            (image, tier) -> { throw new AssertionError("A failed response must not be enriched"); });
        assertThat(capture.upstreamError()).contains("generation stopped");
        assertThat(capture.usage()).containsEntry("prompt_tokens", 11L).containsEntry("completion_tokens", 4L);
        assertThat(capture.imageUsage().tool()).containsEntry("completion_tokens", 2L);
        String data = wire.toString(StandardCharsets.UTF_8).lines().filter(line -> line.startsWith("data:"))
            .findFirst().orElseThrow().substring(5);
        assertThat(json.readTree(data)).isEqualTo(json.readTree(body));
    }

    @Test
    void unknownPriceLeavesUsageWithoutACostAndPreservesOriginalCounts() throws Exception {
        var cap = send("{\"usage\":{\"output_tokens\":3},\"data\":[{\"url\":\"example\"}]}",
            false, direct, (image, tier) -> OptionalDouble.empty());
        assertThat(json.readTree(wire.toByteArray()).path("usage").has("cost")).isFalse();
        assertThat(cap.capturedBody()).containsExactly(wire.toByteArray());
    }

    @Test
    void offeringTheImageToolWithoutCallingItUsesTheChatPrice() throws Exception {
        var cap = send("""
            {"usage":{"input_tokens":2},"output":[{"type":"message"}],
             "tool_usage":{"image_gen":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}
            """, false, tool, (image, tier) -> { throw new AssertionError("The tool did not run"); });
        assertThat(cap.imageUsage()).isNull();
        assertThat(json.readTree(wire.toByteArray()).path("usage").path("cost").asDouble()).isEqualTo(0.001);
    }

    @Test
    void multipleSseDataLinesCarryOneJsonDocument() throws Exception {
        send("data: {\"usage\":{\r\ndata: \"input_tokens\":1},\"data\":[]}\r\n\r\n", true, direct,
            (image, tier) -> OptionalDouble.of(0.25));
        String document = wire.toString(StandardCharsets.UTF_8).lines().filter(line -> line.startsWith("data:"))
            .map(line -> line.substring(5)).collect(java.util.stream.Collectors.joining("\n"));
        JsonNode response = json.readTree(document);
        assertThat(response.path("usage").path("input_tokens").asInt()).isEqualTo(1);
        assertThat(response.path("usage").path("cost").asDouble()).isEqualTo(0.25);
        assertThat(response.path("data").isArray()).isTrue();
    }

    @Test
    void addingThePricePreservesUnrelatedFieldsInTheOriginalUsage() throws Exception {
        String extra = "u".repeat(4096);
        String body = """
            {"usage":{"input_tokens":3,"provider_metadata":"%s"},"data":[{"url":"example"}]}
            """.formatted(extra);
        send(body, false, direct, (image, tier) -> OptionalDouble.of(0.125));
        JsonNode usage = json.readTree(wire.toByteArray()).path("usage");
        assertThat(usage.path("provider_metadata").asText()).isEqualTo(extra);
        assertThat(usage.path("cost").asDouble()).isEqualTo(0.125);
    }

    @Test
    void directCompletedStreamUsesTheDeliveredSizeAndReportedCacheSplit() throws Exception {
        String body = """
            {"type":"image_generation.completed","b64_json":"test","size":"1024x1024","usage":{
            "input_tokens":100,"input_tokens_details":{"cached_tokens":30,"image_tokens":60,
            "cached_tokens_details":{"cached_image_tokens":0,"cached_text_tokens":30}},"output_tokens":5}}
            """.replace("\n", "");
        var cap = send("data: " + body + "\n\n", true, direct, (image, tier) -> OptionalDouble.empty());
        assertThat(cap.usage()).containsEntry("billed_output_pixels", 1024L * 1024)
            .containsEntry("prompt_cache_read_image_tokens", 0L)
            .containsEntry("prompt_cache_read_text_tokens", 30L)
            .containsEntry("completion_image_tokens", 5L);
    }
}
