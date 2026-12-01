import { expect, test } from '@playwright/test';

const PRESETS = ['Day', 'Week', 'Month', 'Last 30 Days', '6 Months', 'Year'];

for (const width of [320, 375, 390]) {
  test(`Statistics time ranges fit and are usable at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    await page.goto('/statistics?tab=requests');

    const ranges = page.getByRole('group', { name: 'Time range', exact: true });
    const timeBar = page.locator('app-time-range-bar.stats-time-range');
    const previous = timeBar.getByRole('button', { name: 'Previous period' });
    const next = timeBar.getByRole('button', { name: 'Next period' });
    await expect(ranges.getByRole('button')).toHaveText(PRESETS);
    await page.evaluate(() => document.fonts.ready);

    // A clipped shell can keep the document width unchanged while hiding the
    // last button. Measure the controls against their actual parent as well.
    const metrics = await timeBar.evaluate(bar => {
      const parent = bar.getBoundingClientRect();
      const group = bar.querySelector('[role="group"]')!.getBoundingClientRect();
      const scrollport = bar.closest('main')!;
      return {
        parentRight: parent.right,
        groupRight: group.right,
        documentOverflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
        pageOverflow: scrollport.scrollWidth - scrollport.clientWidth,
        buttons: [...bar.querySelectorAll('[role="group"] button')].map(button => {
          const rect = button.getBoundingClientRect();
          return { label: button.textContent?.trim(), left: rect.left - group.left, right: group.right - rect.right };
        }),
      };
    });
    expect.soft(metrics.groupRight).toBeLessThanOrEqual(metrics.parentRight + 1);
    expect.soft(metrics.documentOverflow).toBeLessThanOrEqual(1);
    expect.soft(metrics.pageOverflow).toBeLessThanOrEqual(1);
    for (const button of metrics.buttons) {
      expect.soft(button.left, `${button.label} left inset`).toBeGreaterThanOrEqual(-1);
      expect.soft(button.right, `${button.label} right inset`).toBeGreaterThanOrEqual(-1);
    }

    for (const label of PRESETS) {
      const preset = ranges.getByRole('button', { name: label, exact: true });
      await preset.click();
      await expect(preset).toHaveClass(/pill--active/);
    }
    await expect(next).toBeDisabled();
    await previous.click();
    await expect(next).toBeEnabled();
    await next.click();
    await expect(next).toBeDisabled();
  });
}

test('live requests do not move the Statistics page while reading charts on mobile', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 });
  const now = Date.now();
  const timestamp = new Date(now).toISOString();
  const requests = (newest: number) => Array.from({ length: 10 }, (_, offset) => {
    const id = newest - offset;
    const running = id % 3 === 0;
    return {
      request_id: String(id), model_name: `Example model ${id}`, provider_name: 'Example worker',
      is_cloud: false, status: running ? 'pending' : 'success', timestamp, enqueue_ts: timestamp,
      scheduled_ts: timestamp, request_complete_ts: running ? null : timestamp,
      duration: running ? null : 14, queue_seconds: 2, total_seconds: running ? null : 16,
      team_name: 'Example team', full_name: 'Example requester', prompt_tokens: 541, completion_tokens: 857,
    };
  });
  let pushRequests: (newest: number) => void = () => { throw new Error('No Statistics websocket'); };
  const totals = {
    requests: 10, cloudRequests: 0, localRequests: 10, coldStarts: 0, warmStarts: 10,
    avgQueueSeconds: 2, avgRunSeconds: 14, totalTokens: 13980, cloudCostMicroCents: 0,
  };
  await page.routeWebSocket('**/api/ws/stats/v2?*', socket => {
    const send = (type: string, payload: object) => socket.send(JSON.stringify({ type, payload, server_now: timestamp }));
    pushRequests = newest => send('requests', { requests: requests(newest), total: 20 + newest });
    socket.onMessage(message => {
      const { action, timeline } = JSON.parse(String(message));
      if (action === 'ping') send('pong', {});
      if (action !== 'init') return;
      send('timeline_init', {
        range: timeline, bucketSeconds: 60,
        stats: {
          totals, statusCounts: { success: 10 }, modelBreakdown: [],
          timeSeries: [
            { timestamp: now - 60_000, label: '', cloud: 0, local: 5, total: 5, avgRunSeconds: 14 },
            { timestamp: now, label: '', cloud: 0, local: 5, total: 5, avgRunSeconds: 14 },
          ],
        },
      });
      pushRequests(10);
    });
  });

  await page.goto('/statistics?tab=requests');
  const list = page.locator('.rr-list');
  const first = list.locator('.rr-card__model').first();
  const settle = () => page.evaluate(() => new Promise<void>(resolve => {
    requestAnimationFrame(() => requestAnimationFrame(() => resolve()));
  }));
  const scrollState = () => list.evaluate(feed => ({
    outer: feed.closest('main')!.scrollTop,
    inner: feed.scrollTop,
    chart: document.querySelector('app-stats-request-volume-chart')!.getBoundingClientRect().top,
  }));
  await expect(first).toHaveText('Example model 10');
  await expect(page.locator('app-stats-request-volume-chart')).toBeVisible();
  await page.evaluate(() => document.fonts.ready);
  await list.evaluate(feed => {
    const main = feed.closest('main')!;
    // The lower part of the live list is at the top of the screen, while
    // someone reads the volume chart underneath, both sharing the same page.
    main.scrollTop += feed.getBoundingClientRect().top - main.getBoundingClientRect().top + 295;
  });
  await settle();
  const before = await scrollState();
  expect(before.chart).toBeGreaterThan(0);
  expect(before.chart).toBeLessThan(812);

  pushRequests(11);
  await expect(first).toHaveText('Example model 11');
  await settle();
  expect(await scrollState()).toEqual(before);

  // Also keep the page in place after the user has scrolled the nested feed.
  await list.evaluate(feed => { feed.scrollTop = feed.scrollHeight - feed.clientHeight - 30; });
  await settle();
  const afterNestedScroll = await scrollState();
  expect(afterNestedScroll.inner).toBeGreaterThan(0);
  pushRequests(12);
  await expect(first).toHaveText('Example model 12');
  await settle();
  const afterSecondPush = await scrollState();
  expect(afterSecondPush.outer).toBe(afterNestedScroll.outer);
  expect(afterSecondPush.chart).toBe(afterNestedScroll.chart);
});
