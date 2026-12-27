package de.tum.cit.aet.logos.logoswebservice.audit;

import java.util.List;

import org.springframework.stereotype.Component;
import org.springframework.transaction.annotation.Propagation;
import org.springframework.transaction.annotation.Transactional;
import org.springframework.web.context.request.RequestAttributes;
import org.springframework.web.context.request.RequestContextHolder;

import de.tum.cit.aet.logos.logoswebservice.auth.AuthContext;
import jakarta.persistence.EntityManager;

/**
 * Supplies trusted, transaction-local metadata to the permission audit triggers: the cause of a change and the id, the
 * role and the name of its user.
 */
@Component
public class PermissionAuditContext {
    private final EntityManager entityManager;

    public PermissionAuditContext(EntityManager entityManager) {
        this.entityManager = entityManager;
    }

    /**
     * Runs a change of permissions that the triggers record with the user of the request and the given cause. The name
     * of the user is read here, before the change runs, and the triggers store it as it is. A configuration import
     * replaces the users first and the permissions after them, so a name that was read while the permissions change
     * would be the name of whoever has the id in the import.
     */
    @Transactional(propagation = Propagation.MANDATORY)
    public void withCause(String cause, Runnable mutation) {
        // Hibernate must execute queued writes before changing their attribution.
        entityManager.flush();
        Object[] previous = (Object[]) entityManager.createNativeQuery("""
            SELECT current_setting('logos.permission_actor_id', true),
                   current_setting('logos.permission_actor_role', true),
                   current_setting('logos.permission_cause', true),
                   current_setting('logos.permission_actor_name', true)
            """, Object[].class).getSingleResult();
        AuthContext actor = currentActor();
        boolean system = actor == null || "cascade".equals(cause);
        boolean hasUser = !system && actor.userId() != null;
        setContext(hasUser ? actor.userId().toString() : "", system ? "system" : actor.role(), cause,
                   hasUser ? nameOf(actor.userId()) : "");
        try {
            mutation.run();
            entityManager.flush();
        } catch (RuntimeException | Error failure) {
            try {
                setContext(previous[0], previous[1], previous[2], previous[3]);
            } catch (RuntimeException restoreFailure) {
                // A failed SQL statement may already have aborted the transaction.
                failure.addSuppressed(restoreFailure);
            }
            throw failure;
        }
        setContext(previous[0], previous[1], previous[2], previous[3]);
    }

    /**
     * The name of a user as the application shows it: first and last name, else the user name. It is empty if the
     * user is gone.
     */
    private String nameOf(int userId) {
        List<?> names = entityManager.createNativeQuery("""
            SELECT COALESCE(NULLIF(btrim(concat_ws(' ', prename, name)), ''), username)
            FROM users WHERE id = :id
            """).setParameter("id", userId).getResultList();
        return names.isEmpty() ? "" : String.valueOf(names.getFirst());
    }

    private void setContext(Object actorId, Object actorRole, Object cause, Object actorName) {
        entityManager.createNativeQuery("""
            SELECT set_config('logos.permission_actor_id', :actorId, true),
                   set_config('logos.permission_actor_role', :actorRole, true),
                   set_config('logos.permission_cause', :cause, true),
                   set_config('logos.permission_actor_name', :actorName, true)
            """, Object[].class)
            .setParameter("actorId", actorId == null ? "" : actorId.toString())
            .setParameter("actorRole", actorRole == null ? "" : actorRole.toString())
            .setParameter("cause", cause == null ? "" : cause.toString())
            .setParameter("actorName", actorName == null ? "" : actorName.toString())
            .getSingleResult();
    }

    private static AuthContext currentActor() {
        RequestAttributes attrs = RequestContextHolder.getRequestAttributes();
        if (attrs == null) return null;
        Object ctx = attrs.getAttribute("authContext", RequestAttributes.SCOPE_REQUEST);
        return ctx instanceof AuthContext actor ? actor : null;
    }
}
