import { TestBed } from '@angular/core/testing';
import { PublicStatsHourly } from './public-stats.hourly';

describe('Public local request arrivals', () => {
  it('shows hourly means and includes Agent and benchmarks independently', () => {
    const fixture = TestBed.createComponent(PublicStatsHourly);
    fixture.componentRef.setInput('load', {
      hours: [
        { hour: 2, regular: 1.5, agent: 2, benchmark: 4 },
        { hour: 3, regular: 0, agent: 0, benchmark: 0 },
      ],
    });
    fixture.detectChanges();
    const root: HTMLElement = fixture.nativeElement;
    const slots = [...root.querySelectorAll<HTMLButtonElement>('.hourly-public-hour')];
    const [agent, benchmark] = [...root.querySelectorAll<HTMLInputElement>('input[type=checkbox]')];
    expect(slots[0].getAttribute('aria-label')).toContain('02:00: 1.5 requests');
    expect(slots[1].getAttribute('aria-label')).toContain('03:00: 0 requests');
    expect(slots[1].classList.contains('quiet')).toBe(true);
    slots[0].click();
    const output = () => {
      fixture.detectChanges();
      return root.querySelector('output')?.textContent;
    };
    expect(output()).toContain('1.5 requests');
    agent.click();
    expect(output()).toContain('3.5 requests');
    benchmark.click();
    expect(output()).toContain('7.5 requests');
    agent.click();
    expect(output()).toContain('5.5 requests');
  });

  it('renders only the profile for the supplied window without paging controls', () => {
    const fixture = TestBed.createComponent(PublicStatsHourly);
    const hours = Array.from({ length: 24 }, (_, hour) => ({ hour, regular: hour, agent: 0, benchmark: 0 }));
    fixture.componentRef.setInput('load', { hours });
    fixture.detectChanges();
    const root: HTMLElement = fixture.nativeElement;
    expect(root.querySelectorAll('.hourly-public-hour')).toHaveLength(24);
    expect(root.querySelector('.hourly-public-navigation')).toBeNull();
    fixture.componentRef.setInput('load', { hours: hours.map(h => ({ ...h, regular: 0.25 })) });
    fixture.detectChanges();
    expect(root.querySelector('.hourly-public-hour')?.getAttribute('aria-label')).toContain('0.25 requests');
  });

  it('reports missing data without drawing zeros', () => {
    const fixture = TestBed.createComponent(PublicStatsHourly);
    fixture.detectChanges();
    const root: HTMLElement = fixture.nativeElement;
    expect(root.textContent).toContain('No hourly average');
    expect(root.querySelectorAll('.hourly-public-hour')).toHaveLength(0);
  });
});
