package de.tum.cit.aet.logos.logoswebservice.identity.dto;

import tools.jackson.databind.JsonNode;

public record UpdateTeamRequestDTO(
    Integer default_cloud_rpm_limit,
    Integer default_cloud_tpm_limit,
    Integer default_local_rpm_limit,
    Integer default_local_tpm_limit,
    JsonNode default_monthly_budget_micro_cents,
    JsonNode team_monthly_budget_micro_cents,
    /** When non-null, publishes or hides the team on the public stats page. */
    Boolean show_on_public_stats,
    /** When non-null, sets the public stats category; blank clears it. */
    String public_category
) {
    public Long updatedDefaultBudget(Long current) {
        return patchedBudget(default_monthly_budget_micro_cents, current);
    }

    public Long updatedTeamBudget(Long current) {
        return patchedBudget(team_monthly_budget_micro_cents, current);
    }

    // Jackson maps an omitted property to Java null and an explicit JSON null to NullNode.
    private static Long patchedBudget(JsonNode value, Long current) {
        if (value == null) return current;
        if (value.isNull()) return null;
        if (!value.isIntegralNumber() || !value.canConvertToLong() || value.longValue() < 0) {
            throw new IllegalArgumentException("Monthly budgets must be non-negative integers in micro-cents or null");
        }
        return value.longValue();
    }
}
