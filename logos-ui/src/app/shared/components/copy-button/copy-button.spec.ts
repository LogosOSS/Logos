import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { CopyButton } from './copy-button';

describe('CopyButton', () => {
  let written: string[];
  let refuse: boolean;

  beforeEach(() => {
    written = [];
    refuse = false;
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: {
      writeText: (text: string) => refuse ? Promise.reject(new Error('denied')) : (written.push(text), Promise.resolve()),
    } });
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  });
  afterEach(() => { vi.useRealTimers(); Reflect.deleteProperty(navigator, 'clipboard'); });

  async function render(text: string | (() => string), label?: string) {
    const fixture = TestBed.createComponent(CopyButton);
    fixture.componentRef.setInput('text', text);
    if (label) fixture.componentRef.setInput('label', label);
    await fixture.whenStable();
    const button = fixture.nativeElement.querySelector('button') as HTMLButtonElement;
    const click = async () => { button.click(); await Promise.resolve(); await Promise.resolve(); await fixture.whenStable(); };
    return { fixture, button, click };
  }

  it('copies the text and shows the result for two seconds', async () => {
    const { fixture, button, click } = await render('sk-test', 'Copy key');
    expect(button.textContent!.trim()).toBe('Copy key');
    expect(button.querySelector('i.pi-copy')).not.toBeNull();
    await click();
    expect(written).toEqual(['sk-test']);
    expect(button.textContent!.trim()).toBe('Copied');
    expect(button.classList).toContain('btn-copy--ok');
    vi.advanceTimersByTime(2000);
    await fixture.whenStable();
    expect(button.textContent!.trim()).toBe('Copy key');
  });

  it('builds a text given as a function only on a click', async () => {
    const build = vi.fn(() => 'report');
    const { click } = await render(build);
    expect(build).not.toHaveBeenCalled();
    await click();
    expect(written).toEqual(['report']);
  });

  it('says when the browser refuses the clipboard write', async () => {
    refuse = true;
    const { fixture, button, click } = await render('text');
    const failed = vi.fn();
    fixture.componentInstance.failed.subscribe(failed);
    await click();
    expect(button.textContent!.trim()).toBe('Copy failed');
    expect(button.classList).toContain('btn-copy--error');
    expect(failed).toHaveBeenCalledOnce();
  });

  it('discards feedback when the key changes while permission is pending', async () => {
    const { fixture, button } = await render('first');
    let finish!: () => void;
    const pending = new Promise<void>(resolve => { finish = resolve; });
    vi.spyOn(navigator.clipboard, 'writeText').mockReturnValueOnce(pending);
    button.click();
    fixture.componentRef.setInput('text', 'second');
    await fixture.whenStable();
    finish();
    await pending;
    await fixture.whenStable();
    expect(button.textContent!.trim()).toBe('Copy');
  });

  it('does nothing without a text', async () => {
    const { button, click } = await render('');
    await click();
    expect(written).toEqual([]);
    expect(button.textContent!.trim()).toBe('Copy');
  });
});
