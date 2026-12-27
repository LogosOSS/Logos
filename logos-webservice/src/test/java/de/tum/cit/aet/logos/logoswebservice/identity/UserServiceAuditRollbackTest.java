package de.tum.cit.aet.logos.logoswebservice.identity;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.doThrow;
import static org.mockito.Mockito.verify;

import java.util.ArrayList;
import java.util.List;
import java.util.Map;

import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.security.oauth2.jwt.JwtDecoder;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.context.bean.override.mockito.MockitoBean;
import org.testcontainers.containers.PostgreSQLContainer;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditLogService;
import de.tum.cit.aet.logos.logoswebservice.identity.dto.CreateUserRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.identity.service.UserService;

/**
 * An account whose role never reaches the trail keeps its privileges while the
 * audit log stays silent about them, and its email cannot be reused to try
 * again. The account and its audit entry therefore have to share one
 * transaction, which this checks against the database that holds both.
 */
@SpringBootTest
@Testcontainers
class UserServiceAuditRollbackTest {

    @Container
    @SuppressWarnings("resource")
    static PostgreSQLContainer<?> postgres = new PostgreSQLContainer<>("postgres:17")
            .withDatabaseName("logosdb")
            .withUsername("postgres")
            .withPassword("root");

    @DynamicPropertySource
    @SuppressWarnings("unused")
    static void configureProperties(DynamicPropertyRegistry registry) {
        registry.add("spring.datasource.url", postgres::getJdbcUrl);
        registry.add("spring.datasource.username", postgres::getUsername);
        registry.add("spring.datasource.password", postgres::getPassword);
        registry.add("spring.datasource.driver-class-name", () -> "org.postgresql.Driver");
        registry.add("spring.liquibase.enabled", () -> "true");
        registry.add("spring.liquibase.change-log", () -> "classpath:liquibase/changelog/master.xml");
        registry.add("spring.jpa.hibernate.ddl-auto", () -> "validate");
    }

    @MockitoBean
    JwtDecoder jwtDecoder;

    @MockitoBean
    AuditLogService audit;

    @Autowired
    UserService userService;

    @Autowired
    JdbcTemplate jdbc;

    private final List<String> touched = new ArrayList<>();

    @AfterEach
    void removeAccounts() {
        touched.forEach(email -> jdbc.update("DELETE FROM users WHERE email = ?", email));
        touched.clear();
    }

    private Map<String, Object> create(String prename, String name, String email, String role) {
        touched.add(email);
        return userService.createUser(new CreateUserRequestDTO(prename, name, email, role, null));
    }

    private int accountCount(String email) {
        Integer count = jdbc.queryForObject("SELECT COUNT(*) FROM users WHERE email = ?", Integer.class, email);
        return count == null ? -1 : count;
    }

    @Test
    void anAuditFailureRollsBackTheNewAccount() {
        doThrow(new IllegalStateException("audit insert failed")).when(audit)
            .record(any(), any(), any(), any(), any(), any());

        assertThatThrownBy(() -> create("Roll", "Back", "rollback@test.invalid", "logos_admin"))
            .isInstanceOf(IllegalStateException.class);

        assertThat(accountCount("rollback@test.invalid")).isZero();
    }

    @Test
    void aSuccessfulCreationCommitsTheAccountAndItsAuditEntry() {
        Map<String, Object> result = create("Com", "Mit", "committed@test.invalid", "app_admin");

        assertThat(result).containsEntry("role", "app_admin");
        verify(audit).record(eq("user.role_assigned"), eq("user"), any(), any(), any(), any());
        assertThat(accountCount("committed@test.invalid")).isEqualTo(1);
    }
}
