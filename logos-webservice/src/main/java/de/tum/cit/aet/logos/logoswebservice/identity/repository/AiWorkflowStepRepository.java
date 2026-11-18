package de.tum.cit.aet.logos.logoswebservice.identity.repository;

import java.util.Collection;
import java.util.List;
import java.util.Optional;

import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Lock;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;

import jakarta.persistence.LockModeType;

import de.tum.cit.aet.logos.logoswebservice.identity.entity.AiWorkflowStep;

public interface AiWorkflowStepRepository extends JpaRepository<AiWorkflowStep, Integer> {
    List<AiWorkflowStep> findByWorkflowIdInOrderBySortOrderAscIdAsc(Collection<Integer> workflowIds);

    /** Same row of the given team, locked for the rest of the transaction (a review rewrites its SLO). */
    @Lock(LockModeType.PESSIMISTIC_WRITE)
    @Query("SELECT s FROM AiWorkflowStep s WHERE s.id = :id AND s.teamId = :teamId")
    Optional<AiWorkflowStep> lockByIdAndTeamId(@Param("id") Integer id, @Param("teamId") Integer teamId);
}
