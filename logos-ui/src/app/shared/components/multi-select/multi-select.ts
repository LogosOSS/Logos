import { ChangeDetectionStrategy, Component, computed, input, output, signal } from '@angular/core';
import { CdkConnectedOverlay, CdkOverlayOrigin } from '@angular/cdk/overlay';
import { A11yModule } from '@angular/cdk/a11y';
import { AppSelectOption } from '../select/select';

@Component({
  selector: 'app-multi-select',
  imports: [CdkConnectedOverlay, CdkOverlayOrigin, A11yModule],
  templateUrl: './multi-select.html',
  styleUrl: './multi-select.scss',
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class MultiSelectComponent {
  readonly options = input<AppSelectOption[]>([]);
  readonly values = input<string[]>([]);
  readonly label = input.required<string>();
  readonly valuesChange = output<string[]>();
  /**
   * Options shown as checked without being part of `values` — group entries
   * whose members are all selected render checked through this, while the
   * selection and the summary keep counting the real members.
   */
  readonly extraChecked = input<string[]>([]);
  readonly opened = signal(false);
  readonly query = signal('');
  /**
   * The visible rows with their group context: an entry below a group row
   * reads as a member of it, so the template can indent members and style
   * the group rows as headings.
   */
  readonly rows = computed(() => {
    const query = this.query().trim().toLocaleLowerCase();
    let seenGroup = false;
    return this.options()
      .filter((option) => option.label.toLocaleLowerCase().includes(query))
      .map((option) => {
        const group = option.group === true;
        const row = { option, member: seenGroup && !group };
        if (group) seenGroup = true;
        return row;
      });
  });
  readonly summary = computed(() => {
    const values = this.values();
    if (!values.length) return `All ${this.label().toLocaleLowerCase()}`;
    if (values.length === 1)
      return this.options().find((option) => option.value === values[0])?.label ?? values[0];
    return `${values.length} ${this.label().toLocaleLowerCase()}`;
  });

  toggle(): void {
    this.query.set('');
    this.opened.update((open) => !open);
  }

  select(value: string): void {
    const values = this.values();
    this.valuesChange.emit(
      values.includes(value) ? values.filter((item) => item !== value) : [...values, value],
    );
  }

  isChecked(value: string): boolean {
    return this.values().includes(value) || this.extraChecked().includes(value);
  }
}
