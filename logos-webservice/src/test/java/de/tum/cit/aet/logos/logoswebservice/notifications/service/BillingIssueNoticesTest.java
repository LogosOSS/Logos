package de.tum.cit.aet.logos.logoswebservice.notifications.service;

import static org.assertj.core.api.Assertions.assertThat;

import java.util.List;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.context.annotation.Import;
import org.springframework.data.domain.PageRequest;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;

@SpringBootTest
@Import(TestContainersConfig.class)
@TestPropertySource(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml"
})
@Transactional
class BillingIssueNoticesTest {
    @Autowired JdbcTemplate jdbc;
    @Autowired BillingIssueNotices notices;
    @Autowired NotificationService inbox;
    @MockitoBean JwtDecoder jwtDecoder;

    @Test
    void groupsOnlyMarkedSuccessesByModelProviderHourAndReasonForLogosAdmins() {
        int first = resource("Example West");
        int second = resource("Example East");
        insert(2, "2001-02-01 10:05Z", "example-model", first, "fallback_missing_usage", 1_000_000L);
        insert(1, "2001-02-01 10:20Z", "example-model", first, "fallback_missing_price", 1_000_000L);
        insert(1, "2001-02-01 10:45Z", "example-model", first, "unknown_price", null);
        insert(1, "2001-02-01 10:55Z", "example-model", second, "fallback_missing_usage", 1_000_000L);
        insert(1, "2001-02-01 11:01Z", "example-model", first, "fallback_missing_usage", 1_000_000L);
        insert(1, "2001-02-01 10:27Z", "another-model", first, "fallback_missing_usage", 1_000_000L);
        insert(1, "2001-02-01 10:15Z", "measured-free", first, null, 0L);
        insert(1, "2001-02-01 10:15Z", "measured-same-price", first, null, 1_000_000L);

        notices.publishPending();
        var page = PageRequest.of(0, 20);
        assertThat(inbox.listMine(1, "logos_admin", List.of(), false, page).getTotalElements()).isEqualTo(6);
        assertThat(inbox.listMine(2, "app_admin", List.of(), false, page).getContent()).isEmpty();
        assertThat(inbox.listMine(3, "app_developer", List.of(), false, page).getContent()).isEmpty();
        String body = jdbc.queryForObject("SELECT body FROM notifications WHERE payload->>'request_count' = '2'", String.class);
        assertThat(body).contains("2 successful requests", "example-model", "Example West", "2001-02-01 10:00",
            "2001-02-01 11:00 UTC", "$0.02", "did not record billable usage");

        // A later batch settlement in the same historical hour extends the existing notice.
        insert(1, "2001-02-01 10:11Z", "example-model", first, "fallback_missing_usage", 1_000_000L);
        insert(1, "2001-02-01 10:12Z", "example-model", first, "unknown_price", null);
        notices.publishPending();
        notices.publishPending();
        assertThat(inbox.listMine(1, "logos_admin", List.of(), false, page).getTotalElements()).isEqualTo(6);
        assertThat(jdbc.queryForObject("SELECT body FROM notifications WHERE payload->>'request_count' = '3'",
            String.class)).contains("3 successful requests", "$0.03");
        assertThat(jdbc.queryForObject("""
            SELECT payload->>'request_count' FROM notifications
            WHERE type = 'cloud_billing_unknown' AND NOT (payload ? 'fallback_micro_cents')
            """, String.class)).isEqualTo("2");
        assertThat(jdbc.queryForObject("""
            SELECT count(*) FROM log_entry WHERE billing_issue IS NULL AND billing_notice_id IS NOT NULL
            """, Integer.class)).isZero();
        assertThat(jdbc.queryForObject("""
            SELECT bool_and(NOT (payload ? 'input_payload') AND NOT (payload ? 'headers')) FROM notifications
            """, Boolean.class)).isTrue();
    }

    @Test
    void unknownToolChargesNameTheImageModelAndKeepTheSourceRequestPrivate() {
        int provider = resource("Example region");
        int image = jdbc.queryForObject("INSERT INTO models(name) VALUES ('example-image') RETURNING id", Integer.class);
        insert(1, "2001-02-01 10:00Z", "example-chat", provider, "unknown_price", null);
        jdbc.update("""
            INSERT INTO log_entry_image_usage(log_entry_id, model_id, quantities)
            SELECT id, ?, '{}'::jsonb FROM log_entry WHERE provider_id = ?
            """, image, provider);
        notices.publishPending();
        assertThat(jdbc.queryForObject("SELECT body FROM notifications", String.class))
            .contains("example-chat with image model example-image", "Example region")
            .doesNotContain("synthetic-sensitive-input", "synthetic-private-header");
        assertThat(jdbc.queryForObject("SELECT payload::text FROM notifications", String.class))
            .contains("example-image").doesNotContain("synthetic-sensitive-input", "synthetic-private-header");
    }

    @Test
    void aFullPageDoesNotDuplicateOrLoseTheRestOfAnOlderIncident() {
        int provider = resource("Example overflow");
        insert(1001, "2000-01-01 15:10Z", "retired-model", provider, "unknown_price", null);
        notices.publishPending();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM log_entry WHERE billing_notice_id IS NULL",
            Integer.class)).isEqualTo(1);
        notices.publishPending();
        assertThat(jdbc.queryForObject("SELECT count(DISTINCT billing_notice_id) FROM log_entry", Integer.class)).isOne();
        assertThat(jdbc.queryForObject("SELECT payload->>'request_count' FROM notifications", String.class)).isEqualTo("1001");
    }

    private int resource(String name) {
        return jdbc.queryForObject("""
            INSERT INTO providers(name, provider_type, base_url, auth_name, auth_format)
            VALUES (?, 'cloud', '', '', '') RETURNING id
            """, Integer.class, name);
    }

    private void insert(int rows, String at, String model, int provider, String issue, Long amount) {
        jdbc.update("""
            INSERT INTO log_entry(timestamp_request, timestamp_response, model_name, provider_id, result_status,
                                  settled_cost_micro_cents, cost_finalized, billing_issue, input_payload, headers)
            SELECT ?::timestamptz, ?::timestamptz, ?, ?, 'success', ?, true, ?,
                   '{"prompt":"synthetic-sensitive-input"}'::jsonb, '{"example":"synthetic-private-header"}'::jsonb
            FROM generate_series(1, ?)
            """, at, at, model, provider, amount, issue, rows);
    }
}
