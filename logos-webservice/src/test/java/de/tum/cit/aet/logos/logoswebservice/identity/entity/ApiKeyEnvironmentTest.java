package de.tum.cit.aet.logos.logoswebservice.identity.entity;

import static org.assertj.core.api.Assertions.assertThat;

import org.junit.jupiter.api.Test;

class ApiKeyEnvironmentTest {

    @Test
    void parsesCanonicalValuesAndShortSpellings() {
        assertThat(ApiKeyEnvironment.parse("production")).contains(ApiKeyEnvironment.PRODUCTION);
        assertThat(ApiKeyEnvironment.parse("prod")).contains(ApiKeyEnvironment.PRODUCTION);
        assertThat(ApiKeyEnvironment.parse("test")).contains(ApiKeyEnvironment.TEST);
        assertThat(ApiKeyEnvironment.parse("testing")).contains(ApiKeyEnvironment.TEST);
        assertThat(ApiKeyEnvironment.parse("development")).contains(ApiKeyEnvironment.DEVELOPMENT);
        assertThat(ApiKeyEnvironment.parse("dev")).contains(ApiKeyEnvironment.DEVELOPMENT);
        assertThat(ApiKeyEnvironment.parse("other")).contains(ApiKeyEnvironment.OTHER);
    }

    @Test
    void ignoresCaseAndSurroundingWhitespace() {
        assertThat(ApiKeyEnvironment.parse("  PrOd ")).contains(ApiKeyEnvironment.PRODUCTION);
    }

    @Test
    void rejectsEverythingElse() {
        assertThat(ApiKeyEnvironment.parse(null)).isEmpty();
        assertThat(ApiKeyEnvironment.parse("")).isEmpty();
        assertThat(ApiKeyEnvironment.parse("-")).isEmpty();
        assertThat(ApiKeyEnvironment.parse("Prodution")).isEmpty();
        assertThat(ApiKeyEnvironment.parse("staging")).isEmpty();
    }

    @Test
    void storesTheCanonicalText() {
        assertThat(ApiKeyEnvironment.PRODUCTION.value()).isEqualTo("production");
        assertThat(ApiKeyEnvironment.allowedValues()).isEqualTo("production, test, development, other");
    }
}
