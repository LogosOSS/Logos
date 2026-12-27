# Two-engine Dev acceptance

Use two disposable Docker engines with the same release of Logos and an isolated Dev database. The test stops the worker and Core, interrupts worker HTTPS, and pushes to a bare Git repository on the worker engine. The model endpoint must accept Anthropic Messages requests. Prepare the stacks, TLS and fixture image as described in the [agent worker guide](../../../docs/admin/agent-worker.md#repeat-the-two-engine-dev-check).

Run the following from one shell with `docker`, `curl` and `jq`. Set `CORE_CONTEXT` and `WORKER_CONTEXT` to the two Docker context names, `AGENT_URL` to the Dev operator API base ending in `/api/agent`, and `AGENT_TOKEN` to an operator bearer. Set `CORE_SERVICE` and `WORKER_TLS_INGRESS` to the **container names** of the Dev Core agent service and its dedicated worker TLS terminator. Use a valid TLS CA for curl. For a private Dev CA set `CURL_CA_BUNDLE`. Select a working model for new sessions in Agents settings.

```sh
set -eu
core() { docker --context "$CORE_CONTEXT" "$@"; }
node() { docker --context "$WORKER_CONTEXT" "$@"; }
api() { curl --fail-with-body --silent --show-error -H "Authorization: Bearer $AGENT_TOKEN" "$@"; }
runner=$(node ps -q --filter label=com.docker.compose.service=agent-worker)
test -n "$runner"
test "$(core info -f '{{.ID}}')" != "$(node info -f '{{.ID}}')"
test "$(node exec "$runner" printenv LOGOS_AGENT_REPO_URL)" = "git://fixture-git/acceptance.git"
node stop "$runner"
name=smoke-$(date +%s)
workspace=$(api -H 'Content-Type: application/json' -d "{\"name\":\"$name\"}" "$AGENT_URL/workspaces" | jq -er .id)
job=$(api -H 'Content-Type: application/json' \
    -d "{\"workspace_id\":$workspace,\"task\":\"Record the remote model response.\",\"open_pull_request\":false}" \
    "$AGENT_URL/sessions" | jq -er 'select(.status=="queued" and .worker_id==null) | .id')
test -z "$(core ps -aq --filter "label=logos.agent.session=$job")"
test -z "$(node ps -aq --filter "label=logos.agent.session=$job")"
node start "$runner"
```

Wait for a running session and a model reply in its transcript. The fixture keeps the workspace alive for up to 15 minutes. Capture the Docker ID and session resource limits, then interrupt the worker's TLS ingress for at least 31 seconds. An operator API sharing that ingress becomes reachable again after it restarts. On a separate operator ingress, the capacity response shows the last contact and the worker becoming unavailable during the outage.

```sh
record() { api "$AGENT_URL/sessions/$job"; }
state() { record | jq -r .status; }
has_state() { test "$(state)" = "$1"; }
has_message() { api "$AGENT_URL/sessions/$job/messages" | jq -e '.messages[0].text | length > 0' >/dev/null; }
wait_for() {
    deadline=$(( $(date +%s) + 360 ))
    until "$@"; do
        case "$(state || true)" in failed|cancelled) record; return 1;; esac
        test "$(date +%s)" -lt "$deadline" || return 1
        sleep 2
    done
}
wait_for has_state running
wait_for has_message
agent=logos-agent-session-$job
cid=$(node inspect -f '{{.Id}}' "$agent")
node inspect -f '{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}} {{.HostConfig.PidsLimit}} {{.HostConfig.ReadonlyRootfs}} {{.HostConfig.NetworkMode}}' "$agent"
test -z "$(core ps -aq --filter "label=logos.agent.session=$job")"
core stop "$WORKER_TLS_INGRESS"
sleep 31
core start "$WORKER_TLS_INGRESS"
core restart "$CORE_SERVICE"
node restart "$runner"
wait_for node exec "$runner" /usr/local/bin/logos-agent-health worker
wait_for has_state running
test "$(node inspect -f '{{.Id}}' "$agent")" = "$cid"
artifact=/var/lib/logos-agent/artifacts/$job
node exec "$runner" touch "$artifact/allow-finish"
```

The first finalizer now writes a receipt after the bare repository accepts its push. It holds its exit so the Core still reports `finalizing`. Kill the runner at this point. Recovery verifies the checkout again and observes the already-published tree.

```sh
wait_for node exec "$runner" test -s "$artifact/fixture-finalizations"
test "$(state)" = finalizing
branch=$(record | jq -er .branch_name)
git_server=$(node ps -q --filter label=com.docker.compose.service=fixture-git)
pushes() { node exec "$git_server" cat /tmp/accepted-pushes | awk -v ref="refs/heads/$branch" '$3==ref'; }
first=$(pushes)
test -n "$first" && test "$(printf '%s\n' "$first" | wc -l)" -eq 1
node kill --signal KILL "$runner"
node start "$runner"
wait_for has_state succeeded
test "$(pushes)" = "$first"
test "$(node exec "$runner" cat "$artifact/fixture-executions" | wc -l)" -eq 1
test "$(node exec "$runner" cat "$artifact/fixture-finalizations" | wc -l)" -eq 2
test -z "$(core ps -aq --filter "label=logos.agent.session=$job")"
api "$AGENT_URL/sessions/$job/messages" | jq -e '.messages[0].text'
```

For a failure, inspect `GET /sessions/<id>/events`, the worker log and `GET /capacity`. A terminal failure ends that run. Use a new workspace for the next run. Check wrong-environment credentials and key revocation with the same installation UUID after the recovery run, following the [identity rotation procedure](../../../docs/admin/agent-worker.md#rotate-revoke-or-replace).
