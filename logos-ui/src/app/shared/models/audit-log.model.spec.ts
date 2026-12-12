import { describe, expect, it } from 'vitest';

import { DeploymentBuild, buildLabel, outcomeLine } from './audit-log.model';

const build = (kind: DeploymentBuild['kind'], pull_request: number | null = null): DeploymentBuild => ({ kind, pull_request });

describe('buildLabel', () => {
  it('says where the image of a deployment comes from', () => {
    expect(buildLabel(build('main'))).toBe('Main');
    expect(buildLabel(build('pull_request', 318))).toBe('PR #318');
    expect(buildLabel(build('release'))).toBe('Release');
    expect(buildLabel(build('moving'))).toBe('Moving tag');
  });

  it('gives a pull request that its tag does not name a plain label', () => {
    expect(buildLabel(build('pull_request'))).toBe('Pull request');
  });

  it('has no label for a tag of no known form', () => {
    expect(buildLabel(build('other'))).toBeNull();
  });
});

describe('outcomeLine', () => {
  it('says what failed and on which deployer', () => {
    expect(outcomeLine({ failure: 'pull_failed', failed_deployer: 'worker-a' })).toBe('Image pull failed · worker-a');
    expect(outcomeLine({ failure: 'verify_failed', failed_deployer: 'core-host' })).toBe('Verification failed · core-host');
  });

  it('names the kind of failure alone when no deployer is known', () => {
    expect(outcomeLine({ failure: 'timed_out', failed_deployer: null })).toBe('Timed out');
  });

  it('has no line when no step failed', () => {
    expect(outcomeLine({ failure: null, failed_deployer: null })).toBeNull();
    // A deployer without a failure has nothing to report.
    expect(outcomeLine({ failure: null, failed_deployer: 'worker-a' })).toBeNull();
  });
});
