"""Exercise image build and cleanup credential boundaries."""

import json
import subprocess
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
WORKFLOWS = ROOT / ".github/workflows"


def workflow(name):
    return yaml.safe_load((WORKFLOWS / name).read_text())


class RegistryWorkflowsTest(unittest.TestCase):
    def test_pull_request_images_use_the_trusted_main_workflow(self):
        build = workflow("logos_build-and-push-docker.yml")
        events = build.get("on", build.get(True))
        self.assertNotIn("pull_request", events)
        self.assertEqual(events["pull_request_target"]["branches"], ["main"])
        self.assertIn("push", events)
        self.assertIn("release", events)

        source = json.dumps(build)
        self.assertNotIn("github.event_name == 'pull_request'", source)
        self.assertIn("github.event_name == 'pull_request_target'", source)

        self.assertIn(
            "format('pr-{0}-{1}', github.event.pull_request.number, github.event.pull_request.head.sha)",
            build["run-name"],
        )

    def test_only_same_repository_pull_requests_check_out_the_head(self):
        jobs = workflow("logos_build-and-push-docker.yml")["jobs"]
        for job in jobs.values():
            if "github.event_name != 'pull_request_target'" not in job["if"] or "||" in job["if"]:
                self.assertIn("github.event.pull_request.head.repo.full_name == 'LogosOSS/Logos'", job["if"])
        builder = workflow("logos_build-image.yml")["jobs"]["build"]
        for job in (builder, jobs["build-workernode-mlx"], jobs["check-workernode-build"]):
            checkout = next(s for s in job["steps"] if s.get("uses", "").startswith("actions/checkout@"))
            self.assertEqual(checkout["with"]["ref"], "${{ github.event.pull_request.head.sha || github.sha }}")
            self.assertIs(checkout["with"]["persist-credentials"], False)
            self.assertNotIn("allow-unsafe-pr-checkout", checkout["with"])

    def test_worker_reuse_compares_the_built_commit_even_after_the_pull_request_advances(self):
        jobs = workflow("logos_build-and-push-docker.yml")["jobs"]
        previous_build = next(
            step
            for step in jobs["check-workernode-build"]["steps"]
            if step.get("name") == "Find previous successful worker build"
        )["with"]["script"]
        harness = """
            const context = {repo: {}, runId: 3, payload: {pull_request: {number: 7}}};
            const core = {setOutput: (name, value) => console.log(value)};
            const runs = [
              {id: 3, display_title: 'pr-7-' + 'c'.repeat(40)},
              {id: 2, display_title: 'pr-77-' + 'd'.repeat(40)},
              {id: 1, display_title: 'pr-7-' + 'b'.repeat(40), head_sha: 'a'.repeat(40),
               pull_requests: [{number: 7, head: {sha: 'c'.repeat(40)}}]},
            ];
            const github = {
              rest: {actions: {listWorkflowRuns: ({event}) =>
                ({data: {workflow_runs: event === 'pull_request_target' ? runs : []}})}},
              paginate: () => [{name: 'Build Logos Worker Node (vLLM) / build (0)', conclusion: 'success'}]
            };
        """
        script = harness + "(async () => {" + previous_build + "})();"
        output = subprocess.check_output(["node", "-e", script], text=True)
        self.assertEqual(output.strip(), "b" * 40)
        copy = jobs["tag-workernode-vllm"]["steps"][-1]
        self.assertIn('"$IMAGE:pr-$PULL_REQUEST-$PREVIOUS_SHA"', copy["run"])
        self.assertEqual(copy["env"]["PREVIOUS_SHA"], "${{ needs.check-workernode-build.outputs.previous-sha }}")

    def test_builds_do_not_expose_package_write_credentials_to_dockerfiles(self):
        builder = workflow("logos_build-image.yml")
        callers = workflow("logos_build-and-push-docker.yml")["jobs"]
        for job in (builder["jobs"]["build"], callers["build-workernode-mlx"]):
            steps = job["steps"]
            checkout = next(s for s in steps if s.get("uses", "").startswith("actions/checkout@"))
            self.assertIs(checkout["with"]["persist-credentials"], False)
            build = next(s for s in steps if s.get("uses", "").startswith("docker/build-push-action@"))
            self.assertEqual(build["with"]["github-token"], "")
            for secret_input in ("secrets", "secret-envs", "secret-files"):
                self.assertNotIn(secret_input, build["with"])
            self.assertNotIn("secrets.", json.dumps(build))
            meta = next(s for s in steps if s.get("uses", "").startswith("docker/metadata-action@"))
            latest = next(line for line in meta["with"]["tags"].splitlines() if "value=latest" in line)
            self.assertIn("github.event_name == 'push' && github.ref == 'refs/heads/main'", latest)

    def test_pull_request_build_caches_are_isolated_from_trusted_builds(self):
        builder = workflow("logos_build-image.yml")["jobs"]["build"]
        callers = workflow("logos_build-and-push-docker.yml")["jobs"]
        for job in (builder, callers["build-workernode-mlx"]):
            build = next(s for s in job["steps"] if s.get("uses", "").startswith("docker/build-push-action@"))
            cache = build["with"]["cache-to"]
            self.assertIn("github.event_name == 'pull_request_target'", cache)
            self.assertIn("github.event.pull_request.number", cache)
            self.assertIn("trusted", cache)

    def test_every_image_gets_a_tag_that_names_its_commit(self):
        # The page Deployments deploys these tags: the full hash for main, pr-<number>-<hash> for pull requests.
        main_commit = (
            "type=raw,value=${{ github.sha }},"
            "enable=${{ github.event_name == 'push' && github.ref == 'refs/heads/main' }}"
        )
        pull_request = (
            "type=raw,value=pr-${{ github.event.pull_request.number }},"
            "enable=${{ github.event_name == 'pull_request_target' }}"
        )
        pull_request_commit = (
            "type=raw,value=pr-${{ github.event.pull_request.number }}-${{ github.event.pull_request.head.sha }},"
            "enable=${{ github.event_name == 'pull_request_target' }}"
        )
        callers = workflow("logos_build-and-push-docker.yml")["jobs"]
        for job in (workflow("logos_build-image.yml")["jobs"]["build"], callers["build-workernode-mlx"]):
            meta = next(s for s in job["steps"] if s.get("uses", "").startswith("docker/metadata-action@"))
            tags = meta["with"]["tags"].splitlines()
            self.assertIn(main_commit, tags)
            self.assertIn(pull_request, tags)
            self.assertIn(pull_request_commit, tags)
        # A skipped worker build tags the last worker image of the pull request with the commit instead.
        copy = callers["tag-workernode-vllm"]
        self.assertIn("needs.check-workernode-build.outputs.build == 'false'", copy["if"])
        self.assertIn('--tag "$IMAGE:pr-$PULL_REQUEST-$HEAD_SHA"', copy["steps"][-1]["run"])

    def test_cleanup_covers_all_published_packages_and_uses_trusted_code(self):
        published = {
            job["with"]["image"]
            for job in workflow("logos_build-and-push-docker.yml")["jobs"].values()
            if "uses" in job
        }
        published.add("logos-workernode-mlx")
        script = ROOT / ".github/scripts/cleanup-ghcr.cjs"
        output = subprocess.check_output(
            ["node", "-e", "console.log(JSON.stringify(require(process.argv[1]).packages))", str(script)], text=True
        )
        self.assertEqual(set(json.loads(output)), published)
        cleanup = workflow("logos_cleanup-pr-builds.yml")
        events = cleanup.get("on", cleanup.get(True))
        self.assertEqual(events["pull_request_target"]["branches"], ["main"])
        self.assertEqual(cleanup["concurrency"]["group"], "Logos - Build-${{ github.event.pull_request.number }}")
        checkout = cleanup["jobs"]["cleanup"]["steps"][0]
        self.assertEqual(checkout["with"]["ref"], "${{ github.event.repository.default_branch }}")
        self.assertIs(checkout["with"]["persist-credentials"], False)
        self.assertNotIn("pull_request.head.sha", json.dumps(cleanup))


if __name__ == "__main__":
    unittest.main()
