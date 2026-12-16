package de.tum.cit.aet.logos.logoswebservice.configuration.repository;

import java.util.List;
import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Modifying;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;
import org.springframework.transaction.annotation.Transactional;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ApiKeyProviderPermission;
import de.tum.cit.aet.logos.logoswebservice.configuration.entity.ApiKeyProviderPermissionId;

public interface ApiKeyProviderPermissionRepository
        extends JpaRepository<ApiKeyProviderPermission, ApiKeyProviderPermissionId> {

    List<ApiKeyProviderPermission> findById_ApiKeyId(Integer apiKeyId);

    @Query(value = "SELECT all_local_providers FROM api_keys WHERE id = :keyId AND internal_service IS NULL",
           nativeQuery = true)
    java.util.Optional<Boolean> findAllLocalProviders(@Param("keyId") int keyId);

    @Modifying
    @Query(value = "UPDATE api_keys SET all_local_providers = :enabled WHERE id = :keyId AND internal_service IS NULL",
           nativeQuery = true)
    void setAllLocalProviders(@Param("keyId") int keyId, @Param("enabled") boolean enabled);

    @Transactional
    void deleteById_ApiKeyId(Integer apiKeyId);

    /**
     * Transaction-scoped advisory lock serializing one API key's permission
     * mutations (key from {@code PermissionService#apiKeyPermsLockKey});
     * released automatically with the surrounding transaction.
     */
    @Query(value = "SELECT pg_advisory_xact_lock(:key)", nativeQuery = true)
    void lockApiKeyPermissions(@Param("key") long key);
}
