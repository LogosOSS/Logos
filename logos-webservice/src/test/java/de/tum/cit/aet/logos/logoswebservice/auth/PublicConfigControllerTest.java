package de.tum.cit.aet.logos.logoswebservice.auth;

import java.util.Map;

import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.mock.web.MockHttpServletRequest;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.Mockito.mock;

import de.tum.cit.aet.logos.logoswebservice.common.IpRateLimiterService;

class PublicConfigControllerTest {

    @ParameterizedTest
    @ValueSource(booleans = {true, false})
    void infoServesTheSeasonalFeaturesSettingToTheUi(boolean enabled) {
        PublicConfigController controller = new PublicConfigController(
                "https://identity.example/realms/tum", "", "Logos", enabled,
                new KeycloakProperties("logos", 5, null, null),
                mock(IpRateLimiterService.class));

        Map<String, Object> body = controller.info(new MockHttpServletRequest()).getBody();

        assertThat(body).containsEntry("ui", Map.of("seasonal_features_enabled", enabled));
        assertThat(body).containsKey("keycloak");
    }
}
