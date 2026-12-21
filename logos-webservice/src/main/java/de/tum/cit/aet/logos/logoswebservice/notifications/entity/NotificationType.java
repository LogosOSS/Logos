package de.tum.cit.aet.logos.logoswebservice.notifications.entity;

import java.util.Optional;

/**
 * The fixed vocabulary of events the notification system can carry.
 *
 * <p>Adding a new kind of event is a one-line change here plus a producer
 * that calls the publish API with the new value — the storage, fan-out and
 * read paths do not need to know about the meaning of any specific type.
 *
 * <p>The constant names are the stored values (as on the wire), so the
 * {@code @Enumerated(EnumType.STRING)} mapping persists them verbatim.
 */
public enum NotificationType {

    /** A Logos deployment finished (audience: Logos admin). */
    deployment,
    /** A Logos deployment failed or was rolled back and needs a look (audience: Logos admin). */
    deployment_failed,
    /** A previously requested model is now available (audience: Developer). */
    model_request_succeeded,
    /** A batch job reached a terminal state (audience: App admin). */
    batch_job_finished,
    /** A monthly budget was hit (audience: App admin). */
    budget_hit,
    /** New models became available to a team (audience: Developer). */
    new_models_available,
    /** A developer requested a model the team cannot use yet (audience: App admin). */
    model_access_requested,
    /** A gated model was requested (audience: Logos admin). */
    gated_model_requested,
    /**
     * A non-gated model was requested and its license awaits the Logos
     * admin's acceptance (audience: Logos admin) — only while the deployment
     * requires that acceptance.
     */
    model_license_review,
    /**
     * A model's license awaits the requesting team's app-admin acceptance
     * (audience: the team's app admins). Published when the deployment does
     * not require the Logos admin first, and after the Logos admin's
     * acceptance when it does.
     */
    team_model_license_review,
    /** Benchmark results are ready for review (audience: Logos admin). */
    benchmark_result_ready,
    /** A calibration run failed (audience: Logos admin). */
    calibration_failed,
    /** Successful cloud requests settled with an estimated charge. */
    cloud_billing_fallback,
    /** Successful cloud requests for which a complete charge is unknown. */
    cloud_billing_unknown,
    /** Stored approval requests remain readable across deployments that do not publish them. */
    trust_remote_code_required,
    /** Stored notifications about changes to previously approved model code. */
    trust_remote_code_update;

    /** @return the publishable type whose value equals {@code value}, if any. */
    public static Optional<NotificationType> fromValue(String value) {
        if (value == null) {
            return Optional.empty();
        }
        try {
            NotificationType type = NotificationType.valueOf(value);
            return switch (type) {
                case trust_remote_code_required, trust_remote_code_update -> Optional.empty();
                default -> Optional.of(type);
            };
        } catch (IllegalArgumentException e) {
            return Optional.empty();
        }
    }
}
