# Use the workspace image from the same release as the two Dev services.
ARG WORKSPACE_IMAGE
FROM ${WORKSPACE_IMAGE}
COPY --chmod=755 git-server.sh /usr/local/bin/fixture-git-server
COPY run.py /usr/local/lib/worker_smoke.py
ENTRYPOINT ["python3", "/usr/local/lib/worker_smoke.py"]
