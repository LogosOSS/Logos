#!/usr/bin/env node
/*
 * Captures the committed documentation screenshots at 2x pixel density
 * (1440×900 CSS px viewport, 2880 px wide PNGs) from the screenshots stack.
 * The shot list follows the shot matrix in docs/AGENTS.md.
 *
 * Prerequisites: the screenshots stack and `ng serve` on :4300 (docs/AGENTS.md,
 * "Stack"), the seed and the request workload example applied, and
 * `node docs/seed/nightly-worker.mjs` running.
 *
 *   cd docs
 *   NODE_PATH=../logos-ui/node_modules node seed/capture-screenshots.cjs
 *   NODE_PATH=../logos-ui/node_modules node seed/capture-screenshots.cjs roles/batches.png roles/team-detail-overview.png
 *
 * The Deployments shots need seed/deployments.sql after the role seed. The shot of the running deployment adds
 * seed/deployments-running.sql for that one shot and removes the deployment again. The Audit Log shot needs
 * seed/deployments.sql too: it lists the seeded deployments next to the permission changes of the role seed.
 * For roles/logos-admin-deployment-notification.png, apply seed/deployment-notices.sql after seed/deployments.sql.
 * Pass that image path to this script to capture the deployment notifications.
 *
 * The Security incidents and Fleet security shots call no docker command. They need the agent runner API on
 * /api/agent (docs/AGENTS.md, "Stack"), seed/security-incidents.sql and seed/fleet-security.sql, applied with
 * psql as described in docs/AGENTS.md. Name them to run them:
 *
 *   NODE_PATH=../logos-ui/node_modules CHROMIUM_PATH=/usr/bin/chromium node seed/capture-screenshots.cjs
 *     roles/logos-admin-fleet-security.png roles/logos-admin-fleet-host.png roles/logos-admin-fleet-question.png
 *     roles/logos-admin-fleet-facts.png
 *
 * Arguments limit the run to the named files (paths relative to static/img/).
 * Without arguments, shots marked `needs` are left out: the seed does not
 * create their example state, and the committed PNG stays in place.
 * OUT_DIR writes the PNGs to another folder instead of overwriting static/img/.
 * CHROMIUM_PATH names a browser to use when Playwright does not find its own build.
 * LOGOS_SCREENSHOT_WIDTH overrides the viewport width for mobile PR screenshots.
 * The nightly shots change the schedule of llama-3.1-8b-instruct on Docs Local
 * Worker. Use only the isolated documentation stack.
 */
const { chromium } = require("playwright");
const { execFileSync } = require("node:child_process");
const fs = require("node:fs");
const path = require("node:path");

const BASE = process.env.LOGOS_UI_URL || "http://localhost:4300";
const DB_CONTAINER = process.env.LOGOS_DB_CONTAINER || "doks-db";
const IMG = path.join(__dirname, "..", "static", "img");
const OUT = process.env.OUT_DIR || IMG;
const ONLY = process.argv.slice(2);
const WIDTH = Number(process.env.LOGOS_SCREENSHOT_WIDTH || 1440);

// The screenshots stack does not run the agent runner; /api/agent must reach one
// that reads the documentation database.
const AGENT_API = "the agent runner API on /api/agent";

const ADMIN = "tobias.wasner";
const APP_ADMIN = "alexandra.szuminska";
const DEVELOPER = "henriette.huhn";
const NIGHTLY_SCHEDULE = "**/model_benchmarks/nightly/{status,configure}";

function sql(query) {
  return execFileSync("docker", ["exec", DB_CONTAINER, "psql", "-U", "postgres", "-d", "logosdb", "-Atc", query]) // NOSONAR - developer tool: uses the docker CLI from the developer's PATH
    .toString()
    .trim();
}

function lookupIds() {
  const model = sql("SELECT id FROM models WHERE name = 'llama-3.1-8b-instruct'");
  const pair = sql(
    "SELECT mp.id FROM model_provider mp JOIN providers p ON p.id = mp.provider_id " +
      `WHERE p.name = 'Docs Local Worker' AND mp.model_id = ${model}`,
  );
  return {
    team: sql("SELECT id FROM teams WHERE name = 'Logos'"),
    worker: sql("SELECT id FROM providers WHERE name = 'Docs Local Worker'"),
    model,
    azureModel: sql("SELECT id FROM models WHERE name = 'docs-azure-model' AND description LIKE '%[docs-role-screenshots]'"),
    // Use an earlier variant to show its changed parameters.
    linkedBenchmark: sql(
      `SELECT id FROM model_provider_benchmarks WHERE model_provider_id = ${pair}
        AND configuration->'nightly' ? 'parameters' ORDER BY recorded_at DESC, id DESC OFFSET 1 LIMIT 1`,
    ),
  };
}

// ---------------------------------------------------------------- helpers

async function login(browser, user, dark = false) {
  const ctx = await browser.newContext({
    viewport: { width: WIDTH, height: 900 },
    deviceScaleFactor: 2,
    colorScheme: dark ? "dark" : "light",
    reducedMotion: "reduce",
  });
  await ctx.addInitScript((theme) => localStorage.setItem("logos-theme", theme), dark ? "dark" : "light");
  const page = await ctx.newPage();
  if (!user) return { ctx, page };
  await page.goto(BASE + "/");
  await page.getByText(/Sign in with TUM/i).first().click({ timeout: 30000 });
  await page.waitForSelector("#username", { timeout: 30000 });
  await page.fill("#username", user);
  await page.fill("#password", "password");
  await page.click("#kc-login");
  await page.waitForURL((u) => u.toString().startsWith(BASE), { timeout: 30000 });
  await page.locator(".shell-layout").waitFor();
  return { ctx, page };
}

// Marks the inbox read so that the bell shows no unread badge in the shots.
async function markNotificationsRead(page) {
  const bell = page.locator('button[aria-label*="otification"]').first();
  if (!(await bell.count())) return;
  await bell.click();
  const mark = page.getByText("Mark all as read").first();
  await mark.waitFor({ timeout: 5000 }).catch(() => {});
  if ((await mark.count()) && (await mark.isEnabled())) await mark.click();
  await page.keyboard.press("Escape");
  await page.waitForTimeout(500);
}

// Waits for fonts, for skeletons and spinners to disappear, then for paint.
async function settle(page, extra = 1500, readySelector = ".shell-layout") {
  await page.locator(readySelector).waitFor();
  await page.evaluate(() => document.fonts.ready);
  await page
    .waitForFunction(
      () =>
        ![
          ...document.querySelectorAll(
            '[class*="skeleton"], app-stats-skeleton, .pi-spinner, .performance-message',
          ),
        ].some((e) => !e.closest(".benchmark-current-run") && e.getBoundingClientRect().height > 0),
      null,
      { timeout: 30000 },
    )
    .catch(() => console.log("  settle: loading indicator still visible"));
  await page.waitForTimeout(extra);
}

// Opens or closes the <details> whose own <summary> starts with `text`.
async function details(page, text, open = true) {
  const found = await page.evaluate(
    ({ text, open }) => {
      const hit = [...document.querySelectorAll("details > summary")].find(
        (s) => s.textContent.replace(/\s+/g, " ").trim().startsWith(text) && s.getClientRects().length,
      );
      if (!hit) return false;
      const d = hit.parentElement;
      if (d.open !== open) hit.click();
      return true;
    },
    { text, open },
  );
  if (!found) throw new Error(`details "${text}" not found`);
  await page.waitForTimeout(400);
}

const button = (page, name) => page.getByRole("button", { name, exact: true }).first();

async function providerKeyDialog(page, provider, action) {
  await page.goto(BASE + "/providers");
  await settle(page);
  await page.getByRole("button", { name: "Edit provider " + provider, exact: true }).filter({ visible: true }).click();
  await button(page, action).click();
  await page.getByText(action + " API key for " + provider + "?", { exact: true }).waitFor();
}

// The Providers page with the documentation worker expanded to its node models.
async function expandWorker(page) {
  await page.goto(BASE + "/providers");
  await settle(page);
  await page.getByRole("button", { name: "Expand Docs Local Worker" }).first().click();
  await page.locator("app-node-models .table-row").first().waitFor();
}

// The page of one model of the documentation worker (view mode).
async function nodeModel(page, ids, model) {
  await page.goto(`${BASE}/providers/${ids.worker}/models?model=${encodeURIComponent(model)}`);
  await page.locator("h1.page-title").waitFor();
}

