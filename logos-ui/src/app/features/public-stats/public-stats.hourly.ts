import { ChangeDetectionStrategy, Component, computed, input, signal } from '@angular/core';
import type { PublicLocalArrivalHour, PublicLocalRequestArrivals } from './public-stats.service';

const counts = new Intl.NumberFormat('en-GB', { maximumFractionDigits: 2 });

@Component({
  selector: 'app-public-stats-hourly',
  templateUrl: './public-stats.hourly.html',
  styleUrl: './public-stats.hourly.scss',
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class PublicStatsHourly {
  readonly load = input<PublicLocalRequestArrivals | null>(null);
  protected readonly includeAgent = signal(false);
  protected readonly includeBenchmarks = signal(false);
  protected readonly selected = signal<number | null>(null);
  protected readonly preview = signal<number | null>(null);
  protected readonly slots = computed(() => this.load()?.hours ?? []);
  protected readonly activeSlot = computed(() => this.slots().find(s => s.hour === (this.preview() ?? this.selected())));
  protected readonly maximum = computed(() => Math.max(1, ...this.slots().map(s => this.total(s))));

  protected tick(hour: number): string {
    return String(hour).padStart(2, '0') + ':00';
  }

  protected total(slot: PublicLocalArrivalHour): number {
    return slot.regular + (this.includeAgent() ? slot.agent : 0) + (this.includeBenchmarks() ? slot.benchmark : 0);
  }

  protected count(value: number): string {
    return value > 0 && value < 0.01 ? '<0.01' : counts.format(value);
  }
}
