import { MICRO_CENTS_PER_UNIT } from '../../../shared/utils/currency';
import { trimEndChar } from '../../../shared/utils/text';

const usd = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' });
const subCentUsd = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
  maximumFractionDigits: 8,
});

/** A positive limit below one cent must remain distinguishable from a zero budget. */
export function formatBudget(microCents: number): string {
  const dollars = microCents / MICRO_CENTS_PER_UNIT;
  return (dollars > 0 && dollars < 0.01 ? subCentUsd : usd).format(dollars);
}

/** Only an explicit Unlimited selection can remove a limit. */
export function parseBudgetAmount(value: string): number | undefined {
  const match = /^(\d+)(?:[.,](\d{1,8}))?$/.exec(value.trim());
  if (!match) return undefined;
  const amount = Number(match[1] + (match[2] ?? '').padEnd(8, '0'));
  return Number.isSafeInteger(amount) ? amount : undefined;
}

/** Preserve every micro-cent when a saved budget is edited. */
export function budgetAmount(mc: number | null): string {
  if (mc == null) return '';
  const whole = Math.floor(mc / MICRO_CENTS_PER_UNIT);
  const fraction = trimEndChar(String(mc % MICRO_CENTS_PER_UNIT).padStart(8, '0'), '0');
  return fraction ? `${whole}.${fraction}` : String(whole);
}
