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
    void onlyABuildOfACommitNamesTheCommit() {
        assertThat(ImageTags.commitHash(SHA)).contains(SHA);
        assertThat(ImageTags.commitHash("pr-263-" + SHA)).contains(SHA);
        // A release is built from a git tag, and a moving tag points at no fixed commit.
        for (String other : new String[] {"1.0.2", "latest", "pr-263", "main", "b15c83c"}) {
            assertThat(ImageTags.commitHash(other)).as(other).isEmpty();
        }
    }

    @Test
    void onlyTheMovingTagOfAPullRequestNamesOne() {
        assertThat(ImageTags.movingPullRequest("pr-263")).hasValue(263);
        assertThat(ImageTags.movingPullRequest("pr-263-" + SHA)).isEmpty();
        assertThat(ImageTags.movingPullRequest("pr-x")).isEmpty();
    }

    @Test
    void aTagTellsWhereItsBuildComesFrom() {
        assertThat(ImageTags.build(SHA)).isEqualTo(new ImageTags.Build("main", null));
        assertThat(ImageTags.build("pr-263-" + SHA)).isEqualTo(new ImageTags.Build("pull_request", 263));
        assertThat(ImageTags.build("1.0.2")).isEqualTo(new ImageTags.Build("release", null));
        assertThat(ImageTags.build("1.0.2-rc.1")).isEqualTo(new ImageTags.Build("release", null));
        // A moving tag points at no fixed build, also the one of a pull request.
        assertThat(ImageTags.build("latest")).isEqualTo(new ImageTags.Build("moving", null));
        assertThat(ImageTags.build("pr-263")).isEqualTo(new ImageTags.Build("moving", null));
        for (String other : new String[] {"main", "b15c83c", "pr-x", "", "1.0"}) {
            assertThat(ImageTags.build(other)).as(other).isEqualTo(new ImageTags.Build("other", null));
        }
    }

    @Test
    void aPullRequestNumberThatIsTooLargeDoesNotBreakTheClassification() {
        // The pattern of a commit tag takes any number of digits, and the number must still fit an int.
        assertThat(ImageTags.build("pr-99999999999-" + SHA)).isEqualTo(new ImageTags.Build("pull_request", null));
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
