package de.tum.cit.aet.logos.logoswebservice.notifications.auth;

import static org.assertj.core.api.Assertions.assertThat;

import org.junit.jupiter.api.Test;

/**
 * The notification door's credential. A missing configuration closes the door
 * instead of opening it, and only the exact bearer value passes.
 */
class InternalNotificationAuthorizerTest {

    private final InternalNotificationAuthorizer authorizer = new InternalNotificationAuthorizer("door-secret");

    @Test
    void configuredCredentialIsAccepted() {
        assertThat(authorizer.authorized("Bearer door-secret")).isTrue();
    }

    @Test
    void anythingElseIsRejected() {
        assertThat(authorizer.authorized("Bearer wrong-secret")).isFalse();
        assertThat(authorizer.authorized("Bearer ")).isFalse();
        assertThat(authorizer.authorized("door-secret")).isFalse();
        assertThat(authorizer.authorized("Basic door-secret")).isFalse();
        assertThat(authorizer.authorized(null)).isFalse();
    }

    @Test
    void unconfiguredCredentialClosesTheDoor() {
        assertThat(new InternalNotificationAuthorizer("").authorized("Bearer ")).isFalse();
        assertThat(new InternalNotificationAuthorizer("   ").authorized("Bearer    ")).isFalse();
        assertThat(new InternalNotificationAuthorizer(null).authorized("Bearer null")).isFalse();
    }
}
