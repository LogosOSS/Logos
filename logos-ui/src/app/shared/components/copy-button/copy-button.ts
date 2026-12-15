import { ChangeDetectionStrategy, Component, OnChanges, OnDestroy, input, output, signal } from '@angular/core';

const FEEDBACK_MS = 2000;

@Component({
  selector: 'app-copy-button',
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { style: 'display: inline-flex; flex-shrink: 0;' },
  template: `
    <button type="button" class="btn-copy" [class.btn-copy--icon]="iconOnly()"
      [class.btn-copy--ok]="state() === 'ok'" [class.btn-copy--error]="state() === 'failed'"
      (click)="copy()">
      <i class="pi" [class.pi-copy]="state() === 'idle'" [class.pi-check]="state() === 'ok'"
        [class.pi-times]="state() === 'failed'" aria-hidden="true"></i>
      <span aria-live="polite">{{ state() === 'ok' ? 'Copied' : state() === 'failed' ? 'Copy failed' : label() }}</span>
    </button>
  `,
})
export class CopyButton implements OnChanges, OnDestroy {
  /** Pass a function to build a large report only when the user clicks. */
  readonly text = input.required<string | (() => string)>();
  readonly label = input('Copy');
  readonly iconOnly = input(false);
  readonly copied = output<void>();
  readonly failed = output<void>();
  protected readonly state = signal<'idle' | 'ok' | 'failed'>('idle');
  private timer?: ReturnType<typeof setTimeout>;
  private attempt = 0;

  async copy(): Promise<void> {
    const attempt = ++this.attempt;
    const source = this.text();
    let ok = true;
    try {
      const text = typeof source === 'function' ? source() : source;
      if (!text) return;
      await navigator.clipboard.writeText(text);
    } catch {
      ok = false;
    }
    // A key can rotate or a different log can open while clipboard permission is pending.
    if (attempt !== this.attempt) return;
    clearTimeout(this.timer);
    this.state.set(ok ? 'ok' : 'failed');
    this.timer = setTimeout(() => this.state.set('idle'), FEEDBACK_MS);
    (ok ? this.copied : this.failed).emit();
  }

  ngOnChanges(): void {
    this.reset();
  }

  ngOnDestroy(): void {
    this.reset();
  }

  private reset(): void {
    this.attempt++;
    clearTimeout(this.timer);
    this.state.set('idle');
  }
}
