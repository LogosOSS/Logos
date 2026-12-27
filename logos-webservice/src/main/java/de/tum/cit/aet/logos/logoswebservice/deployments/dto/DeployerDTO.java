package de.tum.cit.aet.logos.logoswebservice.deployments.dto;

import java.time.Instant;
import java.util.UUID;

import com.fasterxml.jackson.annotation.JsonProperty;

/**
 * A deployer as the page shows it. {@code online} means it was seen recently; the page greys out the button while the
 * core deployer is not online. The key is never part of this: it is shown once, in {@link Created}.
 */
public record DeployerDTO(
    UUID id,
    String name,
    String kind,
    @JsonProperty("native_mlx") boolean nativeMlx,
    boolean online,
    @JsonProperty("last_seen_at") Instant lastSeenAt,
    String version,
    @JsonProperty("created_at") Instant createdAt
) {

    /** The answer to making a deployer or replacing its key. This is the only time the key is shown. */
    public record Created(DeployerDTO deployer, String key) {}
}