// The shell scrolls inside .main-content; unlock it for a full-page shot and
// stretch fixed full-viewport layers (dialog backdrops) over the whole page.
async function unlock(page) {
  await page.addStyleTag({
    content: `html, body, .main-content, .public-stats-page { height: auto !important; max-height: none !important; overflow: visible !important; }
      .shell-layout { min-height: 100vh !important; height: auto !important; overflow: visible !important; align-items: stretch !important; }
      .sidebar { align-self: stretch !important; min-height: 100% !important; }`,
  });
  await page.evaluate(() => {
    const main = document.querySelector(".main-content");
    if (main) {
      main.querySelectorAll("*").forEach((n) => {
        const cs = getComputedStyle(n);
        const scrollsVertically = (cs.overflowY === "auto" || cs.overflowY === "scroll")
          && n.scrollHeight > n.clientHeight;
        if (scrollsVertically && n.scrollWidth <= n.clientWidth) {
          n.style.setProperty("overflow", "visible", "important");
          n.style.setProperty("height", "auto", "important");
          n.style.setProperty("max-height", "none", "important");
        }
      });
    }
  });
  await page.evaluate(() => {
    for (const dialog of document.querySelectorAll(".tumaet-ui-dialog")) {
      for (const list of dialog.querySelectorAll(".kd-body, .kd-body .perm-list")) {
        list.style.setProperty("max-height", "none", "important");
        list.style.setProperty("overflow-y", "visible", "important");
      }
      const preview = dialog.querySelector(".import-preview-scroll");
      if (preview) {
        preview.style.setProperty("max-height", "none", "important");
        dialog.style.setProperty("height", "auto", "important");
        dialog.style.setProperty("overflow", "visible", "important");
        dialog.closest(".cdk-overlay-pane")?.style.setProperty("max-height", "none", "important");
      }
      if (!dialog.getClientRects().length) continue;
      dialog.style.setProperty("max-height", "none", "important");
      const content = dialog.querySelector(".tumaet-ui-dialog-content");
      content?.style.setProperty("overflow-y", "visible", "important");
      const height = dialog.getBoundingClientRect().height;
      if (height > innerHeight - 48) {
        const wrapper = dialog.closest(".cdk-global-overlay-wrapper");
        wrapper?.style.setProperty("align-items", "flex-start", "important");
        wrapper?.style.setProperty("padding-top", "24px", "important");
        wrapper?.style.setProperty("box-sizing", "border-box", "important");
        const full = Math.max(document.documentElement.scrollHeight, Math.ceil(height) + 48);
        document.querySelector(".shell-layout")?.style.setProperty("min-height", full + "px", "important");
      }
    }
  });
  await page.waitForTimeout(300);
  await page.evaluate(() => {
    const full = document.documentElement.scrollHeight;
    document.querySelectorAll("body *").forEach((n) => {
      const cs = getComputedStyle(n);
      const r = n.getBoundingClientRect();
      if (cs.position === "fixed" && r.top <= 0 && r.width >= innerWidth - 1 && r.height >= innerHeight - 1) {
        const children = [...n.children].map((c) => [c, c.getBoundingClientRect().top]);
        n.style.setProperty("bottom", "auto", "important");
        n.style.setProperty("height", full + "px", "important");
        for (const [c, top] of children) {
          const shift = top - c.getBoundingClientRect().top;
          if (Math.abs(shift) > 1) c.style.setProperty("translate", `0 ${shift}px`);
        }
      }
    });
  });
  await page.waitForTimeout(300);
}

async function setNightly(page, enabled) {
  const customization = page.getByRole("dialog", { name: "Customize benchmark", exact: true });
  if (await customization.isVisible()) {
    await button(page, "Done").evaluate(b => b.click());
    await customization.waitFor({ state: "hidden" });
  }
  await page.getByRole("navigation", { name: "Performance sections" }).getByRole("button", { name: "Overview", exact: true }).click();
  const rotation = page.getByRole("region", { name: "Workers", exact: true });
  const tile = rotation.getByRole("button", { name: /^Docs Local Worker .*Auto benchmarks (enabled|disabled)\b/i });
  await tile.waitFor();
  if (await tile.getAttribute("aria-pressed") !== "true") await tile.click();
  const schedule = rotation.locator("details").filter({ has: page.getByText("Edit schedule", { exact: true }) });
  if ((await schedule.getAttribute("open")) === null) await schedule.locator("summary").first().click();
  const worker = rotation.getByRole("region", { name: "Docs Local Worker", exact: true });
  if (/Auto benchmarks\s+enabled/i.test(await tile.textContent()) === enabled) return;
  if (enabled) {
    await button(worker, "Enable automatic benchmarks").click();
  } else {
    await button(worker, "Disable automatic benchmarks").click();
    const dialog = page.getByRole("dialog", { name: "Disable automatic benchmarks?", exact: true });
    await button(dialog, "Disable").evaluate(b => b.click());
  }
  await rotation.getByRole("button", { name: enabled ? /^Docs Local Worker .*Auto benchmarks enabled\b/i : /^Docs Local Worker .*Auto benchmarks disabled\b/i }).waitFor();
  await page.waitForTimeout(600);
}

async function maintenanceView(page, withNodeLease = false) {
  if (withNodeLease) {
    // Illustrate the lease controls without cordoning the documentation worker.
    await page.route("**/logosdb/maintenance", async (route) => {
      const response = await route.fetch();
      if (!response.ok()) return route.fulfill({ response });
      await route.fulfill({ response, json: {
        ...await response.json(),
        node_maintenance: [{ provider_id: 1, provider_name: "Docs Local Worker",
          deployment_id: "docs-worker-update", age_s: 120, remaining_s: 1800 }],
      } });
    });
  }
  await page.goto(BASE + "/statistics?tab=maintenance");
  await page.getByLabel("Start time", { exact: true }).waitFor();
  await page.getByRole("group", { name: "Average local arrivals by hour of day, Europe/Berlin" }).waitFor();
  if (withNodeLease) await button(page, "Release node lease").waitFor();
}

async function performance(page, ids, view, query = "") {
  await page.goto(`${BASE}/models/${ids.model}/details?tab=performance${query}`);
  await settle(page);
  if (view) await button(page, view).click();
  await settle(page, 800);
}

async function nightlyView(page, ids, nightly) {
  await performance(page, ids, null);
  await setNightly(page, nightly);
}

async function runView(page, ids, customize = false) {
  await performance(page, ids, "Benchmarks");
  if (customize) await button(page, "Customize").click();
}

async function resultsView(page, ids, sections = [], query = "") {
  await performance(page, ids, null, query);
  for (const section of sections) {
    if (section === "Request measurements") await page.getByRole("navigation", { name: "Performance sections" }).getByRole("button", { name: section, exact: true }).click();
    else await details(page, section);
  }
}

