"""Validate media references and decode multipart inference payloads."""

import base64
import binascii
from typing import Any
from urllib.parse import urlsplit

MULTIPART_PAYLOAD_KEY = "_logos_multipart"


# A nonempty list is required: vLLM treats an empty allowlist as unrestricted.
DISABLED_MEDIA_DOMAIN = "logos-media-disabled.invalid"
_MEDIA_FIELDS = frozenset(
    {
        "image",
        "image_url",
        "input_image",
        "audio",
        "audio_url",
        "input_audio",
        "video",
        "video_url",
        "input_video",
        "file",
        "file_url",
        "input_file",
        "document",
    }
)


_TEXT_PROFILE_MEDIA_FIELDS = _MEDIA_FIELDS | {
    "multi_modal_data",
    "prompt_embeds",
    "image_embeds",
    "mm_processor_kwargs",
}
_SCHEMA_FIELDS = {"tools", "functions", "response_format", "structured_outputs"}


class InferenceRequestError(ValueError):
    """A request cannot be sent to this worker's inference engine."""

    code = "invalid_request"

    def error_body(self) -> dict[str, Any]:
        return {"error": {"message": str(self), "type": "invalid_request_error", "param": None, "code": self.code}}


class MediaReferenceError(InferenceRequestError):
    """A media reference would access a source outside the worker's policy."""

    code = "invalid_media_url"


def validate_text_generation_input(payload: dict[str, Any], request_path: str | None) -> str:
    """Return one of the static text engine's two inference routes or reject before relay."""
    if request_path is not None and not isinstance(request_path, str):
        raise InferenceRequestError("The inference request path must be a string.")
    endpoint = (request_path or "v1/chat/completions").removeprefix("/")
    if endpoint not in {"v1/completions", "v1/chat/completions"}:
        raise InferenceRequestError("This text-only lane accepts /v1/completions and /v1/chat/completions.")
    if MULTIPART_PAYLOAD_KEY in payload or payload.get("modalities") not in (None, ["text"]):
        raise InferenceRequestError("This text-only lane accepts JSON text requests.")
    tools = payload.get("tools") or []
    if not isinstance(tools, list) or any(
        not isinstance(tool, dict) or tool.get("type") != "function" for tool in tools
    ):
        raise InferenceRequestError("This text-only lane accepts function tools.")
    messages = payload.get("messages", [])
    if not isinstance(messages, list):
        raise InferenceRequestError("Chat messages must be a list.")
    for message in messages:
        if not isinstance(message, dict):
            raise InferenceRequestError("Chat messages must be objects with text content.")
        content = message.get("content")
        if content is None or isinstance(content, str):
            continue
        if not isinstance(content, list) or not all(
            isinstance(part, dict) and part.get("type") == "text" and isinstance(part.get("text"), str)
            for part in content
        ):
            raise InferenceRequestError("This text-only lane accepts only text chat content.")
    return endpoint


def validate_media_references(
    payload: Any, allowed_domains: list[str] | tuple[str, ...] = (), *, text_only: bool = False
) -> None:
    """Validate embedded and remote media. The static text profile rejects either kind.

    Text, tool argument strings and the names of function/output-schema properties
    are descriptions rather than media references.
    """

    def reject() -> None:
        raise MediaReferenceError(
            "Worker media must use base64 data: URLs or HTTP(S) URLs on explicitly allowed media domains; "
            "local files and other URL schemes are not allowed."
        )

    def check_url(value: Any) -> None:
        if not isinstance(value, str):
            reject()
        if any(char.isspace() or ord(char) < 32 or ord(char) == 127 for char in value) or "\\" in value:
            reject()
        if value.startswith("data:"):
            header, separator, encoded = value.partition(",")
            if not separator or not header.endswith(";base64"):
                reject()
            try:
                base64.b64decode(encoded, validate=True)
            except (ValueError, binascii.Error):
                reject()
            return
        try:
            url = urlsplit(value)
            allowed = (
                url.scheme in {"http", "https"}
                and url.hostname in allowed_domains
                and url.username is None
                and url.password is None
                and url.port != 0
            )
        except ValueError:
            reject()
        if not allowed:
            reject()

    def walk(value: Any, media: bool = False, reference: bool = False) -> None:
        if isinstance(value, dict):
            media_type = value.get("type")
            media = media or (isinstance(media_type, str) and media_type in _MEDIA_FIELDS)
            if text_only and (media or not _TEXT_PROFILE_MEDIA_FIELDS.isdisjoint(value)):
                raise InferenceRequestError("This text-only lane does not accept media inputs.")
            for key, child in value.items():
                # Schemas describe data. A property named "image_url" or "file" is text.
                if text_only and value is payload and key in _SCHEMA_FIELDS:
                    continue
                is_media_field = key in _MEDIA_FIELDS
                is_url = key == "url" or key.endswith("_url")
                if is_url and (media or is_media_field):
                    walk(child, media=True, reference=True)
                elif media and key in {"data", "file_data"} and isinstance(child, str):
                    if child.startswith("data:"):
                        check_url(child)
                    else:
                        try:
                            base64.b64decode(child, validate=True)
                        except (ValueError, binascii.Error):
                            reject()
                else:
                    walk(child, media=media or is_media_field, reference=is_media_field)
        elif isinstance(value, list):
            for child in value:
                walk(child, media=media, reference=reference)
        elif reference:
            check_url(value)

    walk(payload)


def httpx_request_parts(payload: dict[str, Any]) -> tuple[dict[str, Any], dict[str, str]]:
    """Return httpx request kwargs and safe upstream headers for a payload."""
    multipart = payload.get(MULTIPART_PAYLOAD_KEY)
    if not isinstance(multipart, dict):
        return {"json": payload}, {"Content-Type": "application/json"}

    data = [(str(name), str(value)) for name, value in multipart.get("fields", [])]
    files: list[tuple[str, tuple]] = []
    for item in multipart.get("files", []):
        try:
            content = base64.b64decode(item["content_base64"], validate=True)
        except (KeyError, ValueError, binascii.Error) as exc:
            raise ValueError("Invalid encoded multipart file") from exc
        files.append(
            (
                str(item.get("field_name") or "file"),
                (
                    str(item.get("filename") or "audio"),
                    content,
                    str(item.get("content_type") or "application/octet-stream"),
                ),
            )
        )
    form_parts = [(name, (None, value)) for name, value in data]
    return {"files": [*form_parts, *files]}, {}
