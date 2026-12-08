package de.tum.cit.aet.logos.logoswebservice.deployments.service;

/** GitHub or the container registry could not answer a question about the builds. The message is for the admin. */
public class BuildSourceException extends RuntimeException {

    public BuildSourceException(String message) {
        super(message);
    }

    public BuildSourceException(String message, Throwable cause) {
        super(message, cause);
    }
}
