package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import org.springframework.security.core.Authentication;
import org.springframework.security.core.GrantedAuthority;
import org.springframework.stereotype.Component;

import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import de.tum.cit.aet.logos.logoswebservice.deployments.DeploymentProperties;
import de.tum.cit.aet.logos.logoswebservice.deployments.entity.DeploymentPlan;
import de.tum.cit.aet.logos.logoswebservice.identity.entity.Role;

/**
 * Who may deploy. A Logos admin always may. On a Logos without protection, such as Dev or Test, app admins and app
 * developers may too: each of them deploys under their own name, so that a deployment names the person who started
 * it. A protected Logos, such as Prod, leaves deployments to the Logos admins. The deployers and their keys stay with
 * the Logos admins everywhere.
 *
 * <p>A person who is not a Logos admin may abandon only a deployment that they started. A Logos admin may abandon any,
 * so that a stuck deployment does not wait for a starter who is away.
 */
@Component("deploymentAccess")
public class DeploymentAccess {

    private final DeploymentProperties properties;

    public DeploymentAccess(DeploymentProperties properties) {
        this.properties = properties;
    }

    /** The rule for {@code @PreAuthorize}. The authority of a signed-in user is their role. */
    public boolean mayDeploy(Authentication authentication) {
        return authentication != null && authentication.getAuthorities().stream()
            .map(GrantedAuthority::getAuthority)
            .anyMatch(this::roleMayDeploy);
    }

    public boolean roleMayDeploy(String role) {
        if (Role.LOGOS_ADMIN.matches(role)) {
            return true;
        }
        return !properties.protect() && (Role.APP_ADMIN.matches(role) || Role.APP_DEVELOPER.matches(role));
    }

    /** Whether this user may abandon this plan, whatever its status: it is theirs, or they are a Logos admin. */
    public boolean mayAbandon(AuthContext auth, DeploymentPlan plan) {
        if (auth == null || !roleMayDeploy(auth.role())) {
            return false;
        }
        return Role.LOGOS_ADMIN.matches(auth.role())
            || (auth.userId() != null && auth.userId().equals(plan.getInitiatorUserId()));
    }
}
