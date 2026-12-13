package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

import java.util.List;

/**
 * The requesting team's model requests as the team's Models tab reports them:
 * the models the team asked for first, alongside the deployment setting for
 * the Logos admin's acceptance (the
 * REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL environment variable, true while
 * unset), so the user interface knows whether the team's acceptance comes
 * after the global one or is the only one. With the global SNAKE_CASE naming
 * strategy this serializes to {@code models}/{@code
 * require_admin_license_approval}.
 */
public record TeamModelRequestsResponse(List<TeamRequestedModelResponse> models,
                                        Boolean requireAdminLicenseApproval) {}
