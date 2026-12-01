package de.tum.cit.aet.logos.logoswebservice.deployments.dto;

import java.time.Instant;
import java.util.List;

import com.fasterxml.jackson.annotation.JsonProperty;

/**
 * The builds that the page offers, the newest commit first. {@code error} says why the list may be old or empty, in a
 * sentence for the admin, and is null if the list is current.
 */
public record BuildsDTO(List<BuildDTO> builds, String error) {

    /**
     * One published build. {@code tag} is what a deployment of it uses. {@code pullRequest} is null for a build of
     * main.
     */
    public record BuildDTO(
        String tag,
        String sha,
        String title,
        @JsonProperty("committed_at") Instant committedAt,
        @JsonProperty("pull_request") Integer pullRequest
    ) {}
}
