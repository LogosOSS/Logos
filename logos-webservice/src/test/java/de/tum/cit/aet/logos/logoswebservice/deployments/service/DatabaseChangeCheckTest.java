package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.times;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.when;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.List;
import java.util.Optional;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import org.junit.jupiter.api.Test;
import org.springframework.core.io.ClassPathResource;

class DatabaseChangeCheckTest {

    private final GitHubBuildSource source = mock(GitHubBuildSource.class);
    private final DatabaseChangeCheck check = new DatabaseChangeCheck(source);

    /** The master changelog of this version, as a build with the same database changes would have it. */
    private static String changelog() throws IOException {
        return new ClassPathResource("liquibase/changelog/master.xml").getContentAsString(StandardCharsets.UTF_8);
    }

    private void build(String ref, String changelog) {
        when(source.file(ref, DatabaseChangeCheck.CHANGELOG_IN_REPOSITORY)).thenReturn(Optional.of(changelog));
    }

    @Test
    void aBuildWithAllChangesOrMoreMissesNothing() throws IOException {
        build("same", changelog());
        build("newer", changelog().replace("</databaseChangeLog>",
            "<include file=\"liquibase/changelog/999_later.xml\"/></databaseChangeLog>"));

        assertThat(check.missingIn("same")).isEmpty();
        assertThat(check.missingIn("newer")).isEmpty();
    }

    @Test
    void anOlderBuildMissesTheLaterChanges() throws IOException {
        Matcher includes = Pattern.compile("<include file=\"liquibase/changelog/([^\"]+)\"/>").matcher(changelog());
        List<String> files = includes.results().map(result -> result.group(1)).toList();
        String older = changelog()
            .replace("<include file=\"liquibase/changelog/" + files.get(files.size() - 2) + "\"/>", "")
            .replace("<include file=\"liquibase/changelog/" + files.getLast() + "\"/>", "");
        build("older", older);

        assertThat(check.missingIn("older")).containsExactly(files.get(files.size() - 2), files.getLast());
        // A commit does not change, so GitHub is asked once.
        check.missingIn("older");
        verify(source, times(1)).file("older", DatabaseChangeCheck.CHANGELOG_IN_REPOSITORY);
    }

    @Test
    void aBuildThatCannotBeComparedIsNoMiss() {
        when(source.file("unknown", DatabaseChangeCheck.CHANGELOG_IN_REPOSITORY)).thenReturn(Optional.empty());
        build("folder", "<databaseChangeLog><includeAll path=\"changes/\"/></databaseChangeLog>");
        build("broken", "<databaseChangeLog><include");
        // An external entity must not be read.
        build("entity", "<!DOCTYPE x [<!ENTITY e SYSTEM \"file:///etc/passwd\">]><databaseChangeLog>&e;"
            + "</databaseChangeLog>");

        for (String ref : List.of("unknown", "folder", "broken", "entity")) {
            assertThatThrownBy(() -> check.missingIn(ref)).as(ref).isInstanceOf(BuildSourceException.class);
        }
    }
}
