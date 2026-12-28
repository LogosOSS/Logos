package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.awaitility.Awaitility.await;

import java.time.Duration;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.context.annotation.Import;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.springframework.test.context.jdbc.Sql;
import org.springframework.transaction.support.TransactionTemplate;

import de.tum.cit.aet.logos.logoswebservice.TestContainersConfig;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.ModelCapabilitiesRepository;

@SpringBootTest(properties = {
    "spring.liquibase.enabled=true",
    "spring.liquibase.change-log=classpath:liquibase/changelog/master.xml"
})
@Import(TestContainersConfig.class)
@Sql(statements = """
    INSERT INTO models (id, name, weight_latency, weight_accuracy, weight_cost, weight_quality, tags, description)
    VALUES (5603, 'sample-chat', 0, 0, 0, 0, '', '');
    """)
@Sql(statements = "DELETE FROM models WHERE id = 5603", executionPhase = Sql.ExecutionPhase.AFTER_TEST_METHOD)
class ModelCapabilitiesPersistenceServiceTest {

    @MockitoBean JwtDecoder jwtDecoder;
    @Autowired ModelCapabilitiesPersistenceService service;
    @Autowired ModelCapabilitiesRepository repository;
    @Autowired TransactionTemplate transactions;
    @Autowired JdbcTemplate jdbc;

    @Test
    void overlappingFirstRefreshesBothCommitAndKeepTheLastSnapshot() throws Exception {
        try (var executor = Executors.newSingleThreadExecutor()) {
            var second = transactions.execute(tx -> {
                service.updateModelCapabilities(5603, true, false, true, 8192);
                var pending = executor.submit(() -> service.updateModelCapabilities(5603, false, true, false, null));

                // Hold the first insert open until PostgreSQL sees the competing writer waiting for it.
                await().pollInSameThread().atMost(Duration.ofSeconds(10)).until(() -> jdbc.queryForObject("""
                    SELECT EXISTS (SELECT FROM pg_locks
                        WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))
                    """, Boolean.class));
                return pending;
            });
            second.get(10, TimeUnit.SECONDS);
        }

        var saved = repository.findByModelId(5603).orElseThrow();
        assertThat(saved.getSupportsFunctionCalling()).isFalse();
        assertThat(saved.getSupportsVision()).isTrue();
        assertThat(saved.getSupportsReasoning()).isFalse();
        assertThat(saved.getMaxInputTokens()).isNull();
    }

    @Test
    void refreshingAnExistingModelPreservesItsRowAndReplacesTheWindow() {
        service.updateModelCapabilities(5603, true, false, true, null);
        var original = repository.findByModelId(5603).orElseThrow();

        service.updateModelCapabilities(5603, true, false, true, 16384);

        var saved = repository.findByModelId(5603).orElseThrow();
        assertThat(saved.getId()).isEqualTo(original.getId());
        assertThat(saved.getSupportsFunctionCalling()).isTrue();
        assertThat(saved.getSupportsVision()).isFalse();
        assertThat(saved.getSupportsReasoning()).isTrue();
        assertThat(saved.getMaxInputTokens()).isEqualTo(16384);
    }

    @Test
    void identicalRefreshDoesNotRewriteTheRow() {
        String version = "SELECT xmin::text FROM model_capabilities WHERE model_id = 5603";
        service.updateModelCapabilities(5603, true, true, false, null);
        String initial = jdbc.queryForObject(version, String.class);

        service.updateModelCapabilities(5603, true, true, false, null);

        assertThat(jdbc.queryForObject(version, String.class)).isEqualTo(initial);
    }
}
