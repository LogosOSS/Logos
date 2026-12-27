package de.tum.cit.aet.logos.logoswebservice.notifications.repository;

import java.util.Collection;
import java.util.List;
import java.util.Optional;

import org.springframework.data.domain.Page;
import org.springframework.data.domain.Pageable;
import org.springframework.data.jpa.repository.JpaRepository;
import org.springframework.data.jpa.repository.Query;
import org.springframework.data.repository.query.Param;

import de.tum.cit.aet.logos.logoswebservice.notifications.entity.Notification;
import de.tum.cit.aet.logos.logoswebservice.notifications.entity.RecipientKind;

/**
 * The inbox queries. A notification is visible to a user when any recipient
 * row matches their own id, one of their roles, or one of their teams. The
 * three {@code kind*} parameters pin the {@link RecipientKind} literal so the
 * query does not depend on enum-name resolution in JPQL.
 *
 * <p>The shared fragments are plain strings (not text blocks) and are spliced
 * with explicit spaces at the call sites: text blocks strip trailing
 * whitespace, which would glue {@code WHERE} to the following {@code EXISTS}.
 */
public interface NotificationRepository extends JpaRepository<Notification, Long> {

    Optional<Notification> findByEventKey(String eventKey);

    @Query(value = "SELECT 1 FROM pg_advisory_xact_lock(hashtextextended(:eventKey, 0))", nativeQuery = true)
    Integer lockEventKey(@Param("eventKey") String eventKey);

    /** Only notices produced by the grouped billing publisher have a corresponding ledger issue. */
    @Query(value = """
        SELECT n.* FROM notifications n
        WHERE n.event_key LIKE 'webservice:billing:%'
          AND n.type IN ('cloud_billing_fallback', 'cloud_billing_unknown')
          AND NOT EXISTS (
              SELECT 1 FROM log_entry le
              WHERE (le.classification_statistics #>> '{billing,notice_id}') = n.id::text
                AND le.classification_statistics #>> '{billing,notice_id}' IS NOT NULL
                AND (le.result_status IS NULL OR (le.result_status = 'success' AND (
                    le.classification_statistics #>> '{billing,issue}' IS NOT NULL
                    OR NOT le.cost_finalized OR le.settled_cost_micro_cents IS NULL)))
          )
        ORDER BY n.id
        """, nativeQuery = true)
    List<Notification> findClosedBillingIncidents();

    /** A recipient row matches the user's id, one of their roles, or a team. */
    String RECIPIENT_MATCH = """
        EXISTS (
            SELECT 1 FROM NotificationRecipient r
            WHERE r.notificationId = n.id
              AND ( (r.recipientKind = :kindUser AND r.recipientId = :userId)
                 OR (r.recipientKind = :kindRole AND r.recipientRole = :role)
                 OR (r.recipientKind = :kindTeam AND r.recipientId IN :teamIds) )
        )
        """;

    /** Keep the row when not filtering, or when the user has not read it. */
    String UNREAD_FILTER = """
        (
            :unreadOnly = false
            OR ((n.eventKey IS NULL OR n.eventKey <> concat('webservice:billing-resolved:', cast(n.id as string))
                 OR n.type NOT IN (cloud_billing_fallback, cloud_billing_unknown))
                AND (n.eventKey IS NULL OR n.eventKey <> concat('webservice:gated-resolved:', cast(n.id as string))
                 OR n.type <> gated_model_requested)
                AND n.resolved = false
                AND NOT EXISTS (
                SELECT 1 FROM NotificationRead rd
                WHERE rd.notificationId = n.id AND rd.userId = :userId))
        )
        """;

    /**
     * The still-open gated-model requests for a model: the notifications a
     * Logos admin would act on. Once the repository is readable again they are
     * closed and stop matching.
     */
    @Query(value = """
        SELECT n.* FROM notifications n
        WHERE n.type = 'gated_model_requested'
          AND lower(n.payload->>'model') = lower(:model)
          AND (n.event_key IS NULL OR n.event_key NOT LIKE 'webservice:gated-resolved:%')
        """, nativeQuery = true)
    List<Notification> findOpenGatedRequests(@Param("model") String model);

    /** The open license-review notices for a model awaiting the Logos admin. */
    @Query(value = """
        SELECT n.* FROM notifications n
        WHERE n.type = 'model_license_review'
          AND lower(n.payload->>'model') = lower(:model)
          AND n.resolved = false
        """, nativeQuery = true)
    List<Notification> findModelLicenseReviews(@Param("model") String model);

