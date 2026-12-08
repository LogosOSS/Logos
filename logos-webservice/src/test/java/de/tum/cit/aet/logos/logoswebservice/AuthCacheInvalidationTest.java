package de.tum.cit.aet.logos.logoswebservice;

import static org.assertj.core.api.Assertions.assertThat;

import java.sql.SQLException;
import java.util.List;
import liquibase.Contexts;
import liquibase.LabelExpression;
import liquibase.Liquibase;
import liquibase.database.jvm.JdbcConnection;
import liquibase.resource.ClassLoaderResourceAccessor;
import org.junit.jupiter.api.Test;
import org.postgresql.PGConnection;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;

@Testcontainers
class AuthCacheInvalidationTest {
    @Container
    @SuppressWarnings("resource")
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>("postgres:17.12-trixie")
            .withDatabaseName("logosdb").withUsername("postgres");

    @Test
    void committedAuthChangesBroadcastAnEmptyNotificationToEveryListener() throws Exception {
        try (var connection = postgres.createConnection("");
                var resources = new ClassLoaderResourceAccessor();
                var liquibase = new Liquibase("liquibase/changelog/master.xml", resources, new JdbcConnection(connection))) {
            liquibase.update(new Contexts(), new LabelExpression());
        }
        try (var writer = postgres.createConnection("");
                var first = postgres.createConnection("");
                var second = postgres.createConnection("");
                var changes = writer.createStatement();
                var listen1 = first.createStatement();
                var listen2 = second.createStatement()) {
            var listeners = List.of(first.unwrap(PGConnection.class), second.unwrap(PGConnection.class));
            listen1.execute("LISTEN logos_auth_cache_changed");
            listen2.execute("LISTEN logos_auth_cache_changed");
            writer.setAutoCommit(false);
            changes.execute("INSERT INTO teams (id, name) VALUES (-1, 'synthetic team')");
            changes.execute("INSERT INTO users (id, username) VALUES (-1, 'synthetic-owner')");
            changes.execute("""
                    INSERT INTO api_keys (id, key_value, name, team_id, user_id)
                    VALUES (-1, 'synthetic-key', 'test', -1, -1)
                    """);
            changes.execute("UPDATE api_keys SET environment = 'synthetic' WHERE id = -1");
            for (var listener : listeners) {
                assertThat(listener.getNotifications()).isNullOrEmpty();
            }
            writer.commit();
            assertBroadcast(listeners);

            changes.execute("UPDATE api_keys SET is_active = false WHERE id = -1");
            writer.rollback();
            changes.execute("UPDATE users SET role = role, last_synced_at = now() WHERE id = -1");
            changes.execute("UPDATE teams SET priority = priority, name = 'renamed' WHERE id = -1");
            changes.execute("UPDATE api_keys SET settings = settings WHERE id = -1");
            changes.execute("INSERT INTO log_entry (timestamp_request, api_key_id) VALUES (now(), -1)");
            writer.commit();
            for (var listener : listeners) {
                assertThat(listener.getNotifications(100)).isNullOrEmpty();
            }

            for (var update : List.of(
                    "UPDATE api_keys SET key_value = 'synthetic-rotated' WHERE id = -1",
                    "UPDATE api_keys SET is_active = false WHERE id = -1",
                    "UPDATE api_keys SET settings = '{\"rpm_limit\":3}' WHERE id = -1",
                    "UPDATE users SET role = 'app_admin' WHERE id = -1",
                    "UPDATE teams SET priority = 2 WHERE id = -1",
                    "UPDATE teams SET default_cloud_rpm_limit = 17 WHERE id = -1",
                    "UPDATE teams SET default_cloud_tpm_limit = 103 WHERE id = -1",
                    "UPDATE teams SET default_local_rpm_limit = 19 WHERE id = -1",
                    "UPDATE teams SET default_local_tpm_limit = 107 WHERE id = -1",
                    "DELETE FROM api_keys WHERE id = -1",
                    "TRUNCATE api_keys CASCADE")) {
                changes.execute(update);
                writer.commit();
                assertBroadcast(listeners);
            }
        }
    }

    private static void assertBroadcast(List<PGConnection> listeners) throws SQLException {
        for (var listener : listeners) {
            assertThat(listener.getNotifications(2000)).singleElement().satisfies(notification -> {
                assertThat(notification.getName()).isEqualTo("logos_auth_cache_changed");
                assertThat(notification.getParameter()).isEmpty();
            });
        }
    }
}
