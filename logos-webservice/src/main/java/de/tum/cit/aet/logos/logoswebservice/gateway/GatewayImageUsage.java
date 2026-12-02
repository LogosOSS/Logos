package de.tum.cit.aet.logos.logoswebservice.gateway;

import java.util.LinkedHashMap;
import java.util.Map;

import com.fasterxml.jackson.databind.JsonNode;

/** Billable quantities for one direct image request or one Responses image tool invocation. */
record GatewayImageUsage(Integer toolModelId, Map<String, Long> main, Map<String, Long> tool) {

    @FunctionalInterface
    interface Pricer {
        java.util.OptionalDouble price(GatewayImageUsage usage, String serviceTier);
    }

    record Request(boolean direct, Integer toolModelId, String modelName, String size) {
        Request(boolean direct, Integer toolModelId, String modelName) {
            this(direct, toolModelId, modelName, "");
        }

        private long pixels(JsonNode item, JsonNode response) {
            String actual = item.path("size").asText(response.path("size").asText(size));
            if (actual == null || !actual.matches("[1-9][0-9]{0,4}x[1-9][0-9]{0,4}")) return 0;
            int x = actual.indexOf('x');
            return Long.parseLong(actual.substring(0, x)) * Long.parseLong(actual.substring(x + 1));
        }

        GatewayImageUsage observe(JsonNode response) {
            JsonNode reported = response.path("usage");
            if (direct) {
                Map<String, Long> quantities = imageTokens(reported);
                quantities.put("image_generation_request", 1L);
                if (modelName != null && modelName.toLowerCase(java.util.Locale.ROOT).matches("gpt-image-1(?:[.-].*)?")
                        && !reported.path("output_tokens_details").isObject()) {
                    addCount(quantities, "completion_image_tokens", reported.path("output_tokens"));
                }
                JsonNode images = response.path("data");
                if (response.path("b64_json").isTextual() && response.path("type").asText().endsWith(".completed")) {
                    quantities.put("billed_output_images", 1L);
                    long area = pixels(response, response);
                    if (area > 0) quantities.put("billed_output_pixels", area);
                }
                if (images.isArray()) {
                    long count = 0;
                    long totalPixels = 0;
                    boolean sizesKnown = true;
                    for (JsonNode image : images) {
                        if (image.path("b64_json").asText("").isEmpty() && image.path("url").asText("").isEmpty()) continue;
                        count++;
                        long area = pixels(image, response);
                        sizesKnown &= area > 0;
                        totalPixels += area;
                    }
                    if (count > 0) quantities.put("billed_output_images", count);
                    if (sizesKnown && totalPixels > 0) quantities.put("billed_output_pixels", totalPixels);
                }
                return new GatewayImageUsage(null, quantities, null);
            }

            JsonNode image = response.path("tool_usage").path("image_gen");
            Map<String, Long> quantities = imageTokens(image);
            long count = 0;
            boolean invoked = false;
            long totalPixels = 0;
            boolean sizesKnown = true;
            for (JsonNode output : response.path("output")) {
                if ("image_generation_call".equals(output.path("type").asText())) {
                    invoked = true;
                    if (!output.path("result").asText("").isEmpty()) {
                        count++;
                        long area = pixels(output, response);
                        sizesKnown &= area > 0;
                        totalPixels += area;
                    }
                }
            }
            if (count > 0) quantities.put("billed_output_images", count);
            if (sizesKnown && totalPixels > 0) quantities.put("billed_output_pixels", totalPixels);
            if (!invoked && quantities.values().stream().noneMatch(n -> n > 0)) return null;
            return new GatewayImageUsage(toolModelId, GatewayUsageExtractor.normalize(reported), quantities);
        }
    }

    private static Map<String, Long> imageTokens(JsonNode image) {
        Map<String, Long> counts = new LinkedHashMap<>(GatewayUsageExtractor.normalize(image));
        // Totals include their modality breakdown. Keep both; the tariff function
        // charges the disjoint text, image and cached quantities once.
        // Zero is meaningful for a reported modality split (distinct from a missing count).
        addCount(counts, "prompt_tokens", image.path("input_tokens"));
        addCount(counts, "completion_tokens", image.path("output_tokens"));
        addCount(counts, "completion_image_tokens", image.path("output_tokens_details").path("image_tokens"));
        addCount(counts, "completion_text_tokens", image.path("output_tokens_details").path("text_tokens"));
        addCount(counts, "prompt_image_tokens", image.path("input_tokens_details").path("image_tokens"));
        addCount(counts, "prompt_text_tokens", image.path("input_tokens_details").path("text_tokens"));
        JsonNode cached = image.path("input_tokens_details").path("cached_tokens_details");
        addCount(counts, "prompt_cache_read_image_tokens", cached.path("image_tokens"));
        addCount(counts, "prompt_cache_read_text_tokens", cached.path("text_tokens"));
        addCount(counts, "prompt_cache_read_image_tokens", cached.path("cached_image_tokens"));
        addCount(counts, "prompt_cache_read_text_tokens", cached.path("cached_text_tokens"));
        return counts;
    }

    private static void addCount(Map<String, Long> counts, String key, JsonNode n) {
        if (n.isIntegralNumber() && n.canConvertToLong() && n.longValue() >= 0) counts.put(key, n.longValue());
    }
}
