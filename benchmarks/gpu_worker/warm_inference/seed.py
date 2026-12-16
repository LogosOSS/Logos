"""Populate a disposable copy of the E2E database with the measured worker's permissions and profiles."""

import os
from unittest.mock import patch

import psycopg2
from harness.stack import bootstrap_benchmark


def seed():
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as connection, connection.cursor() as cursor:
        cursor.execute("SELECT current_database()")
        if cursor.fetchone()[0] != "logos_migration_inference":
            raise ValueError("use a fresh E2E database clone named logos_migration_inference")
        cursor.execute(
            """INSERT INTO providers(id,name,provider_type,base_url,privacy_level,auth_name,auth_format,api_key)
            VALUES(344503,'migration-inference','logosnode','http://simulated-worker.invalid','LOCAL','','{}',
            'migration-inference-fixture')"""
        )
        with patch.object(bootstrap_benchmark, "_psql", cursor.execute):
            bootstrap_benchmark.seed_models_and_permissions()
            bootstrap_benchmark.seed_provider_links([344503])
            bootstrap_benchmark.seed_calibrated_profiles([344503])


if __name__ == "__main__":
    seed()