async function openBenchmarkInbox(page, ids) {
  await resultsView(page, ids);
  await page.getByRole("button", { name: /^Notifications,/ }).click();
  const inbox = page.getByRole("dialog", { name: "Notifications", exact: true });
  await inbox.getByRole("link", { name: /View benchmark #/ }).first().waitFor();
  return inbox;
}

async function openBaselineNotification(page, ids) {
  const inbox = await openBenchmarkInbox(page, ids);
  await inbox.getByRole("button", { name: /Nightly finished/ }).filter({ hasText: "No new settings adopted" }).first().click();
  const dialog = page.getByRole("dialog").filter({ hasText: /Round baseline #/ });
  await dialog.waitFor();
  return dialog;
}

async function analysisView(page, ids, section) {
  await performance(page, ids, "Analysis");
  await details(page, section);
}

async function selectSavedDataset(page) {
  const dataset = page.getByLabel("Input dataset", { exact: true });
  const value = await dataset.evaluate((select) => [...select.options].find((option) => option.value)?.value);
  if (!value) throw new Error("No saved request dataset is available");
  await dataset.selectOption(value);
  await settle(page, 600);
}

async function teamTab(page, ids, label) {
  await page.goto(`${BASE}/teams/${ids.team}`);
  await settle(page);
  await page.getByRole("tab", { name: label, exact: true }).click();
  await settle(page);
}

// AI Tools wizard up to the step titled `target` (Tool, Team, Model, Install,
// Connect, Verify). The Team step only appears for users with several keys.
async function aiTools(page, target, model) {
  await page.goto(`${BASE}/ai-tools`);
  await settle(page);
  if (target === "Tool") return;
  await page.getByRole("button", { name: "Choose Claude Code" }).click();
  await settle(page, 500);
  const current = () => page.locator('[aria-current="step"] .stepper-title').textContent().then((t) => t.trim());
  for (let i = 0; i < 6; i++) {
    let step = await current();
    if (step === "Tool") {
      await page.locator(".btn-primary", { hasText: "Continue" }).last().click();
      await settle(page, 600);
      step = await current();
    }
    if (step === "Model" && model) await page.locator('select[aria-label="Select model"]').selectOption(model);
    if (step === target) break;
    await page.locator(".btn-primary", { hasText: "Continue" }).last().click();
    await settle(page, 600);
  }
  if ((await current()) !== target) throw new Error(`AI Tools step "${target}" not reached`);
  await settle(page, 600);
}

// The Deployments page. seed/deployments.sql makes three deployers and the finished deployments #139 to #142.
// Logos counts a deployer as online for 90 s after its last request, so every shot marks the example deployers as
// seen first. The running deployment (#143) exists for one shot only: it switches the button Deploy off.
const RUNNING_DEPLOYMENT = fs.readFileSync(path.join(__dirname, "deployments-running.sql"), "utf8");

function psql(input) {
  execFileSync("docker", ["exec", "-i", DB_CONTAINER, "psql", "-U", "postgres", "-d", "logosdb", "-q", "-v", "ON_ERROR_STOP=1"], { input }); // NOSONAR - developer tool: uses the docker CLI from the developer's PATH
}

function prepareDeployments() {
  sql("DELETE FROM deployment_plans WHERE number = 143");
  sql("DELETE FROM deployers WHERE name = 'Docs standby host'");
  sql("UPDATE deployers SET last_seen_at = now() WHERE name IN ('Docs core host', 'Docs Local Worker', 'Docs Mac')");
}

// The list of builds comes from GitHub and the container registry, and so does the check of a tag. The documentation
// stack asks neither: the browser answers both requests with these examples.
const hoursAgo = (hours) => new Date(Date.now() - hours * 3600 * 1000).toISOString();
const exampleBuild = (sha, title, hours) => ({ tag: sha, sha, title, committed_at: hoursAgo(hours), pull_request: null });
const EXAMPLE_BUILDS = [
  exampleBuild("9f2c4e1a7b3d5c8e0f1a2b3c4d5e6f7a8b9c0d1e", "Show queue times for each provider", 1),
  exampleBuild("4b7e9d2c1f0a8b6c5d3e2f1a0b9c8d7e6f5a4b3c", "Add a filter to the permission audit log", 6),
  exampleBuild("c1d8e5f2a9b6c3d0e7f4a1b8c5d2e9f6a3b0c7d4", "Speed up the statistics page", 28),
  exampleBuild("27a9c4e6b8d0f2a4c6e8b0d2f4a6c8e0b2d4f6a8", "Let an app admin rename a team", 76),
];
const REFUSAL =
  "This Logos refuses the build, because it lacks database changes of the version that runs now " +
  "(110_provider_monthly_spend_cap.xml). To undo a release, revert its code, keep its database change, " +
  "and deploy the new build.";

async function mockBuilds(page, refusal = null) {
  await page.unroute("**/api/deployments/builds**");
  await page.unroute("**/api/deployments/check**");
  await page.route("**/api/deployments/builds**", (route) =>
    route.fulfill({ json: { builds: EXAMPLE_BUILDS, error: null } }),
  );
  await page.route("**/api/deployments/check**", (route) => {
    const tag = new URL(route.request().url()).searchParams.get("tag");
    return route.fulfill({ json: { tag, refusal, warnings: [] } });
  });
}

// Puts the part "New deployment" at the top of the viewport.
async function showNewDeployment(page) {
  await page
    .locator('section[aria-label="New deployment"]')
    .evaluate((section) => section.scrollIntoView({ block: "start" }));
}

async function deploymentsPage(page, refusal = null) {
  prepareDeployments();
  await mockBuilds(page, refusal);
  await page.goto(BASE + "/deployments");
  await page.locator("table.deployers").waitFor();
  await page.locator("table.deployers .lg-dot--succeeded").nth(1).waitFor();
}

// The page of one finished deployment, by its number on this Logos.
async function deploymentPage(page, number) {
  prepareDeployments();
  const id = sql(`SELECT id FROM deployment_plans WHERE number = ${number}`);
  await page.goto(`${BASE}/deployments/${id}`);
  await page.locator("ol.timeline").first().waitFor();
}

// The Security incidents page with the status filter set to `filter`.
async function securityIncidents(page, filter) {
  await page.goto(BASE + "/agents/security/incidents");
  await page.locator("article.incident").first().waitFor();
  await page.locator(".toolbar select").selectOption(filter);
  await page.locator("article.incident").first().waitFor();
}

// The Fleet security page with its seeded hosts. Classes below Critical stay collapsed.
async function fleetOverview(page) {
  await page.goto(BASE + "/agents/security");
  await page.getByRole("heading", { name: "Critical hosts" }).waitFor();
  await page.locator(".host-key").first().waitFor();
}

// Expands a host and waits for the list of sources.
async function openFleetHost(page, host) {
  await page.locator("button.host-toggle").filter({ hasText: host }).click();
  await page.locator("button.source-toggle").first().waitFor();
}

// Expands one finding of an expanded host, so the evidence, the question and the override form show.
async function openFleetFinding(page, host, advisory) {
  await openFleetHost(page, host);
  for (const source of await page.locator("button.source-toggle").all()) await source.click();
  await page.locator("button.finding-toggle").filter({ hasText: advisory }).first().click();
  await page.locator(".evidence").waitFor();
}

// ---------------------------------------------------------------- shot list
// file: path relative to static/img/; full: full-page shot (else 1440×900).

const SHOTS = [
  // Logos Admin pages
  {
    file: "roles/logos-admin-benchmark-notification.png",
    user: ADMIN,
    full: true,
    go: openBenchmarkInbox,
    // Later shots should not show the unread badge.
    after: (p) => p.getByText("Mark all as read").first().evaluate((b) => b.click()),
  },
  {
    file: "roles/logos-admin-benchmark-notification-details.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      const inbox = await openBenchmarkInbox(p, ids);
      await inbox.getByRole("button", { name: /Nightly interrupted/ }).first().click();
      await p.getByRole("button", { name: "Close notification", exact: true }).waitFor();
    },
  },

  {
    file: "roles/logos-admin-benchmark-baseline-notification.png",
    user: ADMIN, full: true,
    needs: "seed/baseline-notification.py after the request workload example",
    go: openBaselineNotification,
  },
  {
    file: "roles/logos-admin-benchmark-baseline-variants.png",
    user: ADMIN, full: true,
    needs: "seed/baseline-notification.py after the request workload example",
    go: async (p, ids) => {
      const dialog = await openBaselineNotification(p, ids);
      await dialog.getByRole("link", { name: /View benchmark #/ }).click();
      await p.getByRole("heading", { name: "Variants compared with this baseline" }).waitFor();
    },
  },

  {
    file: "roles/public-stats-hourly-load.png",
    user: null,
    needs: "seed/public-hourly-request-load.sql and a public cache refresh",
    full: true,
    readySelector: ".public-stats-page",
    go: async (p) => {
      await p.goto(BASE + "/usage");
      await p.getByRole("heading", { name: "Average local requests by hour" }).waitFor();
      await p.locator(".hourly-public-hour").first().waitFor();
    },
  },

  {
    file: "roles/logos-admin-maintenance-window.png",
    user: ADMIN,
    full: true,
    go: (p) => maintenanceView(p),
  },
  {
    file: "roles/logos-admin-node-maintenance.png",
    user: ADMIN,
    full: true,
    go: (p) => maintenanceView(p, true),
    after: (p) => p.unroute("**/logosdb/maintenance"),
  },
  {
    file: "roles/logos-admin-node-maintenance-release.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await maintenanceView(p, true);
      await button(p, "Release node lease").click();
      await p.getByRole("dialog", { name: "Release the node lease?" }).waitFor();
    },
    after: (p) => p.unroute("**/logosdb/maintenance"),
  },
  {
    file: "roles/logos-admin-statistics.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await p.goto(BASE + "/statistics?tab=requests");
      await p.locator(".rr-badge--benchmark").waitFor();
    },
  },
  {
    file: "roles/logos-admin-statistics-request-error.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await p.goto(BASE + "/statistics?tab=requests");
      await p.getByRole("combobox", { name: "Filter requests by state" }).selectOption("error");
      const request = p.locator(".rr-card").filter({ has: p.locator('[aria-controls="routing-docs-role-request-error"]') });
      await request.locator(".rr-card__error-message").waitFor();
    },
  },
  {
    file: "roles/logos-admin-statistics-requesters.png",
    user: ADMIN,
    go: async (p) => {
      await p.goto(BASE + "/statistics?tab=requests");
      await settle(p);
      await p.getByRole("button", { name: /All requesters/ }).first().click();
    },
  },
  { file: "roles/logos-admin-models.png", user: ADMIN, full: true, go: (p) => p.goto(BASE + "/models") },
  {
    // Stage the move of local-default (with its team grant) to another model. Never save.
    file: "roles/logos-admin-model-alias-move.png",
    user: ADMIN,
    go: async (p) => {
      await p.goto(BASE + "/models");
      await button(p, "Edit model mistral-small-3.2-24b").first().click();
      await p.locator("#edit-aliases").fill("mistral-3.2, local-default");
      await button(p, "Move here").click();
      await p.getByText("Moves here on save", { exact: true }).waitFor();
    },
  },
  {
    // Take the recommended default over from qwen-2.5-72b-instruct. Never save.
    file: "roles/logos-admin-model-default.png",
    user: ADMIN,
    go: async (p) => {
      await p.goto(BASE + "/models");
      await button(p, "Edit model mistral-small-3.2-24b").first().click();
      await p.getByLabel("Recommended default model").check();
      await p.getByText("Saving moves the default from", { exact: false }).waitFor();
    },
  },
  {
    // Remove local-default, which has a team grant, and stop at the confirmation. Never confirm.
    file: "roles/logos-admin-model-alias-remove.png",
    user: ADMIN,
    go: async (p) => {
      await p.goto(BASE + "/models");
      await button(p, "Edit model llama-3.1-8b-instruct").first().click();
      await p.locator("#edit-aliases").fill("llama-3.1-8b");
      await button(p, "Save").click();
      await p.getByRole("dialog", { name: "Remove aliases with grants?" }).waitFor();
    },
  },
  {
    file: "roles/logos-admin-model-details-access.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await p.goto(`${BASE}/models/${ids.azureModel}/details?tab=access`);
      await p.getByText("Auto-allowed", { exact: true }).first().waitFor();
      await p.getByText("Access", { exact: true }).first().scrollIntoViewIfNeeded();
    },
  },
  {
    file: "roles/model-requests.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await p.goto(BASE + "/models?tab=requests");
      await p.getByRole("button", { name: /^License agreement for logos-docs\/example-chat/ }).waitFor();
    },
  },
  {
    file: "roles/model-request-license.png",
    user: ADMIN,
    go: async (p) => {
      await p.goto(BASE + "/models?tab=requests");
      await p.getByRole("button", { name: /^License agreement for logos-docs\/example-chat/ }).click();
      await p.getByText("Example use policy for the documentation model.", { exact: true }).waitFor();
    },
    after: (p) => button(p, "Cancel").click(),
  },
  {
    file: "roles/model-request-gated.png",
    user: ADMIN,
    go: async (p) => {
      await p.goto(BASE + "/models?tab=requests");
      await p.getByRole("button", { name: /example-chat repository is gated/ }).click();
      await button(p, "Go to Hugging Face").waitFor();
    },
    after: (p) => button(p, "Cancel").click(),
  },
  { file: "roles/logos-admin-providers.png", user: ADMIN, go: (p) => p.goto(BASE + "/providers") },
  {
    file: "roles/logos-admin-provider-connections.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await p.goto(BASE + "/providers");
      await settle(p);
      await p.getByRole("button", { name: "Expand Docs Cloud (EU)" }).filter({ visible: true }).click();
      await p.locator('[data-testid="batch-support"]').first().waitFor();
      await button(p, "Edit spend cap").waitFor();
    },
  },
  {
    file: "roles/logos-admin-provider-spend-cap.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await p.goto(BASE + "/providers");
      await settle(p);
      await p.getByRole("button", { name: "Expand Docs Cloud (EU)" }).filter({ visible: true }).click();
      await button(p, "Edit spend cap").click();
      await p.getByLabel("Monthly maximum (USD)").waitFor();
    },
  },
  {
    file: "roles/logos-admin-edit-cloud-key.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await p.goto(BASE + "/providers");
      await settle(p);
      await button(p, "Edit provider Docs Cloud (EU)").click();
      await p.getByText(/I verified EU processing/).waitFor();
    },
    after: (p) => p.keyboard.press("Escape"),
  },
  {
    file: "roles/logos-admin-rotate-cloud-key.png", user: ADMIN, full: true,
    go: (p) => providerKeyDialog(p, "Docs Cloud (EU)", "Rotate"),
  },
  {
    file: "roles/logos-admin-remove-cloud-key.png", user: ADMIN, full: true,
    go: (p) => providerKeyDialog(p, "Docs Cloud (EU)", "Remove"),
  },
  {
    file: "roles/logos-admin-rotate-worker-key.png", user: ADMIN, full: true,
    go: (p) => providerKeyDialog(p, "Docs Local Worker", "Rotate"),
  },
  {
    file: "roles/logos-admin-worker-key-created.png", user: ADMIN, full: true,
    go: async (p) => {
      await providerKeyDialog(p, "Docs Local Worker", "Rotate");
      // The documentation dialog displays a disposable example and keeps the seeded worker online.
      await p.route("**/logosdb/providers/*/rotate_worker_key", (route) =>
        route.fulfill({ json: { api_key: "docs-example-worker-key" } }), { times: 1 });
      await button(p, "Rotate").click();
      await p.getByText("Worker key rotated", { exact: true }).waitFor();
    },
  },
  {
    file: "roles/logos-admin-add-provider.png",
    full: true,
    user: ADMIN,
    go: async (p) => {
      await p.goto(BASE + "/providers");
      await settle(p);
      await button(p, "Add Provider").click();
      await p.locator("select#add-cloud-type").selectOption("anthropic");
      await p.locator("#add-name").fill("Anthropic");
    },
    after: (p) => p.keyboard.press("Escape"),
  },
  {
    file: "roles/logos-admin-node-models.png",
    user: ADMIN,
    go: expandWorker,
  },
  {
    file: "roles/logos-admin-node-model-view.png",
    user: ADMIN,
    full: true,
    go: (p, ids) => nodeModel(p, ids, "llama-3.1-8b-instruct"),
  },
  {
    file: "roles/logos-admin-node-model-share.png",
    user: ADMIN,
    go: async (p, ids) => {
      await nodeModel(p, ids, "mistral-small-3.2-24b");
      // The screenshots stack has one worker node. The answer lists example nodes of the same platform.
      const node = (id, name, over) => ({
        provider_id: id, name, online: true, state: "available", status: "fits", reason: "",
        reserved: false, has_own_config: false, calibration: "not_calibrated", ...over,
      });
      await p.route("**/node_config/shares", (route) =>
        route.fulfill({
          json: {
            provider_id: ids.worker, model: "mistral-small-3.2-24b", proven: true, reason: "",
            proof: { platform: "cuda", tensor_parallel_size: 2, kv_cache_mb: 4096 },
            nodes: [
              node(901, "Docs Secondary Worker", { state: "shared", calibration: "calibrated" }),
              node(906, "Docs Second Edge Worker", { state: "shared" }),
              node(902, "Docs Edge Worker", { state: "pending" }),
              node(903, "Docs Small Worker", {
                status: "too_few_gpus",
                reason: "The calibration needed 2 GPUs. This node has 1.",
              }),
              node(904, "Docs Reserved Worker", { reserved: true }),
              node(905, "Docs Failed Worker", { state: "excluded", last_error: "Unknown quantization method." }),
              node(907, "Docs Offline Worker", { online: false, state: "pending" }),
            ],
          },
        }),
      );
      await button(p, "Share config").click();
      await p.locator(".share-row").first().waitFor();
    },
    after: async (p) => {
      await p.keyboard.press("Escape");
      await p.unroute("**/node_config/shares");
    },
  },
  {
    file: "roles/logos-admin-node-model-edit.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await nodeModel(p, ids, "llama-3.1-8b-instruct");
      await button(p, "Edit model settings").click();
      await p.locator(".savebar").waitFor();
      await p.getByRole("textbox", { name: /^Extra arguments\b/ }).waitFor();
      // The save bar sticks to the window; in a full-page shot it belongs at the end.
      await p.addStyleTag({ content: ".savebar { position: static !important; }" });
    },
  },
  {
    file: "roles/logos-admin-node-model-lane-report.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await nodeModel(p, ids, "llama-3.1-8b-instruct");
      await p.getByRole("region", { name: "Running lanes" }).locator("details > summary").first().click();
    },
  },
  {
    file: "roles/logos-admin-node-model-field-help.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await nodeModel(p, ids, "llama-3.1-8b-instruct");
      await button(p, "Edit model settings").click();
      await p.getByRole("searchbox", { name: "Filter settings" }).fill("Speculative decoding");
      await p.getByLabel(/Speculative decoding/).waitFor();
      await p.addStyleTag({ content: ".savebar { position: static !important; }" });
    },
  },
  {
    file: "roles/logos-admin-node-model-calibrate.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await nodeModel(p, ids, "mistral-small-3.2-24b");
      await p.getByRole("button", { name: "Calibrate model" }).waitFor();
    },
  },
  {
    file: "roles/logos-admin-node-model-edit-settings.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await nodeModel(p, ids, "mistral-small-3.2-24b");
      await button(p, "Edit model settings").click();
      await p.locator(".grid--single .stack").first().waitFor();
      await p.getByRole("textbox", { name: /^Extra arguments\b/ }).waitFor();
      await p.addStyleTag({ content: ".savebar { position: static !important; }" });
    },
  },
  {
    file: "roles/logos-admin-node-model-unsupported.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      const model = "mistral-small-3.2-24b";
      // The documentation worker has no failed calibration. Show the reported failure for this catalog model.
      await p.route("**/api/logosdb/node_config/insights", async (route) => {
        const response = await route.fetch();
        const insights = await response.json();
        const entry = insights.models.find((m) => m.model_name === model);
        entry.calibration = {
          ...entry.calibration,
          status: "unsupported",
          reason: "The model does not fit in the available GPU memory.",
        };
        await route.fulfill({ response, json: insights });
      });
      await nodeModel(p, ids, model);
      await p.getByRole("link", { name: "Open the error report" }).waitFor();
      await p.getByRole("button", { name: "Retry calibration" }).waitFor();
    },
    after: (p) => p.unroute("**/api/logosdb/node_config/insights"),
  },
  {
    file: "roles/logos-admin-node-connect-model.png",
    user: ADMIN,
    go: async (p, ids) => {
      // The documentation catalog lists only the three models the worker already has.
      // Add example catalog models with organization prefixes, so the search has a choice to narrow.
      const extra = ["Qwen/Qwen4-35B-A3B", "Qwen/Qwen4-8B", "example-org/qwen4-coder-14b", "example-org/gemma-3-27b-it"];
      await p.route("**/api/logosdb/get_models", async (route) => {
        const response = await route.fetch();
        const models = await response.json();
        const added = extra.map((name, i) => ({ ...models[0], id: 9990 + i, name }));
        await route.fulfill({ response, json: [...models, ...added] });
      });
      await expandWorker(p);
      await button(p, "Connect model").click();
      await p.getByText("Add a model from the Logos catalog to this node.").waitFor();
      await p.getByRole("button", { name: "Model: Select model…" }).click();
      await p.getByRole("searchbox", { name: "Search models" }).fill("qwen4");
      await p.getByRole("button", { name: "Qwen/Qwen4-35B-A3B", exact: true }).waitFor();
    },
    after: async (p) => {
      await p.keyboard.press("Escape");
      await button(p, "Cancel").evaluate((b) => b.click());
      await p.unroute("**/api/logosdb/get_models");
    },
  },
  {
    file: "roles/logos-admin-node-settings.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await p.goto(`${BASE}/providers/${ids.worker}/node-settings`);
      await p.locator("#engine-media").waitFor();
      await p.addStyleTag({ content: ".savebar { position: static !important; }" });
    },
  },
  {
    file: "roles/logos-admin-deployments.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await deploymentsPage(p);
      // The field fills with the newest build of main.
      await p.waitForFunction(() => document.querySelector("#deploy-tag")?.value.length === 40);
    },
  },
  {
    file: "roles/logos-admin-deployments-running.png",
    full: true,
    user: ADMIN,
    go: async (p) => {
      prepareDeployments();
      psql(RUNNING_DEPLOYMENT);
      await mockBuilds(p);
      await p.goto(BASE + "/deployments");
      await p.locator(".node").filter({ hasText: "MLX worker" }).waitFor();
    },
    after: () => sql("DELETE FROM deployment_plans WHERE number = 143"),
  },
  {
    file: "roles/logos-admin-deployments-picker.png",
    user: ADMIN,
    go: async (p) => {
      await deploymentsPage(p);
      await showNewDeployment(p);
      await p.locator("#deploy-tag").click();
      await p.getByRole("option").nth(3).waitFor();
    },
    after: (p) => p.keyboard.press("Escape"),
  },
  {
    file: "roles/logos-admin-deployments-confirm.png",
    full: true,
    user: ADMIN,
    go: async (p) => {
      await deploymentsPage(p);
      await button(p, "Deploy").click();
      await p.getByText("Deploy 9f2c4e1?").waitFor();
    },
    // Never confirm: the dialog would start a deployment.
    after: (p) => button(p, "Cancel").evaluate((b) => b.click()),
  },
  {
    file: "roles/logos-admin-deployments-refused.png",
    user: ADMIN,
    go: async (p) => {
      await deploymentsPage(p, REFUSAL);
      await showNewDeployment(p);
      await p.locator("#deploy-tag").click();
      await p.getByRole("option", { name: /Speed up the statistics page/ }).click();
      await button(p, "Deploy").click();
      await p.getByText("This Logos refuses the build").waitFor();
    },
  },
  { file: "roles/logos-admin-deployment-detail.png", user: ADMIN, full: true, go: (p) => deploymentPage(p, 142) },
  { file: "roles/logos-admin-deployment-rolled-back.png", user: ADMIN, full: true, go: (p) => deploymentPage(p, 140) },
  {
    file: "roles/logos-admin-deployer-agent-worker.png",
    user: ADMIN,
    full: true,
    go: async (p) => {
      await deploymentsPage(p);
      await button(p, "Add a deployer").click();
      await p.selectOption("#deployer-kind", "agent_worker");
      await p.fill("#deployer-name", "Docs agent host");
    },
  },
  {
    file: "roles/logos-admin-deployer-key.png",
    user: ADMIN,
    go: async (p) => {
      await deploymentsPage(p);
      await button(p, "Add a deployer").click();
      await p.fill("#deployer-name", "Docs standby host");
      await button(p, "Make the deployer").click();
      await p.locator('[data-testid="deployer-key"]').waitFor();
    },
    // The key is made up for the shot: the deployer goes away again.
    after: async (p) => {
      await button(p, "I have copied the key").evaluate((b) => b.click());
      sql("DELETE FROM deployers WHERE name = 'Docs standby host'");
    },
  },
  {
    file: "roles/logos-admin-cloud-billing-notifications.png",
    user: ADMIN, full: true, noDb: true, needs: "seed/billing-notices.sql",
    go: async (p) => {
      await p.goto(BASE + "/billing");
      await settle(p);
      await p.getByRole("button", { name: /^Notifications,/ }).click();
      const inbox = p.getByRole("dialog", { name: "Notifications" });
      await inbox.getByText("Estimated charge booked", { exact: true }).first().waitFor();
      await inbox.getByText("No charge could be calculated", { exact: true }).first().waitFor();
    },
  },
  {
    file: "roles/logos-admin-deployment-notification.png",
    user: ADMIN, needs: "seed/deployment-notices.sql after seed/deployments.sql",
    go: async (p) => {
      await deploymentsPage(p);
      await p.getByRole("button", { name: /^Notifications,/ }).click();
      const inbox = p.getByRole("dialog", { name: "Notifications" });
      await inbox.getByText("Deployment #142 succeeded", { exact: true }).first().waitFor();
      await inbox.getByText("Deployment #141 failed", { exact: true }).first().waitFor();
    },
  },
  { file: "roles/logos-admin-billing.png", user: ADMIN, go: (p) => p.goto(BASE + "/billing") },
  { file: "roles/logos-admin-user-management.png", full: true, user: ADMIN, go: (p) => p.goto(BASE + "/user-management") },
  { file: "roles/logos-admin-team-management.png", full: true, user: ADMIN, go: (p) => p.goto(BASE + "/team-management") },
  { file: "roles/logos-admin-audit-log.png", user: ADMIN, full: true, go: (p) => p.goto(`${BASE}/audit-log`) },
  {
    file: "roles/logos-admin-new-team.png",
    full: true,
    user: ADMIN,
    go: async (p) => {
      await p.goto(BASE + "/team-management");
      await settle(p);
      await p.getByRole("button", { name: /New Team/ }).click();
      await p.fill("#team-name", "MAISS");
      await p.locator("#team-privacy").selectOption("EU");
      await p.getByRole("textbox", { name: "Search owners…" }).fill("szum");
      await p.getByRole("checkbox", { name: "Alexandra Szuminska" }).check();
    },
  },
  {
    file: "roles/logos-admin-agents.png",
    user: ADMIN,
    full: true,
    needs: AGENT_API,
    go: async (p) => {
      await p.goto(BASE + "/agents");
      await p.getByText("Add input validation to the signup form").waitFor();
    },
  },
  {
    file: "roles/logos-admin-agent-inference.png",
    user: ADMIN,
    full: true,
    needs: AGENT_API,
    go: async (p) => {
      await p.goto(BASE + "/agents");
      await p.getByText("Cloud admission", { exact: true }).waitFor();
      const inference = p.getByRole("group", { name: "Model inference" });
      await inference.locator("select#agent-inference-location").waitFor();
      await inference.locator("select#agent-inference-model option:checked")
        .filter({ hasText: "Docs Logos Gateway" }).waitFor({ state: "attached" });
    },
  },
  {
    file: "roles/logos-admin-agents-messages.png",
    user: ADMIN,
    full: true,
    needs: AGENT_API,
    go: async (p) => {
      await p.goto(BASE + "/agents");
      const session = p.locator("li.session").filter({ hasText: "Fix the flaky login spec" });
      await session.locator(".session__head").click();
      await session.getByRole("button", { name: "Agent messages", expanded: true }).waitFor();
      await session.locator(".agent-message").nth(3).waitFor();
    },
  },
  {
    file: "roles/logos-admin-agents-new-session.png",
    user: ADMIN,
    full: true,
    needs: AGENT_API,
    go: async (p) => {
      await p.goto(BASE + "/agents");
      await settle(p);
      await button(p, "New session").click();
      await p.getByRole("combobox", { name: "Repository", exact: true }).selectOption({ label: "docs-example/sample-app (develop)" });
      await p.getByRole("combobox", { name: "Workspace", exact: true }).selectOption({ label: "sample-app" });
      await p.locator(".form-card textarea").first().fill("Fix the date format in the export of the order list");
      await p.getByRole("textbox", { name: /RAM limit/ }).fill("4096");
      await p.getByRole("textbox", { name: /RAM limit/ }).blur();
      await p.getByText("Dev screenshots are available only for the platform repository.").waitFor();
      await p.getByRole("checkbox", { name: "Private session: no GitHub writes" }).check();
      await p.getByRole("checkbox", { name: "Open a pull request when finished" }).and(p.locator(":disabled")).waitFor();
      await p.getByRole("checkbox", { name: "Deploy to the dev environment afterwards" }).waitFor({ state: "detached" });
    },
  },
  { file: "roles/logos-admin-my-workspace.png", user: ADMIN, go: (p) => p.goto(BASE + "/my-workspace") },
  { file: "roles/team-detail-providers.png", full: true, user: ADMIN, go: (p, ids) => teamTab(p, ids, "Providers") },
  { file: "roles/team-detail-repositories.png", user: ADMIN, full: true, go: (p, ids) => teamTab(p, ids, "Repositories") },
  { file: "roles/team-detail-repository-agent.png", user: ADMIN, full: true, go: async (p, ids) => {
    await teamTab(p, ids, "Repositories");
    await p.locator('.table-row').filter({ hasText: 'docs-example/sample-app' }).getByRole('button', { name: 'Edit repository link' }).click();
    await p.locator('.tumaet-ui-dialog-title').filter({ hasText: 'Edit repository link' }).waitFor();
  } },
  { file: "roles/team-detail-settings.png", user: ADMIN, full: true, go: (p, ids) => teamTab(p, ids, "Settings") },
  {
    file: "roles/team-detail-workflows.png",
    user: ADMIN,
    full: true,
    needs: "an owner-edited diagram with a differing agent update (Edited / Agent update / Keep mine)", go: (p, ids) => teamTab(p, ids, "Workflows") },

  {
    file: "roles/logos-admin-benchmark-window-ended.png",
    user: ADMIN,
    full: true,
    needs: "LOGOS_DOCS_WINDOW_ENDED=true request-workload-example.py seed",
    go: async (p, ids) => {
      await resultsView(p, ids);
      await p.getByText("Last attempt stopped at the end of the maintenance window", { exact: true }).click();
      await p.getByRole("status", { name: "Benchmark stopped" }).waitFor();
    },
  },
  // Model performance: overview, results and analysis
  {
    file: "roles/logos-admin-nightly-results.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await resultsView(p, ids);
      await p.getByRole("region", { name: "Performance timeline" }).getByRole("heading", { name: "What does Logos check?", exact: true }).waitFor();
    },
  },
  {
    file: "roles/logos-admin-benchmark-linked-result.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await resultsView(p, ids, [], `&benchmark=${ids.linkedBenchmark}`);
      await p.getByRole("dialog", { name: `Benchmark #${ids.linkedBenchmark}`, exact: true }).waitFor();
    },
  },
  {
    file: "roles/logos-admin-benchmark-latency-recheck.png",
    user: ADMIN,
    full: true,
    needs: "LOGOS_DOCS_LATENCY_RECHECK=true request-workload-example.py seed",
    go: async (p, ids) => {
      const run = sql(`SELECT b.id FROM model_provider_benchmarks b JOIN model_provider mp ON mp.id = b.model_provider_id
        WHERE mp.model_id = ${ids.model} AND mp.provider_id = ${ids.worker}
        AND b.configuration->'metadata'->>'purpose' = 'docs-role-screenshots'
        AND b.configuration->'nightly'->'p95_recheck'->>'status' = 'completed' ORDER BY b.id LIMIT 1`);
      if (!run) throw new Error("Apply the latency recheck example first");
      await resultsView(p, ids, [], `&benchmark=${run}`);
      await p.getByRole("dialog", { name: `Benchmark #${run}`, exact: true })
        .getByRole("heading", { name: "Latency recheck", exact: true }).waitFor();
    },
  },
  {
    file: "roles/logos-admin-benchmark-comparison.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await analysisView(p, ids, "Compare parameter values");
      await p.getByRole("combobox", { name: "Parameter", exact: true }).selectOption("speculative_config");
      await p.getByRole("figure", { name: /N-gram decoding/ }).waitFor();
    },
  },
  {
    file: "roles/logos-admin-benchmark-configuration.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await analysisView(p, ids, "Inspect saved runs");
      await p.locator(".benchmark-configuration > summary").first().click();
    },
  },
  {
    file: "roles/logos-admin-benchmark-glossary.png",
    user: ADMIN,
    full: true,
    go: (p, ids) => analysisView(p, ids, "Benchmark glossary"),
  },
  // Model performance: Automatic benchmarks and manual setup
  {
    file: "roles/logos-admin-nightly-benchmarks.png",
    user: ADMIN,
    full: true,
    go: (p, ids) => nightlyView(p, ids, true),
    after: (p) => setNightly(p, false),
  },
  {
    file: "roles/logos-admin-nightly-workload.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await nightlyView(p, ids, false);
      await p.getByText("Change dataset", { exact: true }).click();
      await p.getByRole("combobox", { name: "Dataset source", exact: true }).selectOption("");
      await button(p, "Apply dataset").waitFor();
    },
  },
  {
    file: "roles/logos-admin-nightly-enable.png",
    user: ADMIN,
    full: true,
    go: (p, ids) => nightlyView(p, ids, false),
  },
  {
    file: "roles/logos-admin-nightly-disable.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await nightlyView(p, ids, true);
      await button(p, "Disable automatic benchmarks").click();
      await p.waitForTimeout(800);
    },
    after: async (p) => {
      await button(p.getByRole("dialog", { name: "Disable automatic benchmarks?", exact: true }), "Cancel").click();
      await setNightly(p, false);
    },
  },
  {
    file: "roles/logos-admin-benchmark-saved-requests.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await runView(p, ids, true);
      await selectSavedDataset(p);
      await p.locator(".benchmark-customization select").filter({ has: p.locator('option[value="concurrent"]') }).first().selectOption("concurrent");
      await p.getByLabel("Concurrent requests", { exact: true }).fill("4");
      await p.locator("body").click({ position: { x: 5, y: 890 } });
      await p.waitForTimeout(600);
    },
  },
  {
    file: "roles/logos-admin-benchmark-frozen-batch.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await runView(p, ids, true);
      await selectSavedDataset(p);
      await details(p, "Repeat or compare settings");
      await p.getByLabel("Run a batch").check();
      await p.locator('input[aria-label="Repetitions per configuration"]').fill("1");
      const parameter = p.locator('select[aria-label="Add a parameter to vary"]');
      for (const [label, values] of [
        ["Max sequences (0 = auto)", "4, 8"],
        ["Max batched tokens", "2048, 4096"],
      ]) {
        await parameter.selectOption({ label });
        await p.locator('input[aria-label="Values separated by commas"]').last().fill(values);
      }
      await details(p, "View run plan & fixed settings");
    },
  },
  {
    file: "roles/logos-admin-benchmark-confirmation.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await runView(p, ids);
      await button(p, "Review benchmark").click();
    },
    after: (p) => button(p, "Cancel").evaluate((b) => b.click()),
  },
  {
    file: "roles/logos-admin-benchmark-worker-settings.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await runView(p, ids, true);
      await p.getByText("vLLM settings for the next run", { exact: true }).click();
    },
  },
  {
    file: "roles/logos-admin-deployed-configuration.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await resultsView(p, ids);
      await p.getByRole("heading", { name: "Benchmark history", exact: true }).waitFor();
      const notes = p.getByRole("button", { name: /^Warnings and exclusions/ });
      if (await notes.isVisible()) {
        await notes.click();
        const lengths = p.locator(".answer-length-details > summary").first();
        if (await lengths.isVisible()) {
          await lengths.click();
          await p.getByRole("table", { name: "Output tokens by position in the saved workload" }).waitFor();
        }
      }
    },
  },
  {
    file: "roles/logos-admin-model-request-measurements.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      const endpoint = "**/api/logosdb/request_latency_stats";
      await p.route(endpoint, async (route) => {
        const range = route.request().postDataJSON();
        await route.fulfill({ json: {
          range: { start: range.start_date, end: range.end_date },
          rows: [
            { providerId: 1, providerName: "Example Worker A", reasoningEffort: "low", requestCount: 96,
              timeline: { samples: 92, logosP50Ms: 18, logosP95Ms: 60, providerFirstP50Ms: 210,
                providerFirstP95Ms: 510, afterFirstP50Ms: 1200, afterFirstP95Ms: 2400 } },
            { providerId: 2, providerName: "Example Worker B", reasoningEffort: "low", requestCount: 84,
              timeline: { samples: 80, logosP50Ms: 22, logosP95Ms: 72, providerFirstP50Ms: 950,
                providerFirstP95Ms: 2400, afterFirstP50Ms: 1300, afterFirstP95Ms: 2600 } },
            { providerId: 1, providerName: "Example Worker A", reasoningEffort: "high", requestCount: 68,
              timeline: { samples: 66, logosP50Ms: 20, logosP95Ms: 65, providerFirstP50Ms: 800,
                providerFirstP95Ms: 1800, afterFirstP50Ms: 3100, afterFirstP95Ms: 6900 } },
            { providerId: 2, providerName: "Example Worker B", reasoningEffort: "high", requestCount: 72,
              timeline: { samples: 69, logosP50Ms: 24, logosP95Ms: 76, providerFirstP50Ms: 1900,
                providerFirstP95Ms: 4200, afterFirstP50Ms: 3400, afterFirstP95Ms: 7300 } },
          ].map(row => ({ modelId: Number(ids.model), local: true, ...row })),
        } });
      });
      await resultsView(p, ids, ["Request measurements"]);
      await p.getByRole("region", { name: "Provider TTFT" }).getByText("510 ms").waitFor();
      await p.unroute(endpoint);
    },
  },
  {
    file: "roles/logos-admin-benchmark-status.png",
    user: ADMIN,
    full: true,
    needs: "the illustrative running job from LOGOS_DOCS_ACTIVE_BENCHMARK=true",
    go: async (p, ids) => {
      await resultsView(p, ids);
      await p.locator(".benchmark-current-run").waitFor();
    },
  },
  {
    file: "roles/logos-admin-nightly-automatic-source.png",
    user: ADMIN,
    full: true,
    go: async (p, ids) => {
      await p.route(NIGHTLY_SCHEDULE, async (route) => {
        const response = await route.fetch();
        if (!response.ok()) return route.fulfill({ response });
        const status = await response.json();
        await route.fulfill({ response, json: {
          ...status,
          workload_policy: { kind: "recent_user", username: "docs.operator", request_count: 100, ready: true },
        } });
      });
      await nightlyView(p, ids, true);
      await p.getByText(/Nightly benchmarks share \d+ successful FULL requests/).waitFor();
    },
    after: async (p) => {
      await p.unroute(NIGHTLY_SCHEDULE);
      await setNightly(p, false);
    },
  },

  // App Admin
  { file: "roles/app-admin-models.png", user: APP_ADMIN, go: (p) => p.goto(BASE + "/models") },
  { file: "roles/app-admin-user-management.png", full: true, user: APP_ADMIN, go: (p) => p.goto(BASE + "/user-management") },
  { file: "roles/app-admin-team-management.png", full: true, user: APP_ADMIN, go: (p) => p.goto(BASE + "/team-management") },
  { file: "roles/app-admin-my-workspace.png", user: APP_ADMIN, go: (p) => p.goto(BASE + "/my-workspace") },
  {
    file: "roles/batches.png",
    user: APP_ADMIN,
    full: true,
    go: async (p) => {
      await p.goto(BASE + "/batches");
      await p.getByText("batch_docs_completed", { exact: true }).waitFor();
      const lines = Array.from({ length: 4 }, (_, i) => JSON.stringify({
        custom_id: `example-${i + 1}`, method: "POST", url: "/v1/chat/completions",
        body: { model: "llama-3.1-8b-instruct", messages: [{ role: "user", content: "Hello" }] },
      }));
      await p.locator('input[type="file"]').setInputFiles({
        name: "example-requests.jsonl", mimeType: "application/jsonl", buffer: Buffer.from(lines.join("\n")),
      });
      await p.getByText(/Provider batch:\s*\$0\.144/).waitFor();
      await p.getByText(/Logos replay:\s*\$0\.288/).waitFor();
    },
  },
  { file: "roles/team-detail-overview.png", user: APP_ADMIN, go: (p, ids) => teamTab(p, ids, "Overview") },
  {
    file: "roles/team-members-csv.png",
    user: APP_ADMIN,
    full: true,
    go: async (p, ids) => {
      await teamTab(p, ids, "Members");
      await p.getByRole("link", { name: /Import CSV/i }).click();
      const [chooser] = await Promise.all([
        p.waitForEvent("filechooser"),
        button(p, "Choose File").click(),
      ]);
      await chooser.setFiles({
        name: "members.csv", mimeType: "text/csv",
        buffer: Buffer.from("prename,name,email\nAlex,River,alex.river@example.org\nHenriette,Huhn,henriette.huhn@test.de"),
      });
      await p.getByText("alex.river@example.org", { exact: true }).waitFor();
    },
  },
  { file: "roles/team-detail-members.png", full: true, user: APP_ADMIN, go: (p, ids) => teamTab(p, ids, "Members") },
  {
    file: "roles/team-detail-application-keys.png",
    user: APP_ADMIN,
    full: true,
    go: async (p, ids) => {
      await teamTab(p, ids, "Application Keys");
      await p.locator(".table-row").filter({ hasText: "docs-role-logos-app-key" })
        .getByRole("button", { name: "Show permissions" }).click();
      await p.getByText("docs-azure-model", { exact: true }).waitFor();
    },
  },
  {
    file: "roles/team-detail-key-permissions.png",
    user: APP_ADMIN,
    full: true,
    go: async (p, ids) => {
      await teamTab(p, ids, "Application Keys");
      await p.locator(".table-row").filter({ hasText: "docs-role-logos-app-key" })
        .getByRole("button", { name: "Edit key" }).click();
      const dialog = p.getByRole("dialog");
      const toggle = dialog.getByRole("switch", { name: "Override Team Permissions" });
      if ((await toggle.getAttribute("aria-checked")) !== "true") await toggle.click();
      await dialog.getByLabel(/All local providers/).check();
      await dialog.getByLabel("Docs Cloud (EU)", { exact: true }).check();
      await dialog.getByLabel("Allow all synced models from Docs Cloud (EU)").check();
      await dialog.getByLabel("llama-3.1-8b-instruct", { exact: true }).check();
      await p.evaluate(() => document.activeElement?.blur());
    },
  },
  { file: "roles/team-detail-models.png", user: APP_ADMIN, full: true, go: async (p, ids) => {
    await teamTab(p, ids, "Models");
    await p.getByText("local-default", { exact: true }).waitFor();
    await p.getByText("Auto-Allowed Models", { exact: false }).waitFor();
    // The team's model requests render below the model list; wait for the seed's
    // open request so the full page shows a filled section, not the empty state.
    await p.getByText("logos-docs/example-vision", { exact: true }).waitFor();
  } },
  {
    file: "roles/team-detail-models-requests-license.png",
    user: APP_ADMIN,
    go: async (p, ids) => {
      await teamTab(p, ids, "Models");
      await p.getByRole("button", { name: /^License agreement for logos-docs\/example-vision/ }).click();
      await p.getByText("Example use policy for the vision model.", { exact: true }).waitFor();
    },
    after: (p) => button(p, "Cancel").click(),
  },
  { file: "roles/team-detail-activity.png", user: APP_ADMIN, full: true, go: async (p, ids) => {
    await teamTab(p, ids, "Activity");
    await p.getByRole("button", { name: /^Filter by requester/ }).click();
    await p.getByRole("searchbox", { name: "Search requesters" }).fill("wasn");
    await p.getByRole("button", { name: /Tobias Wasner/i }).click();
  } },
  {
    file: "roles/team-detail-cloud-usage.png",
    user: APP_ADMIN,
    full: true,
    go: (p, ids) => teamTab(p, ids, "Cloud Usage"),
  },
  { file: "roles/ai-tools-step-tool.png", user: APP_ADMIN, go: (p) => aiTools(p, "Tool") },
  {
    file: "roles/ai-tools-step-team.png",
    user: APP_ADMIN,
    needs: "a user with more than one API key (the seed gives each user one)", go: (p) => aiTools(p, "Team") },
  { file: "roles/ai-tools-step-model.png", user: APP_ADMIN, go: (p) => aiTools(p, "Model", "llama-3.1-8b-instruct") },
  { file: "roles/ai-tools-step-install.png", user: APP_ADMIN, go: (p) => aiTools(p, "Install") },

  // App Developer
  { file: "roles/app-developer-models.png", user: DEVELOPER, go: (p) => p.goto(BASE + "/models") },
  { file: "roles/app-developer-my-workspace.png", user: DEVELOPER, go: (p) => p.goto(BASE + "/my-workspace") },
  {
    file: "roles/my-workspace-logging-choice.png",
    user: DEVELOPER,
    go: async (p) => {
      await p.goto(BASE + "/my-workspace");
      const team = p.locator(".team-card").filter({ has: p.getByText("Logos", { exact: true }) });
      await team.getByRole("button", { name: "Expand models", exact: true }).click();
      await p.getByRole("heading", { name: "Choose your logging level", exact: true }).waitFor();
    },
  },
  {
    file: "roles/app-developer-my-workspace-budget.png",
    user: DEVELOPER,
    go: async (p) => {
      // Keep the example isolated from the other team members and their workspace shots.
      await p.route("**/api/teams/mine", async (route) => {
        const response = await route.fetch();
        const teams = await response.json();
        await route.fulfill({ response, json: teams.map((team) =>
          team.name === "Logos" ? { ...team, team_monthly_budget_micro_cents: team.budget_used_micro_cents } : team) });
      });
      await p.route("**/api/teams/*/logging-onboarding", (route) => route.fulfill({ json: { pending: false } }));
      await p.goto(BASE + "/my-workspace");
      const team = p.locator(".team-card").filter({ has: p.getByText("Logos", { exact: true }) });
      await team.getByText(/Monthly member cloud budget exhausted/).waitFor();
      await team.getByRole("button", { name: "Expand models", exact: true }).click();
      await team.locator(".models-list").waitFor();
    },
    after: async (p) => {
      await p.unroute("**/api/teams/mine");
      await p.unroute("**/api/teams/*/logging-onboarding");
    },
  },
  // The Security incidents and Fleet security pages. They read the agent runner API on /api/agent and call no
  // docker command: the run needs seed/security-incidents.sql and seed/fleet-security.sql only.
  {
    file: "roles/logos-admin-security-incidents.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: (p) => securityIncidents(p, "all"),
  },
  {
    file: "roles/logos-admin-security-repositories.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: async (p) => {
      await securityIncidents(p, "all");
      await details(p, "Monitored repositories");
    },
  },
  {
    file: "roles/logos-admin-security-intake.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: async (p) => {
      await securityIncidents(p, "all");
      await details(p, "Report an important incident");
    },
  },
  {
    file: "roles/logos-admin-security-evidence.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: async (p) => {
      await securityIncidents(p, "not_affected");
      await p.getByRole("button", { name: "Evidence & history" }).first().click();
      await p.getByText("Assessment evidence").waitFor();
    },
  },
  {
    file: "roles/logos-admin-security-confirm.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: async (p) => {
      await securityIncidents(p, "action_required");
      await p.getByRole("button", { name: "Confirm resolved" }).first().click();
      await p.getByLabel("Reason and evidence").fill(
        "Illustrative confirmation: deployed the verified image and checked the running service configuration.",
      );
    },
  },
  {
    file: "roles/logos-admin-fleet-security.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: fleetOverview,
  },
  {
    file: "roles/logos-admin-fleet-host.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: async (p) => {
      await fleetOverview(p);
      await openFleetHost(p, "web02.example.org");
    },
  },
  {
    file: "roles/logos-admin-fleet-question.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: async (p) => {
      await fleetOverview(p);
      await openFleetFinding(p, "web02.example.org", "CVE-2099-2001");
      await p.locator("textarea.answer-input").first().fill(
        "No. The configuration of web02 does not enable the option. A review of its services confirmed it.",
      );
    },
  },
  {
    file: "roles/logos-admin-fleet-facts.png",
    user: ADMIN,
    full: true,
    noDb: true,
    needs: AGENT_API,
    go: async (p) => {
      await fleetOverview(p);
      await details(p, "Standing facts");
      await p.locator("li.note").first().waitFor();
      const form = p.locator("form.note-form");
      await form.getByLabel("Compose project").fill("web");
      await form.getByLabel("Compose service").fill("nginx");
      await form.getByLabel("Fact").fill(
        "The nginx containers terminate TLS only. HTTP/2 is disabled in every listen directive of the web stack.",
      );
    },
  },
  {
    file: "roles/ai-tools-step-connect.png",
    user: DEVELOPER,
    full: true,
    go: (p) => aiTools(p, "Connect", "mistral-small-3.2-24b"),
  },
  {
    file: "roles/ai-tools-step-verify.png",
    user: DEVELOPER,
    full: true,
    go: (p) => aiTools(p, "Verify", "mistral-small-3.2-24b"),
  },
];

