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
        cleanup = workflow("logos_cleanup-pr-builds.yml")
        publisher = workflow("logos_publish-pr.yml")
        for request in (build, cleanup):
            events = request.get("on", request.get(True))
            self.assertNotIn("pull_request_target", events)
            self.assertEqual(events["pull_request"]["branches"], ["main"])
            self.assertEqual(request["permissions"], {})
            job = request["jobs"]["request"]
            self.assertNotIn("permissions", job)
            self.assertNotIn("uses", job)
            self.assertNotIn("secrets.", json.dumps(job))
            self.assertTrue(all("uses" not in step for step in job["steps"]))
            self.assertIn("github.event.pull_request.head.repo.id == github.event.repository.id", job["if"])
        self.assertIn(
            "format('pr-{0}-{1}', github.event.number, github.event.pull_request.head.sha)", build["run-name"]
        )
        events = build.get("on", build.get(True))
        self.assertEqual(events["push"]["branches"], ["main"])
        self.assertEqual(events["release"]["types"], ["published"])
        publish = build["jobs"]["publish"]
        self.assertEqual(publish["if"], "github.event_name == 'push' || github.event_name == 'release'")
        self.assertEqual(publish["with"]["revision"], "${{ github.sha }}")
        self.assertNotIn("pull-request", publish["with"])
        self.assertEqual(publish["uses"], "./.github/workflows/logos_publish-images.yml")
        signals = publisher.get("on", publisher.get(True))
        self.assertEqual(set(signals), {"workflow_run"})
        self.assertEqual(set(signals["workflow_run"]["workflows"]), {build["name"], cleanup["name"]})
        self.assertEqual(signals["workflow_run"]["types"], ["completed"])
        self.assertNotIn("download-artifact", json.dumps(publisher))
        self.assertEqual(publisher["permissions"], {})
        self.assertNotIn("concurrency", publisher)

    def test_only_same_repository_pull_requests_are_built_and_only_trusted_history_is_checked_out(self):
        jobs = workflow("logos_publish-pr.yml")["jobs"]
        verify = jobs["verify"]
        self.assertIn("github.event.workflow_run.head_repository.id == github.event.repository.id", verify["if"])
        self.assertIn("github.event.workflow_run.event == 'pull_request'", verify["if"])
        self.assertIn("github.event.workflow_run.conclusion == 'success'", verify["if"])
        self.assertEqual(verify["permissions"], {"contents": "read", "actions": "read", "pull-requests": "read"})
        self.assertIn("resolvePullRequest", verify["steps"][-1]["with"]["script"])
        for operation in ("build", "cleanup"):
            job = jobs[operation]
            self.assertEqual(job["needs"], "verify")
            self.assertEqual(job["if"], f"needs.verify.outputs.operation == '{operation}'")
            self.assertEqual(job["concurrency"]["group"], "Logos - Build-${{ needs.verify.outputs.number }}")
            self.assertIs(job["concurrency"]["cancel-in-progress"], True)
        build = jobs["build"]
        self.assertEqual(build["uses"], "./.github/workflows/logos_publish-images.yml")
        self.assertEqual(build["with"]["pull-request"], "${{ needs.verify.outputs.number }}")
        self.assertEqual(build["with"]["revision"], "${{ needs.verify.outputs.revision }}")
        images = workflow("logos_publish-images.yml")
        self.assertEqual(set(images.get("on", images.get(True))), {"workflow_call"})
        history = images["jobs"]["check-workernode-build"]["steps"][0]
        self.assertEqual(history["with"]["fetch-depth"], 0)
        for checkout in (history, verify["steps"][0], jobs["cleanup"]["steps"][0]):
            self.assertTrue(checkout["uses"].startswith("actions/checkout@"))
            self.assertNotIn("ref", checkout["with"])
            self.assertIs(checkout["with"]["persist-credentials"], False)

    def test_dependabot_cannot_publish_or_retag_images(self):
        jobs = workflow("logos_publish-images.yml")["jobs"]
        build = workflow("logos_publish-pr.yml")["jobs"]["build"]
        self.assertEqual(build["with"]["publish"], "${{ needs.verify.outputs.publish == 'true' }}")
        main = workflow("logos_build-and-push-docker.yml")["jobs"]["publish"]
        self.assertIn("github.event.sender.id != 49699333", main["with"]["publish"])
        for job in jobs.values():
            if "uses" in job:
                self.assertEqual(job["with"]["push"], "${{ inputs.publish }}")
                self.assertEqual(job["with"]["pull-request"], "${{ inputs.pull-request }}")
                self.assertEqual(job["with"]["revision"], "${{ inputs.revision }}")
        self.assertIn("&& inputs.publish", jobs["tag-workernode-vllm"]["if"])
        self.assertEqual(jobs["check-workernode-build"]["steps"][-1]["env"]["PUBLISH"], "${{ inputs.publish }}")
        mlx = jobs["build-workernode-mlx"]["steps"]
        self.assertEqual(
            next(s["if"] for s in mlx if s.get("uses", "").startswith("docker/login-action@")), "${{ inputs.publish }}"
        )
        self.assertEqual(mlx[-1]["with"]["push"], "${{ inputs.publish }}")
        login = workflow("logos_build-image.yml")["jobs"]["build"]["steps"][0]
        self.assertEqual(login["if"], "${{ inputs.push }}")

    def test_deployments_webservice_image_waits_for_the_complete_build(self):
        jobs = workflow("logos_publish-images.yml")["jobs"]
        marker = jobs["verify-stack"]
        self.assertEqual(set(marker["needs"]), set(jobs) - {"build-webservice", "verify-stack"})
        self.assertIn("!cancelled() && !failure()", marker["if"])
        self.assertIn("needs.build-workernode-vllm.result == 'success'", marker["if"])
        self.assertIn("needs.tag-workernode-vllm.result == 'success'", marker["if"])
        ready = jobs["build-webservice"]
        self.assertEqual(ready["needs"], "verify-stack")
        self.assertIn("needs.verify-stack.result == 'success'", ready["if"])
        self.assertEqual(ready["with"]["image"], "logos-webservice")

    def test_delayed_publication_rechecks_the_head_before_advertising_the_build(self):
        step = workflow("logos_publish-images.yml")["jobs"]["verify-stack"]["steps"][0]
        self.assertEqual(step["env"]["PUBLISH"], "${{ inputs.publish }}")
        harness = """
            const assert = require('node:assert/strict');
            const context = {repo: {}, payload: {repository: {id: 5}}};
            process.env.PR_NUMBER = '7';
            process.env.REVISION = 'b'.repeat(40);
            process.env.PUBLISH = 'true';
            const head = {repo: {id:5}, sha: process.env.REVISION};
            const current = {state: 'open', base: {ref: 'main'}, head};
            let data, failed;
            const core = {setFailed() {failed = true}};
            const get = ({pull_number}) => {assert.equal(pull_number, 7); return { data }};
            const github = {rest: {pulls: {get}}};
            const verify = async () => {
        """
        cases = """
            };
            (async () => {
              for (const change of [{}, {state: 'closed'}, {base: {ref: 'elsewhere'}},
                                     {head: {...head, repo: null}}, {head: {...head, sha: 'a'.repeat(40)}}]) {
                data = {...current, ...change};
                failed = false;
                await verify();
                assert.equal(failed, Object.keys(change).length > 0);
              }
              failed = false;
              process.env.PUBLISH = 'false';
              await verify();
              assert.equal(failed, false);
              process.env.PUBLISH = 'true';
              delete process.env.PR_NUMBER;
              await verify();
              assert.equal(failed, false);
            })();
        """
        subprocess.run(["node", "-e", harness + step["with"]["script"] + cases], check=True)

    def test_worker_reuse_compares_the_built_commit_even_after_the_pull_request_advances(self):
        jobs = workflow("logos_publish-images.yml")["jobs"]
        previous_build = next(
            step
            for step in jobs["check-workernode-build"]["steps"]
            if step.get("name") == "Find previous successful worker build"
        )["with"]["script"]
        harness = """
            const context = {repo: {}, runId: 3};
            process.env.PR_NUMBER = '7';
            const core = {setOutput: (name, value) => console.log(value)};
            const runs = [
              {id: 3, display_title: 'pr-7-' + 'c'.repeat(40)},
              {id: 2, display_title: 'pr-77-' + 'd'.repeat(40)},
              {id: 1, display_title: 'pr-7-' + 'b'.repeat(40), head_sha: 'a'.repeat(40),
               pull_requests: [{number: 7, head: {sha: 'c'.repeat(40)}}]},
            ];
            const github = {
              rest: {actions: {listWorkflowRuns: ({event, workflow_id}) =>
                ({data: {workflow_runs: event === 'workflow_run' &&
                  workflow_id === 'logos_publish-pr.yml' ? runs : []}})}},
              paginate: () => [{name: 'PR images / Build Logos Worker Node (vLLM) / build (0)', conclusion: 'success'}]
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
        callers = workflow("logos_publish-images.yml")["jobs"]
        context = "${{ github.server_url }}/${{ github.repository }}.git#${{ inputs.revision }}"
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
        jobs = workflow("logos_publish-images.yml")["jobs"]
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
                            "PR_NUMBER": "7",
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
        jobs = workflow("logos_publish-images.yml")["jobs"]
        manager = jobs["build-node-manager"]
        self.assertEqual(manager["with"]["build-args"], "AGENT_IMAGE_LAYOUT=split")
        for component in ("core", "model-relay"):
            job = jobs["build-agent-" + component]
            self.assertEqual(job["with"]["image"], "logos-agent-" + component)
            self.assertNotIn("if", job)
            self.assertNotIn("if", manager)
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
        jobs = workflow("logos_publish-images.yml")["jobs"]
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
        callers = workflow("logos_publish-images.yml")["jobs"]
        for job in (builder, callers["build-workernode-mlx"]):
            build = next(s for s in job["steps"] if s.get("uses", "").startswith("docker/build-push-action@"))
            source = build["with"]["cache-from"]
            self.assertIn("inputs.pull-request != ''", source)
            self.assertIn("inputs.pull-request", source)
            self.assertIn("trusted", source)
            # A PR cannot populate the trusted cache, even through a reusable workflow.
            self.assertIn("inputs.pull-request == ''", build["with"]["cache-to"])

    def test_only_main_and_release_builds_export_the_actions_cache(self):
        builder = workflow("logos_build-image.yml")["jobs"]["build"]
        mlx = workflow("logos_publish-images.yml")["jobs"]["build-workernode-mlx"]
        trusted = "(github.event_name == 'push' || github.event_name == 'release')"
        for job, enabled, export in (
            (
                builder,
                "inputs.cache && ",
                "format('type=gha,scope={0}-trusted,mode={1}', inputs.cache-scope, inputs.cache-mode)",
            ),
            (mlx, "", "'type=gha,scope=logos-workernode-mlx-trusted,mode=max'"),
        ):
            step = next(s for s in job["steps"] if s.get("uses", "").startswith("docker/build-push-action@"))
            expected = "${{ " + enabled + "inputs.pull-request == '' && " + trusted + " && " + export + " || '' }}"
            self.assertEqual(step["with"]["cache-to"], expected)
            self.assertNotIn("cache-mode", job)

    def test_orchestrator_reports_the_release_tag_or_the_requested_revision(self):
        server = workflow("logos_publish-images.yml")["jobs"]["build-server"]
        self.assertEqual(
            server["with"]["build-args"], "LOGOS_VERSION=${{ github.event.release.tag_name || inputs.revision }}"
        )

    def test_every_image_gets_a_tag_that_names_its_commit(self):
        # The page Deployments deploys these tags: the full hash for main, pr-<number>-<hash> for pull requests.
        main_commit = (
            "type=raw,value=${{ github.sha }},"
            "enable=${{ github.event_name == 'push' && github.ref == 'refs/heads/main' }}"
        )
        pull_request = "type=raw,value=pr-${{ inputs.pull-request }},enable=${{ inputs.pull-request != '' }}"
        pull_request_commit = (
            "type=raw,value=pr-${{ inputs.pull-request }}-${{ inputs.revision }},"
            "enable=${{ inputs.pull-request != '' }}"
        )
        callers = workflow("logos_publish-images.yml")["jobs"]
        for job in (workflow("logos_build-image.yml")["jobs"]["build"], callers["build-workernode-mlx"]):
            meta = next(s for s in job["steps"] if s.get("uses", "").startswith("docker/metadata-action@"))
            tags = meta["with"]["tags"].splitlines()
            self.assertIn(main_commit, tags)
            self.assertIn(pull_request, tags)
            self.assertIn(pull_request_commit, tags)
            self.assertIn("type=semver,pattern={{version}},enable=${{ github.event_name == 'release' }}", tags)
            self.assertEqual(len(tags), 5)
        # A skipped worker build tags the last worker image of the pull request with the commit instead.
        copy = callers["tag-workernode-vllm"]
        self.assertIn("needs.check-workernode-build.outputs.build == 'false'", copy["if"])
        self.assertIn('--tag "$IMAGE:pr-$PULL_REQUEST-$HEAD_SHA"', copy["steps"][-1]["run"])

    def test_cleanup_covers_all_published_packages_and_uses_trusted_code(self):
        published = {
            job["with"]["image"] for job in workflow("logos_publish-images.yml")["jobs"].values() if "uses" in job
        }
        published.add("logos-workernode-mlx")
        script = ROOT / ".github/scripts/cleanup-ghcr.cjs"
        output = subprocess.check_output(
            ["node", "-e", "console.log(JSON.stringify(require(process.argv[1]).packages))", str(script)], text=True
        )
        self.assertEqual(set(json.loads(output)), published)
        cleanup = workflow("logos_cleanup-pr-builds.yml")
        events = cleanup.get("on", cleanup.get(True))
        self.assertEqual(events["pull_request"]["types"], ["closed"])
        self.assertEqual(cleanup["run-name"], "close-${{ github.event.number }}")
        self.assertEqual(set(cleanup["jobs"]), {"request"})
        job = workflow("logos_publish-pr.yml")["jobs"]["cleanup"]
        self.assertEqual(job["steps"][-1]["env"]["PR_NUMBER"], "${{ needs.verify.outputs.number }}")
        self.assertNotIn("pull_request.head.sha", json.dumps(job))
        self.assertIn("cleanup-ghcr.cjs", job["steps"][-1]["with"]["script"])


if __name__ == "__main__":
    unittest.main()
