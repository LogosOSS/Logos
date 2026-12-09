# Use the workspace image from the same release as the two Dev services.
ARG WORKSPACE_IMAGE
FROM ${WORKSPACE_IMAGE}
USER root
RUN mkdir -p /usr/local/share/worker-smoke \
  && openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj /CN=api.github.com \
     -addext subjectAltName=DNS:api.github.com -keyout /usr/local/share/worker-smoke/key.pem \
     -out /usr/local/share/worker-smoke/cert.pem \
  && chown agent:agent /usr/local/share/worker-smoke/key.pem
COPY identity.py /usr/local/lib/fixture_identity.py
USER agent
COPY --chmod=755 git-server.sh /usr/local/bin/fixture-git-server
COPY run.py /usr/local/lib/worker_smoke.py
ENTRYPOINT ["python3", "/usr/local/lib/worker_smoke.py"]
