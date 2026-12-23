"""Exercise image build and cleanup credential boundaries."""

import json
import os
import subprocess
import tempfile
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

    def test_only_same_repository_pull_requests_are_built_and_only_trusted_history_is_checked_out(self):
        jobs = workflow("logos_build-and-push-docker.yml")["jobs"]
        for job in jobs.values():
            if "github.event_name != 'pull_request_target'" not in job["if"] or "||" in job["if"]:
                self.assertIn("github.event.pull_request.head.repo.id == github.event.repository.id", job["if"])
        checkout = jobs["check-workernode-build"]["steps"][0]
        self.assertTrue(checkout["uses"].startswith("actions/checkout@"))
        self.assertNotIn("ref", checkout["with"])
        self.assertEqual(checkout["with"]["fetch-depth"], 0)
        self.assertIs(checkout["with"]["persist-credentials"], False)

    def test_dependabot_cannot_publish_or_retag_images(self):
        jobs = workflow("logos_build-and-push-docker.yml")["jobs"]
        guard = "github.event.sender.id != 49699333 && github.event.pull_request.user.id != 49699333"
        for job in jobs.values():
            if "uses" in job:
                self.assertIn(guard, job["with"]["push"])
        self.assertIn(guard, jobs["tag-workernode-vllm"]["if"])
        self.assertIn(guard, jobs["check-workernode-build"]["steps"][-1]["env"]["PUBLISH"])
        mlx = jobs["build-workernode-mlx"]["steps"]
        self.assertIn(guard, next(s["if"] for s in mlx if s.get("uses", "").startswith("docker/login-action@")))
        self.assertIn(guard, mlx[-1]["with"]["push"])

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
        context = (
            "${{ github.server_url }}/${{ github.repository }}.git#"
            "${{ github.event.pull_request.head.sha || github.sha }}"
        )
        for job in (builder["jobs"]["build"], callers["build-workernode-mlx"]):
            steps = job["steps"]
            self.assertNotIn("actions/checkout@", json.dumps(steps))
            build = next(s for s in steps if s.get("uses", "").startswith("docker/build-push-action@"))
            self.assertTrue(build["with"]["context"].startswith(context))
            self.assertEqual(build["with"]["github-token"], "")
            for secret_input in ("secrets", "secret-envs", "secret-files"):
                self.assertNotIn(secret_input, build["with"])
            self.assertNotIn("secrets.", json.dumps(build))
            meta = next(s for s in steps if s.get("uses", "").startswith("docker/metadata-action@"))
            latest = next(line for line in meta["with"]["tags"].splitlines() if "value=latest" in line)
            self.assertIn("github.event_name == 'push' && github.ref == 'refs/heads/main'", latest)

    def test_worker_rebuilds_after_controller_changes_but_reuses_after_test_changes(self):
        jobs = workflow("logos_build-and-push-docker.yml")["jobs"]
        decide = next(step for step in jobs["check-workernode-build"]["steps"] if step.get("id") == "decision")
        with tempfile.TemporaryDirectory() as name:
            repo = Path(name)
            output = repo / "decision"

            def git(*args):
                return subprocess.check_output(["git", *args], cwd=repo, text=True).strip()

            git("init", "-q")
            git("config", "user.name", "Fixture")
            git("config", "user.email", "fixture@example.invalid")
            git("config", "commit.gpgsign", "false")
            git("config", "core.hooksPath", "/dev/null")
            git("commit", "-qm", "Base", "--allow-empty")
            for path, expected in (
                ("main.go", "true"),
                ("lane/placement.go", "true"),
                ("go.mod", "true"),
                ("main_test.go", "false"),
                ("lane/placement_test.go", "false"),
            ):
                with self.subTest(path=path):
                    previous = git("rev-parse", "HEAD")
                    file = repo / "logos-workernode" / "control" / path
                    file.parent.mkdir(parents=True, exist_ok=True)
                    file.write_text("changed")
                    git("add", str(file))
                    git("commit", "-qm", "Change a worker file")
                    output.write_text("")
                    subprocess.run(
                        ["bash", "-c", decide["run"]],
                        cwd=repo,
                        env={
                            "PATH": os.environ["PATH"],
                            "EVENT_NAME": "pull_request_target",
                            "EVENT_ACTION": "synchronize",
                            "CURRENT_SHA": git("rev-parse", "HEAD"),
                            "PREVIOUS_SUCCESSFUL_SHA": previous,
                            "GITHUB_OUTPUT": str(output),
                            "PUBLISH": "false",
                        },
                        check=True,
                        capture_output=True,
                    )
                    self.assertEqual(output.read_text().strip(), f"build={expected}")

    def test_agent_image_layout_matches_the_publisher(self):
        jobs = workflow("logos_build-and-push-docker.yml")["jobs"]
        for suffix in ("", "-pr"):
            manager = jobs["build-node-manager" + suffix]
            self.assertEqual(manager["with"]["build-args"], "AGENT_IMAGE_LAYOUT=split")
            for component in ("core", "model-relay"):
                job = jobs["build-agent-" + component + suffix]
                self.assertEqual(job["with"]["image"], "logos-agent-" + component)
                self.assertEqual(job["if"], manager["if"])
                self.assertEqual(job["with"]["push"], manager["with"]["push"])

        dockerfile = (ROOT / "logos-node-manager/Dockerfile").read_text()
        self.assertIn("ARG AGENT_IMAGE_LAYOUT=combined", dockerfile)
        script = ROOT / "logos-node-manager/package-agent-compose.sh"
        with tempfile.TemporaryDirectory() as name:
            dest = Path(name)
            core = dest / "core.yaml"
            worker = dest / "agent-worker.yaml"
            core.write_bytes((ROOT / "docker-compose.yaml").read_bytes())
            worker.write_bytes((ROOT / "logos-agent/compose.worker.yaml").read_bytes())
            original = (core.read_bytes(), worker.read_bytes())

            def package(layout):
                return subprocess.run(["sh", script, layout, dest], capture_output=True, check=False)

            self.assertNotEqual(package("unknown").returncode, 0)
            self.assertEqual(package("split").returncode, 0)
            self.assertEqual((core.read_bytes(), worker.read_bytes()), original)

            expected_core, expected_worker = [yaml.safe_load(data) for data in original]
            agent = expected_core["services"]["logos-agent"]
            self.assertIn("/logos-agent-core:", agent["image"])
            agent["image"] = agent["image"].replace("/logos-agent-core:", "/logos-agent:")
            runner = expected_worker["services"]["agent-worker"]["image"]
            self.assertIn("logos-agent@sha256:", runner)
            for service in ("logos-agent-gateway", "logos-agent-remote-gateway"):
                expected_worker["services"][service]["image"] = runner
            expected_worker["x-model-relay"]["image"] = runner
            self.assertEqual(package("combined").returncode, 0)
            self.assertEqual(yaml.safe_load(core.read_bytes()), expected_core)
            self.assertEqual(yaml.safe_load(worker.read_bytes()), expected_worker)
            self.assertNotIn("${LOGOS_AGENT_MODEL_RELAY_IMAGE:", worker.read_text())
            self.assertNotEqual(package("combined").returncode, 0)

    def test_dockerfiles_are_relative_to_the_git_context(self):
        jobs = workflow("logos_build-and-push-docker.yml")["jobs"]
        builder = workflow("logos_build-image.yml")["jobs"]["build"]["steps"][-1]["with"]
        self.assertIn("inputs.context != '.' && format(':{0}', inputs.context) || ''", builder["context"])
        self.assertEqual(builder["file"], "${{ inputs.file }}")
        for name, job in jobs.items():
            if "uses" in job:
                context = ROOT / job["with"]["context"]
                self.assertTrue((context / job["with"]["file"]).is_file(), name)
        mlx = jobs["build-workernode-mlx"]["steps"][-1]["with"]
        self.assertTrue(mlx["context"].endswith(":logos-workernode"))
        self.assertEqual(mlx["file"], "Dockerfile.mlx")
        self.assertTrue((ROOT / "logos-workernode" / mlx["file"]).is_file())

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
        self.assertIn(
            "github.event.pull_request.head.repo.id == github.event.repository.id", cleanup["jobs"]["cleanup"]["if"]
        )
        checkout = cleanup["jobs"]["cleanup"]["steps"][0]
        self.assertNotIn("ref", checkout["with"])
        self.assertIs(checkout["with"]["persist-credentials"], False)
        self.assertNotIn("pull_request.head.sha", json.dumps(cleanup))


if __name__ == "__main__":
    unittest.main()
