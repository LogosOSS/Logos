/**
 * The environment type of an application key. The orchestrator ranks requests inside a queue tier by it
 * (production first, then test); the free-text environment name only labels the key.
 */
export type KeyEnvironment = 'production' | 'test' | 'development' | 'other';

export interface KeyEnvironmentOption {
  value: KeyEnvironment;
  label: string;
}

export const KEY_ENVIRONMENT_OPTIONS: readonly KeyEnvironmentOption[] = [
  { value: 'production', label: 'Production' },
  { value: 'test', label: 'Test' },
  { value: 'development', label: 'Development' },
  { value: 'other', label: 'Other' },
];

export const DEFAULT_KEY_ENVIRONMENT: KeyEnvironment = 'development';

export const KEY_ENVIRONMENT_NAME_MAX_LENGTH = 64;

/**
 * The environment type for a stored value: trimmed and case-insensitive, with prod, testing and dev accepted.
 * Anything else, including an older free-text name, maps to `other`.
 */
export function toKeyEnvironment(value: string | null | undefined): KeyEnvironment {
  switch ((value ?? '').trim().toLowerCase()) {
    case 'production':
    case 'prod':
      return 'production';
    case 'test':
    case 'testing':
      return 'test';
    case 'development':
    case 'dev':
      return 'development';
    default:
      return 'other';
  }
}

/** The type of a key: its own `environment_type`, or for an older key without one the type its name implies. */
export function keyEnvironmentOf(key: { environment_type?: string | null; environment?: string | null }): KeyEnvironment {
  return toKeyEnvironment(key.environment_type ? key.environment_type : key.environment);
}

/** The label of an environment type, for example `Production`. */
export function keyEnvironmentLabel(type: KeyEnvironment): string {
  return KEY_ENVIRONMENT_OPTIONS.find((option) => option.value === type)?.label ?? type;
}
