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
import de.tum.cit.aet.logos.logoswebservice.gateway.GatewayCloudAccounting;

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
    @Autowired GatewayCloudAccounting gateway;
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
        assertThat(body).isEqualTo("$0.02 estimated for 2 requests.");
        assertThat(jdbc.queryForObject("SELECT payload::text FROM notifications WHERE payload->>'request_count' = '2'",
            String.class)).contains("example-model", "Example West", "2001-02-01T10:00", "2001-02-01T11:00",
                "fallback_missing_usage");

        // A later batch settlement in the same historical hour extends the existing notice.
        insert(1, "2001-02-01 10:11Z", "example-model", first, "fallback_missing_usage", 1_000_000L);
        insert(1, "2001-02-01 10:12Z", "example-model", first, "unknown_price", null);
        notices.publishPending();
        notices.publishPending();
        assertThat(inbox.listMine(1, "logos_admin", List.of(), false, page).getTotalElements()).isEqualTo(6);
        assertThat(jdbc.queryForObject("SELECT body FROM notifications WHERE payload->>'request_count' = '3'",
            String.class)).isEqualTo("$0.03 estimated for 3 requests.");
        assertThat(jdbc.queryForObject("""
            SELECT payload->>'request_count' FROM notifications
            WHERE type = 'cloud_billing_unknown' AND NOT (payload ? 'fallback_micro_cents')
            """, String.class)).isEqualTo("2");
        assertThat(jdbc.queryForObject("""
            SELECT count(*) FROM log_entry WHERE classification_statistics #>> '{billing,issue}' IS NULL
              AND classification_statistics #>> '{billing,notice_id}' IS NOT NULL
            """, Integer.class)).isZero();
        assertThat(jdbc.queryForObject("""
            SELECT bool_and(NOT (payload ? 'input_payload') AND NOT (payload ? 'headers')) FROM notifications
            """, Boolean.class)).isTrue();
    }

    @Test
    void unknownToolChargesNameTheImageModelAndKeepTheSourceRequestPrivate() {
        int provider = resource("Example region");
        int image = jdbc.queryForObject("INSERT INTO models(name) VALUES ('example-image') RETURNING id", Integer.class);
        int chat = jdbc.queryForObject("INSERT INTO models(name) VALUES ('example-chat') RETURNING id", Integer.class);
        insert(1, "2001-02-01 10:00Z", "example-chat", provider, "unknown_price", null);
        jdbc.update("UPDATE log_entry SET model_id = ? WHERE provider_id = ?", chat, provider);
        jdbc.update("""
            UPDATE log_entry SET classification_statistics = logos_merge_billing_metadata(classification_statistics,
                jsonb_build_object('image_tool', jsonb_build_object('model_id', ?::integer, 'quantities', '{}'::jsonb)))
            WHERE provider_id = ?
            """, image, provider);
        notices.publishPending();
        assertThat(jdbc.queryForObject("SELECT body FROM notifications", String.class))
            .isEqualTo("Cost unavailable for 1 request.");
        assertThat(jdbc.queryForObject("SELECT title FROM notifications", String.class))
            .isEqualTo("No charge could be calculated");
        assertThat(jdbc.queryForMap("SELECT (payload->>'model_id')::integer AS chat, (payload->>'image_model_id')::integer AS image FROM notifications"))
            .containsEntry("chat", chat).containsEntry("image", image);
        assertThat(jdbc.queryForObject("SELECT payload::text FROM notifications", String.class))
            .contains("example-chat", "example-image", "Example region").doesNotContain("synthetic-sensitive-input", "synthetic-private-header");
    }

    @Test
    void nonnumericNoticeLinksAndOutOfRangeImageModelIdsDoNotBlockDeliveryOrResolution() {
        int provider = resource("Example region");
        insert(1, "2001-02-01 10:00Z", "example-chat", provider, "unknown_price", null);
        jdbc.update("""
            UPDATE log_entry SET classification_statistics = logos_merge_billing_metadata(
                classification_statistics, '{"image_tool":{"model_id":"999999999999999999999"}}'::jsonb)
            WHERE provider_id = ?
            """, provider);
        notices.publishPending();
        assertThat(jdbc.queryForObject("SELECT payload->>'image_model' FROM notifications", String.class))
            .isEqualTo("Unknown image model");
        jdbc.update("""
            UPDATE log_entry SET settled_cost_micro_cents = 0, classification_statistics =
                logos_merge_billing_metadata(classification_statistics, '{"issue":null}'::jsonb)
            WHERE provider_id = ?
            """, provider);
        insert(1, "2001-02-01 11:00Z", "other-request", provider, null, null);
        jdbc.update("""
            UPDATE log_entry SET classification_statistics = '{"billing":{"notice_id":"old-label"}}'::jsonb
            WHERE model_name = 'other-request'
            """);
        notices.publishPending();
        assertThat(inbox.listMine(505, "logos_admin", List.of(), false, PageRequest.of(0, 10)).getContent())
            .singleElement().matches(item -> item.read());
    }

    @Test
    void aFullPageDoesNotDuplicateOrLoseTheRestOfAnOlderIncident() {
        int provider = resource("Example overflow");
        insert(1001, "2000-01-01 15:10Z", "retired-model", provider, "unknown_price", null);
        notices.publishPending();
        assertThat(jdbc.queryForObject("SELECT count(*) FROM log_entry WHERE classification_statistics #>> '{billing,notice_id}' IS NULL",
            Integer.class)).isEqualTo(1);
        notices.publishPending();
        assertThat(jdbc.queryForObject("SELECT count(DISTINCT (classification_statistics #>> '{billing,notice_id}')) FROM log_entry", Integer.class)).isOne();
        assertThat(jdbc.queryForObject("SELECT payload->>'request_count' FROM notifications", String.class)).isEqualTo("1001");
    }

    @Test
    void closesForAllRecipientsOnlyAfterEveryLinkedChargeIsActuallyCorrected() {
        int provider = resource("Example reconciled");
        int model = jdbc.queryForObject("INSERT INTO models(name) VALUES ('example-priced') RETURNING id", Integer.class);
        int reader = jdbc.queryForObject("""
            INSERT INTO users(username, prename, name, role) VALUES ('example-reader', 'Example', 'Reader', 'logos_admin')
            RETURNING id
            """, Integer.class);
        insert(2, "2001-02-01 10:05Z", "example-priced", provider, "fallback_missing_price", 1_000_000L);
        var ids = jdbc.queryForList("SELECT id FROM log_entry WHERE provider_id = ? ORDER BY id", Integer.class, provider);
        jdbc.update("UPDATE log_entry SET model_id = ?, request_id = 'gw-example-' || id WHERE provider_id = ?", model, provider);
        jdbc.update("""
            INSERT INTO token_types(name, description) VALUES ('prompt_tokens', 'Prompt tokens') ON CONFLICT(name) DO NOTHING
            """);
        assertThat(jdbc.update("""
            INSERT INTO usage_tokens(log_entry_id, type_id, token_count)
            SELECT le.id, tt.id, 1000 FROM log_entry le CROSS JOIN token_types tt
            WHERE le.provider_id = ? AND tt.name = 'prompt_tokens'
            """, provider)).isEqualTo(2);
        insert(1, "2001-02-01 12:00Z", "other-incident", provider, "unknown_price", null);
        notices.publishPending();
        long noticeId = jdbc.queryForObject("SELECT (classification_statistics #>> '{billing,notice_id}')::bigint FROM log_entry WHERE id = ?", Long.class, ids.getFirst());
        var page = PageRequest.of(0, 10);
        assertThat(inbox.markRead(reader, "logos_admin", List.of(), noticeId)).isTrue();
        assertThat(inbox.unreadCount(reader, "logos_admin", List.of())).isOne();
        assertThat(inbox.unreadCount(999, "logos_admin", List.of())).isEqualTo(2);

        // A newly available historic tariff is not a correction of a finalized charge.
        jdbc.update("""
            INSERT INTO token_prices(model_id, provider_id, type_id, price_per_k_unit, valid_from)
            SELECT ?, ?, id, 100, '2000-01-01' FROM token_types WHERE name = 'billed_input_uncached'
            """, model, provider);
        notices.publishPending();
        assertThat(jdbc.queryForObject("SELECT settled_cost_micro_cents FROM log_entry WHERE id = ?", Long.class, ids.getFirst()))
            .isEqualTo(1_000_000L);
        assertThat(inbox.unreadCount(999, "logos_admin", List.of())).isEqualTo(2);

        jdbc.update("UPDATE log_entry SET cost_finalized = FALSE WHERE id = ?", ids.getFirst());
        assertThat(gateway.finalizeUnsettled()).isOne();
        notices.publishPending();
        assertThat(inbox.unreadCount(999, "logos_admin", List.of())).isEqualTo(2);
        // An intermediate snapshot with a missing marker must not close the still-unpriced request.
        jdbc.update("""
            UPDATE log_entry SET cost_finalized = FALSE, settled_cost_micro_cents = NULL,
                classification_statistics = logos_merge_billing_metadata(classification_statistics, '{"issue":null}'::jsonb)
            WHERE id = ?
            """,
            ids.getLast());
        notices.publishPending();
        assertThat(inbox.unreadCount(999, "logos_admin", List.of())).isEqualTo(2);
        assertThat(gateway.finalizeUnsettled()).isOne();
        notices.publishPending();
        notices.publishPending();
        assertThat(jdbc.queryForList("SELECT settled_cost_micro_cents FROM log_entry WHERE model_id = ?", Long.class, model))
            .containsExactly(100L, 100L);
        assertThat(inbox.unreadCount(999, "logos_admin", List.of())).isOne();
        assertThat(inbox.listMine(999, "logos_admin", List.of(), true, page).getTotalElements()).isOne();
        assertThat(inbox.listMine(999, "logos_admin", List.of(), false, page).getContent())
            .filteredOn(n -> n.id() == noticeId).singleElement().matches(n -> n.read());
        assertThat(jdbc.queryForObject("SELECT count(*) FROM notification_reads WHERE notification_id = ?", Integer.class, noticeId))
            .isOne();

        // A late settlement in the original hour starts a new unread incident, also for the original reader.
        insert(1, "2001-02-01 10:20Z", "example-priced", provider, "fallback_missing_price", 1_000_000L);
        notices.publishPending();
        assertThat(inbox.unreadCount(reader, "logos_admin", List.of())).isEqualTo(2);
        assertThat(inbox.unreadCount(999, "logos_admin", List.of())).isEqualTo(2);
        assertThat(inbox.listMine(reader, "logos_admin", List.of(), false, page).getTotalElements()).isEqualTo(3);
    }

    @Test
    void changedSettlementReasonClosesOnlyTheOldIncidentAndStartsANewDelivery() {
        int provider = resource("Example corrected");
        insert(1, "2001-02-01 10:05Z", "example-retired", provider, "unknown_price", null);
        notices.publishPending();
        long first = jdbc.queryForObject("SELECT (classification_statistics #>> '{billing,notice_id}')::bigint FROM log_entry WHERE provider_id = ?", Long.class, provider);
        jdbc.update("""
            UPDATE log_entry SET settled_cost_micro_cents = 1000000, classification_statistics =
                logos_merge_billing_metadata(classification_statistics, '{"issue":"fallback_missing_usage"}'::jsonb)
            WHERE provider_id = ?
            """, provider);
        notices.publishPending();
        var page = inbox.listMine(505, "logos_admin", List.of(), false, PageRequest.of(0, 10));
        assertThat(page.getContent()).filteredOn(n -> n.id() == first).singleElement().matches(n -> n.read());
        assertThat(page.getContent()).filteredOn(n -> !n.read()).singleElement()
            .matches(n -> n.type().equals("cloud_billing_fallback") && n.id() != first);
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
                                  settled_cost_micro_cents, cost_finalized, classification_statistics, input_payload, headers)
            SELECT ?::timestamptz, ?::timestamptz, ?, ?, 'success', ?, true,
                   jsonb_build_object('billing', jsonb_strip_nulls(jsonb_build_object('issue', ?::text))),
                   '{"prompt":"synthetic-sensitive-input"}'::jsonb, '{"example":"synthetic-private-header"}'::jsonb
            FROM generate_series(1, ?)
            """, at, at, model, provider, amount, issue, rows);
    }
}
