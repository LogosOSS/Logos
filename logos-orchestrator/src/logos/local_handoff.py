"""Restrict named GPU requests to the workers eligible under gateway policy."""

from typing import Optional

from fastapi import HTTPException

from logos.dbutils.types import Deployment, normalize_provider_type

LOCAL_DEPLOYMENT_HEADER = "x-logos-gateway-local-deployment"


def constrain_local_deployment(
    headers: dict[str, str],
    deployments: list[Deployment],
    benchmark_provider: Optional[int] = None,
) -> tuple[list[Deployment], Optional[int]]:
    # A selector only narrows an authenticated key's deployments. It never grants
    # access or substitutes for the active-job check on a benchmark credential.
    selected = next((v for k, v in headers.items() if k.lower() == LOCAL_DEPLOYMENT_HEADER), None)
    if selected is None:
        if benchmark_provider is None:
            return deployments, None
        return [d for d in deployments if d["provider_id"] == benchmark_provider], benchmark_provider

    model, sep, selector = selected.partition("/")
    candidates = selector.startswith("~")
    providers = selector.removeprefix("~").split(",") if candidates else [selector]
    # Catalog IDs are PostgreSQL integers. Bound input before converting to int.
    if not sep or any(not (v.isascii() and v.isdecimal() and len(v) <= 10) for v in [model, *providers]):
        raise HTTPException(status_code=400, detail="Invalid local deployment selection")
    model_id, provider_ids = int(model), {int(provider) for provider in providers}
    if benchmark_provider is not None and benchmark_provider not in provider_ids:
        raise HTTPException(status_code=403, detail="Selected worker differs from benchmark affinity")
    required = benchmark_provider if candidates else int(selector)
    permitted = [
        d
        for d in deployments
        if d["model_id"] == model_id
        and d["provider_id"] in provider_ids
        and (required is None or d["provider_id"] == required)
        and normalize_provider_type(d.get("type")) == "logosnode"
    ]
    if not permitted:
        raise HTTPException(status_code=404, detail="Selected local deployment is no longer available for this key")
    return permitted, required
