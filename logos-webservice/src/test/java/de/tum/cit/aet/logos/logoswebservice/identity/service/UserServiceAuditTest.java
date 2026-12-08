package de.tum.cit.aet.logos.logoswebservice.identity.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.mockito.ArgumentMatchers.any;
import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.ArgumentMatchers.isNull;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import java.lang.reflect.Method;
import java.util.List;
import java.util.Map;
import java.util.Optional;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.mockito.ArgumentCaptor;
import org.springframework.test.util.ReflectionTestUtils;
import org.springframework.transaction.annotation.AnnotationTransactionAttributeSource;
import org.springframework.transaction.support.TransactionTemplate;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditLogService;
import de.tum.cit.aet.logos.logoswebservice.common.ConflictException;
import de.tum.cit.aet.logos.logoswebservice.identity.dto.CreateUserRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.User;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.TeamRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.UserRepository;

/**
 * The role decides what an account may administer, so both the role an
 * account is created with and every later change of it are audited.
 */
class UserServiceAuditTest {

    private UserRepository users;
    private TeamRepository teams;
    private TeamService teamService;
    private AuditLogService audit;
    private UserService service;

    @BeforeEach
    void setUp() {
        users = mock(UserRepository.class);
        teams = mock(TeamRepository.class);
        teamService = mock(TeamService.class);
        audit = mock(AuditLogService.class);
        service = new UserService(users, teams, teamService, audit, mock(TransactionTemplate.class));
    }

    private static User user(int id, String username, String role) {
        User user = new User();
        ReflectionTestUtils.setField(user, "id", id);
        user.setUsername(username);
        user.setPrename("Alice");
        user.setName("Admin");
        user.setRole(role);
        return user;
    }

    @Test
    @SuppressWarnings("unchecked")
    void changingAPlatformRoleIsAudited() {
        User user = user(7, "alice", "app_admin");
        when(users.findByIdForUpdate(7)).thenReturn(Optional.of(user));
        when(users.save(user)).thenReturn(user);
        when(teams.findTeamsForUser(7)).thenReturn(List.of());

        service.updateRole(7, "logos_admin");

        assertThat(user.getRole()).isEqualTo("logos_admin");
        ArgumentCaptor<Object> targetId = ArgumentCaptor.forClass(Object.class);
        ArgumentCaptor<Map<String, Object>> before = ArgumentCaptor.forClass(Map.class);
        ArgumentCaptor<Map<String, Object>> after = ArgumentCaptor.forClass(Map.class);
        verify(audit).record(eq("user.role_changed"), eq("user"), targetId.capture(), isNull(),
            before.capture(), after.capture());
        assertThat(targetId.getValue()).isEqualTo(7);
        assertThat(before.getValue()).containsEntry("role", "app_admin");
        assertThat(after.getValue()).containsEntry("role", "logos_admin");
    }

    @Test
    void aRefusedDemotionLeavesNoTrace() {
        User user = user(7, "alice", "logos_admin");
        when(users.findByIdForUpdate(7)).thenReturn(Optional.of(user));
        when(teamService.ownsAnyTeam(7)).thenReturn(true);

        assertThatThrownBy(() -> service.updateRole(7, "app_developer"))
            .isInstanceOf(ConflictException.class);

        assertThat(user.getRole()).isEqualTo("logos_admin");
        verify(audit, never()).record(anyString(), anyString(), any(), any(), any(), any());
    }

    @Test
    @SuppressWarnings("unchecked")
    void creatingAnAccountAuditsTheRoleItIsGiven() {
        when(users.save(any(User.class))).thenAnswer(invocation -> {
            User saved = invocation.getArgument(0);
            ReflectionTestUtils.setField(saved, "id", 42);
            return saved;
        });
        when(teams.findTeamsForUser(42)).thenReturn(List.of());

        Map<String, Object> result = service.createUser(
            new CreateUserRequestDTO("Alice", "Admin", "alice@example.com", "logos_admin", null));

        assertThat(result).containsEntry("role", "logos_admin");
        ArgumentCaptor<Object> targetId = ArgumentCaptor.forClass(Object.class);
        ArgumentCaptor<Map<String, Object>> before = ArgumentCaptor.forClass(Map.class);
        ArgumentCaptor<Map<String, Object>> after = ArgumentCaptor.forClass(Map.class);
        verify(audit).record(eq("user.role_assigned"), eq("user"), targetId.capture(), isNull(),
            before.capture(), after.capture());
        assertThat(targetId.getValue()).isEqualTo(42);
        assertThat(before.getValue()).isEmpty();
        assertThat(after.getValue()).containsEntry("role", "logos_admin");
    }

    @Test
    void accountCreationCarriesATransactionAttribute() throws Exception {
        Method createUser = UserService.class.getMethod("createUser", CreateUserRequestDTO.class);

        // The rollback itself is covered against a real database in
        // UserServiceAuditRollbackTest; this keeps the transaction boundary from
        // being dropped silently, which no mock can observe.
        assertThat(new AnnotationTransactionAttributeSource()
            .getTransactionAttribute(createUser, UserService.class))
            .isNotNull();
    }
}
