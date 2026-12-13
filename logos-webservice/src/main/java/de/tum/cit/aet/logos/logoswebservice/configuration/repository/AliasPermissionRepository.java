package de.tum.cit.aet.logos.logoswebservice.configuration.repository;

import java.util.List;
import java.util.Optional;

import org.springframework.data.jpa.repository.Modifying;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.Repository;
import org.springframework.data.repository.query.Param;

import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ModelAlias;

/**
 * Team and API key grants on a model alias. A grant gives access to the model
 * that currently carries the alias; the deployment views apply privacy scope,
 * provider grants and reserved providers on top. Single-row writes only, so a
 * concurrent edit of another grant is never replaced. The permission audit
 * triggers record every change.
 */
public interface AliasPermissionRepository extends Repository<ModelAlias, Integer> {

    /** Every alias with its current target model, by alias name. */
    @Query(value = """
        SELECT a.id AS alias_id, a.alias, m.id AS model_id, m.name AS model_name
        FROM model_aliases a
        JOIN models m ON m.id = a.model_id
        ORDER BY LOWER(a.alias), a.id
        """, nativeQuery = true)
    List<AliasTargetProjection> findAliasTargets();

    /** Every alias with its target and the number of team and key grants. */
    @Query(value = """
        SELECT a.id AS alias_id, a.alias, m.id AS model_id, m.name AS model_name,
               (SELECT COUNT(*) FROM team_alias_permissions g WHERE g.alias_id = a.id) AS team_grants,
               (SELECT COUNT(*) FROM api_key_alias_permissions g WHERE g.alias_id = a.id) AS key_grants
        FROM model_aliases a
        JOIN models m ON m.id = a.model_id
        ORDER BY LOWER(a.alias), a.id
        """, nativeQuery = true)
    List<AliasGrantCountProjection> findAliasesWithGrantCounts();

    @Query(value = "SELECT model_id FROM model_aliases WHERE id = :aliasId", nativeQuery = true)
    Optional<Integer> findTargetModelId(@Param("aliasId") int aliasId);

    @Query(value = "SELECT alias_id FROM team_alias_permissions WHERE team_id = :teamId ORDER BY alias_id",
        nativeQuery = true)
    List<Integer> findTeamAliasIds(@Param("teamId") int teamId);

    @Query(value = "SELECT alias_id FROM api_key_alias_permissions WHERE api_key_id = :keyId ORDER BY alias_id",
        nativeQuery = true)
    List<Integer> findKeyAliasIds(@Param("keyId") int keyId);

    @Modifying
    @Query(value = """
        INSERT INTO team_alias_permissions (team_id, alias_id) VALUES (:teamId, :aliasId)
        ON CONFLICT DO NOTHING
        """, nativeQuery = true)
    int grantTeam(@Param("teamId") int teamId, @Param("aliasId") int aliasId);

    @Modifying
    @Query(value = "DELETE FROM team_alias_permissions WHERE team_id = :teamId AND alias_id = :aliasId",
        nativeQuery = true)
    int revokeTeam(@Param("teamId") int teamId, @Param("aliasId") int aliasId);

    @Modifying
    @Query(value = """
        INSERT INTO api_key_alias_permissions (api_key_id, alias_id) VALUES (:keyId, :aliasId)
        ON CONFLICT DO NOTHING
        """, nativeQuery = true)
    int grantKey(@Param("keyId") int keyId, @Param("aliasId") int aliasId);

    @Modifying
    @Query(value = "DELETE FROM api_key_alias_permissions WHERE api_key_id = :keyId AND alias_id = :aliasId",
        nativeQuery = true)
    int revokeKey(@Param("keyId") int keyId, @Param("aliasId") int aliasId);

    /** Granted aliases that currently point at the model, per team. */
    @Query(value = """
        SELECT g.team_id AS owner_id, a.alias
        FROM team_alias_permissions g
        JOIN model_aliases a ON a.id = g.alias_id
        WHERE a.model_id = :modelId
        ORDER BY g.team_id, LOWER(a.alias)
        """, nativeQuery = true)
    List<AliasGrantOwnerProjection> findTeamAliasGrantsForModel(@Param("modelId") int modelId);

    /** Granted aliases that currently point at the model, per API key. */
    @Query(value = """
        SELECT g.api_key_id AS owner_id, a.alias
        FROM api_key_alias_permissions g
        JOIN model_aliases a ON a.id = g.alias_id
        WHERE a.model_id = :modelId
        ORDER BY g.api_key_id, LOWER(a.alias)
        """, nativeQuery = true)
    List<AliasGrantOwnerProjection> findKeyAliasGrantsForModel(@Param("modelId") int modelId);

    interface AliasTargetProjection {
        Integer getAliasId();
        String getAlias();
        Integer getModelId();
        String getModelName();
    }

    interface AliasGrantCountProjection extends AliasTargetProjection {
        Long getTeamGrants();
        Long getKeyGrants();
    }

    interface AliasGrantOwnerProjection {
        Integer getOwnerId();
        String getAlias();
    }
}
