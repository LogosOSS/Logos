package de.tum.cit.aet.logos.logoswebservice.deployments.dto;

import java.util.List;

/**
 * What a deployment of a tag would do: the tag that it deploys, why this Logos refuses it (null if it does not), and
 * warnings for the admin. Refusal and warnings are sentences that the page shows as they are.
 */
public record TagCheckDTO(String tag, String refusal, List<String> warnings) {}
