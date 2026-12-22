package de.tum.cit.aet.logos.logoswebservice.configuration.service;

import java.util.List;
import java.util.Optional;
import java.util.regex.Pattern;

import org.springframework.jdbc.core.namedparam.MapSqlParameterSource;
import org.springframework.jdbc.core.namedparam.NamedParameterJdbcTemplate;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

import de.tum.cit.aet.logos.logoswebservice.notifications.service.NotificationService;

/**
 * The newest commit an admin declined for a model that runs custom code, one per model. The page of the model
 * stops offering that commit and the orchestrator's daily check does not announce it; a later commit asks again.
 */
@Service
public class RemoteCodeRejectionService {

    private static final Pattern COMMIT = Pattern.compile("[0-9a-f]{40}");

    private final NamedParameterJdbcTemplate jdbc;
    private final NotificationService notifications;

    public RemoteCodeRejectionService(NamedParameterJdbcTemplate jdbc, NotificationService notifications) {
        this.jdbc = jdbc;
        this.notifications = notifications;
    }

    /** The commit declined for the model, if any. */
    public Optional<String> rejectedCommit(String model) {
        List<String> rows = jdbc.queryForList(
            "SELECT commit_hash FROM remote_code_rejection WHERE model_name = :model",
            new MapSqlParameterSource("model", model), String.class);
        return rows.stream().findFirst();
    }

    /**
     * Remember that the commit is declined and close the newer-commit notices of the model for every admin.
     *
     * @throws IllegalArgumentException when the model is blank or the commit is not a full hash
     */
    @Transactional
    public void reject(String model, String commit, Integer userId) {
        if (model == null || model.isBlank()) {
            throw new IllegalArgumentException("model_name is required");
        }
        if (commit == null || !COMMIT.matcher(commit).matches()) {
            throw new IllegalArgumentException("commit must be a full 40-character commit hash");
        }
        jdbc.update("""
            INSERT INTO remote_code_rejection (model_name, commit_hash, rejected_by)
            VALUES (:model, :commit, :user)
            ON CONFLICT (model_name) DO UPDATE
               SET commit_hash = EXCLUDED.commit_hash, rejected_by = EXCLUDED.rejected_by,
                   rejected_at = CURRENT_TIMESTAMP
            """,
            new MapSqlParameterSource("model", model).addValue("commit", commit).addValue("user", userId));
        notifications.resolveRemoteCodeUpdates(model);
    }
}
