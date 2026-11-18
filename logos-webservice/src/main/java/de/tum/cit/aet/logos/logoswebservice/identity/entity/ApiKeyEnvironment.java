package de.tum.cit.aet.logos.logoswebservice.identity.entity;

import java.util.Arrays;
import java.util.Locale;
import java.util.Optional;
import java.util.stream.Collectors;

/**
 * The environment type of an application key. The orchestrator ranks requests inside a queue tier by it
 * (production first, then test), so the stored text is one of these values.
 */
public enum ApiKeyEnvironment {
    PRODUCTION("production"),
    TEST("test"),
    DEVELOPMENT("development"),
    OTHER("other");

    private final String value;

    ApiKeyEnvironment(String value) {
        this.value = value;
    }

    /** The text stored in {@code api_keys.environment_type}. */
    public String value() {
        return value;
    }

    /**
     * Reads a request value: trimmed and case-insensitive, with the short spellings {@code prod},
     * {@code testing} and {@code dev} accepted. Anything else, including null, is empty.
     */
    public static Optional<ApiKeyEnvironment> parse(String raw) {
        if (raw == null) {
            return Optional.empty();
        }
        String text = raw.trim().toLowerCase(Locale.ROOT);
        return switch (text) {
            case "production", "prod" -> Optional.of(PRODUCTION);
            case "test", "testing" -> Optional.of(TEST);
            case "development", "dev" -> Optional.of(DEVELOPMENT);
            case "other" -> Optional.of(OTHER);
            default -> Optional.empty();
        };
    }

    /** The accepted values for error messages, for example {@code production, test, development, other}. */
    public static String allowedValues() {
        return Arrays.stream(values()).map(ApiKeyEnvironment::value).collect(Collectors.joining(", "));
    }
}
