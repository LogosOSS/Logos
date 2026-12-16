package de.tum.cit.aet.logos.logoswebservice.identity.repository;

public interface KeyProviderGrantProjection {
    Integer getApiKeyId();
    Integer getProviderId();
    Boolean getEligible();
    Boolean getGranted();
    Boolean getInheritedLocal();
    Boolean getAutomatic();
    Boolean getReservedBlocked();
}
