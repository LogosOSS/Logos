package de.tum.cit.aet.logos.logoswebservice.orchestrator;

import java.nio.charset.StandardCharsets;
import java.util.Map;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpMethod;
import org.springframework.http.HttpStatus;
import org.springframework.http.MediaType;
import org.springframework.test.util.ReflectionTestUtils;
import org.springframework.test.web.client.MockRestServiceServer;
import org.springframework.web.client.HttpServerErrorException;
import org.springframework.web.client.RestTemplate;

import tools.jackson.databind.json.JsonMapper;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.springframework.test.web.client.match.MockRestRequestMatchers.method;
import static org.springframework.test.web.client.match.MockRestRequestMatchers.requestTo;
import static org.springframework.test.web.client.response.MockRestResponseCreators.withStatus;

class OrchestratorWorkerAdminClientResponseTest {
    private MockRestServiceServer server;
    private OrchestratorWorkerAdminClient client;

    @BeforeEach
    void setUp() {
        var template = new RestTemplate();
        server = MockRestServiceServer.bindTo(template).build();
        client = new OrchestratorWorkerAdminClient(template);
        ReflectionTestUtils.setField(client, "orchestratorUrl", "http://orchestrator");
        ReflectionTestUtils.setField(client, "internalSecret", "test-secret");
    }

    @Test
    void sleepResponseDoesNotForwardLengthOfDifferentUpstreamJson() {
        String json = "{\"sleep_state\":\"sleeping\",\"ratio\":1e-05}";
        int originalLength = json.getBytes(StandardCharsets.UTF_8).length;
        server.expect(requestTo("http://orchestrator/internal/logosnode/lanes/sleep"))
            .andExpect(method(HttpMethod.POST))
            .andRespond(withStatus(HttpStatus.OK).contentType(MediaType.APPLICATION_JSON)
                .header(HttpHeaders.CONTENT_LENGTH, String.valueOf(originalLength)).body(json));

        var result = client.sleepLane(7, "planner-test-2");
        byte[] encoded = JsonMapper.builder().build().writeValueAsBytes(result.getBody());

        assertThat(encoded.length).isGreaterThan(originalLength);
        assertThat(result.getStatusCode()).isEqualTo(HttpStatus.OK);
        assertThat(result.getBody()).isEqualTo(Map.of("sleep_state", "sleeping", "ratio", 1e-5));
        assertThat(result.getHeaders().getContentLength()).isEqualTo(-1);
        server.verify();
    }

    @Test
    void maintenanceStatusDoesNotForwardUpstreamTransportHeaders() {
        server.expect(requestTo("http://orchestrator/internal/maintenance/status"))
            .andExpect(method(HttpMethod.GET))
            .andRespond(withStatus(HttpStatus.OK).contentType(MediaType.APPLICATION_JSON)
                .header(HttpHeaders.TRANSFER_ENCODING, "chunked").body("{\"active\":false}"));

        var result = client.maintenanceStatus();

        assertThat(result.getStatusCode()).isEqualTo(HttpStatus.OK);
        assertThat(result.getBody()).isEqualTo(Map.of("active", false));
        assertThat(result.getHeaders().containsHeader(HttpHeaders.TRANSFER_ENCODING)).isFalse();
        server.verify();
    }

    @Test
    void sleepStillPropagatesAnActualWorkerFailure() {
        server.expect(requestTo("http://orchestrator/internal/logosnode/lanes/sleep"))
            .andRespond(withStatus(HttpStatus.BAD_GATEWAY).contentType(MediaType.APPLICATION_JSON)
                .body("{\"error\":\"Worker rejected sleep\"}"));

        assertThatThrownBy(() -> client.sleepLane(7, "planner-test-2"))
            .isInstanceOfSatisfying(HttpServerErrorException.class, failure -> {
                assertThat(failure.getStatusCode()).isEqualTo(HttpStatus.BAD_GATEWAY);
                assertThat(failure.getResponseBodyAsString()).contains("Worker rejected sleep");
            });
        server.verify();
    }
}
