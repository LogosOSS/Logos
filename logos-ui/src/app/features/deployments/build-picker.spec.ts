import { Component, signal } from '@angular/core';
import { ComponentFixture, TestBed } from '@angular/core/testing';
import { describe, expect, it, vi } from 'vitest';

import { Build } from '../../shared/models/deployment.model';
import { BuildPicker } from './build-picker';

const MAIN_SHA = 'b15c83c4bfde4bc9188e32afdb1b706e56f526e0';
const PR_SHA = 'fdbf646c7c703d01ff8c4d0fd8ece7e264bb37dc';

@Component({
  imports: [BuildPicker],
  template: `<app-build-picker
    inputId="deploy-tag"
    [builds]="builds"
    [value]="value()"
    (valueChange)="value.set($event)"
    (refresh)="refresh()"
  />
  <button type="button" id="outside">Outside</button>`,
})
class Host {
  readonly builds: Build[] = [
    {
      tag: `pr-263-${PR_SHA}`,
      sha: PR_SHA,
      title: 'Download images early',
      committed_at: '2026-11-28T13:25:08Z',
      pull_request: 263,
    },
    {
      tag: MAIN_SHA,
      sha: MAIN_SHA,
      title: 'Tune prefix caching',
      committed_at: '2026-11-27T23:12:42Z',
      pull_request: null,
    },
  ];
  readonly value = signal(MAIN_SHA);
  readonly refresh = vi.fn();
}

describe('BuildPicker', () => {
  let fixture: ComponentFixture<Host>;
  let root: HTMLElement;

  const input = () => root.querySelector('input') as HTMLInputElement;
  const options = () => Array.from(root.querySelectorAll<HTMLElement>('[role="option"]'));

  function press(key: string): KeyboardEvent {
    const event = new KeyboardEvent('keydown', { key, bubbles: true, cancelable: true });
    input().dispatchEvent(event);
    fixture.detectChanges();
    return event;
  }

  function type(text: string): void {
    input().value = text;
    input().dispatchEvent(new Event('input'));
    fixture.detectChanges();
  }

  async function render(): Promise<void> {
    await TestBed.configureTestingModule({ imports: [Host] }).compileComponents();
    fixture = TestBed.createComponent(Host);
    fixture.detectChanges();
    root = fixture.nativeElement;
    input().focus();
  }

  it('lists title and time first and the short hash last, with the pull request', async () => {
    await render();
    input().click();
    fixture.detectChanges();

    const [pullRequest, main] = options();
    const parts = Array.from(pullRequest.querySelectorAll('.picker__title, time, .picker__pr, code')).map((part) =>
      part.textContent?.trim(),
    );
    expect(parts[0]).toBe('Download images early');
    expect(parts[1]).toMatch(/^28\.11\.2026, \d{2}:\d{2}$/);
    expect(parts.slice(2)).toEqual(['PR 263', 'fdbf646']);
    expect(main.querySelector('.picker__pr')).toBeNull();
    expect(main.getAttribute('aria-selected')).toBe('true');
  });

  it('filters by title, hash and pull request while the admin types', async () => {
    await render();

    type('prefix');
    expect(options()).toHaveLength(1);
    type('fdbf646');
    expect(options()[0].textContent).toContain('Download images early');
    type('#263');
    expect(options()).toHaveLength(1);
    type('1.0.2');
    expect(options()).toHaveLength(0);
    expect(root.textContent).toContain('No build matches. The tag is used as typed.');
    expect(fixture.componentInstance.value()).toBe('1.0.2');
  });

  it('shows every build again when it opens, and picks one with the keyboard', async () => {
    await render();
    type('1.0.2');
    press('Escape');
    expect(options()).toHaveLength(0);

    press('ArrowDown');
    expect(options()).toHaveLength(2);
    expect(input().getAttribute('aria-activedescendant')).toBe('deploy-tag-build-0');
    press('ArrowDown');
    const enter = press('Enter');

    expect(enter.defaultPrevented).toBe(true);
    expect(fixture.componentInstance.value()).toBe(MAIN_SHA);
    expect(options()).toHaveLength(0);
  });

  it('picks a build with a click', async () => {
    await render();
    input().click();
    fixture.detectChanges();

    options()[0].click();
    fixture.detectChanges();

    expect(fixture.componentInstance.value()).toBe(`pr-263-${PR_SHA}`);
    expect(input().value).toBe(`pr-263-${PR_SHA}`);
    expect(input().getAttribute('aria-expanded')).toBe('false');
  });

  it('keeps the keys working after the focus moved into the list', async () => {
    await render();
    input().click();
    fixture.detectChanges();
    const panel = root.querySelector('.picker__panel') as HTMLElement;
    // A click on the scroll bar moves the focus here.
    panel.focus();

    panel.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    fixture.detectChanges();

    expect(options()).toHaveLength(0);
    expect(document.activeElement).toBe(input());
  });

  it('closes when the focus leaves it, and not when it moves within', async () => {
    await render();
    input().click();
    fixture.detectChanges();

    (root.querySelector('.picker__panel') as HTMLElement).focus();
    fixture.detectChanges();
    expect(options()).toHaveLength(2);

    (root.querySelector('#outside') as HTMLButtonElement).focus();
    fixture.detectChanges();
    expect(options()).toHaveLength(0);
  });

  it('closes on a press outside, also if the focus stays', async () => {
    await render();
    input().click();
    fixture.detectChanges();

    root.querySelector('[role="option"]')!.dispatchEvent(new Event('pointerdown', { bubbles: true }));
    fixture.detectChanges();
    expect(options()).toHaveLength(2);

    document.body.dispatchEvent(new Event('pointerdown', { bubbles: true }));
    fixture.detectChanges();
    expect(options()).toHaveLength(0);
  });

  it('draws the list inside the page, below the field', async () => {
    await render();
    input().click();
    fixture.detectChanges();

    // Part of the component, not an overlay on the body: it scrolls with the field.
    expect(root.querySelector('app-build-picker .picker__panel')).not.toBeNull();
  });

  it('asks for a new list with the refresh button', async () => {
    await render();
    (root.querySelector('button[aria-label="Refresh the list of builds"]') as HTMLButtonElement).click();
    expect(fixture.componentInstance.refresh).toHaveBeenCalledOnce();
  });
});
