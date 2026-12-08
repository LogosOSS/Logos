package de.tum.cit.aet.logos.logoswebservice.identity.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.mockito.ArgumentMatchers.eq;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import java.util.Map;
import java.util.Optional;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.mockito.ArgumentCaptor;

import de.tum.cit.aet.logos.logoswebservice.audit.AuditLogService;
import de.tum.cit.aet.logos.logoswebservice.configuration.repository.TeamModelPermissionRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.dto.UpdateTeamMemberRequestDTO;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.TeamMember;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.TeamMemberId;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.User;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.ApiKeyRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.TeamMemberRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.TeamRepository;
import de.tum.cit.aet.logos.logoswebservice.identity.repository.UserRepository;
import de.tum.cit.aet.logos.logoswebservice.operations.repository.TeamBudgetRepository;

/**
 * Ownership is the role a member holds inside a team: it decides who may
 * change that team's budget, keys and permissions, so granting or taking it
 * away is audited.
 */
class TeamServiceAuditTest {

    private TeamMemberRepository members;
    private UserRepository users;
    private AuditLogService audit;
    private TeamService service;

    @BeforeEach
    void setUp() {
        members = mock(TeamMemberRepository.class);
        users = mock(UserRepository.class);
        audit = mock(AuditLogService.class);
        service = new TeamService(mock(TeamRepository.class), members, users,
            mock(TeamBudgetRepository.class), mock(TeamModelPermissionRepository.class),
            mock(ApiKeyRepository.class), mock(TeamMembershipService.class), audit);
    }

    @Test
    @SuppressWarnings("unchecked")
    void makingAMemberAnOwnerIsAudited() {
        TeamMember member = new TeamMember();
        member.setId(new TeamMemberId(7, 3));
        member.setIsOwner(false);
        when(members.findById(new TeamMemberId(7, 3))).thenReturn(Optional.of(member));
        User owner = new User();
        owner.setUsername("alice");
        owner.setRole("app_admin");
        when(users.findByIdForUpdate(7)).thenReturn(Optional.of(owner));

        assertThat(service.updateMember(3, 7, new UpdateTeamMemberRequestDTO(true))).isTrue();

        ArgumentCaptor<Map<String, Object>> before = ArgumentCaptor.forClass(Map.class);
        ArgumentCaptor<Map<String, Object>> after = ArgumentCaptor.forClass(Map.class);
        verify(audit).record(eq("team.member_updated"), eq("team_member"), eq("3/7"), eq(3),
            before.capture(), after.capture());
        assertThat(before.getValue()).containsEntry("is_owner", false);
        assertThat(after.getValue()).containsEntry("is_owner", true);
        assertThat(member.getIsOwner()).isTrue();
    }
}
