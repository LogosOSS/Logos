package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.springframework.test.web.client.match.MockRestRequestMatchers.requestTo;
import static org.springframework.test.web.client.response.MockRestResponseCreators.withServerError;
import static org.springframework.test.web.client.response.MockRestResponseCreators.withSuccess;

import java.util.List;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.context.annotation.Import;
import org.springframework.data.domain.PageRequest;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.web.client.MockRestServiceServer;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.transaction.support.TransactionTemplate;
import org.springframework.web.client.RestTemplate;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.configuration.service.RemoteCodeRejectionService;
import de.tum.cit.aet.logos.logoswebservice.notifications.dto.NotificationResponseDTO;
import de.tum.cit.aet.logos.logoswebservice.notifications.repository.NotificationRepository;

@SpringBootTest
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml",
    "logos.orchestrator.url=",
    "logos.orchestrator.internal-secret="
})
@Transactional
class RemoteCodeNoticesTest {
    private static final String OLD = "a".repeat(40);
    private static final String NEW = "b".repeat(40);
    private static final String URL = "https://huggingface.co/api/models/acme/custom";

    @Autowired JdbcTemplate jdbc;
    @Autowired NotificationService inbox;
    @Autowired NotificationRepository items;
    @Autowired RemoteCodeRejectionService rejections;
    @Autowired TransactionTemplate transactions;
    @MockitoBean JwtDecoder jwtDecoder;

    private RemoteCodeNotices notices;
    private MockRestServiceServer hub;

    @BeforeEach
    void setup() {
        var client = new RestTemplate();
        hub = MockRestServiceServer.bindTo(client).build();
        notices = new RemoteCodeNotices(jdbc, inbox, client, transactions);
        jdbc.update("""
            INSERT INTO providers (id, name, base_url, auth_name, auth_format)
            VALUES (71, 'node-a', '', '', ''), (72, 'node-b', '', '', '')
            """);
    }

    private List<NotificationResponseDTO> inbox(int admin, boolean unreadOnly) {
        return inbox.listMine(admin, "logos_admin", List.of(), unreadOnly, PageRequest.of(0, 50)).getContent();
    }

    @Test
    void clearingAVerdictClosesOnlyThatWorkersTaskForEveryAdmin() {
        jdbc.update("INSERT INTO node_model_config(provider_id, model_name) VALUES (71, 'acme/custom'), (72, 'acme/custom')");
        jdbc.update("""
            INSERT INTO model_profiles(provider_id, model_name, profile, sync_revision)
            SELECT id, 'acme/custom',
                '{"calibration_unsupported":true,"calibration_unsupported_reason":"requires-trust-remote-code"}'::jsonb, 3
            FROM providers WHERE id IN (71, 72)
            """);
        jdbc.update("""
            INSERT INTO model_profiles(provider_id, model_name, profile) VALUES
            (71, 'acme/other', '{"calibration_unsupported":true,"calibration_unsupported_reason":"other"}')
            """);
        notices.reconcile();
        notices.reconcile();
        assertThat(items.count()).isEqualTo(2);
        var first = items.findByEventKey("orchestrator:trust-remote-code:71:acme/custom:3").orElseThrow();
        assertThat(first.getTitle()).contains("acme/custom");
        assertThat(first.getBody()).contains("node-a");
        assertThat(inbox.unreadCount(11, "app_admin", List.of())).isZero();
        jdbc.update("UPDATE model_profiles SET profile = '{}', sync_revision = 4 WHERE provider_id = 71");
        notices.reconcile();
        for (int admin : List.of(11, 12)) {
            assertThat(inbox(admin, true)).singleElement().matches(n -> n.body().contains("node-b"));
            assertThat(inbox(admin, false)).filteredOn(n -> n.id().equals(first.getId()))
                .singleElement().matches(NotificationResponseDTO::read);
        }
        jdbc.update("UPDATE model_profiles SET sync_revision = 5 WHERE provider_id = 72");
        notices.reconcile();
        assertThat(items.count()).isEqualTo(3);
        assertThat(inbox(12, true)).hasSize(1);
        jdbc.update("DELETE FROM node_model_config WHERE provider_id = 72");
        notices.reconcile();
        assertThat(inbox(12, true)).isEmpty();
    }

    private void pin(int provider, String commit) {
        jdbc.update("""
            INSERT INTO node_model_config(provider_id, model_name, overrides)
            VALUES (?, 'acme/custom', jsonb_build_object('extra_args',
                jsonb_build_array('--trust-remote-code', '--revision', CAST(? AS text))))
            ON CONFLICT (provider_id, model_name) DO UPDATE SET overrides = excluded.overrides
            """, provider, commit);
    }

    private void latest(String commit) {
        hub.expect(requestTo(URL)).andRespond(withSuccess("{\"sha\":\"" + commit + "\"}", MediaType.APPLICATION_JSON));
    }

