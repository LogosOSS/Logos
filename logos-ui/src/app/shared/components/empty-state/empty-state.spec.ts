import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { EmptyStateComponent } from './empty-state';

@Component({
  imports: [EmptyStateComponent],
  template: `<app-empty-state icon="sitemap" title="Nothing here" message="Add one first."
    ><button type="button" class="action">Add</button></app-empty-state
  >`,
})
class Host {}

describe('EmptyStateComponent', () => {
  it('shows the title, the message and a projected action', () => {
    const fixture = TestBed.createComponent(Host);
    fixture.detectChanges();
    const el: HTMLElement = fixture.nativeElement;
    expect(el.querySelector('.empty-state__title')?.textContent).toContain('Nothing here');
    expect(el.querySelector('.empty-state__message')?.textContent).toContain('Add one first.');
    expect(el.querySelector('.action')?.textContent).toBe('Add');
    expect(el.querySelector('.pi-sitemap')).not.toBeNull();
  });

  it('omits the message when none is given', () => {
    const fixture = TestBed.createComponent(EmptyStateComponent);
    fixture.componentRef.setInput('title', 'Empty');
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('.empty-state__message')).toBeNull();
  });
});