// ---------------------------------------------------------------- main

(async () => {
  // Shots marked `needs` require example data that the seed does not create;
  // they run only when named on the command line.
  const selected = SHOTS.filter((s) => (ONLY.length ? ONLY.includes(s.file) : !s.needs));
  // Shots marked `noDb` read no ids. If only such shots run, no docker command is called.
  const ids = selected.every((s) => s.noDb) ? {} : lookupIds();
  console.log("ids", ids);
  for (const s of SHOTS) if (!ONLY.length && s.needs) console.log("not selected", s.file, "- needs", s.needs);
  const browser = await chromium.launch(process.env.CHROMIUM_PATH ? { executablePath: process.env.CHROMIUM_PATH } : {});
  let session = null;
  const failed = [];
  for (const shot of selected) {
    const key = shot.user + (shot.dark ? ":dark" : "");
    if (!session || session.key !== key) {
      if (session) await session.ctx.close();
      session = { key, ...(await login(browser, shot.user, shot.dark)) };
      const keepsUnread = ["benchmark-notification.png", "cloud-billing-notifications.png", "deployment-notification.png"];
      if (shot.user && !keepsUnread.some((name) => shot.file.endsWith(name))) await markNotificationsRead(session.page);
    }
    const { page } = session;
    try {
      await shot.go(page, ids);
      await settle(page, undefined, shot.readySelector);
      if (shot.full) await unlock(page);
      const target = path.join(OUT, shot.file);
      fs.mkdirSync(path.dirname(target), { recursive: true });
      await page.screenshot({ path: target, fullPage: !!shot.full });
      console.log("shot", shot.file);
      if (shot.after) {
        await shot.after(page, ids);
        await page.waitForTimeout(1000);
      }
    } catch (err) {
      // The previous file stays in place; the summary lists every skipped shot.
      failed.push(shot.file);
      console.log("SKIPPED", shot.file, "-", err.message.split("\n")[0]);
    }
  }
  if (session) await session.ctx.close();
  await browser.close();
  if (failed.length) {
    console.log("Not captured:", failed.join(", "));
    process.exitCode = 1;
  }
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
