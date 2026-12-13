package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

import java.time.OffsetDateTime;

/**
 * A requested model's license, as the requesting team's acceptance dialog
 * renders it. {@code status} is {@code pending} (no license fetched yet),
 * {@code available} (a license exists to accept) or {@code no_license} (the
 * repository carries no license information). {@code licenseText} is the
 * license file's text when the repository carries one, {@code licenseId} the
 * SPDX expression the model card declares (null when it names none), and
 * {@code approved}/{@code approvedAt} the team's own app-admin acceptance
 * (null while it is absent). {@code adminApproved} is the Logos admin's
 * global acceptance — while the deployment requires it, it must exist before
 * the team's acceptance can be recorded. The repository's acceptable-use
 * policy — fetched alongside the license — comes with it: {@code
 * usePolicyFile} the file it was read from, {@code usePolicyText} its text;
 * both null when the repository publishes none.
 */
public record TeamModelLicenseResponse(
    String status,
    String licenseId,
    String licenseText,
    String usePolicyFile,
    String usePolicyText,
    Boolean approved,
    OffsetDateTime approvedAt,
    Boolean adminApproved
) {}
