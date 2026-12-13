package de.tum.cit.aet.logos.logoswebservice.audit;

import java.time.OffsetDateTime;
import java.util.List;

/**
 * One requested model's license agreement together with its acceptances, as
 * the audit log shows them: the stored license and use-policy text and the
 * acceptance record (who, which scope, when) for the Logos admin and each team.
 */
public record LicenseAcceptanceRow(
    Integer requestedModelId,
    String modelName,
    Boolean isGated,
    String licenseId,
    String licenseText,
    String usePolicyFile,
    String usePolicyText,
    OffsetDateTime licenseFetchedDate,
    List<Approval> approvals
) {

    /**
     * One acceptance of the agreement. The scope is {@code global} for the
     * Logos admin's acceptance (no team) and {@code team} for a team's app
     * admin acceptance, which names its team.
     */
    public record Approval(
        String scope,
        Integer teamId,
        String teamName,
        Integer userId,
        String username,
        OffsetDateTime approvedAt
    ) {}
}
