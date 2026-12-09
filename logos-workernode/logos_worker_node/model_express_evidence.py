"""Recognize a completed TP=1 ModelExpress v0.8.0 peer weight load from engine logs."""

import re

from logos_worker_node.model_express_transport import transport_unsupported


class PeerLoadEvidence:
    def __init__(self) -> None:
        self._main = False
        self._transferred = False
        self.verified = False
        self.transport_rejected = False

    def observe(self, line: str) -> None:
        """Track the transfer, subsequent strategy fallback and final loader result."""
        if transport_unsupported(line):
            self.transport_rejected = True
            self.verified = False
        if self.transport_rejected:
            return
        _, rank, message = line.partition("[Worker 0] ")
        if not rank:
            return
        if message.startswith("MxModelLoader starting"):
            self._main = "p2p_enabled=True, p2p_role=main)" in message
            self._transferred = self.verified = False
        elif self._main:
            if message.startswith(("Trying strategy:", "Strategy rdma failed", "Strategy rdma raised")):
                self._transferred = self.verified = False
            elif re.match(r"\[TIMING\] RDMA transfer complete: [1-9][0-9]* tensors\b", message):
                self._transferred = True
            elif message.startswith("MxModelLoader.load_model() COMPLETE"):
                self.verified = self._transferred
