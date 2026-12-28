import { ChangeDetectionStrategy, Component, Input } from '@angular/core';
import { IconTileComponent } from '../icon-tile/icon-tile';

/**
 * What a view shows when it has nothing to list yet: an icon, a title, one or two lines that say what to do next,
 * and an optional action. Put the action inside the element, e.g. a `btn-primary` button.
 */
@Component({
  selector: 'app-empty-state',
  standalone: true,
  imports: [IconTileComponent],
  templateUrl: './empty-state.html',
  styleUrl: './empty-state.scss',
  changeDetection: ChangeDetectionStrategy.Eager,
})
export class EmptyStateComponent {
  /** A PrimeIcons name without the `pi-` prefix. */
  @Input() icon = 'inbox';
  @Input({ required: true }) title!: string;
  @Input() message?: string;
}
