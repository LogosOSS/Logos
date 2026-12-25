"""Deterministic media responses for the GPU-less lane."""

import hashlib
from email import policy
from email.parser import BytesParser


def serve(handler, path):
    if path == "/v1/audio/speech":
        body = handler._read_json()
        if not isinstance(body.get("input"), str):
            handler._send(400, {"error": "missing speech input"})
            return
        audio = b"RIFF\x00\xff" + hashlib.sha256(body["input"].encode()).digest()
        handler.send_response(200)
        handler.send_header("Content-Type", "audio/wav")
        handler.send_header("Content-Length", str(len(audio)))
        handler.end_headers()
        handler.wfile.write(audio)
        return
    size = int(handler.headers.get("Content-Length", 0))
    if not 0 < size < 2 * 1024 * 1024:
        handler._send(400, {"error": "expected a small multipart audio sample"})
        return
    media = handler.headers["Content-Type"].encode("ascii")
    envelope = BytesParser(policy=policy.default).parsebytes(
        b"Content-Type: " + media + b"\r\n\r\n" + handler.rfile.read(size)
    )
    fields = {p.get_param("name", header="content-disposition"): p for p in envelope.iter_parts()}
    if not {"model", "file"} <= fields.keys() or fields["file"].get_content_type() != "audio/wav":
        handler._send(422, {"error": "missing audio fields"})
        return
    digest = hashlib.sha256(fields["file"].get_payload(decode=True)).hexdigest()
    text = path.rsplit("/", 1)[-1] + " " + digest
    handler._send(200, {"text": text, "duration": 2.0505, "usage": {"type": "duration", "seconds": 2.0505}})
