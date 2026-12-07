import { HttpErrorResponse } from '@angular/common/http';
import { ChangeDetectionStrategy, Component, computed, inject, OnInit, signal } from '@angular/core';
import { PublicStatsHourly } from '../../../public-stats/public-stats.hourly';
import { PublicLocalRequestArrivals, PublicStatsService } from '../../../public-stats/public-stats.service';
import { MaintenanceWindow, StatisticsService } from '../../services/statistics.service';

@Component({
  selector: 'app-stats-maintenance-schedule',
  imports: [PublicStatsHourly],
  templateUrl: './maintenance-schedule.html',
  styleUrl: './maintenance-schedule.scss',
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class MaintenanceSchedule implements OnInit {
  private readonly statistics = inject(StatisticsService);
  private readonly usage = inject(PublicStatsService);
  protected readonly window = signal<MaintenanceWindow | null>(null);
  protected readonly start = signal('');
  protected readonly end = signal('');
  protected readonly saving = signal(false);
  protected readonly windowError = signal('');
  protected readonly saved = signal(false);
  protected readonly hourlyLoad = signal<PublicLocalRequestArrivals | null>(null);
  protected readonly loadState = signal<'loading' | 'ready' | 'error'>('loading');
  protected readonly changed = computed(() => {
    const current = this.window();
    return !!current && (this.start() !== current.start || this.end() !== current.end);
  });
  protected readonly valid = computed(() => {
    const minutes = (clock: string) => {
      const [hour, minute] = clock.split(':').map(Number);
      return hour * 60 + minute;
    };
    return minutes(this.end()) - minutes(this.start()) > 10;
  });

  ngOnInit(): void {
    void this.loadWindow();
    void this.loadHourly();
  }

  protected async loadHourly(): Promise<void> {
    this.loadState.set('loading');
    try {
      const stats = await this.usage.getStats('30');
      this.hourlyLoad.set(stats.local_request_arrivals ?? null);
      this.loadState.set('ready');
    } catch {
      this.loadState.set('error');
    }
  }

  private showWindow(window: MaintenanceWindow): void {
    this.window.set(window);
    this.start.set(window.start);
    this.end.set(window.end);
  }

  protected async loadWindow(): Promise<void> {
    this.windowError.set('');
    try {
      this.showWindow(await this.statistics.getMaintenanceWindow());
    } catch {
      this.window.set(null);
      this.windowError.set('Could not load the maintenance window.');
    }
  }

  protected async save(event: Event): Promise<void> {
    event.preventDefault();
    const expected = this.window();
    if (!expected || !this.valid() || !this.changed() || this.saving()) return;
    this.saving.set(true);
    this.windowError.set('');
    this.saved.set(false);
    try {
      this.showWindow(await this.statistics.saveMaintenanceWindow(this.start(), this.end(), expected));
      this.saved.set(true);
    } catch (error) {
      if (error instanceof HttpErrorResponse && error.status === 409) {
        await this.loadWindow();
        if (this.window()) {
          this.windowError.set('The window changed while you were editing. Review the latest times before saving.');
        }
      } else {
        this.windowError.set('Could not save the maintenance window. Try again.');
      }
    } finally {
      this.saving.set(false);
    }
  }
}
