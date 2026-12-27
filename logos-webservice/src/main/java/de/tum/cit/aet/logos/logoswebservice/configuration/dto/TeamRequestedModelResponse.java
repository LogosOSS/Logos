package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

/**
 * A requested model as the requesting team's Models tab reports it: the
 * registry row id, the model name, how many users have voted for it, whether
 * the Hugging Face repository is gated for the central HF_TOKEN (null until
 * the precheck has produced a verdict), and the license state:
 * {@code licenseStatus} is {@code pending} (no license fetched yet),
 * {@code available} (a license exists to accept) or {@code no_license} (the
 * repository carries no license information). {@code licenseApproved} is the
 * team's own app-admin acceptance, {@code adminLicenseApproved} the Logos
 * admin's global acceptance — while the deployment requires it, the team's
 * acceptance comes after it, so the user interface shows the waiting state
 * until it exists. With the global SNAKE_CASE naming strategy this serializes
 * to {@code id}/{@code name}/{@code request_count}/{@code is_gated}/
 * {@code license_status}/{@code license_approved}/{@code
 * admin_license_approved}.
 */
public record TeamRequestedModelResponse(
    Integer id,
    String name,
    Integer requestCount,
    Boolean isGated,
    String licenseStatus,
    Boolean licenseApproved,
    Boolean adminLicenseApproved
) {}
