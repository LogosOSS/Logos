package de.tum.cit.aet.logos.logoswebservice.deployments.service;

import static org.assertj.core.api.Assertions.assertThat;

import org.junit.jupiter.api.Test;

class ImageTagsTest {

    private static final String SHA = "b15c83c4bfde4bc9188e32afdb1b706e56f526e0";

    @Test
    void aTagNamesTheCommitOrTheGitTagThatWasBuilt() {
        assertThat(ImageTags.gitRef(SHA)).contains(SHA);
        assertThat(ImageTags.gitRef("pr-263-" + SHA)).contains(SHA);
        // The release workflow drops the v of the git tag.
        assertThat(ImageTags.gitRef("1.0.2")).contains("v1.0.2");
        for (String moving : new String[] {"latest", "pr-263", "main", "b15c83c"}) {
            assertThat(ImageTags.gitRef(moving)).as(moving).isEmpty();
        }
    }

    @Test
    void onlyTheMovingTagOfAPullRequestNamesOne() {
        assertThat(ImageTags.movingPullRequest("pr-263")).hasValue(263);
        assertThat(ImageTags.movingPullRequest("pr-263-" + SHA)).isEmpty();
        assertThat(ImageTags.movingPullRequest("pr-x")).isEmpty();
    }

    @Test
    void aCommitHashIsShortenedForPeople() {
        assertThat(ImageTags.shortForm(SHA)).isEqualTo("b15c83c");
        assertThat(ImageTags.shortForm("pr-263-" + SHA)).isEqualTo("pr-263-b15c83c");
        assertThat(ImageTags.shortForm("1.0.2")).isEqualTo("1.0.2");
        assertThat(ImageTags.commitTag(SHA, null)).isEqualTo(SHA);
        assertThat(ImageTags.commitTag(SHA, 263)).isEqualTo("pr-263-" + SHA);
    }
}
