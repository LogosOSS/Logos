package de.tum.cit.aet.logos.logoswebservice.identity.repository;

import java.util.List;
import java.util.Optional;
import java.util.UUID;

import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Lock;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;

import de.tum.cit.aet.logos.logoswebservice.identity.entity.User;
import jakarta.persistence.LockModeType;

public interface UserRepository extends JpaRepository<User, Integer> {

    List<User> findByIsActiveTrue();

    @Query("""
        SELECT DISTINCT u FROM User u
        JOIN TeamMember member ON member.id.userId = u.id
        JOIN TeamMember owner ON owner.id.teamId = member.id.teamId
        WHERE u.isActive = true
          AND owner.id.userId = :ownerId
          AND owner.isOwner = true
        """)
    List<User> findActiveUsersInTeamsOwnedBy(@Param("ownerId") Integer ownerId);

    /**
     * Locks the user row until the surrounding transaction ends. Role changes and
     * ownership grants both acquire this lock before their cross-entity check
     * (role vs. team ownership), so the two mutations serialize and cannot race
     * an app_developer into team ownership.
     */
    @Lock(LockModeType.PESSIMISTIC_WRITE)
    @Query("SELECT u FROM User u WHERE u.id = :id")
    Optional<User> findByIdForUpdate(@Param("id") Integer id);

    @Query("SELECT u FROM User u WHERE u.isActive = true AND u.role IN ('logos_admin', 'app_admin')")
    List<User> findAdmins();

    @Query("""
        SELECT DISTINCT u FROM User u
        JOIN TeamMember member ON member.id.userId = u.id
        JOIN TeamMember owner ON owner.id.teamId = member.id.teamId
        WHERE u.isActive = true
          AND u.role IN ('logos_admin', 'app_admin')
          AND owner.id.userId = :ownerId
          AND owner.isOwner = true
        """)
    List<User> findActiveAdminsInTeamsOwnedBy(@Param("ownerId") Integer ownerId);

    boolean existsByUsername(String username);

    boolean existsByEmailIgnoreCase(String email);

    Optional<User> findByEmailIgnoreCase(String email);

    Optional<User> findFirstByEmailIgnoreCase(String email);

    Optional<User> findByKeycloakId(UUID keycloakId);

    @Lock(LockModeType.PESSIMISTIC_WRITE)
    @Query("SELECT u FROM User u WHERE u.keycloakId = :subject")
    Optional<User> findByKeycloakIdForUpdate(@Param("subject") UUID subject);

    @Lock(LockModeType.PESSIMISTIC_WRITE)
    @Query("SELECT u FROM User u WHERE lower(u.email) = lower(:email)")
    Optional<User> findByEmailForUpdate(@Param("email") String email);

    Optional<User> findByUsername(String username);

    List<User> findByKeycloakIdIsNotNull();

    @Query("""
        SELECT u FROM User u
        WHERE u.id = (
            SELECT ak.userId FROM ApiKey ak
            WHERE ak.keyValue = :keyValue AND ak.isActive = true
        )
        """)
    Optional<User> findByActiveApiKeyValue(@Param("keyValue") String keyValue);
}
