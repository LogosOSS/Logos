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


def fetch_graph(destination):
    repository = (
        "https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/"
        "resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/"
    )
    destination.mkdir(parents=True, exist_ok=True)
    for source, target, digest in [
        ("onnx/model_O2.onnx", "encoder.onnx", "1de3905029190b398c7d300b530e320cf4b5e7d3dfb9af1429ebd73fd9a16faf"),
        ("vocab.txt", "vocab.txt", "07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3"),
    ]:
        with urllib.request.urlopen(repository + source + "?download=true", timeout=60) as response:
            with (destination / target).open("w+b") as output:
                shutil.copyfileobj(response, output)
                output.seek(0)
                if hashlib.file_digest(output, "sha256").hexdigest() != digest:
                    raise ValueError(f"{target} does not match the pinned model revision")


if __name__ == "__main__":
    destination = Path("/opt/encoder")
    if sys.argv[1] == "graph":
        fetch_graph(destination)
    else:
        extract(sys.argv[1], destination)
