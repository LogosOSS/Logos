"""Extract the pinned CPU runtime library and its notices for a Linux build."""

import hashlib
import shutil
import sys
import tempfile
import urllib.request
from pathlib import Path
from zipfile import ZipFile

WHEELS = {
    "amd64": (
        "https://files.pythonhosted.org/packages/92/74/1f7c51522822e93aa91f633ebcd75688e2deebeca5901b2e6da8a8c5ad7c/"
        "onnxruntime-1.32.0-cp313-cp313-manylinux_2_28_x86_64.whl",
        "02ea12a28c069ea8510093d95a7f6ff8126bfd9fc5c0d3381c03b80fb2b424ba",
    ),
    "arm64": (
        "https://files.pythonhosted.org/packages/96/c7/26be6be3ebe42597a521645a7bb18701ce0716af87af0cd2c9281d2e84a5/"
        "onnxruntime-1.32.0-cp313-cp313-manylinux_2_28_aarch64.whl",
        "54d02baff2df38777b4c3cc7af326406fe8b8a48f54720f4c446d2d327920a79",
    ),
}


def extract(architecture, destination):
    url, digest = WHEELS[architecture]
    destination.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryFile() as archive:
        with urllib.request.urlopen(url, timeout=60) as source:
            shutil.copyfileobj(source, archive)
        archive.seek(0)
        if hashlib.file_digest(archive, "sha256").hexdigest() != digest:
            raise ValueError(f"ONNX Runtime wheel checksum mismatch for {architecture}")
        with ZipFile(archive) as wheel:
            for source, target in [
                ("onnxruntime/capi/libonnxruntime.so.1.32.0", "libonnxruntime.so"),
                ("onnxruntime/LICENSE", "LICENSE-onnxruntime"),
                ("onnxruntime/ThirdPartyNotices.txt", "ThirdPartyNotices.txt"),
            ]:
                (destination / target).write_bytes(wheel.read(source))


if __name__ == "__main__":
    extract(sys.argv[1], Path(sys.argv[2]))
