package de.tum.cit.aet.logos.logoswebservice.configuration.repository;

import java.util.List;
import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Modifying;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;
import org.springframework.transaction.annotation.Transactional;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.TeamProviderPermission;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.TeamProviderPermissionId;

public interface TeamProviderPermissionRepository
        extends JpaRepository<TeamProviderPermission, TeamProviderPermissionId> {

    List<TeamProviderPermission> findById_TeamId(Integer teamId);

    @Query(value = "SELECT provider_id FROM allowed_team_provider_grants WHERE team_id = :teamId ORDER BY provider_id",
        nativeQuery = true)
    List<Integer> findEffectiveProviderIds(@Param("teamId") int teamId);

    @Query(value = "SELECT all_local_providers FROM teams WHERE id = :teamId", nativeQuery = true)
    java.util.Optional<Boolean> findAllLocalProviders(@Param("teamId") int teamId);

    @Modifying
    @Query(value = "UPDATE teams SET all_local_providers = :enabled WHERE id = :teamId AND all_local_providers <> :enabled",
        nativeQuery = true)
    int setAllLocalProviders(@Param("teamId") int teamId, @Param("enabled") boolean enabled);

    /**
     * Acquires a transaction-scoped advisory lock on the given key, blocking
     * until any other holder's transaction commits or rolls back. Used to
     * serialize one team's provider-permission mutations (see
     * {@code PermissionService#teamProviderPermsLockKey}); released
     * automatically with the surrounding transaction.
     */
    @Query(value = "SELECT pg_advisory_xact_lock(:key)", nativeQuery = true)
    void lockTeamProviderPermissions(@Param("key") long key);

    @Transactional
    void deleteById_TeamId(Integer teamId);

    /**
     * Idempotent single-grant insert: adds this one team-provider row without
     * reading or replacing the team's other grants, so a concurrent permission
     * edit can neither be overwritten nor trigger the model-grant cascade.
     */
    @Transactional
    @Modifying
    @Query(value = """
        INSERT INTO team_provider_permissions (team_id, provider_id)
        VALUES (:teamId, :providerId)
        ON CONFLICT DO NOTHING
        """, nativeQuery = true)
    void grantIfAbsent(@Param("teamId") int teamId, @Param("providerId") int providerId);

    /**
     * Atomic single-grant removal (model access page): deletes exactly this
     * one team-provider row. Like grantIfAbsent it never reads or replaces the
     * team's other grants, so a concurrent permission edit cannot be undone by
     * a stale client snapshot. The model-grant cascade is applied by the
     * caller (PermissionService) in the same transaction.
     */
    @Transactional
    @Modifying
    @Query(value = """
        DELETE FROM team_provider_permissions
        WHERE team_id = :teamId AND provider_id = :providerId
        """, nativeQuery = true)
    void revoke(@Param("teamId") int teamId, @Param("providerId") int providerId);

    // The historical table name keeps existing opt-ins and exported permissions compatible.
    @Query(value = """
        SELECT a.provider_id FROM team_azure_model_auto_access a
        JOIN providers p ON p.id = a.provider_id
        WHERE a.team_id = :teamId AND p.provider_type = 'cloud' ORDER BY a.provider_id
        """, nativeQuery = true)
    List<Integer> findCloudAutoAccess(@Param("teamId") int teamId);

    /** One synced cloud deployment that the team defaults include without a model or alias grant. */
    interface AutoAllowedModelProjection {
        Integer getModelId();
        String getModelName();
        Integer getProviderId();
        String getProviderName();
    }

    /**
     * The deployments that automatic cloud access adds to the team defaults.
     * Follows the same sync evidence and provider eligibility as
     * {@code allowed_team_model_deployments}.
     */
    @Query(value = """
        SELECT sync.model_id AS modelId, m.name AS modelName, p.id AS providerId, p.name AS providerName
        FROM team_azure_model_auto_access preference
        JOIN allowed_team_provider_grants g
          ON g.team_id = preference.team_id AND g.provider_id = preference.provider_id
        JOIN synced_cloud_model_deployments sync ON sync.provider_id = preference.provider_id
        JOIN models m ON m.id = sync.model_id
        JOIN providers p ON p.id = sync.provider_id
        WHERE preference.team_id = :teamId
        ORDER BY m.name, p.name, p.id
        """, nativeQuery = true)
    List<AutoAllowedModelProjection> findAutoAllowedModels(@Param("teamId") int teamId);

    @Modifying
    @Query(value = """
        INSERT INTO team_azure_model_auto_access (team_id, provider_id)
        VALUES (:teamId, :providerId)
        ON CONFLICT DO NOTHING
        """, nativeQuery = true)
    int enableCloudAutoAccess(@Param("teamId") int teamId, @Param("providerId") int providerId);

    @Modifying
    @Query(value = """
        DELETE FROM team_azure_model_auto_access WHERE team_id = :teamId AND provider_id = :providerId
        """, nativeQuery = true)
    int disableCloudAutoAccess(@Param("teamId") int teamId, @Param("providerId") int providerId);
}
