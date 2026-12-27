package de.tum.cit.aet.logos.logoswebservice.notifications.controller;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.jsonPath;
import static org.springframework.test.web.servlet.result.MockMvcResultMatchers.status;

import java.util.List;
import java.util.Map;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.webmvc.test.autoconfigure.AutoConfigureMockMvc;
import org.springframework.context.annotation.Import;
import org.springframework.http.MediaType;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.test.web.servlet.MockMvc;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationTargetDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.PublishNotificationRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.Notification;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.NotificationType;
import de.tum.cit.aet.logos.logoswebservice.notifications.repository.NotificationRecipientRepository;
import de.tum.cit.aet.logos.logoswebservice.notifications.repository.NotificationRepository;
import de.tum.cit.aet.logos.logoswebservice.notifications.service.NotificationService;

/**
 * The orchestrator's emission door: it authenticates with the internal secret
 * as a Bearer token (not a JWT), forces the source to {@code orchestrator},
 * and validates the payload. Exercises the whole filter chain, like
 * InternalModelControllerTest does for models_discovered.
 */
@SpringBootTest
@AutoConfigureMockMvc
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml",
    "logos.auth.roles.logos-admin=itg-admin",
    "logos.auth.roles.app-admin=chair-member",
    "logos.auth.sync-debounce-minutes=5",
    "logos.orchestrator.url=",
    "logos.orchestrator.internal-secret=test-internal-secret"
})
@Sql(scripts = {"/sql/seed-identity.sql", "/sql/seed-notifications.sql"},
     executionPhase = Sql.ExecutionPhase.BEFORE_TEST_METHOD)
