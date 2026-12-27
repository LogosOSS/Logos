package de.tum.cit.aet.logos.logoswebservice.identity.dto;

public record AddTeamMemberRequestDTO(Integer user_id, Boolean is_owner, String email) {
    public AddTeamMemberRequestDTO(Integer userId, Boolean isOwner) {
        this(userId, isOwner, null);
    }
}
