import { CdkTrapFocus } from '@angular/cdk/a11y';
import { CdkConnectedOverlay } from '@angular/cdk/overlay';
import { afterNextRender, ChangeDetectionStrategy, Component, computed, ElementRef, inject, Injector, input, output, signal } from '@angular/core';
import type { benchmarkProgress } from './benchmark-progress';

type TimelinePoint = ReturnType<typeof benchmarkProgress>[number]['points'][number];

@Component({
  selector: 'button[appBenchmarkChange]',
  imports: [CdkConnectedOverlay, CdkTrapFocus],
  templateUrl: './benchmark-change-button.html',
  styleUrl: './benchmark-change-button.scss',
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: {
    'aria-haspopup': 'dialog',
    '[attr.aria-expanded]': 'opened()',
    '(click)': 'open()',
  },
})
export class BenchmarkChangeButton {
  readonly point = input.required<TimelinePoint>({ alias: 'appBenchmarkChange' });
  readonly showRun = output<void>();
  readonly sections = computed(() => {
    const changes = this.point().settingsChanges;
    return [
      { label: 'Changes behind this marker', rows: changes.filter(change => change.boundary) },
      { label: 'Other run settings', rows: changes.filter(change => !change.boundary) },
    ].filter(section => section.rows.length);
  });
  readonly opened = signal(false);
  readonly trigger = inject<ElementRef<HTMLButtonElement>>(ElementRef);
  private readonly injector = inject(Injector);

  open(): void {
    // Pointer activation doesn't always focus a button. The focus trap returns here on close.
    this.trigger.nativeElement.focus({ preventScroll: true });
    this.opened.set(true);
  }

  close(): void {
    this.opened.set(false);
    afterNextRender(() => this.trigger.nativeElement.focus({ preventScroll: true }), { injector: this.injector });
  }

  revealRun(): void {
    this.opened.set(false);
    // Let the trap restore focus before moving it to the benchmark in the plot.
    afterNextRender(() => this.showRun.emit(), { injector: this.injector });
  }
}
