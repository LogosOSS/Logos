"""Loopback-free fixture identity endpoint for the private helper network."""

import http.server
import json
import os
import ssl


class Identity(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/user" or self.headers.get("Authorization") != "Bearer fixture-only":
            self.send_error(403)
            return
        body = json.dumps({"login": os.getenv("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent")}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


if __name__ == "__main__":
    with http.server.ThreadingHTTPServer(("", 443), Identity) as server:
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain("/usr/local/share/worker-smoke/cert.pem", "/usr/local/share/worker-smoke/key.pem")
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        server.serve_forever()