@Sql(scripts = {"/sql/cleanup-notifications.sql", "/sql/cleanup-identity.sql"},
     executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class InternalNotificationControllerTest {

    @Autowired MockMvc mvc;
    @Autowired NotificationRepository notifications;
    @Autowired NotificationService service;
    @Autowired NotificationRecipientRepository recipients;
    @MockitoBean JwtDecoder jwtDecoder;

    @Test
    void internalSecretPublishesWithForcedOrchestratorSource() throws Exception {
        mvc.perform(post("/internal/notifications")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"batch_job_finished\",\"title\":\"Batch done\","
                    + "\"payload\":{\"job_id\":7},"
                    + "\"targets\":[{\"kind\":\"team\",\"id\":2001}]}"))
           .andExpect(status().isOk())
           .andExpect(jsonPath("$.status").value("accepted"));

        var batch = notifications.findAll().stream()
            .filter(n -> n.getType() == NotificationType.batch_job_finished)
            .toList();
        assertThat(batch).hasSize(1);
        assertThat(batch.get(0).getSource()).isEqualTo("orchestrator");
        // It is addressed to team 2001.
        var target = recipients.findAll().stream()
            .filter(r -> r.getNotificationId().equals(batch.get(0).getId()))
            .toList();
        assertThat(target).hasSize(1);
        assertThat(target.get(0).getRecipientId()).isEqualTo(2001);
    }

    @Test
    void repeatedProducerEventCreatesOneNotification() throws Exception {
        String body = "{\"type\":\"benchmark_result_ready\",\"title\":\"Nightly done\","
            + "\"targets\":[{\"kind\":\"role\",\"role\":\"logos_admin\"}]}";
        for (int retry = 0; retry < 2; retry++) {
            mvc.perform(post("/internal/notifications")
                    .header("Authorization", "Bearer test-internal-secret")
                    .header("Idempotency-Key", "nightly:31:2026-10-28")
                    .contentType(MediaType.APPLICATION_JSON).content(body))
                .andExpect(status().isOk());
        }
        assertThat(notifications.findByEventKey("orchestrator:nightly:31:2026-10-28")).isPresent();
        assertThat(notifications.count()).isEqualTo(5L);
    }

    @Test
    void wrongSecretIsRejected() throws Exception {
        mvc.perform(post("/internal/notifications")
                .header("Authorization", "Bearer wrong-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"budget_hit\",\"title\":\"x\","
                    + "\"targets\":[{\"kind\":\"role\",\"role\":\"app_admin\"}]}"))
           .andExpect(status().isUnauthorized());
        // The seed created exactly four; the rejected request added none.
        assertThat(notifications.count()).isEqualTo(4L);
    }

    @Test
    void missingAuthorizationIsRejected() throws Exception {
        mvc.perform(post("/internal/notifications")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"budget_hit\",\"title\":\"x\","
                    + "\"targets\":[{\"kind\":\"role\",\"role\":\"app_admin\"}]}"))
           .andExpect(status().isUnauthorized());
    }

    @Test
    void unknownTypeIsBadRequest() throws Exception {
        mvc.perform(post("/internal/notifications")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"nope\",\"title\":\"x\","
                    + "\"targets\":[{\"kind\":\"role\",\"role\":\"app_admin\"}]}"))
           .andExpect(status().isBadRequest());
    }

    @Test
    void incompleteTargetIsBadRequestAndStoresNothing() throws Exception {
        mvc.perform(post("/internal/notifications")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"budget_hit\",\"title\":\"x\","
                    + "\"targets\":[{\"kind\":\"user\"}]}"))
           .andExpect(status().isBadRequest());
        assertThat(notifications.count()).isEqualTo(4L);
    }

    @Test
    void noTargetsIsBadRequest() throws Exception {
        mvc.perform(post("/internal/notifications")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"budget_hit\",\"title\":\"x\",\"targets\":[]}"))
           .andExpect(status().isBadRequest());
    }

    @Test
    void resolveClosesTheRemoteCodeApprovalOfOneModelOnOneWorker() throws Exception {
        mvc.perform(post("/internal/notifications")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"trust_remote_code_required\",\"title\":\"Approval needed\","
                    + "\"payload\":{\"model\":\"acme/custom\",\"provider_id\":7},"
                    + "\"targets\":[{\"kind\":\"role\",\"role\":\"logos_admin\"}]}"))
           .andExpect(status().isOk());

        mvc.perform(post("/internal/notifications/resolve")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"trust_remote_code_required\",\"model\":\"acme/custom\",\"provider_id\":7}"))
           .andExpect(status().isOk());

        assertThat(notifications.findAll().stream()
            .filter(n -> n.getType() == NotificationType.trust_remote_code_required)
            .allMatch(n -> n.isResolved())).isTrue();
    }

    @Test
    void resolveConfigOnlyClosesMatchingOrchestratorWarningsEvenOnRetry() throws Exception {
        var type = NotificationType.trust_remote_code_required;
        long first = publishNotice(type, "orchestrator", 3000000000L);
        long second = publishNotice(type, "orchestrator", 3000000000L);
        publishNotice(type, "orchestrator", null);
        publishNotice(type, "orchestrator", 3000000001L);
        publishNotice(type, "orchestrator", "3000000000");
        publishNotice(type, "webservice", 3000000000L);
        publishNotice(NotificationType.trust_remote_code_update, "orchestrator", 3000000000L);

        for (int attempt = 0; attempt < 2; attempt++) {
            mvc.perform(post("/internal/notifications/resolve-config")
                    .header("Authorization", "Bearer test-internal-secret")
                    .contentType(MediaType.APPLICATION_JSON)
                    .content("{\"config_id\":3000000000}"))
                .andExpect(status().isOk());
            assertThat(notifications.findAll()).filteredOn(Notification::isResolved)
                .extracting(Notification::getId).containsExactlyInAnyOrder(first, second);
        }
    }

    private long publishNotice(NotificationType type, String source, Object configId) {
        Map<String, Object> payload = configId == null
            ? Map.of("model", "acme/custom", "provider_id", 7)
            : Map.of("model", "acme/custom", "provider_id", 7, "config_id", configId);
        return service.publish(new PublishNotificationRequestDTO(type.name(), "Review code", null, payload,
            source, null, List.of(NotificationTargetDTO.role(Role.LOGOS_ADMIN))));
    }

    @Test
    void resolveConfigRequiresAnInternalSecretAndAPositiveInteger() throws Exception {
        mvc.perform(post("/internal/notifications/resolve-config")
                .contentType(MediaType.APPLICATION_JSON).content("{\"config_id\":34}"))
            .andExpect(status().isUnauthorized());
        mvc.perform(post("/internal/notifications/resolve-config")
                .header("Authorization", "Bearer wrong-secret")
                .contentType(MediaType.APPLICATION_JSON).content("{\"config_id\":34}"))
            .andExpect(status().isUnauthorized());
        for (String id : List.of("0", "-1", "null", "1.5", "\"34\"", "9223372036854775808")) {
            mvc.perform(post("/internal/notifications/resolve-config")
                    .header("Authorization", "Bearer test-internal-secret")
                    .contentType(MediaType.APPLICATION_JSON).content("{\"config_id\":" + id + "}"))
                .andExpect(status().isBadRequest());
        }
        mvc.perform(post("/internal/notifications/resolve-config")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON).content("{}"))
            .andExpect(status().isBadRequest());
    }

    @Test
    void resolveClosesTheNewerCommitNoticeOfOneModel() throws Exception {
        mvc.perform(post("/internal/notifications")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"trust_remote_code_update\",\"title\":\"Newer commit\","
                    + "\"payload\":{\"model\":\"acme/custom\",\"provider_id\":7},"
                    + "\"targets\":[{\"kind\":\"role\",\"role\":\"logos_admin\"}]}"))
           .andExpect(status().isOk());

        mvc.perform(post("/internal/notifications/resolve")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"trust_remote_code_update\",\"model\":\"acme/custom\"}"))
           .andExpect(status().isOk());

        assertThat(notifications.findAll().stream()
            .filter(n -> n.getType() == NotificationType.trust_remote_code_update)
            .allMatch(n -> n.isResolved())).isTrue();
    }

    @Test
    void resolveRequiresTheInternalSecretAndAKnownType() throws Exception {
        mvc.perform(post("/internal/notifications/resolve")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"trust_remote_code_required\",\"model\":\"m\",\"provider_id\":1}"))
           .andExpect(status().isUnauthorized());
        mvc.perform(post("/internal/notifications/resolve")
                .header("Authorization", "Bearer test-internal-secret")
                .contentType(MediaType.APPLICATION_JSON)
                .content("{\"type\":\"budget_hit\",\"model\":\"m\",\"provider_id\":1}"))
           .andExpect(status().isBadRequest());
    }
}
