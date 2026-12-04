const packages = Object.freeze([
  'logos-orchestrator',
  'logos-webservice',
  'logos-gateway',
  'logos-ui',
  'logos-db',
  'logos-workernode-vllm',
  'logos-workernode-mlx',
  'logos-node-manager',
  'logos-agent',
  'logos-agent-core',
  'logos-agent-gateway',
  'logos-agent-model-relay',
  'logos-rate-gateway',
  'logos-agent-workspace',
]);

// A pull request publishes pr-<number> and, for each commit, pr-<number>-<commit hash>. A version belongs to the
// pull request alone when all of its tags are among these.
function exclusiveToPull(version, pull_number) {
  const tags = version.metadata?.container?.tags;
  const own = new RegExp(`^pr-${pull_number}(-[0-9a-f]{40})?$`);
  return Boolean(tags?.length) && tags.every(tag => own.test(tag));
}

async function missingIsEmpty(operation) {
  try {
    return await operation();
  } catch (error) {
    if (error.status === 404) return undefined;
    throw error;
  }
}

async function cleanup({ github, context, core }) {
  const pull_number = context.payload.pull_request.number;
  const pull = await github.rest.pulls.get({ ...context.repo, pull_number });
  if (pull.data.state !== 'closed') {
    core.info(`PR ${pull_number} is open; keeping its images.`);
    return;
  }

  for (const package_name of packages) {
    const params = { org: context.repo.owner, package_type: 'container', package_name };
    // Snapshot all pages before deleting, so pagination cannot skip versions.
    const versions = await missingIsEmpty(() => github.paginate(
      github.rest.packages.getAllPackageVersionsForPackageOwnedByOrg,
      { ...params, per_page: 100 },
    ));
    for (const version of versions || []) {
      // GHCR deletes entire versions, not individual tags. Keep shared tags
      // and untagged manifests, which may be children of a live image index.
      if (!exclusiveToPull(version, pull_number)) continue;
      const target = { ...params, package_version_id: version.id };
      const current = await missingIsEmpty(() => github.rest.packages.getPackageVersionForOrganization(target));
      if (!current || !exclusiveToPull(current.data, pull_number)) continue;
      // A PR can be reopened while packages are being enumerated.
      const latestPull = await github.rest.pulls.get({ ...context.repo, pull_number });
      if (latestPull.data.state !== 'closed') return;
      await missingIsEmpty(() => github.rest.packages.deletePackageVersionForOrg(target));
      core.info(`Removed ${package_name}:${current.data.metadata.container.tags.join(', ')} (version ${version.id}).`);
    }
  }
}

module.exports = { cleanup, packages };
