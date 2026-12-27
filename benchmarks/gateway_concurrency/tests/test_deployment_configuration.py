"""Check the environment that Compose actually gives the gateway container."""

import json
import os
import shutil
import subprocess
import unittest
from pathlib import Path


@unittest.skipUnless(shutil.which("docker"), "Docker Compose is required")
class DeploymentConfigurationTest(unittest.TestCase):
    def test_gateway_capacity_reaches_production_and_development_containers(self):
        root = Path(__file__).resolve().parents[3]
        for compose in ("docker-compose.yaml", "docker-compose.dev.yaml"):
            for value, expected in ((None, "0"), ("", "0"), ("0", "0"), ("128", "128")):
                with self.subTest(compose=compose, value=value):
                    env = dict(os.environ)
                    env.update(
                        LOGOS_DB_PASSWORD="configuration-test",
                        LOGOS_REDIS_PASSWORD="configuration-test",
                        KEYCLOAK_ISSUER_URI="https://example.invalid/realms/test",
                    )
                    env.pop("LOGOS_GATEWAY_MAX_IN_FLIGHT", None)
                    if value is not None:
                        env["LOGOS_GATEWAY_MAX_IN_FLIGHT"] = value
                    result = subprocess.run(
                        ["docker", "compose", "--env-file", os.devnull, "-f", compose, "config", "--format", "json"],
                        cwd=root,
                        env=env,
                        capture_output=True,
                        text=True,
                        check=True,
                    )
                    service = json.loads(result.stdout)["services"]["logos-gateway"]
                    self.assertEqual(service["environment"]["LOGOS_GATEWAY_MAX_IN_FLIGHT"], expected)

    def stack_configs(self):
        root = Path(__file__).resolve().parents[3]
        env = {
            **os.environ,
            "LOGOS_DB_PASSWORD": "configuration-test",
            "LOGOS_REDIS_PASSWORD": "valkey-configuration-test",
            "KEYCLOAK_ISSUER_URI": "https://example.invalid/realms/test",
        }
        for compose in (
            "docker-compose.yaml",
            "docker-compose.dev.yaml",
            "e2e/harness/stack/docker-compose.e2e.yaml",
        ):
            result = subprocess.run(
                [
                    "docker",
                    "compose",
                    "--env-file",
                    os.devnull,
                    "-f",
                    compose,
                    "--profile",
                    "*",
                    "config",
                    "--format",
                    "json",
                ],
                cwd=root,
                env=env,
                capture_output=True,
                text=True,
                check=True,
            )
            yield compose, json.loads(result.stdout)

    def test_traefik_uses_a_private_discovery_socket(self):
        for compose, config in self.stack_configs():
            with self.subTest(compose=compose):
                services = config["services"]
                traefik = services["traefik"]
                proxy = services["traefik-discovery"]
                volume = "traefik-discovery"
                path = "/run/logos-discovery"
                consumers = {
                    name
                    for name, service in services.items()
                    if any(m.get("source") == volume for m in service.get("volumes", []))
                }
                self.assertEqual(consumers, {"traefik", "traefik-discovery"})
                self.assertIn(f"--providers.docker.endpoint=unix://{path}/docker.sock", traefik["command"])
                router_mounts = {m["source"]: m for m in traefik["volumes"]}
                self.assertNotIn("/var/run/docker.sock", router_mounts)
                self.assertEqual(router_mounts[volume]["target"], path)
                self.assertTrue(router_mounts[volume]["read_only"])
                self.assertIn("traefik-discovery", traefik["depends_on"])
                mounts = {m["target"]: m for m in proxy["volumes"]}
                self.assertEqual(mounts[path]["source"], volume)
                self.assertTrue(mounts["/var/run/docker.sock"]["read_only"])
                self.assertEqual(proxy["network_mode"], "none")
                self.assertEqual(proxy["command"], ["serve", "--config", "/etc/sockguard/traefik.yaml"])
                self.assertEqual(proxy["environment"]["SOCKGUARD_LISTEN_SOCKET"], path + "/docker.sock")
                self.assertEqual(
                    proxy["environment"]["SOCKGUARD_RESPONSE_VISIBLE_RESOURCE_LABELS"],
                    f"com.docker.compose.project={config['name']},traefik.enable=true",
                )

    def test_all_stacks_use_the_same_ephemeral_valkey_image(self):
        images = set()
        for compose, config in self.stack_configs():
            with self.subTest(compose=compose):
                services = config["services"]
                store = services["logos-valkey"]
                if not compose.startswith("e2e/"):
                    self.assertEqual(store["container_name"], "logos-valkey")
                images.add(store["image"])
                self.assertRegex(store["image"], r"^valkey/valkey:\d+\.\d+\.\d+-alpine@sha256:[a-f0-9]{64}$")
                self.assertEqual(store["command"][:5], ["valkey-server", "--save", "", "--appendonly", "no"])
                self.assertIn("/data", store["tmpfs"])
                self.assertNotIn("ports", store)
                self.assertEqual(store["healthcheck"]["test"], ["CMD", "valkey-cli", "-e", "ping"])
                for service in (services["logos-gateway"], services["logos-webservice"]):
                    self.assertEqual(service["depends_on"]["logos-valkey"]["condition"], "service_healthy")
                    self.assertEqual(service["environment"]["REDIS_HOST"], "logos-valkey")
                if compose == "docker-compose.yaml":
                    password = "valkey-configuration-test"
                    self.assertEqual(store["command"][5:], ["--requirepass", password])
                    self.assertEqual(store["environment"]["VALKEYCLI_AUTH"], password)
                    for service in (services["logos-gateway"], services["logos-webservice"]):
                        self.assertEqual(service["environment"]["REDIS_PASSWORD"], password)
        self.assertEqual(len(images), 1)
