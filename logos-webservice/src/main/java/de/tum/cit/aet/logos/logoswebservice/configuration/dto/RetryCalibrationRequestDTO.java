package de.tum.cit.aet.logos.logoswebservice.configuration.dto;

public record RetryCalibrationRequestDTO(
    Integer providerId,
    /** The model whose unsupported verdict is dropped before it is calibrated again. */
    String model
) {}
