package de.tum.cit.aet.logos.logoswebservice.configuration.repository;

import java.util.Optional;

import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Modifying;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;

import de.tum.cit.aet.logos.logoswebservice.configuration.entity.RequestedModelVote;

public interface RequestedModelVoteRepository extends JpaRepository<RequestedModelVote, Integer> {

    Optional<RequestedModelVote> findByRequestedModelIdAndUserId(Integer requestedModelId, Integer userId);

    boolean existsByRequestedModelIdAndUserId(Integer requestedModelId, Integer userId);

    long countByRequestedModelId(Integer requestedModelId);

    /** Remove every vote for a requested model, e.g. once the model is served. */
    @Modifying
    @Query("DELETE FROM RequestedModelVote v WHERE v.requestedModelId = :requestedModelId")
    int deleteByRequestedModelId(@Param("requestedModelId") Integer requestedModelId);
}