    /** The open team license-review notices for a model of one team. */
    @Query(value = """
        SELECT n.* FROM notifications n
        WHERE n.type = 'team_model_license_review'
          AND lower(n.payload->>'model') = lower(:model)
          AND (n.payload->>'team_id')::int = :teamId
          AND n.resolved = false
        """, nativeQuery = true)
    List<Notification> findTeamLicenseReviews(@Param("model") String model, @Param("teamId") Integer teamId);

    /** The open remote-code approval notices for a model on one worker. */
    @Query(value = """
        SELECT n.* FROM notifications n
        WHERE n.type = 'trust_remote_code_required'
          AND lower(n.payload->>'model') = lower(:model)
          AND n.payload->>'provider_id' = CAST(:providerId AS text)
          AND n.resolved = false
        """, nativeQuery = true)
    List<Notification> findOpenRemoteCodeApprovals(@Param("model") String model, @Param("providerId") Integer providerId);

    @Query(value = """
        SELECT n.* FROM notifications n
        WHERE n.source = 'orchestrator'
          AND n.type = 'trust_remote_code_required'
          AND n.payload->'config_id' = to_jsonb(CAST(:configId AS bigint))
          AND n.resolved = false
        """, nativeQuery = true)
    List<Notification> findOpenRemoteCodeConfigNotices(@Param("configId") long configId);

    /** The open notices of a newer commit for a model approved to run custom code, on any worker. */
    @Query(value = """
        SELECT n.* FROM notifications n
        WHERE n.type = 'trust_remote_code_update'
          AND lower(n.payload->>'model') = lower(:model)
          AND n.resolved = false
        """, nativeQuery = true)
    List<Notification> findOpenRemoteCodeUpdates(@Param("model") String model);

    /** Every open license-review notice for a model, both scopes. */
    @Query(value = """
        SELECT n.* FROM notifications n
        WHERE n.type IN ('model_license_review', 'team_model_license_review')
          AND lower(n.payload->>'model') = lower(:model)
          AND n.resolved = false
        """, nativeQuery = true)
    List<Notification> findOpenLicenseReviewsForModel(@Param("model") String model);

    @Query("SELECT DISTINCT n FROM Notification n WHERE " + RECIPIENT_MATCH
        + " AND " + UNREAD_FILTER
        + " ORDER BY n.createdAt DESC, n.id DESC")
    Page<Notification> findForUser(
        @Param("userId") Integer userId,
        @Param("role") String role,
        @Param("teamIds") List<Integer> teamIds,
        @Param("unreadOnly") boolean unreadOnly,
        @Param("kindUser") RecipientKind kindUser,
        @Param("kindRole") RecipientKind kindRole,
        @Param("kindTeam") RecipientKind kindTeam,
        Pageable pageable);

    @Query("SELECT COUNT(DISTINCT n.id) FROM Notification n WHERE " + RECIPIENT_MATCH
        + " AND " + UNREAD_FILTER)
    long countForUser(
        @Param("userId") Integer userId,
        @Param("role") String role,
        @Param("teamIds") List<Integer> teamIds,
        @Param("unreadOnly") boolean unreadOnly,
        @Param("kindUser") RecipientKind kindUser,
        @Param("kindRole") RecipientKind kindRole,
        @Param("kindTeam") RecipientKind kindTeam);

    /** Whether the notification exists and is addressed to this user. */
    @Query("SELECT COUNT(n) > 0 FROM Notification n WHERE n.id = :notificationId AND " + RECIPIENT_MATCH)
    boolean existsForUser(
        @Param("notificationId") Long notificationId,
        @Param("userId") Integer userId,
        @Param("role") String role,
        @Param("teamIds") List<Integer> teamIds,
        @Param("kindUser") RecipientKind kindUser,
        @Param("kindRole") RecipientKind kindRole,
        @Param("kindTeam") RecipientKind kindTeam);

    /**
     * Of the given users, those who are active and addressed by the
     * notification right now: directly, through their current role, or
     * through a team they are currently a member of. Live delivery checks this
     * on every push, so revoked access stops the push as it stops the inbox.
     */
    @Query(value = """
        SELECT u.id FROM users u
        WHERE u.id IN (:userIds)
          AND u.is_active
          AND EXISTS (
              SELECT 1 FROM notification_recipients r
              WHERE r.notification_id = :notificationId
                AND ( (r.recipient_kind = 'user' AND r.recipient_id = u.id)
                   OR (r.recipient_kind = 'role' AND r.recipient_role = u.role)
                   OR (r.recipient_kind = 'team' AND r.recipient_id IN (
                          SELECT tm.team_id FROM team_members tm WHERE tm.user_id = u.id)) ))
        """, nativeQuery = true)
    List<Integer> findAddressedActiveUsers(
        @Param("notificationId") Long notificationId,
        @Param("userIds") Collection<Integer> userIds);
}
