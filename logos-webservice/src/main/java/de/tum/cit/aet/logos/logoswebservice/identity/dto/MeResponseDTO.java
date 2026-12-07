package de.tum.cit.aet.logos.logoswebservice.identity.dto;

import java.util.List;

/** The signed-in user. {@code can_deploy} says whether this Logos lets them use the Deployments page. */
public record MeResponseDTO(
    Integer user_id,
    String username,
    String prename,
    String name,
    String email,
    String role,
    List<TeamResponseDTO> teams,
    boolean can_deploy
) {}
