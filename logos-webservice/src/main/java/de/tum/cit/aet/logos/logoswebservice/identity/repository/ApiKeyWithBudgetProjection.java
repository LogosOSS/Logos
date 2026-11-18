package de.tum.cit.aet.logos.logoswebservice.identity.repository;

public interface ApiKeyWithBudgetProjection {
    Integer getId();
    String getKeyValue();
    String getName();
    String getKeyType();
    Integer getUserId();
    String getEnvironment();
    String getEnvironmentType();
    String getLog();
    String getSettingsText();
    Boolean getIsActive();
    Boolean getUseCustomPermissions();
    Long getUsedMicroCents();
}
