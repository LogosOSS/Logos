package de.tum.cit.aet.logos.logoswebservice.identity.service;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import org.junit.jupiter.api.Test;

import static org.assertj.core.api.Assertions.assertThat;

class RateLimitWindowConsistencyTest {

    private static final Path QUOTA_SOURCE = Path.of("logos-orchestrator", "go", "inference", "quota.go");
    private static final Pattern WINDOW_SECONDS = Pattern.compile("(?m)^const\\h+rateLimitWindowSeconds\\h*=\\h*(\\d+)\\h*$");

    @Test
    void windowSecondsMatchesTheOrchestratorRateLimiter() throws IOException {
        Matcher window = WINDOW_SECONDS.matcher(Files.readString(findQuotaSource()));
        assertThat(window.find()).as("rateLimitWindowSeconds in %s", QUOTA_SOURCE).isTrue();
        assertThat(MeKeysService.RATE_LIMIT_WINDOW_SECONDS)
            .as("The usage shown to developers must match the local RPM and TPM window")
            .isEqualTo(Integer.parseInt(window.group(1)));
    }

    // Maven starts in logos-webservice, while IDEs can start in the repository root.
    private static Path findQuotaSource() {
        for (Path dir = Path.of("").toAbsolutePath(); dir != null; dir = dir.getParent()) {
            Path candidate = dir.resolve(QUOTA_SOURCE);
            if (Files.isRegularFile(candidate)) {
                return candidate;
            }
        }
        throw new AssertionError("Missing orchestrator quota source " + QUOTA_SOURCE);
    }
}
