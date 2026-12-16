import { Directive, ElementRef, OnDestroy, OnInit, inject, output } from '@angular/core';

/** Emits each time the element is in, or within 600 px of, the visible part of the page. */
@Directive({ selector: '[appWhenVisible]' })
export class WhenVisible implements OnInit, OnDestroy {
  readonly appWhenVisible = output<void>();
  private readonly element = inject<ElementRef<HTMLElement>>(ElementRef).nativeElement;
  private observer: IntersectionObserver | null = null;
  private again: ReturnType<typeof setTimeout> | null = null;

  ngOnInit(): void {
    if (typeof IntersectionObserver === 'undefined') return;
    this.observer = new IntersectionObserver(entries => {
      if (!entries.some(e => e.isIntersecting)) return;
      this.appWhenVisible.emit();
      // An observer reports changes only. Observe again, so that an element that is still visible after
      // the listener added content emits once more.
      this.again = setTimeout(() => { this.observer?.unobserve(this.element); this.observer?.observe(this.element); }, 50);
    }, { rootMargin: '600px' });
    this.observer.observe(this.element);
  }

  ngOnDestroy(): void {
    if (this.again) clearTimeout(this.again);
    this.observer?.disconnect();
  }
}
