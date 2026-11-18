import {
  DEFAULT_KEY_ENVIRONMENT,
  KEY_ENVIRONMENT_OPTIONS,
  keyEnvironmentLabel,
  keyEnvironmentOf,
  toKeyEnvironment,
} from './key-environment';

describe('key environment', () => {
  it('offers production, test, development and other', () => {
    expect(KEY_ENVIRONMENT_OPTIONS.map((o) => o.value)).toEqual(['production', 'test', 'development', 'other']);
  });

  it('defaults to development', () => {
    expect(DEFAULT_KEY_ENVIRONMENT).toBe('development');
  });

  it('maps stored text to a type, leniently', () => {
    expect(toKeyEnvironment('test')).toBe('test');
    expect(toKeyEnvironment(' Prod ')).toBe('production');
    expect(toKeyEnvironment('production')).toBe('production');
    expect(toKeyEnvironment('TESTING')).toBe('test');
    expect(toKeyEnvironment('dev')).toBe('development');
    expect(toKeyEnvironment('development')).toBe('development');
    expect(toKeyEnvironment('staging-eu')).toBe('other');
    expect(toKeyEnvironment(null)).toBe('other');
    expect(toKeyEnvironment('')).toBe('other');
  });

  it('prefers the stored type and falls back to the name for older keys', () => {
    expect(keyEnvironmentOf({ environment_type: 'test', environment: 'prod' })).toBe('test');
    expect(keyEnvironmentOf({ environment_type: null, environment: 'prod' })).toBe('production');
    expect(keyEnvironmentOf({ environment: 'staging' })).toBe('other');
  });

  it('labels a type', () => {
    expect(keyEnvironmentLabel('production')).toBe('Production');
  });
});
