import { Component, Input, ChangeDetectionStrategy, InjectionToken, inject } from '@angular/core';
import { isSeasonalFeaturesEnabled } from '../../../core/auth/keycloak';

/** Whether seasonal decorations are on; read from /api/info at startup. */
export const SEASONAL_FEATURES_ENABLED = new InjectionToken<boolean>('SEASONAL_FEATURES_ENABLED', {
  providedIn: 'root',
  factory: isSeasonalFeaturesEnabled,
});

/** Whether the date falls on 24, 25 or 26 December in the browser's time zone. */
export function isChristmas(date: Date): boolean {
  return date.getMonth() === 11 && date.getDate() >= 24 && date.getDate() <= 26;
}

@Component({
  selector: 'app-logo',
  standalone: true,
  templateUrl: './logo.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './logo.scss',
})
export class Logo {
  @Input() size = 42;
  /** Chosen when the logo is created; a page reload picks up a new day. */
  readonly christmas = inject(SEASONAL_FEATURES_ENABLED) && isChristmas(new Date());
}
