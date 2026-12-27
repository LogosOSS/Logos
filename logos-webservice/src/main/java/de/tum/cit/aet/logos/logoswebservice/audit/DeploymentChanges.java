package de.tum.cit.aet.logos.logoswebservice.audit;

/**
 * Which deployments the Audit Log lists: the ones that changed something. The log is a record of changes, so a
 * deployment that left every container as it was is not in it, however long it ran and however it ended. The page
 * Deployments still lists every deployment.
 *
 * <p>A step of a plan changed something when it replaced a container, or tried to:
 * <ul>
 *   <li>it ended {@code succeeded}: the new version runs;</li>
 *   <li>it ended {@code rolled_back}: the new version ran for a time, then the previous one came back;</li>
 *   <li>it ended {@code failed} after it reached the swap: the deployer reported the phase {@code swapping},
 *       {@code verifying} or {@code rolling_back}. This covers a swap that failed, a new version that failed its
 *       checks, a rollback that failed, a manager that gave up in one of those phases, and a deployer that went silent
 *       in one of them. Whether a container was replaced is then not certain, so the log errs on the side of listing it.</li>
 * </ul>
 * A step that ended {@code unchanged} found every container on the requested version. A step that ended {@code failed}
 * before the swap (the pull failed, the node did not drain, the deployer refused the order, the deployer went silent while
 * it pulled or never took the order) left everything as it was, and so did a step that was {@code cancelled}.
 *
 * <p>A plan is listed when one of its steps changed something, also while the other steps still run: the log shows it
 * as a deployment with no outcome yet. The condition reads the steps as they are, so it needs no column of its own and
 * also holds for the deployments from before it existed.
 */
public final class DeploymentChanges {

    /**
     * A term for the {@code WHERE} clause of a query {@code FROM deployment_plans p}. The phases are looked up in
     * {@code deployment_steps.events}, a JSON array of {@code {at, phase, note}} with the phases that a deployer went
     * through. It holds the last 60 events, so it always holds the latest phases.
     */
    public static final String CONDITION = """
        EXISTS (
            SELECT 1
            FROM deployment_steps c
            WHERE c.plan_id = p.id
              AND (c.status IN ('succeeded', 'rolled_back')
                   OR (c.status = 'failed'
                       AND (c.events @> CAST('[{"phase":"swapping"}]' AS jsonb)
                            OR c.events @> CAST('[{"phase":"verifying"}]' AS jsonb)
                            OR c.events @> CAST('[{"phase":"rolling_back"}]' AS jsonb))))
        )
        """;

    private DeploymentChanges() {
    }
}