    @Test
    void oneUpdatePerModelAndCommitClosesWhenThePinChanges() {
        pin(71, NEW);
        pin(72, OLD);
        latest(NEW);
        latest(NEW);
        notices.checkUpdates();
        notices.checkUpdates();
        hub.verify();
        assertThat(items.count()).isEqualTo(1);
        assertThat(inbox(11, true)).singleElement().matches(n -> n.body().contains("node-b")
            && n.body().contains(OLD.substring(0, 12)) && n.body().contains(NEW.substring(0, 12)));
        notices.reconcile();
        assertThat(inbox(11, true)).hasSize(1);
        pin(72, NEW);
        notices.reconcile();
        assertThat(inbox(11, true)).isEmpty();
        assertThat(inbox(12, false)).singleElement().matches(NotificationResponseDTO::read);
    }

    @Test
    void removingTheNamedWorkerRetargetsTheSharedUpdateUntilTheLastPinIsGone() {
        pin(71, OLD);
        pin(72, OLD);
        latest(NEW);
        latest(NEW);
        notices.checkUpdates();
        var original = inbox(11, true).getFirst();
        assertThat(original.body()).contains("node-a");
        jdbc.update("DELETE FROM node_model_config WHERE provider_id = 71");
        notices.reconcile();
        notices.checkUpdates();
        notices.reconcile();
        hub.verify();
        assertThat(items.count()).isEqualTo(1);
        var remaining = inbox(12, true).getFirst();
        assertThat(remaining.id()).isEqualTo(original.id());
        assertThat(remaining.body()).contains("node-b").doesNotContain("node-a");
        assertThat(((java.util.Map<?, ?>) remaining.payload()).get("provider_id")).isEqualTo(72);
        pin(72, NEW);
        notices.reconcile();
        assertThat(inbox(11, true)).isEmpty();
        assertThat(inbox(12, true)).isEmpty();
    }

    @Test
    void adoptingTheOfferedCommitOnOneWorkerRetargetsAnotherWorkersDifferentPin() {
        String offered = "c".repeat(40);
        pin(71, OLD);
        pin(72, NEW);
        latest(offered);
        latest(offered);
        notices.checkUpdates();
        var original = inbox(11, true).getFirst();
        assertThat(original.body()).contains("node-a", OLD.substring(0, 12));
        pin(71, offered);
        notices.reconcile();
        notices.checkUpdates();
        hub.verify();
        assertThat(items.count()).isEqualTo(1);
        var remaining = inbox(12, true).getFirst();
        assertThat(remaining.id()).isEqualTo(original.id());
        assertThat(remaining.body()).contains("node-b", NEW.substring(0, 12), offered.substring(0, 12));
        var payload = (java.util.Map<?, ?>) remaining.payload();
        assertThat(payload.get("provider_id")).isEqualTo(72);
        assertThat(payload.get("pinned")).isEqualTo(NEW);
        assertThat(payload.get("latest")).isEqualTo(offered);
        pin(72, offered);
        notices.reconcile();
        assertThat(inbox(11, true)).isEmpty();
        assertThat(inbox(12, true)).isEmpty();
    }

    @Test
    void changingThePinDoesNotResolveAnOverlappingNewerReview() {
        pin(71, OLD);
        String next = "c".repeat(40);
        latest(NEW);
        latest(next);
        latest(next);
        notices.checkUpdates();
        pin(71, NEW);
        notices.checkUpdates();
        notices.reconcile();
        notices.checkUpdates();
        notices.reconcile();
        hub.verify();
        assertThat(items.count()).isEqualTo(2);
        for (int admin : List.of(11, 12)) {
            assertThat(inbox(admin, true)).singleElement().matches(n -> n.body().contains(next.substring(0, 12)));
            assertThat(inbox(admin, false)).filteredOn(NotificationResponseDTO::read)
                .singleElement().matches(n -> n.body().contains(OLD.substring(0, 12)));
        }
    }

    @Test
    void checksUnderscoreFlagsInCapabilityArguments() {
        jdbc.update("""
            INSERT INTO node_model_config(provider_id, model_name, capability)
            VALUES (71, 'acme/custom', jsonb_build_object('extra_args',
                jsonb_build_array('--trust_remote_code', '--revision', CAST(? AS text))))
            """, OLD);
        latest(NEW);
        notices.checkUpdates();
        hub.verify();
        assertThat(inbox(11, true)).hasSize(1);
    }

    @Test
    void rejectionClosesTheCurrentQuestionAndOnlyANewCommitCanAskAgain() {
        pin(71, OLD);
        latest(NEW);
        latest(NEW);
        latest("c".repeat(40));
        notices.checkUpdates();
        rejections.reject("acme/custom", NEW, null);
        notices.checkUpdates();
        assertThat(inbox(11, true)).isEmpty();
        notices.checkUpdates();
        assertThat(inbox(11, true)).singleElement().matches(n -> n.body().contains("c".repeat(12)));
        hub.verify();
    }

    @Test
    void onlyFullCommitsDifferentFromThePinTriggerAnUpdate() {
        pin(71, OLD);
        latest(OLD);
        latest("main");
        hub.expect(requestTo(URL)).andRespond(withServerError());
        notices.checkUpdates();
        notices.checkUpdates();
        notices.checkUpdates();
        hub.verify();
        assertThat(items.count()).isZero();
        assertThat(RemoteCodeNotices.revision(new String[]{"--revision", OLD, "--revision=" + NEW})).isEqualTo(NEW);
        assertThat(RemoteCodeNotices.revision(new String[]{"--revision", "main"})).isNull();
    }
}
