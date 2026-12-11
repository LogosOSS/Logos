package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

public record RetryCalibrationRequestDTO(
    Integer providerId,
    /** The model whose unsupported verdict is dropped before it is calibrated again. */
    String model,
    /** Calibrate despite a verdict that the model is too big by estimate. */
    Boolean ignoreVramPrecheck
) {}
