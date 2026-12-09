package de.tum.cit.aet.logos.logoswebservice.operations.repository;

/** Provider options additionally carry the provider kind, so the statistics picker can group them. */
public interface ProviderOptionProjection extends ScopeOptionProjection {
    String getType();
}
