import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { Logo, SEASONAL_FEATURES_ENABLED, isChristmas } from './logo';

describe('Logo', () => {
  afterEach(() => vi.useRealTimers());

  function hatShown(date: Date, enabled: boolean): boolean {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(date);
    TestBed.configureTestingModule({ providers: [{ provide: SEASONAL_FEATURES_ENABLED, useValue: enabled }] });
    const fixture = TestBed.createComponent(Logo);
    fixture.detectChanges();
    return fixture.nativeElement.querySelector('[data-testid="logo-santa-hat"]') !== null;
  }

  it.each([
    { name: 'on 24 December with seasonal features', date: new Date(2026, 11, 24, 0, 0), enabled: true, expected: true },
    { name: 'on 26 December with seasonal features', date: new Date(2026, 11, 26, 23, 59), enabled: true, expected: true },
    { name: 'on 23 December with seasonal features', date: new Date(2026, 11, 23, 23, 59), enabled: true, expected: false },
    { name: 'on 27 December with seasonal features', date: new Date(2026, 11, 27, 0, 0), enabled: true, expected: false },
    { name: 'on 25 December without seasonal features', date: new Date(2026, 11, 25, 12, 0), enabled: false, expected: false },
  ])('shows the Santa hat only $name when expected', ({ date, enabled, expected }) => {
    expect(hatShown(date, enabled)).toBe(expected);
  });

  it('is off when the runtime config does not enable it', () => {
    expect(TestBed.inject(SEASONAL_FEATURES_ENABLED)).toBe(false);
  });

  it('treats 24 to 26 December of any year as Christmas', () => {
    expect(isChristmas(new Date(2030, 11, 25))).toBe(true);
    expect(isChristmas(new Date(2030, 10, 25))).toBe(false);
  });
});
