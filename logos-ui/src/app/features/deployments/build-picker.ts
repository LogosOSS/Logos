import {
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  computed,
  inject,
  input,
  output,
  signal,
} from '@angular/core';
import { Build, fullDate } from '../../shared/models/deployment.model';
import { formatDateTime } from '../../shared/utils/date';

/** What a search finds a build by: its title, its tag with the commit hash, and its pull request. */
function searchText(build: Build): string {
  const pullRequest = build.pull_request ? `pr ${build.pull_request} #${build.pull_request}` : '';
  return `${build.title} ${build.tag} ${pullRequest}`.toLowerCase();
}

/**
 * The field of a new deployment: a list of published builds that filters as the admin types, and the freedom to type
 * any other tag. The list is drawn in the page, below the field, so it moves with the field when the page scrolls.
 */
@Component({
  selector: 'app-build-picker',
  standalone: true,
  templateUrl: './build-picker.html',
  styleUrls: ['./deployments-fields.scss', './build-picker.scss'],
  changeDetection: ChangeDetectionStrategy.OnPush,
  // A touch screen may not move the focus on a tap outside, so a press anywhere else closes the list too.
  host: { '(document:pointerdown)': 'onOutsidePress($event)' },
})
export class BuildPicker {
  readonly inputId = input.required<string>();
  readonly builds = input<Build[]>([]);
  /** The tag in the field: of a build, or typed. */
  readonly value = input('');
  readonly loading = input(false);
  readonly disabled = input(false);
  readonly valueChange = output<string>();
  readonly refresh = output<void>();

  readonly open = signal(false);
  /** What the admin typed since the list opened; empty shows every build. */
  private readonly query = signal('');
  readonly activeIndex = signal(0);
  readonly matches = computed(() => {
    const query = this.query().trim().toLowerCase();
    return query ? this.builds().filter((build) => searchText(build).includes(query)) : this.builds();
  });
  readonly activeId = computed(() =>
    this.open() && this.matches()[this.activeIndex()] ? this.optionId(this.activeIndex()) : null,
  );
  readonly emptyText = computed(() => {
    if (this.builds().length > 0) return 'No build matches. The tag is used as typed.';
    return this.loading() ? 'Loading the builds…' : 'There is no finished build to show.';
  });

  readonly formatDateTime = formatDateTime;
  readonly fullDate = fullDate;

  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);

  listId(): string {
    return `${this.inputId()}-builds`;
  }

  optionId(index: number): string {
    return `${this.inputId()}-build-${index}`;
  }

  /** Opens the list with every build, at the one in the field. */
  show(): void {
    if (this.disabled() || this.open()) return;
    this.query.set('');
    this.activeIndex.set(Math.max(0, this.builds().findIndex((b) => b.tag === this.value())));
    this.open.set(true);
    this.revealActive();
  }

  close(): void {
    this.open.set(false);
  }

  toggle(): void {
    if (this.open()) this.close();
    else this.show();
  }

  onInput(text: string): void {
    this.query.set(text);
    this.activeIndex.set(0);
    this.open.set(true);
    this.valueChange.emit(text);
  }

  choose(build: Build): void {
    this.close();
    this.valueChange.emit(build.tag);
  }

  onKeydown(event: KeyboardEvent): void {
    // The buttons keep their own keys.
    if (event.target instanceof HTMLButtonElement) return;
    switch (event.key) {
      case 'ArrowDown':
        event.preventDefault();
        if (this.open()) this.move(1);
        else this.show();
        break;
      case 'ArrowUp':
        event.preventDefault();
        if (this.open()) this.move(-1);
        break;
      case 'Enter': {
        if (!this.open()) break;
        event.preventDefault();
        const build = this.matches()[this.activeIndex()];
        if (build) this.choose(build);
        else this.close();
        this.focusField();
        break;
      }
      case 'Escape':
        if (!this.open()) break;
        event.preventDefault();
        event.stopPropagation();
        this.close();
        this.focusField();
        break;
      case 'Tab':
        this.close();
        break;
    }
  }

  /** The list closes when the focus leaves the field, its buttons and the list. */
  onFocusOut(event: FocusEvent): void {
    if (!this.inside(event.relatedTarget)) this.close();
  }

  onOutsidePress(event: Event): void {
    if (this.open() && !this.inside(event.target)) this.close();
  }

  private inside(target: EventTarget | null): boolean {
    return target instanceof Node && this.host.nativeElement.contains(target);
  }

  private focusField(): void {
    this.host.nativeElement.querySelector('input')?.focus();
  }

  private move(step: number): void {
    const last = this.matches().length - 1;
    this.activeIndex.set(Math.max(0, Math.min(last, this.activeIndex() + step)));
    this.revealActive();
  }

  /** Scrolls the list to the active build once it is drawn. */
  private revealActive(): void {
    setTimeout(() => {
      const option = this.host.nativeElement.querySelector(`#${this.optionId(this.activeIndex())}`);
      option?.scrollIntoView?.({ block: 'nearest' });
    });
  }
}
