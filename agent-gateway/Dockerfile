# The model gateway the agent's session containers talk to.
#
# The configuration is baked in rather than bind-mounted from the host. A
# deployment of this stack copies exactly one file to its VM — the compose
# file — so a mount of `./agent-gateway/nginx.conf` resolved to a path that
# does not exist there, Docker created an empty *directory* in its place,
# and nginx came up with its stock configuration: no /v1 proxying, no
# credential injection, no /healthz. The container then failed its health
# check forever and the runner's `service_healthy` dependency never
# released. Shipping the file inside the image removes the whole class of
# that failure.
#
# It stays a *template*: the image's entrypoint runs envsubst over
# /etc/nginx/templates at container start, which is what puts
# ${LOGOS_INTERNAL_SECRET} into the live configuration — the key belongs in
# the running container, not in an image layer. internal-secret.envsh runs
# just before envsubst and escapes the secret for the quoted string it is
# placed in.
FROM nginx:1.31-alpine

RUN mkdir -p /run/logos-agent-model

COPY agent-gateway/nginx.conf /etc/nginx/templates/default.conf.template
COPY --chmod=755 agent-gateway/internal-secret.envsh /docker-entrypoint.d/18-internal-secret.envsh
COPY agent-gateway/remote-model-gateway.conf.template agent-gateway/remote-model-proxy.conf.template /etc/nginx/
COPY --chmod=755 agent-gateway/select-model-gateway.sh /docker-entrypoint.d/17-select-model-gateway.sh
