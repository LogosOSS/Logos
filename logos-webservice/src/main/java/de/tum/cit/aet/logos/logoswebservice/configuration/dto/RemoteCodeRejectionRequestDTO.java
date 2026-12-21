package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

import com.fasterxml.jackson.annotation.JsonProperty;

/**
 * Payload to read or declare the rejected commit of a model.
 *
 * @param modelName the model that runs custom code
 * @param commit    the full commit hash to decline; not used when reading
 */
public record RemoteCodeRejectionRequestDTO(
        @JsonProperty("model_name") String modelName,
        String commit) {}
