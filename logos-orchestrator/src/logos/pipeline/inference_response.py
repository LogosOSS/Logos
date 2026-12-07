"""Translate worker and job response bodies at the boundary of the inference pipeline."""

import base64
import json
from typing import Any

from logos.errors import upstream_error_message
from logos.logosnode_registry import LogosNodeCommandError
from logos.pipeline.executor import ExecutionResult
from logos.request_content import is_multipart_payload


def decode_worker_response(rpc_result: dict, request_payload: dict) -> tuple[ExecutionResult, tuple[str, str] | None]:
    """Decode an inference reply and retain any upstream detail for logging after timeout classification."""
    status = int(rpc_result.get("status_code", 200))
    body = rpc_result.get("body")
    headers = rpc_result.get("headers") if isinstance(rpc_result.get("headers"), dict) else {}
    content_type = headers.get("content-type")
    binary = "body_encoding" in rpc_result or "body_base64" in rpc_result
    encoded = rpc_result.get("body_base64")
    if binary and (rpc_result.get("body_encoding") != "base64" or not isinstance(encoded, str)):
        raise LogosNodeCommandError("logosnode infer returned invalid binary response metadata")

    raw_body = None
    if status < 400 and binary:
        try:
            raw_body = base64.b64decode(encoded, validate=True)
        except ValueError as exc:
            raise LogosNodeCommandError("logosnode infer returned invalid base64 response data") from exc
        body = {
            "binary_response": True,
            "content_type": content_type or "application/octet-stream",
            "size": len(raw_body),
        }
    elif status < 400 and isinstance(body, str) and is_multipart_payload(request_payload):
        raw_body = body.encode("utf-8")
    elif body is None:
        body = {}

    error = str(rpc_result.get("error") or "").strip() or None
    detail = None
    if status >= 400 and error is None:
        error = f"logosnode infer returned HTTP {status}"
        message = upstream_error_message(body)
        if message:
            detail = (error, f"{error}: {message}")
    if raw_body is None and not isinstance(body, dict):
        body = {"error" if status >= 400 else "response": body}

    result = ExecutionResult(
        success=status < 400,
        response=body,
        error=error,
        usage={},
        is_streaming=False,
        headers=headers,
        status_code=status,
        raw_body=raw_body,
        content_type=content_type,
    )
    return result, detail


def job_response_data(result: ExecutionResult, response_payload: Any, audio_format: str | None) -> Any:
    """Represent a synchronous inference response in the JSON job result."""
    if result.raw_body is None or not result.success:
        return response_payload
    media_type = (result.content_type or "").partition(";")[0].strip().lower()
    if audio_format or media_type.startswith("text/") or media_type in {"application/json", "application/x-subrip"}:
        try:
            text = result.raw_body.decode("utf-8")
        except UnicodeDecodeError:
            pass  # Preserve undecodable bytes even when the provider labels the body as text.
        else:
            return json.loads(text) if audio_format == "json" else text
    return {
        "content_base64": base64.b64encode(result.raw_body).decode("ascii"),
        "content_type": result.content_type or "application/octet-stream",
        "encoding": "base64",
    }
