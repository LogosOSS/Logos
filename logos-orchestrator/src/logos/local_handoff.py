"""Keep a named GPU request on the permitted model and worker selected by the gateway."""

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

    model, sep, provider = selected.partition("/")
    if not sep or not (model.isascii() and model.isdecimal() and provider.isascii() and provider.isdecimal()):
        raise HTTPException(status_code=400, detail="Invalid local deployment selection")
    # Catalog IDs are PostgreSQL integers. Keep arbitrary header input outside int().
    if len(model) > 10 or len(provider) > 10:
        raise HTTPException(status_code=400, detail="Invalid local deployment selection")
    model_id, provider_id = int(model), int(provider)
    if benchmark_provider is not None and benchmark_provider != provider_id:
        raise HTTPException(status_code=403, detail="Selected worker differs from benchmark affinity")
    permitted = [
        d
        for d in deployments
        if d["model_id"] == model_id
        and d["provider_id"] == provider_id
        and normalize_provider_type(d.get("type")) == "logosnode"
    ]
    if not permitted:
        raise HTTPException(status_code=404, detail="Selected local deployment is no longer available for this key")
    return permitted, provider_id
