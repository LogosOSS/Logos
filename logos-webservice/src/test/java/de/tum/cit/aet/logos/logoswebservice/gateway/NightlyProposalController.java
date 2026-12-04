package de.tum.cit.aet.logos.logoswebservice.gateway;

import com.fasterxml.jackson.databind.ObjectMapper;
import jakarta.servlet.http.HttpServletRequest;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.util.List;
import java.util.Map;

import org.springframework.beans.factory.annotation.Value;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpStatus;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RestController;
import org.springframework.web.server.ResponseStatusException;

/** Internal Nightly access to the environment's selected Agent cloud model. */
@RestController
public final class NightlyProposalController {
    public static final String PATH = "/internal/nightly-proposal";
    private static final int MAX_INPUT_BYTES = 32 * 1024;

    private final AgentInferenceRelay relay;
    private final ObjectMapper json;
    private final byte[] authorization;

    NightlyProposalController(AgentInferenceRelay relay, ObjectMapper json,
            @Value("${logos.orchestrator.internal-secret:}") String secret) {
        this.relay = relay;
        this.json = json;
        this.authorization = secret.isBlank() ? new byte[0] : ("Bearer " + secret).getBytes(StandardCharsets.UTF_8);
    }

    private record Proposal(String model, String instructions, String context) { }

    @PostMapping(path = PATH, consumes = MediaType.APPLICATION_JSON_VALUE)
    ResponseEntity<byte[]> propose(HttpServletRequest request) throws IOException {
        String bearer = AgentGatewayHeaders.single(request, HttpHeaders.AUTHORIZATION);
        if (authorization.length == 0 || bearer == null
                || !MessageDigest.isEqual(authorization, bearer.getBytes(StandardCharsets.UTF_8))) {
            throw new ResponseStatusException(HttpStatus.UNAUTHORIZED, "Invalid internal authorization");
        }
        byte[] input = request.getInputStream().readNBytes(MAX_INPUT_BYTES + 1);
        if (input.length > MAX_INPUT_BYTES) {
            throw new ResponseStatusException(HttpStatus.PAYLOAD_TOO_LARGE, "Nightly proposal request is too large");
        }
        Proposal proposal;
        try {
            proposal = json.readValue(input, Proposal.class);
        } catch (IOException invalid) {
            throw invalidProposal();
        }
        if (proposal == null || proposal.model() == null || proposal.model().isBlank() || proposal.model().length() > 200
                || proposal.instructions() == null || proposal.context() == null) {
            throw invalidProposal();
        }
        byte[] body = json.writeValueAsBytes(Map.of(
            "model", proposal.model(), "system", proposal.instructions(),
            "messages", List.of(Map.of("role", "user", "content", proposal.context())),
            "stream", false, "temperature", 0, "max_tokens", 256));
        return ResponseEntity.ok().contentType(MediaType.APPLICATION_JSON)
            .body(relay.nightlyProposal(proposal.model(), body));
    }

    private static ResponseStatusException invalidProposal() {
        return new ResponseStatusException(HttpStatus.BAD_REQUEST, "Invalid Nightly proposal request");
    }
}
