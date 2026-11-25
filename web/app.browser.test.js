const { EventEmitter } = require("node:events");
const assert = require("node:assert/strict");
const crypto = require("node:crypto");
const fs = require("node:fs");
const http = require("node:http");
const net = require("node:net");
const os = require("node:os");
const path = require("node:path");
const { spawn } = require("node:child_process");
const test = require("node:test");

const chromePath = process.env.CHROME_PATH || findChrome();
// skip reasons for firefox / safari may need to launch the browser
// itself through Playwright to know whether the host can drive it
// (e.g. WebKit on Linux without libgstreamer). Resolution is async
// and happens inside the top-level test below.
const browserTargets = discoverBrowserTargets();

test("embedded UI browser smoke matrix", async (t) => {
  const resolvedTargets = await resolveTargetSkips(browserTargets);
  for (const target of resolvedTargets) {
    await t.test(target.name, { skip: target.skip }, async (browserTest) => {
      for (const viewport of viewports()) {
        await browserTest.test(viewport.name, async () => {
          const server = await startFixtureServer();
          browserTest.after(() => server.close());
          const baseURL = `http://127.0.0.1:${server.address().port}`;
          const browser = await target.launch(viewport);
          try {
            await runBrowserSmoke(browser, `${baseURL}/?lang=en-US`);
          } finally {
            await browser.close();
          }
        });
      }
    });
  }
});

async function resolveTargetSkips(targets) {
  const resolved = [];
  for (const target of targets) {
    const skip = await target.skipReason();
    resolved.push({ ...target, skip });
  }
  return resolved;
}

function discoverBrowserTargets() {
  return [
    {
      name: "chrome",
      skipReason: () => Promise.resolve(chromePath ? false : "Chrome executable not found"),
      launch: launchChrome,
    },
    {
      name: "firefox",
      skipReason: firefoxSkipReason,
      launch: launchFirefox,
    },
    {
      name: "safari",
      skipReason: safariSkipReason,
      launch: launchSafari,
    },
  ];
}

function viewports() {
  return [
    { name: "desktop", width: 1280, height: 800 },
    { name: "mobile", width: 390, height: 844 },
  ];
}

async function runBrowserSmoke(browser, url) {
  const page = await connectPage(browser);
  const errors = [];
  page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
  page.onEvent("Log.entryAdded", (event) => {
    if (event.entry?.level === "error") errors.push(event.entry.text);
  });
  await page.send("Runtime.enable");
  await page.send("Log.enable");
  await page.send("Page.enable");
  await page.navigate(url);
  await page.waitForExpression(() => document.querySelector("#system-status")?.textContent.includes("browser"));
  await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
  await page.waitForExpression(() => document.querySelectorAll(".topic-item").length === 1);
  await page.waitForExpression(() => !!document.querySelector("#search-results"));
  await page.waitForExpression(() => document.querySelectorAll("#thought-list .result-item").length === 2);
  // Primary navigation badges summarize saved content and topics.
  // Notes now comes from GET /api/thoughts, while Topics and Compose
  // come from their own list endpoints.
  await page.waitForExpression(() => {
    const notes = document.querySelector('.tf-menu-badge[data-badge="notes"]');
    const topics = document.querySelector('.tf-menu-badge[data-badge="topics"]');
    return notes && topics && notes.dataset.count && topics.dataset.count;
  });

  const state = await page.evaluate(async () => {
    const dashboardActive = document.querySelector("#page-dashboard")?.classList.contains("active");
    const settleRoute = async (hash) => {
      const previous = window.location.hash;
      window.location.hash = hash;
      if (previous === hash) window.dispatchEvent(new HashChangeEvent("hashchange"));
      await new Promise((resolve) => setTimeout(resolve, 25));
    };
    const waitUntil = async (predicate) => {
      for (let index = 0; index < 300; index++) {
        if (predicate()) return;
        await new Promise((resolve) => setTimeout(resolve, 50));
      }
      throw new Error("timed out waiting for browser UI state");
    };
    const routes = [
      ["capture", "#/capture", "#page-capture", "#capture-composer"],
      ["notes", "#/notes", "#page-thoughts", "#thought-list"],
      ["search", "#/search", "#page-search", "#search-results"],
      ["topics", "#/topics", "#page-topics", "#topic-list"],
      ["compose", "#/write", "#page-compose", "#compose-writing"],
      ["about", "#/help", "#page-about", "#about-system-status"],
    ];
    // PR3 placeholder: /jobs lives in the settings drawer; no sidebar
    // entry and no dedicated page section, so it isn't in the routes
    // matrix. The deep-link still resolves in parseRoute.
    const routeStates = [];
    for (const [name, hash, pageSelector, visibleSelector] of routes) {
      await settleRoute(hash);
      // Normalize navActive to a boolean so deepStrictEqual can compare
      // against missing sidebar entries (those would otherwise surface as
      // `undefined` and trip the strict comparator).
      const navEl = document.querySelector(`[data-nav="${name === "compose" ? "notes" : name}"]`);
      routeStates.push({
        name,
        active: !!document.querySelector(pageSelector)?.classList.contains("active"),
        visible: !!document.querySelector(visibleSelector),
        navActive: navEl ? navEl.classList.contains("active") : false,
      });
    }
    // Settings is a full page reached from the sidebar footer or gear.
    // Its direct route must survive refresh and normal page navigation.
    await settleRoute("#/settings");
    await new Promise((resolve) => setTimeout(resolve, 20));
    routeStates.push({
      name: "settings",
      active: !!document.querySelector("#page-settings")?.classList.contains("active"),
      visible: true,
      navActive: false,
    });
    await settleRoute("#/capture");
    const composer = document.querySelector("#capture-composer-input");
    composer.value = "Captured from browser smoke";
    document.querySelector("#capture-composer").requestSubmit();
    await waitUntil(() => Array.from(document.querySelectorAll("#capture-conversation .tf-msg")).length >= 2);
    const captureResult = document.querySelector("#capture-conversation")?.textContent || "";

    await settleRoute("#/search?q=browser");
    await waitUntil(() => document.querySelector("#search-query")?.value === "browser");
    document.querySelector("#search-form").requestSubmit();
    await waitUntil(() => document.querySelectorAll("#search-results .result-item").length > 0);
    document.querySelector("[data-preview-id='thought-1']")?.click();
    await waitUntil(() => document.querySelector("#thought-drawer")?.classList.contains("open"));
    const thoughtDrawerOpen = document.querySelector("#thought-drawer")?.classList.contains("open");
    const thoughtDrawerText = document.querySelector("#thought-drawer-content")?.textContent || "";
    document.querySelector("#drawer-add-compose")?.click();
    await waitUntil(() => document.querySelector("#compose-source-count-sources")?.getAttribute("data-n") === "1");
    const basketTextAfterDrawer = document.querySelector("#compose-source-count-sources")?.textContent || "";
    const basketCountAfterDrawer = document.querySelector("#compose-source-count-sources")?.getAttribute("data-n") || "";
    document.querySelector("[data-close-drawer='thought-drawer']")?.click();
    document.querySelector("[data-select-id='thought-1']").checked = true;
    document.querySelector("[data-select-id='thought-1']").dispatchEvent(new Event("change", { bubbles: true }));
    document.querySelector("#add-selected-compose").click();
    await waitUntil(() => document.querySelector("#page-compose")?.classList.contains("active"));
    await waitUntil(() => document.querySelector("#compose-source-count-sources")?.getAttribute("data-n") === "1");
    const composeActive = document.querySelector("#page-compose")?.classList.contains("active");
    const basketText = document.querySelector("#compose-source-count-sources")?.textContent || "";
    const basketCount = document.querySelector("#compose-source-count-sources")?.getAttribute("data-n") || "";
    document.querySelector("#open-compose-create").click();
    const composeDrawerOpen = document.querySelector("#compose-create-drawer")?.classList.contains("open");
    document.querySelector("[data-close-drawer='compose-create-drawer']")?.click();

    await settleRoute("#/topics");
    document.querySelector("#open-create-topic").click();
    const createTopicDrawerOpen = document.querySelector("#topic-create-drawer")?.classList.contains("open");
    document.querySelector("[data-close-drawer='topic-create-drawer']")?.click();
    // Topic detail / members / rules live under #/topics/{id} as tabs.
    // The legacy "members" pane is folded into the detail tab.
    await settleRoute("#/topics/demo?tab=detail");
    await waitUntil(() => document.querySelector("#topics-tab-rules")?.disabled === false);
    const topicRouteActive = document.querySelector("#page-topics")?.classList.contains("active");
    const topicDetailActive = document.querySelector("#tab-topics-detail")?.classList.contains("active");
    const topicDocumentText = document.querySelector("#topic-document")?.textContent || "";
    const topicsNavActive = document.querySelector('[data-nav="topics"]')?.classList.contains("active");
    document.querySelector("[data-tab='topics-rules']").click();
    await waitUntil(() => (document.querySelector("#topic-rules-summary")?.textContent || "").includes("Keywords any"));
    const rulesText = document.querySelector("#topic-rules-summary")?.textContent || "";
    document.querySelector("#open-topic-rules").click();
    const rulesDrawerOpen = document.querySelector("#topic-rules-drawer")?.classList.contains("open");
    document.querySelector("[data-close-drawer='topic-rules-drawer']")?.click();

    // Unknown legacy addresses retain their overview fallback. Actual
    // settings routes now open the management page.
    await settleRoute("#/legacy-jobs?id=job-capture");
    await new Promise((resolve) => setTimeout(resolve, 20));
    const overviewAfterJobsFallback = !!document.querySelector("#page-dashboard")?.classList.contains("active");
    await settleRoute("#/legacy-settings");
    await new Promise((resolve) => setTimeout(resolve, 20));
    const overviewAfterSettingsFallback = !!document.querySelector("#page-dashboard")?.classList.contains("active");
    const openSettingsBtn = document.querySelector("#open-settings");
    openSettingsBtn?.click();
    await waitUntil(() => document.querySelector("#page-settings")?.classList.contains("active"));
    const settingsDrawerOpen = !!document.querySelector("#page-settings")?.classList.contains("active");
    // Switch to the events tab and confirm the event list exists.
    document.querySelector("[data-tab='settings-drawer-events']")?.click();
    await new Promise((resolve) => setTimeout(resolve, 20));
    const eventsTabActive = !!document.querySelector("#tab-settings-drawer-events")?.classList.contains("active");
    const eventsListPresent = !!document.querySelector("#settings-drawer-event-list");
    await settleRoute("#/overview");
    const metricsText = document.querySelector("#settings-drawer-metrics-json")?.textContent || "";
    const shell = document.querySelector(".tf-layout").getBoundingClientRect();
    const clientWidth = document.documentElement.clientWidth;
    const wideElements = Array.from(document.querySelectorAll("body *"))
      .map((node) => {
        const rect = node.getBoundingClientRect();
        return {
          tag: node.tagName.toLowerCase(),
          id: node.id,
          className: String(node.className || ""),
          width: Math.round(rect.width),
          right: Math.round(rect.right),
        };
      })
      .filter((item) => item.right > clientWidth + 4)
      .slice(0, 8);
    return {
      title: document.querySelector("h1")?.textContent,
      status: document.querySelector("#system-status")?.textContent,
      sidebar: !!document.querySelector(".tf-sider"),
      dashboardActive,
      topicItems: document.querySelectorAll(".topic-item").length,
      notesItems: document.querySelectorAll("#thought-list .result-item").length,
      searchItems: document.querySelectorAll("#search-results .result-item").length,
      // PR4: each page description in zh-CN must be ≤ 12 chars and in
      // en-US must be ≤ 60 chars. Sample every visible page section and
      // assert against the locale currently active on <html>.
      descriptions: Array.from(document.querySelectorAll(".tf-page-header p[data-i18n]")).map((node) => ({
        page: node.closest(".tf-page")?.dataset.page || "?",
        key: node.dataset.i18n,
        text: (node.textContent || "").trim(),
        lang: document.documentElement.lang,
      })),
      routeStates,
      captureResult,
      thoughtDrawerOpen,
      thoughtDrawerText,
      basketTextAfterDrawer,
      basketCountAfterDrawer,
      composeActive,
      basketText,
      basketCount,
      composeDrawerOpen,
      createTopicDrawerOpen,
      topicRouteActive,
      topicDetailActive,
      topicDocumentText,
      topicsNavActive,
      rulesText,
      rulesDrawerOpen,
      metricsText,
      notesAfterJobsRedirect: overviewAfterJobsFallback,
      overviewAfterSettingsRedirect: overviewAfterSettingsFallback,
      settingsDrawerOpen,
      eventsTabActive,
      eventsListPresent,
      // Primary navigation badges summarize saved content and topics.
      sidebarWidth: document.querySelector(".tf-sider")?.getBoundingClientRect().width,
      sidebarBadges: {
        notes: document.querySelector('.tf-menu-badge[data-badge="notes"]')?.dataset.count || "",
        topics: document.querySelector('.tf-menu-badge[data-badge="topics"]')?.dataset.count || "",
        compose: document.querySelector('.tf-menu-badge[data-badge="compose"]')?.dataset.count || "",
      },
      shellWidth: shell.width,
      scrollWidth: document.documentElement.scrollWidth,
      clientWidth,
      wideElements,
    };
  });

  assert.equal(state.title, "ThoughtFlow");
  assert.match(state.status, /browser \/ ready/);
  assert.equal(state.sidebar, true);
  assert.equal(state.dashboardActive, true);
  assert.equal(state.topicItems, 1);
  assert.equal(state.notesItems, 2);
  assert.equal(state.searchItems, 1);
  assert.deepEqual(state.routeStates, [
    { name: "capture", active: true, visible: true, navActive: true },
    { name: "notes", active: true, visible: true, navActive: true },
    { name: "search", active: true, visible: true, navActive: false },
    { name: "topics", active: true, visible: true, navActive: true },
    { name: "compose", active: true, visible: true, navActive: true },
    { name: "about", active: true, visible: true, navActive: false },
    { name: "settings", active: true, visible: true, navActive: false },
  ]);
  assert.match(state.captureResult, /Captured from browser smoke|Session context|Archive preview/);
  assert.equal(state.thoughtDrawerOpen, true);
  assert.match(state.thoughtDrawerText, /Browser Thought/);
  assert.equal(state.basketCountAfterDrawer, "1", `basket count after drawer mismatch: ${state.basketTextAfterDrawer}`);
  assert.equal(state.composeActive, true);
  assert.equal(state.basketCount, "1", `basket count mismatch: ${state.basketText}`);
  assert.equal(state.composeDrawerOpen, true);
  assert.equal(state.createTopicDrawerOpen, true);
  assert.equal(state.topicRouteActive, true);
  assert.equal(state.topicDetailActive, true);
  assert.match(state.topicDocumentText, /Demo Topic/);
  assert.equal(state.topicsNavActive, true);
  assert.match(state.rulesText, /Keywords any/);
  assert.equal(state.rulesDrawerOpen, true);
  assert.match(state.metricsText, /thoughtflow_background_jobs/);
  // /jobs and /settings are gone — visiting them falls through to overview.
  assert.equal(state.notesAfterJobsRedirect, true);
  assert.equal(state.overviewAfterSettingsRedirect, true);
  assert.equal(state.settingsDrawerOpen, true);
  assert.equal(state.eventsTabActive, true);
  assert.equal(state.eventsListPresent, true);
  // Primary navigation badges summarize saved content and topics.
  // Width check skipped on mobile because @media (max-width: 760px)
  // collapses the sidebar to a single column (full viewport width);
  // we only assert width on viewports that use the grid layout —
  // i.e. desktop, where the sidebar is the 184px column. Anything
  // < 130px is treated as "sidebar not rendered" (e.g. hidden by
  // responsive collapse) and skipped too.
  const width = state.sidebarWidth || 0;
  const usesGrid = width >= 130 && width < 250;
  if (usesGrid) {
    assert.ok(width <= 225, `sidebar too wide (${width}px)`);
    assert.ok(width >= 150, `sidebar too narrow (${width}px) — labels may clip`);
  }
  assert.ok(state.sidebarBadges.notes && state.sidebarBadges.notes.length > 0, `notes badge empty: ${JSON.stringify(state.sidebarBadges)}`);
  assert.ok(state.sidebarBadges.topics && state.sidebarBadges.topics.length > 0, `topics badge empty: ${JSON.stringify(state.sidebarBadges)}`);
  assert.equal(state.sidebarBadges.compose, "", "composition is reached from content rather than primary navigation");
  assert.ok(state.shellWidth > 0);
  if (state.clientWidth >= 760) {
    assert.ok(state.scrollWidth <= state.clientWidth + 4, `horizontal overflow: ${JSON.stringify(state)}`);
  }
  assert.deepEqual(errors, []);
  // Page descriptions are bounded so the header stays compact (v2 unified
  // workspace overview/topics copy extends the earlier PR4 single-phrase limits).
  for (const item of state.descriptions) {
    assert.ok(item.text.length > 0, `empty description on ${item.page}`);
    if (item.lang === "zh-CN") {
      assert.ok(item.text.length <= 36, `zh description too long (${item.text.length}) on ${item.page}: ${item.text}`);
    } else {
      assert.ok(item.text.length <= 120, `en description too long (${item.text.length}) on ${item.page}: ${item.text}`);
    }
  }
}

function findChrome() {
  for (const candidate of [
    findExecutable("google-chrome"),
    findExecutable("google-chrome-stable"),
    findExecutable("chromium"),
    findExecutable("chromium-browser"),
    "/usr/bin/google-chrome",
    "/usr/bin/chromium",
    "/usr/bin/chromium-browser",
  ]) {
    if (fs.existsSync(candidate)) return candidate;
  }
  return "";
}

// firefox smoke runs through Playwright (see launchFirefox below) so
// the skip reason is "can Playwright actually launch Firefox on this
// host?" not "is geckodriver on PATH?".
async function firefoxSkipReason() {
  if (!playwrightAvailable()) return "playwright npm package is not installed";
  return await probePlaywright("firefox");
}

// safari / webkit has a stronger platform constraint: WebDriver /
// Playwright / Safari are only meaningful on macOS. On Linux the
// honest reason is "this host is not macOS" — even though Playwright
// ships a WebKit binary that runs on Linux, the WebKit binaries
// require system libraries (libgstreamer-plugins-bad1.0-0, libflite1,
// libavif16, gstreamer1.0-libav) that need sudo apt-get install on
// the test host. Probing launches the browser; if the probe fails
// the subtest skips with the underlying launch error as the reason.
async function safariSkipReason() {
  if (process.platform !== "darwin") {
    return `Safari/WebKit automation is unavailable on this ${process.platform} test host`;
  }
  if (!playwrightAvailable()) return "playwright npm package is not installed";
  return await probePlaywright("webkit");
}

// probePlaywright returns false when the browser launches cleanly
// and a skip-reason string when it cannot. The probe exercises the
// same launcher code path the test body will use, so the decision is
// a true signal — not a guess.
async function probePlaywright(kind) {
  let playwright;
  try { playwright = require("playwright"); }
  catch (error) { return `playwright require failed: ${error.message}`; }
  const launcher = playwright[kind];
  if (!launcher) return `playwright does not expose a ${kind} launcher`;
  let browser;
  try {
    browser = await launcher.launch({ headless: true });
  } catch (error) {
    return `${kind}.launch failed: ${error.message.split("\n")[0]}`;
  }
  try { await browser.close(); } catch (_) { /* ignore */ }
  return false;
}

function playwrightAvailable() {
  try {
    require.resolve("playwright");
    return true;
  } catch (_) {
    return false;
  }
}

// Launch Firefox via Playwright. Returns a { kind: "playwright",
// page, close } object so connectPage can route to PlaywrightPage
// instead of CDPPage. The firefox binary is downloaded by
// A developer or CI host may provide Playwright externally. The repo root
// intentionally does not carry package.json / package-lock.json.
async function launchFirefox(viewport) {
  if (!playwrightAvailable()) {
    throw new Error("playwright npm package is not installed");
  }
  const { firefox } = require("playwright");
  const browser = await firefox.launch({ headless: true });
  const context = await browser.newContext({ viewport: { width: viewport.width, height: viewport.height } });
  const page = await context.newPage();
  return {
    kind: "playwright",
    page,
    async close() {
      try { await page.close(); } catch (_) { /* ignore */ }
      try { await context.close(); } catch (_) { /* ignore */ }
      try { await browser.close(); } catch (_) { /* ignore */ }
    },
  };
}

// Launch Safari/WebKit via Playwright. Same shape as launchFirefox;
// in practice this only runs on macOS test hosts (see
// safariSkipReason). On Linux the subtest is skipped before this
// is ever called.
async function launchSafari(viewport) {
  if (!playwrightAvailable()) {
    throw new Error("playwright npm package is not installed");
  }
  const { webkit } = require("playwright");
  const browser = await webkit.launch({ headless: true });
  const context = await browser.newContext({ viewport: { width: viewport.width, height: viewport.height } });
  const page = await context.newPage();
  return {
    kind: "playwright",
    page,
    async close() {
      try { await page.close(); } catch (_) { /* ignore */ }
      try { await context.close(); } catch (_) { /* ignore */ }
      try { await browser.close(); } catch (_) { /* ignore */ }
    },
  };
}

function findFirefox() {
  return findExecutable("firefox") || findExecutable("firefox-esr");
}

function findExecutable(name) {
  const paths = String(process.env.PATH || "").split(path.delimiter);
  for (const dir of paths) {
    const candidate = path.join(dir, name);
    if (fs.existsSync(candidate)) return candidate;
  }
  return "";
}

function isUnavailableSnapWrapper(filePath) {
  try {
    const body = fs.readFileSync(filePath, "utf8");
    return body.includes("requires the firefox snap to be installed");
  } catch {
    return false;
  }
}

test("browser smoke matrix declares cross-browser targets", () => {
  assert.deepEqual(browserTargets.map((target) => target.name), ["chrome", "firefox", "safari"]);
});

test("browser fixture serves the document profile catalog used during boot and refresh", async (t) => {
  const server = await startFixtureServer();
  t.after(() => server.close());
  const response = await fetch(`http://127.0.0.1:${server.address().port}/api/document-profiles`);
  assert.equal(response.status, 200);
  const payload = await response.json();
  assert.deepEqual(payload.data.issues, []);
  assert.ok(payload.data.profiles.some((profile) => profile.ref?.profile_id === "builtin.note"));
  assert.ok(payload.data.profiles.some((profile) => profile.ref?.profile_id === "builtin.design-doc"));
});

function hashNavigationScript(hash) {
  return new Function(`
    const nextHash = ${JSON.stringify(hash)};
    const previousHash = window.location.hash;
    window.location.hash = nextHash;
    if (previousHash === nextHash) {
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    }
  `);
}

async function setPageHash(page, hash) {
  await page.evaluate(hashNavigationScript(hash));
}

async function waitForExpectedHashParam(page, label) {
  try {
    await page.waitForExpression(() => {
      const key = document.documentElement.dataset.expectedHashKey || "";
      const value = document.documentElement.dataset.expectedHashValue || "";
      if (!key) return false;
      const query = window.location.hash.includes("?") ? window.location.hash.split("?").slice(1).join("?") : "";
      return new URLSearchParams(query).get(key) === value;
    }, 30000);
  } catch (error) {
    const current = await page.evaluate(() => window.location.hash);
    throw new Error(`${label} hash did not settle: ${current}`);
  } finally {
    await page.evaluate(() => {
      delete document.documentElement.dataset.expectedHashKey;
      delete document.documentElement.dataset.expectedHashValue;
    });
  }
}

async function waitForCaptureComposerIdle(page) {
  await page.waitForExpression(() => {
    const send = document.querySelector("#capture-composer-send");
    return send && !send.disabled;
  }, 30000);
}

test("embedded UI restores deep-link query into inputs and reflects input changes back into the hash", async (t) => {
  const server = await startFixtureServer();
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Runtime.enable");
    await page.send("Log.enable");
    await page.send("Page.enable");
    // Boot with a search query in the hash and assert inputs are populated.
    // Navigate first, then set the hash via JS to dodge the URL parser
    // stripping the query from the fragment.
    await page.navigate(`${baseURL}/`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await page.waitForExpression(() => window.__thoughtflowReady === true, 30000);
    await setPageHash(page, "#/search?q=rag&selected=thought-1");
    await page.waitForExpression(() => document.querySelector("#page-search")?.classList.contains("active"));
    await page.waitForExpression(() => document.querySelector("#search-query")?.value === "rag");
    const restored = await page.evaluate(() => ({
      q: document.querySelector("#search-query")?.value,
      hasTopicInput: Boolean(document.querySelector("#search-topic-id")),
    }));
    assert.equal(restored.q, "rag");
    assert.equal(restored.hasTopicInput, false);

    // Typing into the search box updates the hash via the debounced serializer.
    await page.evaluate(() => {
      const input = document.querySelector("#search-query");
      document.documentElement.dataset.expectedHashKey = "q";
      document.documentElement.dataset.expectedHashValue = "vector store";
      input.value = "vector store";
      input.dispatchEvent(new Event("input", { bubbles: true }));
      window.syncHash();
    });
    await waitForExpectedHashParam(page, "search query");
    const hashAfter = await page.evaluate(() => window.location.hash);
    assert.match(hashAfter, /q=vector(\+|%20)store/);

    // Topics page filter input → hash round-trip.
    await setPageHash(page, "#/topics");
    await page.waitForExpression(() => document.querySelector("#page-topics")?.classList.contains("active"));
    await page.evaluate(() => {
      const input = document.querySelector("#topic-filter");
      document.documentElement.dataset.expectedHashKey = "keyword";
      document.documentElement.dataset.expectedHashValue = "demo";
      input.value = "demo";
      input.dispatchEvent(new Event("input", { bubbles: true }));
      window.syncHash();
    });
    await waitForExpectedHashParam(page, "topic filter");
    const topicsHash = await page.evaluate(() => window.location.hash);
    assert.match(topicsHash, /keyword=demo/);
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

test("compose sources load from the backend", async (t) => {
  const server = await startFixtureServer({
    composeSources: [
      { source_type: "thought", source_id: "thought-1", title: "Browser Thought" },
      { source_type: "thought", source_id: "thought-2", title: "Another Thought" },
    ],
  });
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    await page.send("Page.enable");
    await page.navigate(`${baseURL}/`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await setPageHash(page, "#/write");
    await page.waitForExpression(() => {
      const el = document.querySelector("#compose-source-count-sources");
      return el && /2/.test(el.textContent || "");
    });
    const count = await page.evaluate(() => document.querySelector("#compose-source-count-sources")?.textContent || "");
    assert.match(count, /2/);
    const current = await page.evaluate(() => window.localStorage.getItem("tflow.compose.sources"));
    assert.equal(current, null);
  } finally {
    await browser.close();
  }
});

test("compose draft reader opens preview and supports edit/preview toggle", async (t) => {
  const server = await startFixtureServer();
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }

  for (const viewport of viewports()) {
    const browser = await target.launch(viewport);
    try {
      const page = await connectPage(browser);
      await page.send("Page.enable");
      await page.navigate(`${baseURL}/`);
      await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
      await setPageHash(page, "#/write");
      await page.waitForExpression(() => document.querySelector("#page-compose")?.classList.contains("active"));
      await page.waitForExpression(() => document.querySelectorAll("#compose-writing [data-compose-id]").length > 0);

      const layout = await page.evaluate(() => {
        const workspace = document.querySelector(".tf-compose-workspace");
        const list = document.querySelector(".tf-compose-list-pane");
        const main = document.querySelector(".tf-compose-main-pane");
        if (!workspace || !list || !main) return null;
        const ws = workspace.getBoundingClientRect();
        const lr = list.getBoundingClientRect();
        const mr = main.getBoundingClientRect();
        return {
          wsWidth: ws.width,
          listWidth: lr.width,
          mainWidth: mr.width,
          stacked: mr.top >= lr.bottom - 1,
        };
      });
      assert.ok(layout, `compose workspace missing on ${viewport.name}`);
      if (viewport.width >= 760) {
        assert.ok(layout.mainWidth > layout.listWidth, `main should be wider than list on ${viewport.name}: ${JSON.stringify(layout)}`);
        assert.ok(layout.listWidth <= 320, `list too wide on ${viewport.name}: ${layout.listWidth}`);
      } else {
        assert.ok(layout.stacked || layout.mainWidth >= layout.wsWidth * 0.9, `narrow layout should stack/full-width on ${viewport.name}: ${JSON.stringify(layout)}`);
      }

      await page.evaluate(() => {
        document.querySelector('#compose-writing [data-compose-id="draft-1"]')?.click();
      });
      await page.waitForExpression(() => {
        const preview = document.querySelector("#compose-preview");
        return preview && !preview.hidden && /Smoke test draft/.test(preview.textContent || "");
      });

      const previewState = await page.evaluate(() => ({
        previewHidden: document.querySelector("#compose-preview")?.hidden,
        editorHidden: document.querySelector("#compose-output")?.hidden,
        previewHTML: document.querySelector("#compose-preview")?.innerHTML || "",
        editDisabled: document.querySelector("#compose-mode-edit")?.disabled,
        saveDisabled: document.querySelector("#save-compose")?.disabled,
        previewPressed: document.querySelector("#compose-mode-preview")?.getAttribute("aria-pressed"),
      }));
      assert.equal(previewState.previewHidden, false, `preview should show on ${viewport.name}`);
      assert.equal(previewState.editorHidden, true, `editor should hide on ${viewport.name}`);
      assert.match(previewState.previewHTML, /<h1>Smoke test draft<\/h1>/);
      assert.match(previewState.previewHTML, /<li>alpha<\/li>/);
      assert.equal(previewState.editDisabled, false);
      assert.equal(previewState.saveDisabled, false);
      assert.equal(previewState.previewPressed, "true");

      const readerWidth = await page.evaluate(() => {
        const main = document.querySelector(".tf-compose-main-pane");
        const preview = document.querySelector("#compose-preview");
        if (!main || !preview) return null;
        return {
          main: main.getBoundingClientRect().width,
          preview: preview.getBoundingClientRect().width,
        };
      });
      assert.ok(readerWidth, `compose reader width missing on ${viewport.name}`);
      assert.ok(
        readerWidth.preview >= readerWidth.main - 2,
        `preview should fill the main pane on ${viewport.name}: ${JSON.stringify(readerWidth)}`
      );

      // Keyboard: focus Edit and activate.
      await page.evaluate(() => {
        const edit = document.querySelector("#compose-mode-edit");
        edit?.focus();
        edit?.click();
      });
      await page.waitForExpression(() => {
        const editor = document.querySelector("#compose-output");
        return editor && !editor.hidden;
      });
      await page.evaluate(() => {
        const editor = document.querySelector("#compose-output");
        editor.value = "# Edited in browser\n\n- gamma";
        editor.dispatchEvent(new Event("input", { bubbles: true }));
      });
      await page.evaluate(() => document.querySelector("#compose-mode-preview")?.click());
      await page.waitForExpression(() => {
        const preview = document.querySelector("#compose-preview");
        return preview && !preview.hidden && /Edited in browser/.test(preview.textContent || "");
      });
      const afterToggle = await page.evaluate(() => ({
        previewHTML: document.querySelector("#compose-preview")?.innerHTML || "",
        editorHidden: document.querySelector("#compose-output")?.hidden,
      }));
      assert.match(afterToggle.previewHTML, /<h1>Edited in browser<\/h1>/);
      assert.equal(afterToggle.editorHidden, true);
    } finally {
      await browser.close();
    }
  }
});

test("capture composer starts a new session, persists a thought, and shows the conversation", async (t) => {
  const server = await startFixtureServer({ autoCommit: true });
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Page.enable");
    await page.send("Page.addScriptToEvaluateOnNewDocument", {
      source: "window.localStorage.clear();",
    });
    await page.navigate(`${baseURL}/`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await setPageHash(page, "#/capture");
    await page.waitForExpression(() => document.querySelector("#page-capture")?.classList.contains("active"));
    await page.evaluate(() => {
      const input = document.querySelector("#capture-composer-input");
      input.value = "Browser session smoke text";
      document.querySelector("#capture-composer").requestSubmit();
    });
    await page.waitForExpression(() => document.querySelectorAll("#capture-conversation .tf-msg").length >= 2);
    // The current capture flow keeps the raw user input in the user
    // bubble. The context bubble may briefly show a pending reply and
    // should not be required to repeat the raw input.
    await page.waitForExpression(() => /thought-capture|Browser capture/.test(document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-capture"]')?.textContent || ""));
    const messages = await page.evaluate(() => Array.from(document.querySelectorAll("#capture-conversation .tf-msg")).map((el) => el.textContent || ""));
    assert.ok(messages.some((text) => text.includes("Browser session smoke text")), "user message should be in conversation");
    assert.ok(messages.some((text) => text.includes("thought-capture")), "AI response should include the new thought id");
    const cardHTML = await page.evaluate(() => {
      const thoughtBubble = document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-capture"]');
      return thoughtBubble ? thoughtBubble.innerHTML : "";
    });
    assert.match(cardHTML, /thought-capture|Browser capture/, "thought anchor bubble should render markdown text");
    const sessionsRaw = await page.evaluate(() => window.localStorage.getItem("tflow.capture.sessions"));
    assert.equal(sessionsRaw, null, "capture sessions should stay server-side");
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

test("capture conversation accepts edits and archives through chat", async (t) => {
  const server = await startFixtureServer({captureAutomaticArchive:true});
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Page.enable");
    await page.send("Page.addScriptToEvaluateOnNewDocument", {
      source: "window.localStorage.clear();",
    });
    // Use en-US so per-command feedback ("Renamed to", "Added tags")
    // is assertion-friendly; the i18n registry and language switcher
    // are exercised in the dedicated locale test.
    await page.navigate(`${baseURL}/?lang=en-US`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await setPageHash(page, "#/capture");
    await page.waitForExpression(() => document.querySelector("#page-capture")?.classList.contains("active"));
    // Start a session and wait for the extracted context card in the
    // conversation stream.
    await page.evaluate(() => {
      const input = document.querySelector("#capture-composer-input");
      input.value = "Multi-turn browser smoke";
      document.querySelector("#capture-composer").requestSubmit();
    });
    await page.waitForExpression(() => /Multi-turn browser smoke/.test(document.querySelector("#capture-conversation")?.textContent || ""));
    await waitForCaptureComposerIdle(page);
    // Issue a rename command; in the current capture flow it updates
    // session_context.CandidateTitle rather than PATCHing a Thought.
    await page.evaluate(() => {
      const input = document.querySelector("#capture-composer-input");
      input.value = "rename to Renamed in browser";
      document.querySelector("#capture-composer").requestSubmit();
    });
    await page.waitForExpression(() => /Renamed in browser/.test(document.querySelector("#capture-conversation")?.textContent || ""));
    await waitForCaptureComposerIdle(page);
    await page.evaluate(() => {
      document.querySelector("#capture-composer-input").value = "/save";
      document.querySelector("#capture-composer").requestSubmit();
    });
    await page.waitForExpression(() => !!document.querySelector('#capture-conversation [data-kind="archive_status"][data-thought-id="thought-capture"]'));
    const rendered = await page.evaluate(() => ({
      conversation: document.querySelector("#capture-conversation").textContent,
      previews: document.querySelectorAll('[data-kind="archive_preview"], #capture-workbench, #capture-archive-preview, #capture-context-panel').length,
    }));
    assert.match(rendered.conversation, /Renamed in browser/);
    assert.match(rendered.conversation, /Archived/);
    assert.equal(rendered.previews, 0);
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

// Regression: the capture lock indicator has author CSS
// `.tf-capture-lock { display: flex }` which on its own has the same
// specificity as the UA `[hidden] { display: none }` and would win,
// making the indicator visible even when `el.hidden = true`. The
// global `[hidden] { display: none !important }` rule added in
// styles.css restores the intended semantics. This test asserts the
// indicator is laid out (zero offsetHeight) on a fresh page load,
// catching any future regression that drops the !important rule.
test("capture lock indicator stays hidden when no session is active", async (t) => {
  const server = await startFixtureServer();
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    await page.send("Page.enable");
    await page.send("Runtime.enable");
    await page.send("Page.addScriptToEvaluateOnNewDocument", {
      source: "window.localStorage.clear();",
    });
    await page.navigate(`${baseURL}/`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await setPageHash(page, "#/capture");
    await page.waitForExpression(() => document.querySelector("#page-capture")?.classList.contains("active"));
    const layout = await page.evaluate(() => {
      const el = document.querySelector("#capture-lock-indicator");
      if (!el) return { found: false };
      const cs = getComputedStyle(el);
      return {
        found: true,
        hiddenAttr: el.hasAttribute("hidden"),
        display: cs.display,
        offsetHeight: el.offsetHeight,
      };
    });
    assert.ok(layout.found, "lock indicator must be in the DOM");
    assert.equal(layout.display, "none", `display should be "none" when indicator is hidden (got ${layout.display})`);
    assert.equal(layout.offsetHeight, 0, "lock indicator must have zero height when hidden");
  } finally {
    await browser.close();
  }
});

test("embedded UI renders zh-CN by default and switches to en-US", async (t) => {
  const server = await startFixtureServer();
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Runtime.enable");
    await page.send("Log.enable");
    await page.send("Page.enable");
    // Force the i18n boot path onto the default locale by overriding
    // navigator.language. Headless
    // Chrome reports en-US as navigator.language by default, which the
    // detect logic would otherwise treat as a positive match and skip
    // the fallback to DEFAULT_LOCALE (zh-CN). fr-FR is not a supported
    // locale and starts with neither "en" nor "zh", so detection falls
    // through to the default.
    await page.send("Page.addScriptToEvaluateOnNewDocument", {
      source: [
        "try {",
        "  Object.defineProperty(navigator, 'language', { value: 'fr-FR', configurable: true });",
        "  Object.defineProperty(navigator, 'languages', { value: ['fr-FR'], configurable: true });",
        "} catch (_) {}",
      ].join(" "),
    });
    // default locale is zh-CN
    await page.navigate(`${baseURL}/`);
    // The dashboard is active in static HTML, before asynchronous boot binds
    // the settings button. Wait for the existing application-ready signal.
    await page.waitForExpression(() => window.__thoughtflowReady === true);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    const zhSnapshot = await page.evaluate(() => ({
      lang: document.documentElement.lang,
      overviewTitle: document.querySelector("#page-dashboard h2")?.textContent,
      navOverview: document.querySelector('[data-nav="overview"] .tf-menu-label')?.textContent,
      captureNav: document.querySelector('[data-nav="capture"] .tf-menu-label')?.textContent,
    }));
    assert.equal(zhSnapshot.lang, "zh-CN");
    assert.equal(zhSnapshot.overviewTitle, "从讨论到完整成果");
    assert.equal(zhSnapshot.navOverview, "总览");
    assert.equal(zhSnapshot.captureNav, "对话");
    // Language belongs to the general category of the settings page.
    await page.evaluate(() => { document.querySelector("#open-settings")?.click(); });
    await page.waitForExpression(() => document.querySelector("#page-settings")?.classList.contains("active"));
    await page.evaluate(() => {
      const button = document.querySelector('#settings-language [data-locale="en-US"]');
      if (button) button.click();
    });
    await page.waitForExpression(() => document.documentElement.lang === "en-US");
    const enSnapshot = await page.evaluate(() => ({
      lang: document.documentElement.lang,
      overviewTitle: document.querySelector("#page-dashboard h2")?.textContent,
      navOverview: document.querySelector('[data-nav="overview"] .tf-menu-label')?.textContent,
      captureNav: document.querySelector('[data-nav="capture"] .tf-menu-label')?.textContent,
    }));
    assert.equal(enSnapshot.lang, "en-US");
    assert.equal(enSnapshot.overviewTitle, "From discussion to complete results");
    assert.equal(enSnapshot.navOverview, "Overview");
    assert.equal(enSnapshot.captureNav, "Conversations");
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

test("embedded UI exposes a11y affordances: skip link, aria-current, focus trap, live region", async (t) => {
  const server = await startFixtureServer();
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Runtime.enable");
    await page.send("Log.enable");
    await page.send("Page.enable");
    await page.navigate(`${baseURL}/?lang=en-US`);
    // #page-dashboard ships with class="active" in static HTML, so waiting
    // only on that can race boot()/renderRoute(). aria-current is set by
    // renderRoute after parseRoute, so wait for app ready + the attribute.
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await page.waitForExpression(() => window.__thoughtflowReady === true, 30000);
    await page.waitForExpression(() => {
      const active = document.querySelector(".tf-menu-item.active");
      return active?.getAttribute("aria-current") === "page";
    });

    const structural = await page.evaluate(() => {
      const skip = document.querySelector(".tf-skip-link");
      const navSider = document.querySelector(".tf-sider[aria-label]");
      const activeNav = document.querySelector(".tf-menu-item.active");
      const otherNav = document.querySelector('.tf-menu-item[data-nav="capture"]');
      const toast = document.querySelector("#toast");
      const confirmModal = document.querySelector("#confirm-modal");
      const confirmPanel = document.querySelector("#confirm-modal .tf-modal-panel");
      return {
        skipHref: skip?.getAttribute("href"),
        skipText: skip?.textContent?.trim(),
        skipPresent: Boolean(skip),
        siderLabel: navSider?.getAttribute("aria-label"),
        activeAriaCurrent: activeNav?.getAttribute("aria-current"),
        otherAriaCurrent: otherNav?.getAttribute("aria-current"),
        toastLive: toast?.getAttribute("aria-live"),
        toastRole: toast?.getAttribute("role"),
        confirmRole: confirmPanel?.getAttribute("role"),
        confirmModal: confirmPanel?.getAttribute("aria-modal"),
        confirmLabelledby: confirmPanel?.getAttribute("aria-labelledby"),
      };
    });
    assert.equal(structural.skipHref, "#page-container");
    assert.ok(structural.skipText, "skip link must have text");
    assert.equal(structural.siderLabel, "Navigation");
    assert.equal(structural.activeAriaCurrent, "page");
    assert.equal(structural.otherAriaCurrent, null);
    assert.equal(structural.toastLive, "polite");
    assert.equal(structural.toastRole, "status");
    assert.equal(structural.confirmRole, "dialog");
    assert.equal(structural.confirmModal, "true");
    assert.equal(structural.confirmLabelledby, "confirm-title");

    // Settings is now a routable page with ordinary keyboard navigation.
    // The source-picker regression below checks native modal keyboard focus.
    await page.evaluate(() => document.querySelector("#open-settings").click());
    await page.waitForExpression(() => document.querySelector("#page-settings")?.classList.contains("active"));
    assert.match(await page.evaluate(() => location.hash), /^#\/settings\/general$/);
    await page.evaluate(() => document.querySelector('[data-tab="settings-drawer-models"]').click());
    await page.waitForExpression(() => location.hash === "#/settings/models" && document.querySelector("#tab-settings-drawer-models").classList.contains("active"));
    assert.equal(await page.evaluate(() => document.querySelector(".workspace-sidebar-bottom [aria-current='page']")?.getAttribute("href")), "#/settings/general");
    await page.reload();
    await page.waitForExpression(() => document.querySelector("#tab-settings-drawer-models").classList.contains("active") && window.__thoughtflowReady === true);
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

test("scratchpad.context_updated updates assistant replies while context stays internal", async (t) => {
  // The real backend's enrichSessionContextAsync runs the LLM after the
  // user submits a message and publishes scratchpad.context_updated
  // when it lands. The front-end refetches the scratchpad and
  // renders the persisted assistant reply without exposing context fields.
  // The 800 ms delay exercises the real SSE subscription and GET path.
  const server = await startFixtureServer({ enrichEnabled: true, enrichDelayMs: 800, answerFirst: true });
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Page.enable");
    await page.send("Page.addScriptToEvaluateOnNewDocument", {
      source: "window.localStorage.clear();",
    });
    await page.navigate(`${baseURL}/`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await setPageHash(page, "#/capture");
    await page.waitForExpression(() => document.querySelector("#page-capture")?.classList.contains("active"));
    await waitForFixtureEventClient(baseURL);
    await page.evaluate(() => {
      const input = document.querySelector("#capture-composer-input");
      input.value = "LLM enrichment probe";
      document.querySelector("#capture-composer").requestSubmit();
    });
    await page.waitForExpression(() => document.querySelector("#capture-conversation")?.textContent.includes("ERP 下达生产订单"), 8000);
    const result = await page.evaluate(() => ({
      conversation: document.querySelector("#capture-conversation").textContent,
      panels: document.querySelectorAll('#capture-context-panel, #capture-archive-preview, #capture-workbench').length,
    }));
    assert.match(result.conversation, /LLM enrichment probe/);
    assert.doesNotMatch(result.conversation, /ARCHIVE_METADATA_ONLY|LLM-enriched summary/);
    assert.equal(result.panels, 0);
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

test("SSE context response arriving after A-B-A preserves the latest conversation", async (t) => {
  const server = await startFixtureServer();
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    await page.send("Page.enable");
    await page.navigate(`${baseURL}/?lang=en-US#/capture`);
    await page.waitForExpression(() => window.__thoughtflowReady === true);
    await waitForFixtureEventClient(baseURL);
    await page.evaluate(async () => {
      window.fixtureAPI = async (path, options = {}) => {
        const response = await fetch(path, { ...options, headers: { "Content-Type": "application/json", ...options.headers } });
        if (!response.ok) throw new Error(`fixture status=${response.status}`);
        if (response.status === 204) return null;
        return (await response.json()).data;
      };
      for (const id of ["A", "B"]) {
        await window.fixtureAPI("/api/capture/sessions", { method: "POST", headers: { "X-Session-Id": id }, body: JSON.stringify({ content: `Original ${id}` }) });
      }
      await window.fixtureAPI("/api/capture/sessions/A/archive/preview", {method:"POST"});
      document.querySelector("#capture-sessions-toggle").click();
    });
    await page.waitForExpression(() => !!document.querySelector('.tf-sessions-open[data-session-id="A"]'));
    await page.evaluate(() => document.querySelector('.tf-sessions-open[data-session-id="A"]').click());
    await page.waitForExpression(() => document.querySelector("#capture-conversation").textContent.includes("Original A"));
    await page.evaluate(async () => {
      // Hold the real GET snapshot fetched by the next SSE event. Later GETs
      // remain free to return a new snapshot when the user selects A again.
      const originalFetch = window.fetch;
      let held = false;
      window.fetch = async (input, options) => {
        const response = await originalFetch(input, options);
        if (input !== "/api/capture/sessions/A" || held) return response;
        held = true;
        const payload = await response.json();
        const gate = new Promise((resolve) => { window.releaseDelayedContext = resolve; });
        window.delayedContextReady = true;
        return { ok: response.ok, json: async () => { await gate; return payload; } };
      };
      await window.fixtureAPI("/api/test/emit", { method: "POST",
        body: JSON.stringify({ type: "scratchpad.context_updated", payload: { resource_id: "A", payload: { session_id: "A" } } }) });
    });
    await page.waitForExpression(() => window.delayedContextReady === true);
    await page.evaluate(() => {
      document.querySelector("#capture-sessions-toggle").click();
      document.querySelector('.tf-sessions-open[data-session-id="B"]').click();
    });
    await page.waitForExpression(() => document.querySelector("#capture-conversation").textContent.includes("Original B"));
    await page.evaluate(async () => {
      await window.fixtureAPI("/api/capture/sessions/A/messages", { method: "POST", body: JSON.stringify({ role: "user", text: "Latest A follow-up" }) });
      await window.fixtureAPI("/api/capture/sessions/A/archive/preview", {method:"POST"});
      document.querySelector("#capture-sessions-toggle").click();
      document.querySelector('.tf-sessions-open[data-session-id="A"]').click();
    });
    await page.waitForExpression(() => document.querySelector("#capture-conversation").textContent.includes("Latest A follow-up"));
    const before = await page.evaluate(() => ({
      panels: document.querySelectorAll("#capture-archive-preview, #capture-context-panel").length,
      conversation: document.querySelector("#capture-conversation").textContent,
    }));
    assert.match(before.conversation, /Latest A follow-up/);
    const after = await page.evaluate(async () => {
      window.releaseDelayedContext();
      // API decoding and the synchronous SSE state update finish in microtasks
      // before the next paint. Compare the actual visible UI after two paints.
      await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      return { panels: document.querySelectorAll("#capture-archive-preview, #capture-context-panel").length, conversation: document.querySelector("#capture-conversation").textContent };
    });
    assert.deepEqual(after, before);
  } finally {
    await browser.close();
  }
});

test("scratchpad.committed mode=supplement switches activeThoughtId and anchors a new bubble", async (t) => {
  // Multi-thought flow: the same scratchpad session is committed a
  // second time with strategy=supplement, producing a fresh
  // thought_id. The front-end must switch activeThoughtId and emit a
  // new anchor bubble for the new thoughtId (without losing the first
  // thought's bubble). We drive the supplement commit through the
  // real /api/capture/sessions/{id}/archive path so the fixture
  // publishes scratchpad.committed with the correct session_id —
  // the front-end's session_id guard would otherwise reject an
  // event synthesized via /api/test/emit.
  const server = await startFixtureServer({ autoCommit: true });
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Page.enable");
    await page.send("Page.addScriptToEvaluateOnNewDocument", {
      source: "window.localStorage.clear();",
    });
    await page.navigate(`${baseURL}/`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await setPageHash(page, "#/capture");
    await page.waitForExpression(() => document.querySelector("#page-capture")?.classList.contains("active"));
    await waitForFixtureEventClient(baseURL);
    await page.evaluate(() => {
      const input = document.querySelector("#capture-composer-input");
      input.value = "first thought body";
      document.querySelector("#capture-composer").requestSubmit();
    });
    // First commit anchors the original thought-capture bubble.
    await page.waitForExpression(() => !!document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-capture"]'), 8000);
    // Supplement commit through the real archive endpoint. The
    // fixture detects strategy=supplement and publishes
    // scratchpad.committed with thought_id=thought-2 and the real
    // session_id, which is what the front-end's session guard
    // expects.
    await page.evaluate(async () => {
      await fetch("/api/capture/sessions/browser-session/archive", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ strategy: "supplement" }),
      });
    });
    await page.waitForExpression(() => !!document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]'), 8000);
    // The original thought-capture bubble must still be present —
    // supplement is additive.
    const bubbleCount = await page.evaluate(() => ({
      first: !!document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-capture"]'),
      second: !!document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]'),
    }));
    assert.ok(bubbleCount.first, "first thought-capture bubble should remain anchored");
    assert.ok(bubbleCount.second, "supplement commit should add a thought-2 anchor bubble");
    const active = await page.evaluate(() => {
      // state is module-scoped, not on window. The presence of the
      // second bubble + its fetched snapshot is the observable
      // contract; we re-fetch via DOM as a proxy for the active flip.
      const card = document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]');
      return card ? card.getAttribute("data-thought-id") : "";
    });
    assert.equal(active, "thought-2");
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

test("thought.refined updates only the matching thoughtId bubble, not the first thought", async (t) => {
  // Per-bubble isolation: a thought.refined event whose resource_id is
  // thought-2 must re-fetch and re-render the thought-2 bubble only.
  // The thought-1 bubble (no anchor in the conversation here, but
  // fetched through state.capture.thoughtSnapshots) must not gain the
  // second thought's summary / key_points / ai_tags.
  const server = await startFixtureServer({ autoCommit: true });
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Page.enable");
    await page.send("Page.addScriptToEvaluateOnNewDocument", {
      source: "window.localStorage.clear();",
    });
    await page.navigate(`${baseURL}/`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await setPageHash(page, "#/capture");
    await page.waitForExpression(() => document.querySelector("#page-capture")?.classList.contains("active"));
    await waitForFixtureEventClient(baseURL);
    // Prime: submit a message so the fixture scratchpad is alive and
    // the first thought-capture bubble is anchored.
    await page.evaluate(() => {
      const input = document.querySelector("#capture-composer-input");
      input.value = "isolation primer";
      document.querySelector("#capture-composer").requestSubmit();
    });
    await page.waitForExpression(() => !!document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-capture"]'), 8000);
    // Anchor the second thought via a real supplement commit. The
    // fixture publishes scratchpad.committed with the real session_id
    // (the front-end's session guard would reject a session-less
    // /api/test/emit event).
    await page.evaluate(async () => {
      await fetch("/api/capture/sessions/browser-session/archive", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ strategy: "supplement" }),
      });
    });
    await page.waitForExpression(() => !!document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]'), 8000);
    // Pre-refine: thought-2 bubble exists but does not yet have the
    // fixture's "Refined second thought" summary text.
    const beforeRefine = await page.evaluate(() => {
      const second = document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]');
      return second ? second.textContent || "" : "";
    });
    assert.ok(!/Refined second thought/.test(beforeRefine), "thought-2 should not yet carry the refined summary");
    // Now fire thought.refined for thought-2; the front-end must
    // re-fetch /api/thoughts/thought-2 and re-render only the
    // thought-2 bubble. thought.refined only requires a resource_id,
    // so the /api/test/emit shortcut is safe here (no session guard).
    await page.evaluate(async () => {
      await fetch("/api/test/emit", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          type: "thought.refined",
          payload: {
            resource_type: "thought",
            resource_id: "thought-2",
            status: "succeeded",
          },
        }),
      });
    });
    await page.waitForExpression(() => {
      const second = document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]');
      return second && /Refined second thought/.test(second.textContent || "");
    }, 8000);
    const afterRefine = await page.evaluate(() => {
      const first = document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-capture"]');
      const second = document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]');
      return {
        first: first ? first.textContent || "" : "",
        second: second ? second.textContent || "" : "",
      };
    });
    assert.match(afterRefine.second, /Refined second thought/, "thought-2 bubble should pick up the refined summary");
    assert.match(afterRefine.second, /Second point alpha/, "thought-2 bubble should pick up refined key points");
    assert.match(afterRefine.second, /supplement/, "thought-2 bubble should pick up refined ai_tags");
    // The first thought-capture bubble must NOT contain thought-2's
    // refined fields — that's the per-bubble isolation guarantee.
    assert.ok(!/Refined second thought/.test(afterRefine.first), "thought-1 bubble must not absorb thought-2's refined summary");
    assert.ok(!/Second point alpha/.test(afterRefine.first), "thought-1 bubble must not absorb thought-2's refined key points");
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

test("LLM-enriched thought fields land in the conversation without a reload", async (t) => {
  // End-to-end dynamic-display assertion: a supplement commit followed
  // by a thought.refined event must surface every LLM-enriched field
  // (summary / key_points / ai_tags / related_thought_ids /
  // suggested_topic_ids / url_followups / expansion_plan) in the
  // thought-2 bubble, without a navigation reload.
  const server = await startFixtureServer({ autoCommit: true });
  t.after(() => server.close());
  const baseURL = `http://127.0.0.1:${server.address().port}`;
  const target = browserTargets.find((item) => item.name === "chrome");
  if (!target || !chromePath) {
    t.skip("Chrome executable not found");
    return;
  }
  const browser = await target.launch(viewports()[0]);
  try {
    const page = await connectPage(browser);
    const errors = [];
    page.onEvent("Runtime.exceptionThrown", (event) => errors.push(event.exceptionDetails?.text || "runtime exception"));
    page.onEvent("Log.entryAdded", (event) => {
      if (event.entry?.level === "error") errors.push(event.entry.text);
    });
    await page.send("Page.enable");
    await page.send("Page.addScriptToEvaluateOnNewDocument", {
      source: "window.localStorage.clear();",
    });
    await page.navigate(`${baseURL}/`);
    await page.waitForExpression(() => document.querySelector("#page-dashboard")?.classList.contains("active"));
    await setPageHash(page, "#/capture");
    await page.waitForExpression(() => document.querySelector("#page-capture")?.classList.contains("active"));
    await waitForFixtureEventClient(baseURL);
    await page.evaluate(() => {
      const input = document.querySelector("#capture-composer-input");
      input.value = "dynamic field surface";
      document.querySelector("#capture-composer").requestSubmit();
    });
    await page.waitForExpression(() => !!document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-capture"]'), 8000);
    // Anchor thought-2 via a real supplement archive commit. The
    // refined event is intentionally sent only after the anchor bubble
    // exists: handleCaptureEvent ignores thought.* events for thoughts
    // not yet tracked by the capture conversation, so firing both
    // requests back-to-back can race on slower CI browsers.
    await page.evaluate(async () => {
      await fetch("/api/capture/sessions/browser-session/archive", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ strategy: "supplement" }),
      });
    });
    await page.waitForExpression(() => !!document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]'), 8000);
    await page.evaluate(async () => {
      await fetch("/api/test/emit", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          type: "thought.refined",
          payload: {
            resource_type: "thought",
            resource_id: "thought-2",
            status: "succeeded",
          },
        }),
      });
    });
    await page.waitForExpression(() => {
      const second = document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]');
      if (!second) return false;
      const text = second.textContent || "";
      return /Refined second thought/.test(text)
        && /Second point alpha/.test(text)
        && /Second point beta/.test(text)
        && /Approach: merge supplement into existing topic\./.test(text)
        && /Supplements follow-up/.test(text)
        && /https:\/\/example\.test\/supplement/.test(text);
    }, 10000);
    const card = await page.evaluate(() => {
      const el = document.querySelector('#capture-conversation .tf-msg-ai[data-thought-id="thought-2"]');
      return el ? el.innerHTML : "";
    });
    assert.match(card, /Refined second thought/);
    assert.match(card, /Second point alpha/);
    assert.match(card, /Second point beta/);
    assert.match(card, /Supplements follow-up/);
    assert.match(card, /https:\/\/example\.test\/supplement/);
    assert.match(card, /Approach: merge supplement into existing topic/);
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});

function startFixtureServer(options = {}) {
  // The LLM-enrichment side-effect is opt-in. Defaulting it to
  // "always on with a 50ms delay" silently broke several legacy
  // capture tests (PATCH command flow, scratchpad lock indicator)
  // because the enrichment rewrote the session_context mid-flight
  // and corrupted the conversation the tests were probing. We use
  // an explicit flag so the wiring stays disabled for tests that
  // don't opt in.
  const { autoCommit = false, composeSources = [], enrichEnabled = false, enrichDelayMs = 50 } = options;
  const webRoot = __dirname;
  const api = (data) => JSON.stringify({ request_id: "browser-test", data, error: null });
  // SSE plumbing: tests can subscribe to /api/events, and post events via
  // POST /api/test/emit { type, payload }. The capture enrichment and
  // archive flows schedule real events through this bus so the front-end
  // receives scratchpad.context_updated / scratchpad.committed without
  // polling.
  const eventBus = new EventEmitter();
  let activeEventClients = 0;
  // Per-thought PATCH state. The GET response reflects the most recent
  // PATCH so thought detail tests stay deterministic.
  const thoughtState = new Map();
  const importedThoughts = new Map();
  const importRequests = [];
  const captureSessions = new Map();
  let composeSourcesState = {
    sources: composeSources,
    updated_at: "2026-06-13T00:00:00Z",
  };
  const makeScratchpad = (id, text = "Captured from browser smoke") => ({
    session_generation: 1,
    input_generation: 1,
    session_id: id,
    workspace_id: "browser",
    title: "",
    tags: [],
    topic_hints: [],
    content: text,
    messages: text ? [{ role: "user", text, at: "2026-06-13T00:00:00Z" }] : [],
    draft: {},
    session_context: {
      ...(options.captureNeedsInputs ? {candidate_profile_id:"builtin.note",candidate_profile_version:1,document_parameters:{}} : {}),
      topic: text,
      goal: "Keep collecting this topic",
      confirmed_facts: [text],
      open_questions: [],
      conflicts: [],
      candidate_title: text,
      candidate_tags: ["browser"],
      candidate_summary: text,
      candidate_body: text,
      source_links: [],
      related_thought_ids: [],
      suggested_topic_ids: [],
      archive_intent: "none",
      archive_strategy: "new",
    },
    archive_intent: "none",
    archive_strategy: "new",
    archive_preview: null,
    source_thought_id: "",
    committed_thought_id: "",
    created_at: "2026-06-13T00:00:00Z",
    updated_at: "2026-06-13T00:00:00Z",
  });
  if (options.captureSeed) {
    const seed = options.captureSeed;
    captureSessions.set(seed.session_id, { ...makeScratchpad(seed.session_id), ...seed });
  }
  // scheduleCaptureEnrichment mocks enrichSessionContextAsync: after
  // enrichDelayMs it rewrites the session_context with the same
  // fields the production code populates and publishes
  // scratchpad.context_updated so the SSE subscriber sees the rich
  // output without polling. Used by both the session-create and
  // session-messages entry points because the front-end primes a
  // new session through POST /api/capture/sessions (no messages
  // round-trip) and follows up with /messages on later turns.
  // Gated on `enrichEnabled` so legacy capture tests can opt out.
  const scheduleCaptureEnrichment = (sessionID, text, sp) => {
    if (!enrichEnabled) return;
    setTimeout(() => {
      const live = captureSessions.get(sessionID) || sp;
      if (!live) return;
      live.session_context = {
        ...live.session_context,
        candidate_title: `[LLM] ${text}`.slice(0, 60),
        candidate_summary: `LLM-enriched summary for: ${text}`,
        candidate_tags: ["browser", "llm", "enriched"],
        related_thought_ids: ["thought-1"],
        suggested_topic_ids: ["demo"],
        url_followups: [
          { title: "Follow-up reading", url: "https://example.test/follow-up" },
        ],
        expansion_plan: `Approach: process ${text} via refine pipeline.`,
        key_points: [
          "LLM-enriched point 1",
          "LLM-enriched point 2",
        ],
      };
      if (options.answerFirst) {
        const reply = text.includes("还有什么")
          ? "还要区分资源能力与生产计划：能力说明能够完成什么，计划安排何时执行。统一设备标识减少系统间映射歧义。"
          : "ISA-95 用于企业业务与制造运营的集成。ERP 下达生产订单，MES 反馈实际产量和物料消耗。";
        live.session_context.assistant_reply = reply;
        live.session_context.candidate_summary = "ARCHIVE_METADATA_ONLY";
        live.messages.push({role:"ai",text:reply,at:new Date().toISOString()});
      }
      if (options.captureBackgroundArchive && text.includes("归档")) {
        live.archive_operation = { id:"background-op", state:options.captureBackgroundArchive, input_generation:live.input_generation };
        live.archive_preview = {body:"INTERNAL_ARCHIVE_PREVIEW", validation:{status:"valid",issues:[]}};
        if(options.captureBackgroundArchive === "saved") live.committed_thought_id = "thought-capture";
        if(options.captureBackgroundArchive === "needs_input") {
          live.archive_preview.validation = {status:"invalid",issues:[{code:"input_required",section:"scope",severity:"error"}]};
        }
      }
      if (options.captureAutomaticSet && text.includes("归档")) {
        live.document_set_id = "demo";
        live.document_set_plan_id = "automatic-plan";
        live.document_set_run_id = "automatic-design-run";
        live.archive_operation = {id:"automatic-archive",state:"document_set",input_generation:live.input_generation};
        const revision = options.documentSet.revisions[0];
        options.captureAutomaticSetRun = {
          run_id:live.document_set_run_id,state:"committed",state_version:4,calls:[],
          plan:{...revision.plan,set_id:"demo",capture:{session_id:sessionID},members:revision.members.map(m=>({member_key:m.member_key,title:m.contract.title,role:m.member_key}))},
          members:revision.members.map(m=>({member_key:m.member_key,state:"ready"})),candidate:revision,
        };
      }
      captureSessions.set(sessionID, live);
      eventBus.emit("event", "scratchpad.context_updated", {
        resource_type: "session",
        resource_id: sessionID,
        payload: {
          session_id: sessionID,
          workspace_id: live.workspace_id,
          source_thought_id: live.source_thought_id || "",
          committed_thought_id: live.committed_thought_id || "",
          updated_at: live.updated_at,
        },
      });
    }, enrichDelayMs);
  };
  let libraryReferenceLinks={schema_version:1,generation:0,entries:[]};
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://127.0.0.1");
    // Authoritative saved-content projection fixture, independent of the raw
    // Thought endpoint. This exercises the product library, not the prototype.
    const libraryNotes = () => options.archivedDesignNotes ? [] : options.markdownImport ? Array.from(importedThoughts.values(),s=>s.thought) : [
      {id:"thought-2",display_title:"Second Browser Thought",updated_at:"2026-06-10T10:00:00Z"},
      {id:"thought-1",display_title:"Browser Thought",summary:"Browser summary",updated_at:"2026-06-10T09:00:00Z"}
    ];
    const libraryDetail = selection => {
      if(options.documentSet){
        const data=options.documentSet;
        const id=selection || data.head.finalized_set_revision || data.head.working_set_revision;
        const r=data.revisions.find(r=>r.set_revision_id===id);if(!r)return null;
        const versions=data.revisions.map((v,i)=>({kind:"revision",id:v.set_revision_id,state:v.set_revision_id===data.head.finalized_set_revision?"finalized":"working",created_at:`2026-11-0${4-i}T08:00:00Z`,count:v.members.length}));
        return {id:"demo",kind:"document_set",title:r.plan.profile.name,description:"Feature design goal",state:id===data.head.finalized_set_revision?"finalized":"working",selection:{kind:"revision",id},versions,updated_at:versions.find(v=>v.id===id).created_at,members:r.members.map(m=>({key:m.member_key,title:m.contract.title,thought_id:m.document_id,role:m.member_key,body:m.body,resources:m.resource_bindings?.bindings||[],available:true})),sources:[],questions:[],validation:"ready",new_version:id!==versions[0].id,task_state:options.libraryTaskState||"committed"};
      }
      const run=options.captureAutomaticSetRun;
      if(run?.state==="draft_saved"){
        if(selection&&selection!==run.run_id)return null;
        const members=run.archive_draft.members.map(m=>({key:m.member_key,title:m.title,thought_id:m.thought_id,filename:m.filename,role:m.member_key,body:m.body,available:true}));
        return {id:run.plan.set_id||"set-design",kind:"document_set",title:"工程设计与交付成果集",description:"自动归档设计草稿",state:"draft",selection:{kind:"archive",id:run.run_id},versions:[{kind:"archive",id:run.run_id,state:"draft",created_at:"2026-11-04T08:00:00Z",count:members.length-1}],members:members.filter(m=>m.key!=="archive-source"),sources:members.filter(m=>m.key==="archive-source"),validation:"not_reviewed",task_state:"draft_saved",task_run_id:run.run_id,questions:[]};
      }
      return null;
    };
    if(url.pathname==="/api/content-library/sources" && req.method==="POST") {
      const body=await readJson(req);
      if(body.thought_id) {
        const thought=libraryNotes().find(note=>note.id===body.thought_id);
        if(!thought)return json(res,{error:{message:"source missing"}},404);
        return json(res,api([{source_type:"frozen_thought",source_id:"snapshot-"+body.thought_id,title:thought.display_title||thought.user_title,source_link:"/api/content-library/sources/snapshot-"+body.thought_id,metadata:{thought_id:body.thought_id}}]));
      }
      const detail=libraryDetail(body.selection?.id);
      if(!detail)return json(res,{error:{message:"source missing"}},404);
      const members=body.member?[...detail.members,...detail.sources].filter(member=>member.key===body.member):detail.members;
      return json(res,api(members.map(member=>({source_type:"document_set_member",source_id:`snapshot-${detail.selection.id}-${member.key}`,title:member.title,metadata:{set_id:detail.id,kind:detail.selection.kind,version:detail.selection.id,member:member.key,body_hash:"fixture"}}))));
    }
    if(url.pathname==="/api/content-library"){
      if(url.searchParams.get("overview")==="1"&&options.overviewError)return json(res,JSON.stringify({data:null,error:{message:"Overview inventory unavailable"}}),503);
      const d=libraryDetail();let items=libraryNotes().map(thought=>({id:thought.id,kind:"thought",title:thought.display_title||thought.user_title||thought.id,description:thought.summary||"",state:"note",updated_at:thought.updated_at,thought}));
      if(d)items.unshift(d);
      const counts={content:items.length,sets:d?1:0,notes:libraryNotes().length,documents:libraryNotes().length+(d?.members.length||0),drafts:d?.state==="draft"?1:0};
      const kind=url.searchParams.get("kind"),q=url.searchParams.get("q")?.toLowerCase();
      if(kind&&kind!=="all")items=items.filter(i=>i.kind===kind);
      if(url.searchParams.get("state"))items=items.filter(i=>i.state===url.searchParams.get("state"));
      if(url.searchParams.get("layout")==="flat")items=items.flatMap(i=>i.kind==="document_set"?i.members.map(m=>({id:i.id+":"+m.key,kind:"member",set_id:i.id,member_key:m.key,title:m.title,description:i.title,state:i.state,selection:i.selection,members:[m]})):i);
      if(q)items=items.filter(i=>(i.title+" "+i.description).toLowerCase().includes(q));
      return json(res,api({items,total:items.length,page:1,page_size:24,counts,...(url.searchParams.get("overview")==="1"?{attention:options.overviewAttention||[],attention_total:options.overviewAttention?.length||0,archived_sessions:options.overviewArchivedSessions||[]}: {})}));
    }
    if(url.pathname.startsWith("/api/content-library/sets/")){const d=libraryDetail(url.searchParams.get("version"));return json(res,d?api(d):{error:{message:"not found"}},d?200:404);}
    if(url.pathname.match(/^\/api\/topics\/[^/]+\/content-links$/)&&req.method==="PUT"){
      const body=await readJson(req);
      if(body.expected_generation!==libraryReferenceLinks.generation)return json(res,{error:{message:"stale generation"}},409);
      libraryReferenceLinks={schema_version:1,generation:libraryReferenceLinks.generation+1,entries:body.entries};return json(res,api(libraryReferenceLinks));
    }
    if(url.pathname.match(/^\/api\/topics\/[^/]+\/content-library$/)){
      const ref=libraryReferenceLinks.entries[0];
      let selected=ref?.policy==="pinned"?ref.selection.id:ref?.policy==="latest_working"?options.documentSet?.head.working_set_revision:ref?.policy==="latest_finalized"?options.documentSet?.head.finalized_set_revision:"";
      const d=libraryDetail(selected);
      return json(res,api({sets:d?[{set_id:d.id,policy:ref?.policy||(d.state==="draft"?"latest_archive":"latest_finalized"),item:d}]:[],notes:d?[]:libraryNotes().map(t=>({id:t.id,kind:"thought",title:t.display_title,state:"note"})),sources:[],links:libraryReferenceLinks}));
    }
    if (options.archivedDesignNotes) {
      if (url.pathname === "/api/thoughts" && req.method === "GET") return json(res, api(options.archivedDesignNotes.map(snapshot=>snapshot.thought)));
      const match = url.pathname.match(/^\/api\/thoughts\/([^/]+)(?:\/(markdown))?$/);
      const snapshot = match && options.archivedDesignNotes.find(item=>item.thought.id===match[1]);
      if (snapshot && !match[2]) return json(res, api(snapshot));
      if (snapshot && match[2]) { res.setHeader("Content-Type","text/markdown; charset=utf-8");return res.end(snapshot.content.ai_notes); }
    }
    if (options.markdownImport) {
      if (url.pathname === "/api/thoughts/import") {
        const chunks = []; for await (const chunk of req) chunks.push(chunk);
        const raw = Buffer.concat(chunks);
        importRequests.push({ contentType: req.headers["content-type"], raw });
        const id = `imported-${importedThoughts.size + 1}`;
        const snapshot = { thought: { id, user_title: "Imported full document", path: `thoughts/${id}.md`, source: "markdown-import", markdown_import: { filename: "source.md", size: Buffer.byteLength(options.importSource), sha256: "fixture-hash" } }, content: { original: options.importSource, ai_notes: options.importSource }, jobs: [], git_commits: [] };
        importedThoughts.set(id, snapshot);
        return json(res, api({ thought: snapshot.thought, jobs: [] }), 201);
      }
      if (url.pathname === "/api/thoughts" && req.method === "GET") return json(res, api(Array.from(importedThoughts.values(), snapshot => snapshot.thought)));
      const match = url.pathname.match(/^\/api\/thoughts\/(imported-\d+)(?:\/(markdown|import-source))?$/);
      if (match && importedThoughts.has(match[1])) {
        const snapshot = importedThoughts.get(match[1]);
        if (!match[2]) return json(res, api(snapshot));
        res.setHeader("Content-Type", "text/markdown; charset=utf-8");
        if (match[2] === "markdown") return setTimeout(() => res.end(`---\nid: ${match[1]}\n---\n\n${snapshot.content.original}`), 250);
        return res.end(snapshot.content.original);
      }
    }
    if (url.pathname === "/api/system/privacy") {
      return json(res, api({
        llm: { kind: "llm", enabled: false },
        embedding: { kind: "embedding", enabled: false },
        reader: { kind: "reader", enabled: false },
        actions: [],
      }));
    }
    if(options.handoff && url.pathname === "/api/document-sets/demo/handoff-previews") {
      const body=await readJson(req);options.handoff.requests.push(body);
      return json(res,api({status:"MATERIALS_EXPORTABLE_CONSUMER_PENDING",input_confirmation_status:"UNCONFIRMED",input_confirmation_hash:"payload-exact-input",pending:["template_snapshot_not_bound","consumer_file_owner_materialization"],blockers:[],input:{goal_text:body.goal_text||"Confirmed engineering scope",acceptance_requirements:body.direct_acceptance.map(x=>x.text)},budget:{input_status:"PASS",merged_acceptance_status:"PENDING_TEMPLATE",consumer_validation_status:"NOT_RUN"},mappings:[{channel:"design_resource",source_design_fact_ref:"REQ-ORDER"}]}));
    }
    if (options.captureAutomaticSetRun && url.pathname === "/api/document-set-runs/automatic-design-run") return json(res,api(options.captureAutomaticSetRun));
    if (options.documentSet && url.pathname === "/api/document-sets/demo") return json(res,api(options.documentSet));
    if (options.documentSet && url.pathname === "/api/document-sets/demo/search") {
      const q=url.searchParams.get("q");if(q==="old")await new Promise(resolve=>setTimeout(resolve,250));
      return json(res,api([{member_key:"architecture",contract:{title:q==="old"?"OLD_RESULT":"NEW_RESULT"}}]));
    }
    if (options.documentSnapshot && url.pathname.startsWith("/api/documents/thought-1")) {
      const snapshot=options.documentSnapshot;
      if(req.method==="GET")return json(res,api(snapshot));
      const body=(await readJson(req)) || {};
      if(url.pathname.endsWith("/revisions")) {
        snapshot.head.generation++;snapshot.head.working_revision_id=`r-${snapshot.head.generation}`;snapshot.body=body.body;snapshot.contract=body.contract;snapshot.freshness="unavailable";snapshot.report=null;
        return json(res,api(snapshot));
      }
      if(url.pathname.endsWith("/validate")) {
        snapshot.report={report_id:`v-${snapshot.head.generation}`,revision_id:snapshot.head.working_revision_id,status:"needs_review",issues:[{id:"i1",code:"manual_review",group:"consistency",severity:"warning",human_confirmation:true,basis:"Review this exact revision",suggestion:"Check the source",line:1}]};snapshot.freshness="current";return json(res,api(snapshot.report));
      }
      if(url.pathname.endsWith("/finalize")) {
        snapshot.head.generation++;snapshot.head.finalized_revision_id=body.revision_id;snapshot.finalization={review_method:"structure_and_manual"};return json(res,api(snapshot.finalization));
      }
    }
    if (url.pathname.startsWith("/api/capture/sessions/")) {
      const suffix = url.pathname.slice("/api/capture/sessions/".length);
      const [sessionID] = suffix.split("/");
      const sp = captureSessions.get(sessionID) || makeScratchpad(sessionID, "");
      if (suffix === `${sessionID}` && req.method === "GET") {
        captureSessions.set(sessionID, sp);
        return json(res, api(sp));
      }
      if (suffix === `${sessionID}/messages` && req.method === "POST") {
        const body = (await readJson(req)) || {};
        const text = body.text || "";
        sp.messages.push({ role: body.role || "user", text, at: "2026-06-13T00:00:00Z" });
        sp.content = [sp.content, text].filter(Boolean).join("\n\n");
        sp.session_context.candidate_body = sp.content;
        sp.session_context.candidate_summary = sp.content;
        if (!sp.session_context.candidate_title) sp.session_context.candidate_title = text;
        if (autoCommit && !sp.committed_thought_id) {
          // Mock-only: bypass the two-step "preview → archive" flow
          // so the composer→AI-bubble happy path can be exercised
          // end-to-end. The real backend only sets
          // committed_thought_id on /archive; the front-end surfaces
          // the rich status chip whenever a scratchpad transitions
          // from "no anchor" to "anchored to thought-X", so the test
          // can assert the same rendering it would see after a
          // genuine archive round-trip.
          sp.committed_thought_id = "thought-capture";
          sp.archive_preview = null;
        }
        captureSessions.set(sessionID, sp);
        scheduleCaptureEnrichment(sessionID, text, sp);
        return json(res, api(sp));
      }
      if (suffix === `${sessionID}/context` && req.method === "POST") {
        const body = (await readJson(req)) || {};
        sp.session_context = { ...sp.session_context, ...body };
        sp.title = sp.session_context.candidate_title || sp.title;
        captureSessions.set(sessionID, sp);
        return json(res, api(sp));
      }
      if (suffix === `${sessionID}/intent` && req.method === "POST") {
        const body = (await readJson(req)) || {};
        sp.archive_intent = body.intent || "none";
        sp.session_context.archive_intent = sp.archive_intent;
        captureSessions.set(sessionID, sp);
        return json(res, api(sp));
      }
      if (suffix === `${sessionID}/parameters` && req.method === "PATCH") {
        if(options.captureAutomaticArchive){res.statusCode=500;return json(res,api(null));} // No confirmation call is part of automatic archiving.
        const body=await readJson(req);
        if (Number(req.headers["if-match"])!==sp.session_generation) {res.statusCode=409;return json(res,api(null));}
        sp.session_context.document_parameters=body.values;
        sp.session_context.source_links=body.source_links || [];
        sp.session_generation++;sp.input_generation++;
        sp.archive_preview=null;
        return json(res,api(sp));
      }
      if (suffix === `${sessionID}/archive/draft` && req.method === "POST") {
        sp.draft_thought_id="thought-capture";sp.archive_operation={id:"draft-op",state:"draft_saved",input_generation:sp.input_generation};
        sp.session_generation++;
        return json(res,api({draft_thought_id:sp.draft_thought_id,scratchpad:sp}));
      }
      if (suffix === `${sessionID}/archive/preview` && req.method === "GET") {
        return json(res, api({preview:sp.archive_preview || null, persisted:!!sp.archive_preview, scratchpad:sp}));
      }
      if (suffix === `${sessionID}/archive/preview` && req.method === "POST") {
        const archiveRequest=(await readJson(req)) || {};
        sp.archive_preview = {
          validation: {status:"valid", issues:[]},
          title: sp.session_context.candidate_title || "Browser capture",
          body: sp.session_context.candidate_body || sp.content,
          tags: sp.session_context.candidate_tags || ["browser"],
          source_links: sp.session_context.source_links || [],
          related_topics: sp.session_context.suggested_topic_ids || [],
          strategy: sp.archive_strategy || "new",
          generated_at: "2026-06-13T00:00:00Z",
        };
        if(options.captureNeedsInputs){
          const valid=!!sp.session_context.document_parameters?.audience;
          sp.archive_preview.validation={status:valid?"valid":"invalid",issues:valid?[]:[{code:"input_required",section:"audience",severity:"error"}]};
          sp.archive_operation={id:"preview-op",state:valid?"ready":"needs_input",input_generation:sp.input_generation};
        }
        if(options.captureAutomaticArchive && archiveRequest.commit_after_preview && sp.archive_preview.validation.status==="valid"){
          sp.committed_thought_id="thought-capture";
          sp.archive_operation={id:"auto-op",state:"saved",input_generation:sp.input_generation};
          sp.content="";sp.messages=[];sp.archive_preview=null;
        }
        captureSessions.set(sessionID, sp);
        return json(res, api({ preview: sp.archive_preview, operation:sp.archive_operation, persisted: true, scratchpad:sp }));
      }
      if (suffix === `${sessionID}/archive` && req.method === "POST") {
        const body = (await readJson(req)) || {};
        // For the multi-thought (supplement / repeat / update) flows we
        // allocate a fresh thought id so the front-end's per-bubble
        // snapshot cache has a second entry to update. The single-shot
        // case keeps the legacy id so existing tests stay deterministic.
        const isMulti = body && (body.strategy === "supplement" || body.strategy === "repeat" || body.strategy === "update");
        const newID = isMulti ? "thought-2" : "thought-capture";
        sp.committed_thought_id = newID;
        sp.archive_preview = null;
        captureSessions.set(sessionID, sp);
        // Emit on the next macrotask and again 100ms later so the
        // browser-side EventSource has time to register its
        // listener. The archive POST handler returns to the test
        // synchronously, and on cold cache + first EventSource
        // connection the listener isn't always installed before
        // the synchronous emit fires — silently dropping the frame
        // and the new anchor bubble. The 100ms retry is a safety
        // net that doubles the chance both scratchpad.committed
        // and thought.captured are observed; the front-end is
        // idempotent on the receiver side.
        const scratchpadPayload = {
          resource_type: "thought",
          resource_id: newID,
          payload: {
            session_id: sessionID,
            workspace_id: sp.workspace_id,
            thought_id: newID,
            source_thought_id: sp.source_thought_id || "",
            mode: body.strategy || sp.archive_strategy || "new",
            updated_at: sp.updated_at,
          },
        };
        const capturedPayload = {
          resource_type: "thought",
          resource_id: newID,
          workspace_id: sp.workspace_id,
          status: "captured",
          capture_status: "captured",
          occurred_at: "2026-06-13T00:00:00Z",
          payload: { thought_id: newID, session_id: sessionID },
        };
        const emitArchiveEvents = () => {
          eventBus.emit("event", "scratchpad.committed", scratchpadPayload);
          eventBus.emit("event", "thought.captured", capturedPayload);
        };
        setImmediate(emitArchiveEvents);
        setTimeout(emitArchiveEvents, 100);
        return json(res, api({
          thought: {
            id: newID,
            display_title: sp.session_context.candidate_title || "Browser capture",
            user_title: sp.session_context.candidate_title || "Browser capture",
            capture_status: "captured",
            path: `thoughts/${newID}.md`,
          },
          jobs: [{ id: "job-capture", type: "refine", status: "queued" }],
        }));
      }
    }
    if (options.collection && url.pathname === "/api/search" && url.searchParams.get("scope") === "topic") {
      const query=url.searchParams.get("q") || "";
      const reply=()=>json(res,api({results:[{thought_id:"thought-A",title:`Result ${query}`,snippet:query,indexed_revision_id:"rev-A",version_kind:"working"}]}));
      if(query==="old")return setTimeout(reply,180);
      return reply();
    }
    if (options.collection && url.pathname.startsWith("/api/topics/demo")) {
      const catalog={schema_version:1,topic_id:"demo",generation:4,required_delivery_level:"ready_for_use",groups:[{id:"second",title:"Implementation"},{id:"first",title:"Architecture"}],entries:[{id:"A",group_id:"first",title:"Design A",role:"design",required:true,binding:{kind:"thought",thought_id:"thought-A",version_policy:"latest_finalized"}},{id:"B",group_id:"second",title:"Design B",role:"design",required:true,binding:{kind:"thought",thought_id:"thought-B",version_policy:"latest_finalized"}},{id:"planned",group_id:"second",title:"Missing plan",required:true,binding:{kind:"planned"}},{id:"C",group_id:"first",title:"Design C",required:true,binding:{kind:"thought",thought_id:"thought-C",version_policy:"latest_finalized"}}]};
      const topic={id:"demo",slug:"demo",name:"Demo Collection",mode:"collection",generation:2,search_policy:{topic_global_visible:true,owned_thoughts_global_default:false},rules:{},outline:[],auto_weave:false};
      if(url.pathname==="/api/topics/demo")return json(res,api({topic,document:"Manual overview",members:[]}));
      if(url.pathname==="/api/topics/demo/catalog")return json(res,api({workspace_key:"browser",topic,catalog,required_count:3,delivered_count:1,uncatalogued:[],entries:catalog.entries.map(entry=>({entry,binding_status:entry.id==="planned"?"planned":"bound",delivery_status:entry.id==="A"?"ready_for_use":"not_finalized",work_status:entry.id==="B"?"new_draft":"no_new_draft",has_new_draft:entry.id==="B",version_status:"latest_finalized",availability:"available",selected_revision_id:entry.id==="A"?(options.collectionLatestRevision||"rev-A"):entry.id==="C"?"rev-C":""}))}));
      const match=url.pathname.match(/^\/api\/topics\/demo\/entries\/([^/]+)\/content$/);
      if(match){const id=match[1];if(id!=="A"&&id!=="C"&&url.searchParams.get("view")!=="draft")return json(res,JSON.stringify({data:null,error:{message:"No finalized version"}}),422);return json(res,api({document_id:`thought-${id}`,revision:{revision_id:url.searchParams.get("revision")||(id==="A"?(options.collectionLatestRevision||"rev-A"):`rev-${id}`)},body:`# ${id} full document\n\n## Details\n\nComplete independent body ${id}.`,resource_bindings:[]}));}
      if(url.pathname.endsWith("/candidates"))return json(res,api([]));
    }
    switch (url.pathname) {
      case "/":
      case "/index.html":
        return serveFile(res, path.join(webRoot, "index.html"), "text/html; charset=utf-8");
      case "/styles.css":
        return serveFile(res, path.join(webRoot, "styles.css"), "text/css; charset=utf-8");
      case "/content-library.js":
        return serveFile(res,path.join(webRoot,"content-library.js"),"application/javascript; charset=utf-8");
      case "/app.js":
        return serveFile(res, path.join(webRoot, "app.js"), "application/javascript; charset=utf-8");
      case "/i18n/index.js":
        return serveFile(res, path.join(webRoot, "i18n", "index.js"), "application/javascript; charset=utf-8");
      case "/i18n/en-US.js":
        return serveFile(res, path.join(webRoot, "i18n", "en-US.js"), "application/javascript; charset=utf-8");
      case "/i18n/zh-CN.js":
        return serveFile(res, path.join(webRoot, "i18n", "zh-CN.js"), "application/javascript; charset=utf-8");
      case "/vendor/markdown-it.min.js":
        return serveFile(res, path.join(webRoot, "vendor", "markdown-it.min.js"), "application/javascript; charset=utf-8");
      case "/session-lock.js":
        return serveFile(res, path.join(webRoot, "session-lock.js"), "application/javascript; charset=utf-8");
      case "/assets/thoughtflow.png":
        return serveFile(res, path.join(webRoot, "assets", "thoughtflow.png"), "image/png");
      case "/favicon.ico":
        res.writeHead(204);
        return res.end();
      case "/api/system/status":
        return json(res, api({
          status: "ready",
          workspace: { id: "browser", status: "ready", root_path: "/tmp/browser" },
          ai: { status: "ready", chat_model: "browser-chat" },
          git: { status: "disabled" },
          duckdb: { status: "ready", path: "/tmp/browser-data/thoughtflow.duckdb" },
          background: { status: "ready" },
          events: { status: "ready" },
        }));
      case "/api/system/metrics":
        return json(res, api({
          values: {
            thoughtflow_background_jobs: 1,
            thoughtflow_git_commit_total: 0,
            thoughtflow_capture_total: 3,
          },
        }));
      case "/api/topics":
        if (req.method === "GET") {
          return json(res, api([{ id: "demo", name: "Demo Topic", member_count: 1, word_count: 12, description: "Browser smoke" }]));
        }
        return json(res, api({ id: "demo", name: "Demo Topic" }), 201);
      case "/api/topics/demo":
        return json(res, api({
          topic: {
            id: "demo",
            name: "Demo Topic",
            rules: { keywords: { any: ["browser"] }, tags: { any: ["ui"] }, semantic: { enabled: true, threshold: 0.75 } },
            outline: [{ title: "Notes" }],
            auto_weave: true,
          },
          document: "# Demo Topic\n\nBrowser smoke document.",
          members: [{ thought_id: "thought-1", title: "Browser Thought", match_type: "keyword", score: 0.9 }],
        }));
      case "/api/topics/demo/candidates":
        return json(res, api({
          candidates: [{
            source: "thought",
            candidate_id: "thought-1",
            thought_id: "thought-1",
            title: "Browser Thought",
            match_type: "keyword",
            score: 0.9,
            reasons: ["keyword hit: browser"],
            updated_at: "2026-06-10T00:00:00Z",
          }],
        }));
      case "/api/compose/drafts":
        if (req.method === "POST") {
          // Mirror the async generate contract: accept and return a job.
          return json(res, api({
            id: "job-compose-1",
            type: "compose_generate",
            resource_type: "compose_draft",
            resource_id: "draft-1",
            status: "queued",
            message: "compose generation queued",
          }), 202);
        }
        return json(res, api([
          { id: "draft-1", goal: "Smoke test draft", format: "summary", status: "draft", created_at: "2026-06-09T00:00:00Z", updated_at: "2026-06-09T00:00:00Z" },
        ]));
      case "/api/compose/drafts/draft-1":
        if (req.method === "DELETE") {
          return json(res, api({ draft_id: "draft-1", deleted: true }));
        }
        return json(res, api({
          id: "draft-1",
          goal: "Smoke test draft",
          format: "summary",
          status: "draft",
          content: "# Smoke test draft\n\n- alpha\n- beta\n\n```js\nconst n = 1;\n```\n\n| A | B |\n| --- | --- |\n| 1 | 2 |\n",
          created_at: "2026-06-09T00:00:00Z",
          updated_at: "2026-06-09T00:00:00Z",
        }));
      case "/api/compose/sources":
        if (req.method === "GET") return json(res, api(composeSourcesState));
        if (req.method === "PUT") {
          const body = (await readJson(req)) || {};
          composeSourcesState = {
            sources: Array.isArray(body.sources) ? body.sources : [],
            updated_at: "2026-06-13T00:00:00Z",
          };
          return json(res, api(composeSourcesState));
        }
        if (req.method === "DELETE") {
          composeSourcesState = { sources: [], updated_at: "2026-06-13T00:00:00Z" };
          return json(res, api(composeSourcesState));
        }
        break;
      case "/api/document-profiles":
        return json(res, api({
          issues: [],
          profiles: [
            {
              ref: { family: "note", profile_id: "builtin.note", version: 1 },
              name: "Note",
              inputs: options.captureNeedsInputs ? [{key:"audience",label:"Audience",required:true}] : [],
              description: "Flexible note",
              enabled: true,
              auto_match: { enabled: true, priority: 0 },
            },
            {
              ref: { family: "design", profile_id: "builtin.design-doc", version: 1 },
              name: "Design document",
              description: "Structured design document",
              enabled: true,
              auto_match: { enabled: true, priority: 20 },
            },
          ],
        }));
      case "/api/thoughts":
        if (req.method === "GET") {
          return json(res, api([
            {
              id: "thought-2",
              display_title: "Second Browser Thought",
              user_title: "Second Browser Thought",
              refine_status: "pending",
              index_status: "pending",
              topic_status: "unmatched",
              path: "thoughts/browser-2.md",
              summary: "",
              updated_at: "2026-06-10T10:00:00Z",
              created_at: "2026-06-10T09:50:00Z",
            },
            {
              id: "thought-1",
              display_title: "Browser Thought",
              user_title: "Browser Thought",
              refine_status: "succeeded",
              index_status: "succeeded",
              topic_status: "matched",
              path: "thoughts/browser.md",
              summary: "Browser summary",
              updated_at: "2026-06-10T09:00:00Z",
              created_at: "2026-06-10T08:30:00Z",
            },
          ]));
        }
        if (req.method === "POST") {
          return json(res, api({
            thought: {
              id: "thought-capture",
              title: "Browser capture",
              status: "captured",
              path: "thoughts/browser-capture.md",
            },
            jobs: [{ id: "job-capture", type: "refine", status: "queued" }],
          }), 202);
        }
        break;
      case "/api/capture/sessions":
        if (req.method === "GET") {
          const summaries = Array.from(captureSessions.values()).map((sp) => ({
            session_id: sp.session_id,
            title: sp.session_context?.candidate_title || sp.session_id,
            committed_thought_id: sp.committed_thought_id || "",
            source_thought_id: sp.source_thought_id || "",
            archive_strategy: sp.archive_strategy || "new",
            message_count: sp.messages.length,
            content_length: sp.content.length,
            updated_at: sp.updated_at,
          }));
          return json(res, api({
            summaries,
            last_active_session_id: summaries[0]?.session_id || "",
          }));
        }
        if (req.method === "POST") {
          const body = (await readJson(req)) || {};
          if (body.reuse_last) {
            const latest = Array.from(captureSessions.values())[0] || {};
            return json(res, api(latest));
          }
          const id = req.headers["x-session-id"] || "browser-session";
          const sp = makeScratchpad(id, body.content || "");
          if (autoCommit) {
            // Mock-only: see the note in the /messages handler.
            sp.committed_thought_id = "thought-capture";
          }
          captureSessions.set(id, sp);
          // The capture flow's first user turn lands here (no
          // existing session), so the front-end never goes through
          // /api/capture/sessions/{id}/messages for the priming
          // turn. Mirror the LLM-enrichment wiring in the messages
          // path so SSE-driven context updates fire for both
          // entry points.
          scheduleCaptureEnrichment(id, body.content || "", sp);
          return json(res, api(sp));
        }
        break;
      case "/api/thoughts/thought-1":
        return json(res, api({
          thought: {
            id: "thought-1",
            ...(options.documentSnapshot ? {document:{document_id:"thought-1",revision_id:options.documentSnapshot.head.working_revision_id},document_profile:{family:"design",profile_id:"builtin.design-doc",version:2}} : {}),
            display_title: "Browser Thought",
            user_title: "Browser Thought",
            refine_status: "succeeded",
            index_status: "succeeded",
            topic_status: "matched",
            path: "thoughts/browser.md",
            summary: "Browser summary",
          },
          content: {
            original: "Browser original",
            extracted_content: "Browser extracted",
            links: "- https://example.test",
          },
          jobs: [{ id: "job-capture", type: "refine", status: "succeeded" }],
        }));
      case "/api/thoughts/thought-2":
        // Second thought created by a supplement / repeat / update
        // commit on the same scratchpad session. The fixture
        // defaults to a "pending refine, no LLM fields" state so
        // the per-bubble isolation test can assert that a
        // `thought.refined` event flips refine_status and surfaces
        // the rich fields. The full set of LLM-enriched fields is
        // also returned after the test publishes thought.refined
        // (the LLM-emit handler promotes thought-2 into its
        // "refined" snapshot), and the dynamic-display test asserts
        // each surface lands in the conversation without a page
        // reload.
        const thought2State = thoughtState.get("thought-2") || {};
        const thought2 = {
          id: "thought-2",
          display_title: thought2State.display_title || "Second Browser Thought",
          user_title: thought2State.user_title || "Second Browser Thought",
          refine_status: thought2State.refine_status || "pending",
          index_status: thought2State.index_status || "pending",
          topic_status: thought2State.topic_status || "unmatched",
          path: "thoughts/browser-2.md",
          summary: thought2State.summary || "",
          key_points: thought2State.key_points || [],
          ai_tags: thought2State.ai_tags || [],
          related_thought_ids: thought2State.related_thought_ids || [],
          suggested_topic_ids: thought2State.suggested_topic_ids || [],
          url_followups: thought2State.url_followups || [],
          expansion_plan: thought2State.expansion_plan || "",
        };
        return json(res, api({
          thought: thought2,
          content: {
            original: "Captured via supplement flow",
            extracted_content: thought2State.summary || "",
            links: "- https://example.test/2",
          },
          jobs: [{ id: "job-capture-2", type: "refine", status: thought2.refine_status === "succeeded" ? "succeeded" : "queued" }],
        }));
      case "/api/thoughts/thought-capture":
        if (req.method === "PATCH") {
          // Phase 10 capture UX: PATCH on the active thought is what
          // drives the per-command feedback bubble in the chat. The
          // fixture only has to echo a snapshot back so the test can
          // assert the in-place re-render; the unit tests cover the
          // full PATCH contract.
          const body = (await readJson(req)) || {};
          const next = {
            display_title: body.title || "Browser capture renamed",
            user_title: body.title || "Browser capture renamed",
            user_tags: Array.isArray(body.tags) ? body.tags : ["browser", "smoke"],
            refine_status: "refined",
            index_status: "indexed",
            topic_status: "matched",
          };
          thoughtState.set("thought-capture", next);
          return json(res, api({
            thought: {
              id: "thought-capture",
              ...next,
              capture_status: "captured",
              path: "thoughts/browser-capture.md",
              summary: "Refine landed after rename.",
              key_points: ["First key point", "Second key point"],
              ai_tags: ["rename", "ux"],
              related_thought_ids: ["thought-1"],
              suggested_topic_ids: ["demo"],
            },
            content: { original: "Captured from browser smoke" },
            jobs: [{ id: "job-capture", type: "refine", status: "succeeded" }],
          }), 200);
        }
        // GET — overlay any PATCH state set earlier.
        const patched = thoughtState.get("thought-capture") || {};
        return json(res, api({
          thought: {
            id: "thought-capture",
            display_title: patched.display_title || "Browser capture",
            user_title: patched.user_title || "Browser capture",
            capture_status: "captured",
            refine_status: patched.refine_status || "pending",
            index_status: patched.index_status || "pending",
            topic_status: patched.topic_status || "unmatched",
            user_tags: patched.user_tags || ["browser", "smoke"],
            path: "thoughts/browser-capture.md",
            summary: "",
          },
          content: {
            original: "Captured from browser smoke",
          },
          jobs: [{ id: "job-capture", type: "refine", status: "queued" }],
        }));
      case "/api/jobs":
        return json(res, api([]));
      case "/api/jobs/job-capture":
        return json(res, api({
          id: "job-capture",
          type: "refine",
          resource_type: "thought",
          resource_id: "thought-capture",
          status: "succeeded",
          message: "done",
          attempt: 1,
          max_attempts: 1,
          progress: 1,
          created_at: "2026-06-10T00:00:00Z",
        }));
      case "/api/search":
        return json(res, api({
          results: [{
            thought_id: "thought-1",
            title: "Browser Thought",
            snippet: "Smoke result",
            tags: ["ui"],
            source: "thought",
            source_id: "thought-1",
            path_hint: "thoughts/browser.md",
            actions: ["preview", "open_note", "add_to_compose", "copy_path"],
          }],
          page: 1,
          page_size: 20,
          total: 1,
        }));
      case "/api/events":
        if (req.method !== "GET") break;
        // Server-Sent Events stream. The fixture mirrors the real
        // backend: a single long-lived connection per subscriber,
        // comment preamble to keep proxies happy, and an event
        // listener that frames each bus emission as a `data:` line.
        // We deliberately do NOT res.end() — the test harness
        // tears the connection down via server.close().
        res.writeHead(200, {
          "Content-Type": "text/event-stream",
          "Cache-Control": "no-cache",
          "Connection": "keep-alive",
        });
        res.write(": browser smoke\n\n");
        const onEvent = (type, payload) => {
          res.write(`event: ${type}\n`);
          res.write(`data: ${JSON.stringify(payload)}\n\n`);
        };
        activeEventClients += 1;
        eventBus.on("event", onEvent);
        req.on("close", () => {
          activeEventClients = Math.max(0, activeEventClients - 1);
          eventBus.off("event", onEvent);
        });
        return;
      case "/api/test/events/clients":
        return json(res, JSON.stringify({ active: activeEventClients }));
      case "/api/test/emit":
        if (req.method !== "POST") break;
        // Test-only seam: lets the browser test trigger arbitrary
        // domain events through the same bus the real backend uses,
        // so the SSE wiring can be exercised without driving a real
        // pipeline. The handler also updates the matching thought's
        // fixture snapshot so subsequent GET /api/thoughts/{id}
        // calls return the post-event state — without this,
        // thought.refined events would still see a "pending"
        // snapshot because the fixture's per-thought GET path is
        // static by default.
        (async () => {
          const body = (await readJson(req)) || {};
          const type = body.type || "";
          const payload = body.payload || {};
          if (type === "thought.refined" || type === "thought.expanded" || type === "thought.patched") {
            const resourceID = payload.resource_id || "";
            if (resourceID) {
              thoughtState.set(resourceID, {
                refine_status: "succeeded",
                index_status: "succeeded",
                topic_status: "matched",
                summary: "Refined second thought",
                key_points: ["Second point alpha", "Second point beta"],
                ai_tags: ["supplement", "ux"],
                related_thought_ids: ["thought-1"],
                suggested_topic_ids: ["demo"],
                url_followups: [
                  { title: "Supplements follow-up", url: "https://example.test/supplement" },
                ],
                expansion_plan: "Approach: merge supplement into existing topic.",
                ...(thoughtState.get(resourceID) || {}),
              });
            }
          }
          if (type) eventBus.emit("event", type, payload);
          res.writeHead(204);
          res.end();
        })();
        return;
      default:
        res.writeHead(404);
        res.end("not found");
    }
  });
  server.importRequests = importRequests;
  return new Promise((resolve) => server.listen(0, "127.0.0.1", () => resolve(server)));
}

function serveFile(res, filePath, contentType) {
  res.writeHead(200, { "Content-Type": contentType });
  fs.createReadStream(filePath).pipe(res);
}

function json(res, body, status = 200) {
  res.writeHead(status, { "Content-Type": "application/json; charset=utf-8" });
  res.end(body);
}

// readJson drains the request body and parses it as JSON. Used by the
// PATCH/POST fixtures; returns null on missing or malformed payloads
// so the caller can fall back to defaults.
function readJson(req) {
  return new Promise((resolve) => {
    const chunks = [];
    req.on("data", (chunk) => chunks.push(chunk));
    req.on("end", () => {
      const text = Buffer.concat(chunks).toString("utf8");
      if (!text) return resolve(null);
      try {
        resolve(JSON.parse(text));
      } catch (_) {
        resolve(null);
      }
    });
    req.on("error", () => resolve(null));
  });
}

async function launchChrome(viewport) {
  const userDataDir = fs.mkdtempSync(path.join(os.tmpdir(), "thoughtflow-chrome-"));
  const chrome = spawn(chromePath, [
    "--headless=new",
    "--disable-gpu",
    "--no-sandbox",
    "--disable-dev-shm-usage",
    "--remote-debugging-port=0",
    `--user-data-dir=${userDataDir}`,
    `--window-size=${viewport.width},${viewport.height}`,
    "about:blank",
  ], { stdio: ["ignore", "pipe", "pipe"] });
  const wsURL = await new Promise((resolve, reject) => {
    let settled = false;
    let output = "";
    let pollTimer = null;
    const stopPoll = () => {
      if (pollTimer) {
        clearInterval(pollTimer);
        pollTimer = null;
      }
    };
    const fail = (error) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      stopPoll();
      chrome.kill("SIGTERM");
      cleanupChromeUserDataDir(userDataDir);
      reject(error);
    };
    const pass = (url) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      stopPoll();
      resolve(url);
    };
    const timer = setTimeout(() => {
      fail(new Error(`timed out waiting for Chrome DevTools endpoint from ${chromePath}: ${output.trim()}`));
    }, 20000);
    pollTimer = setInterval(() => {
      try {
        const portFile = path.join(userDataDir, "DevToolsActivePort");
        if (!fs.existsSync(portFile)) return;
        const lines = fs.readFileSync(portFile, "utf8").trim().split(/\r?\n/);
        if (lines.length >= 2 && /^\d+$/.test(lines[0]) && lines[1].startsWith("/")) {
          pass(`ws://127.0.0.1:${lines[0]}${lines[1]}`);
        }
      } catch (_) {
        // Ignore transient reads while Chrome is still writing DevToolsActivePort.
      }
    }, 200);
    const onData = (chunk) => {
      output += chunk;
      if (output.length > 4000) output = output.slice(-4000);
      const match = output.match(/DevTools listening on (ws:\/\/[^\s]+)/);
      if (match) {
        pass(match[1]);
      }
    };
    chrome.stdout.setEncoding("utf8");
    chrome.stderr.setEncoding("utf8");
    chrome.stdout.on("data", onData);
    chrome.stderr.on("data", onData);
    chrome.once("exit", (code) => {
      fail(new Error(`Chrome exited before DevTools endpoint was ready: ${code}; output: ${output.trim()}`));
    });
    chrome.once("error", fail);
  });
  return {
    wsURL,
    async close() {
      chrome.kill("SIGTERM");
      if (!await waitForProcessExit(chrome, 5000)) {
        chrome.kill("SIGKILL");
        await waitForProcessExit(chrome, 5000);
      }
      cleanupChromeUserDataDir(userDataDir);
    },
  };
}

function waitForProcessExit(child, timeout) {
  if (child.exitCode !== null || child.signalCode !== null) return Promise.resolve(true);
  return new Promise((resolve) => {
    const timer = setTimeout(() => {
      child.off("exit", onExit);
      resolve(false);
    }, timeout);
    const onExit = () => {
      clearTimeout(timer);
      resolve(true);
    };
    child.once("exit", onExit);
  });
}

function cleanupChromeUserDataDir(userDataDir) {
  try {
    fs.rmSync(userDataDir, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
  } catch (error) {
    process.emitWarning(`failed to remove Chrome user data dir ${userDataDir}: ${error.message}`);
  }
}

async function connectPage(browser) {
  // Playwright-launched browsers expose a `kind: "playwright"` tag
  // and a Playwright Page object. We still want the rest of the
  // smoke test to talk to a CDPPage-shaped interface, so wrap the
  // Playwright Page in PlaywrightPage below.
  if (browser && browser.kind === "playwright") {
    return new PlaywrightPage(browser.page);
  }
  const { port } = new URL(browser.wsURL);
  const targets = await getJSON(`http://127.0.0.1:${port}/json/list`);
  const target = targets.find((item) => item.type === "page" && item.webSocketDebuggerUrl);
  assert.ok(target, "Chrome page target not found");
  return new CDPPage(target.webSocketDebuggerUrl);
}

function getJSON(url) {
  return new Promise((resolve, reject) => {
    http.get(url, (res) => {
      let data = "";
      res.on("data", (chunk) => { data += chunk; });
      res.on("end", () => {
        try {
          resolve(JSON.parse(data));
        } catch (error) {
          reject(error);
        }
      });
    }).on("error", reject);
  });
}

async function waitForFixtureEventClient(baseURL, timeout = 5000) {
  const started = Date.now();
  while (Date.now() - started < timeout) {
    try {
      const state = await getJSON(`${baseURL}/api/test/events/clients`);
      if ((state.active || 0) > 0) return;
    } catch (_) {
      // The fixture route may not be ready on the first loop after boot.
    }
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  throw new Error("timed out waiting for fixture EventSource client");
}

class CDPPage {
  constructor(wsURL) {
    this.nextID = 1;
    this.pending = new Map();
    this.listeners = new Map();
    this.ready = new Promise((resolve, reject) => {
      this.ws = new DevToolsWebSocket(wsURL);
      this.ws.addEventListener("open", resolve, { once: true });
      this.ws.addEventListener("error", reject, { once: true });
      this.ws.addEventListener("message", (event) => this.handleMessage(event));
    });
  }

  onEvent(method, handler) {
    this.listeners.set(method, handler);
  }

  async send(method, params = {}) {
    await this.ready;
    const id = this.nextID++;
    const promise = new Promise((resolve, reject) => this.pending.set(id, { resolve, reject }));
    this.ws.send(JSON.stringify({ id, method, params }));
    return promise;
  }

  async navigate(url) {
    const loaded = this.waitForEvent("Page.loadEventFired", 10000);
    try {
      const nav = await this.send("Page.navigate", { url });
      if (!nav || !nav.loaderId) {
        loaded.cancel();
        return;
      }
      await loaded;
    } catch (error) {
      loaded.cancel();
      throw error;
    }
  }

  async reload() {
    // The CDP command acknowledges scheduling the reload, not completion.
    // Wait for the new document before asserting restored state or clicking.
    const loaded = this.waitForEvent("Page.loadEventFired", 15000);
    await this.send("Page.reload");
    await loaded;
  }

  async evaluate(fn, arg) {
    const result = await this.send("Runtime.evaluate", {
      expression: `(${fn.toString()})(${JSON.stringify(arg) ?? ""})`,
      returnByValue: true,
      awaitPromise: true,
    });
    if (result.exceptionDetails) {
      throw new Error(result.exceptionDetails.text || "evaluation failed");
    }
    return result.result.value;
  }

  async waitForExpression(fn, timeout = 10000) {
    const started = Date.now();
    while (Date.now() - started < timeout) {
      const ok = await this.evaluate(fn);
      if (ok) return;
      await new Promise((resolve) => setTimeout(resolve, 100));
    }
    throw new Error("timed out waiting for browser expression");
  }

  waitForEvent(method, timeout) {
    let cancel = () => {};
    const promise = new Promise((resolve, reject) => {
      const previous = this.listeners.get(method);
      const cleanup = () => {
        clearTimeout(timer);
        if (this.listeners.get(method) === handler) {
          this.listeners.set(method, previous);
        }
      };
      const handler = (event) => {
        cleanup();
        if (previous) previous(event);
        resolve(event);
      };
      const timer = setTimeout(() => {
        cleanup();
        reject(new Error(`timed out waiting for ${method}`));
      }, timeout);
      cancel = cleanup;
      this.listeners.set(method, handler);
    });
    promise.cancel = cancel;
    return promise;
  }

  handleMessage(event) {
    const message = JSON.parse(event.data);
    if (message.id && this.pending.has(message.id)) {
      const { resolve, reject } = this.pending.get(message.id);
      this.pending.delete(message.id);
      if (message.error) reject(new Error(message.error.message));
      else resolve(message.result || {});
      return;
    }
    if (message.method && typeof this.listeners.get(message.method)==="function") {
      this.listeners.get(message.method)(message.params || {});
    }
  }
}

// Node did not expose a global WebSocket until recent releases. The browser
// smoke tests connect directly to Chrome's local DevTools endpoint, so use the
// platform implementation when available and a small RFC 6455 client backed
// by Node core otherwise. It only implements the text-frame subset CDP uses.
class NodeWebSocket {
  constructor(url) {
    this.listeners = new Map();
    this.buffer = Buffer.alloc(0);
    this.connected = false;
    this.connect(url);
  }

  addEventListener(type, handler, options = {}) {
    const handlers = this.listeners.get(type) || [];
    handlers.push({ handler, once: Boolean(options.once) });
    this.listeners.set(type, handlers);
  }

  send(message) {
    if (!this.connected) throw new Error("WebSocket is not open");
    const payload = Buffer.from(message);
    const mask = crypto.randomBytes(4);
    const header = websocketHeader(0x81, payload.length, true);
    const masked = Buffer.alloc(payload.length);
    for (let index = 0; index < payload.length; index++) {
      masked[index] = payload[index] ^ mask[index % mask.length];
    }
    this.socket.write(Buffer.concat([header, mask, masked]));
  }

  connect(url) {
    const target = new URL(url);
    if (target.protocol !== "ws:") {
      throw new Error(`unsupported DevTools WebSocket protocol: ${target.protocol}`);
    }
    const key = crypto.randomBytes(16).toString("base64");
    const port = Number(target.port || 80);
    this.socket = net.createConnection({ host: target.hostname, port });
    this.socket.once("error", (error) => this.emit("error", { error }));
    this.socket.once("connect", () => {
      const request = [
        `GET ${target.pathname}${target.search} HTTP/1.1`,
        `Host: ${target.host}`,
        "Upgrade: websocket",
        "Connection: Upgrade",
        `Sec-WebSocket-Key: ${key}`,
        "Sec-WebSocket-Version: 13",
        "",
        "",
      ].join("\r\n");
      this.socket.write(request);
    });
    this.socket.on("data", (chunk) => this.receive(chunk));
  }

  receive(chunk) {
    this.buffer = Buffer.concat([this.buffer, chunk]);
    if (!this.connected) {
      const headerEnd = this.buffer.indexOf("\r\n\r\n");
      if (headerEnd === -1) return;
      const response = this.buffer.subarray(0, headerEnd).toString("utf8");
      this.buffer = this.buffer.subarray(headerEnd + 4);
      if (!response.startsWith("HTTP/1.1 101")) {
        this.emit("error", { error: new Error(`DevTools WebSocket upgrade failed: ${response.split("\r\n", 1)[0]}`) });
        this.socket.destroy();
        return;
      }
      this.connected = true;
      this.emit("open", {});
    }
    this.receiveFrames();
  }

  receiveFrames() {
    while (this.buffer.length >= 2) {
      const first = this.buffer[0];
      const second = this.buffer[1];
      let offset = 2;
      let length = second & 0x7f;
      if (length === 126) {
        if (this.buffer.length < offset + 2) return;
        length = this.buffer.readUInt16BE(offset);
        offset += 2;
      } else if (length === 127) {
        if (this.buffer.length < offset + 8) return;
        const value = this.buffer.readBigUInt64BE(offset);
        if (value > BigInt(Number.MAX_SAFE_INTEGER)) throw new Error("WebSocket frame is too large");
        length = Number(value);
        offset += 8;
      }
      const masked = Boolean(second & 0x80);
      if (masked) {
        if (this.buffer.length < offset + 4) return;
      }
      const mask = masked ? this.buffer.subarray(offset, offset + 4) : null;
      offset += masked ? 4 : 0;
      if (this.buffer.length < offset + length) return;
      const payload = this.buffer.subarray(offset, offset + length);
      this.buffer = this.buffer.subarray(offset + length);
      if (mask) {
        for (let index = 0; index < payload.length; index++) payload[index] ^= mask[index % mask.length];
      }
      const opcode = first & 0x0f;
      if (opcode === 0x1) this.emit("message", { data: payload.toString("utf8") });
      if (opcode === 0x8) this.socket.end();
    }
  }

  emit(type, event) {
    const handlers = this.listeners.get(type) || [];
    this.listeners.set(type, handlers.filter(({ handler, once }) => {
      handler(event);
      return !once;
    }));
  }
}

function websocketHeader(firstByte, length, masked) {
  const maskBit = masked ? 0x80 : 0;
  if (length < 126) return Buffer.from([firstByte, maskBit | length]);
  if (length <= 0xffff) {
    const header = Buffer.alloc(4);
    header[0] = firstByte;
    header[1] = maskBit | 126;
    header.writeUInt16BE(length, 2);
    return header;
  }
  const header = Buffer.alloc(10);
  header[0] = firstByte;
  header[1] = maskBit | 127;
  header.writeBigUInt64BE(BigInt(length), 2);
  return header;
}

const DevToolsWebSocket = globalThis.WebSocket || NodeWebSocket;

// PlaywrightPage is a CDPPage-compatible adapter for Playwright Page
// objects. The smoke matrix only uses a small slice of CDP: enabling
// runtime/log domains (no-op over Playwright), navigating, evaluating
// a function and waiting for a boolean expression to become true.
// Playwright's own page.evaluate / page.waitForFunction cover the
// evaluation and waiting halves directly; for the domain-enable /
// event-listener half we wire Playwright's `pageerror` and `console`
// streams into the same listener map CDPPage exposes, so the smoke
// body can stay identical regardless of which browser the launch
// returned.
class PlaywrightPage {
  constructor(page) {
    this.page = page;
    this.listeners = new Map();
    this._wireConsoleEvents();
  }

  _wireConsoleEvents() {
    this.page.on("pageerror", (err) => {
      const handler = this.listeners.get("Runtime.exceptionThrown");
      if (handler) handler({ exceptionDetails: { text: err.message } });
    });
    this.page.on("console", (msg) => {
      if (msg.type() === "error") {
        const handler = this.listeners.get("Log.entryAdded");
        if (handler) handler({ entry: { level: "error", text: msg.text() } });
      }
    });
  }

  onEvent(method, handler) {
    this.listeners.set(method, handler);
  }

  // Domain-enable calls (Runtime.enable / Log.enable / Page.enable)
  // are no-ops over Playwright. The smoke body treats them as
  // advisory, so we just acknowledge.
  async send(method, _params = {}) {
    if (method.endsWith(".enable") || method.endsWith(".disable")) return {};
    throw new Error(`PlaywrightPage cannot dispatch CDP method ${method}`);
  }

  async navigate(url) {
    await this.page.goto(url, { waitUntil: "load", timeout: 15000 });
  }

  async reload() {
    await this.page.reload({ waitUntil: "load", timeout: 15000 });
  }

  async evaluate(fn, arg) {
    return await this.page.evaluate(fn, arg);
  }

  async waitForExpression(fn, timeout = 10000) {
    await this.page.waitForFunction(fn, undefined, { timeout, polling: 100 });
  }
}


test("typed document editor separates draft, review, confirmation and pinned export", async (t) => {
 if(!chromePath){t.skip("Chrome executable not found");return;}
 const snapshot={document_id:"thought-1",head:{generation:1,working_revision_id:"r-1"},body:"# Browser document\n\nA draft.",freshness:"unavailable",contract:{profile_ref:{profile_id:"builtin.design-doc",version:2},parameters:{problem:"A problem",audience:"Engineers"},purpose:"Review",audience:"Engineers",language:"en-US"},source_manifest:{schema_version:1,sources:[]}};
 const server=await startFixtureServer({documentSnapshot:snapshot});t.after(()=>server.close());
 const target=browserTargets.find(item=>item.name==="chrome");const browser=await target.launch(viewports()[0]);
 try {
  const page=await connectPage(browser);await page.send("Page.enable");await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US`);
  await page.waitForExpression(()=>window.__thoughtflowReady===true,30000);
  await setPageHash(page,"#/notes?id=thought-1&tab=detail");
  await page.waitForExpression(()=>!!document.querySelector("[data-document-open=thought-1]"));
  await page.evaluate(()=>document.querySelector("[data-document-open=thought-1]").click());
  await page.waitForExpression(()=>document.querySelector(".tf-document-dialog")?.open);
  assert.equal(await page.evaluate(()=>document.querySelector("[data-document-finalize]").disabled),true);
  await page.evaluate(()=>{const body=document.querySelector("[data-document-body]");body.value+="\nNew local edit";body.dispatchEvent(new Event("input",{bubbles:true}));document.querySelector("[data-document-review-mode]").value="manual";document.querySelector("[data-document-check]").click();});
  await page.waitForExpression(()=>!!document.querySelector("[data-document-confirm]"));
  await page.evaluate(()=>{document.querySelector("[data-document-confirm]").checked=true;document.querySelector("[data-document-reason]").value="Checked original evidence for this revision";document.querySelector("[data-document-finalize]").click();});
  await page.waitForExpression(()=>document.querySelector("[data-document-final-export]")?.hidden===false);
  const finalHref=await page.evaluate(()=>document.querySelector("[data-document-final-export]").getAttribute("href"));assert.match(finalHref,/r-2.*mode=final/);
  await page.evaluate(()=>{const body=document.querySelector("[data-document-body]");body.value+="\nNewer unsaved edit";body.dispatchEvent(new Event("input",{bubbles:true}));});
  assert.equal(await page.evaluate(()=>document.querySelector("[data-document-finalize]").disabled),true);
  assert.equal(await page.evaluate(()=>document.querySelector("[data-document-final-export]").getAttribute("href")),finalHref);
  await page.evaluate(()=>{window.confirm=()=>false;document.querySelector('.tf-document-dialog form[method="dialog"] button').click();});
  assert.equal(await page.evaluate(()=>document.querySelector(".tf-document-dialog")?.open),true);
  await page.send("Input.dispatchKeyEvent",{type:"keyDown",key:"Escape",code:"Escape",windowsVirtualKeyCode:27});
  await page.send("Input.dispatchKeyEvent",{type:"keyUp",key:"Escape",code:"Escape",windowsVirtualKeyCode:27});
  assert.equal(await page.evaluate(()=>document.querySelector(".tf-document-dialog")?.open),true);
  await page.evaluate(()=>document.querySelector("[data-document-open=thought-1]").click());
  assert.match(await page.evaluate(()=>document.querySelector("[data-document-body]").value),/Newer unsaved edit/);
  await page.evaluate(()=>{const original=window.fetch;window.fetch=(url,options)=>String(url).endsWith("/revisions")?Promise.resolve(new Response(JSON.stringify({error:{code:"conflict",message:"Concurrent edit retained"}}),{status:409,headers:{"Content-Type":"application/json"}})):original(url,options);document.querySelector("[data-document-save]").click();});
  await page.waitForExpression(()=>document.querySelector("#toast")?.textContent.includes("Concurrent edit retained"));
  assert.match(await page.evaluate(()=>document.querySelector("[data-document-body]").value),/Newer unsaved edit/);
 } finally {await browser.close();}
});


test("collection continuous reading keeps filters, deep links and mobile focus", async (t) => {
 if(!chromePath){t.skip("Chrome executable not found");return;}
 const fixtureOptions={collection:true,collectionLatestRevision:"rev-A"};
 const server=await startFixtureServer(fixtureOptions);t.after(()=>server.close());
 const target=browserTargets.find(item=>item.name==="chrome");
 for(const viewport of viewports()){
 await t.test(viewport.name,async()=>{
  fixtureOptions.collectionLatestRevision="rev-A";
  const browser=await target.launch(viewport);
  try{
   const page=await connectPage(browser);const errors=[];
   page.onEvent("Runtime.exceptionThrown",event=>errors.push(event.exceptionDetails?.exception?.description||event.exceptionDetails?.text));
   await page.send("Runtime.enable");await page.send("Page.enable");
   await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/topics/demo?tab=documents&entry=A&view=final`);
   await page.waitForExpression(()=>document.querySelector("#collection-body")?.textContent.includes("Complete independent body A."));
   assert.equal(await page.evaluate(()=>document.querySelectorAll(".collection-entry.active").length),1);
   if(viewport.name==="mobile"){
    await page.evaluate(()=>document.querySelector("#collection-toggle").click());
    assert.equal(await page.evaluate(()=>document.activeElement.id),"collection-filter");
    const escaped=await page.evaluate(()=>{document.querySelector(".collection-catalog").dispatchEvent(new KeyboardEvent("keydown",{key:"Escape",bubbles:true}));return {hidden:document.querySelector(".collection-catalog").hidden,focus:document.activeElement.id};});
    assert.deepEqual(escaped,{hidden:true,focus:"collection-toggle"});
    await page.evaluate(()=>document.querySelector("#collection-toggle").click());
   }
   await page.evaluate(()=>{const filter=document.querySelector("#collection-filter");filter.value="Design";filter.dispatchEvent(new Event("input",{bubbles:true}));document.querySelector("#collection-next").click();});
   await page.waitForExpression(()=>document.querySelector("#collection-body")?.textContent.includes("Complete independent body C."));
   assert.equal(await page.evaluate(()=>document.querySelector("#collection-filter").value),"Design");
   assert.match(await page.evaluate(()=>window.location.hash),/entry=C/);
   await page.evaluate(()=>document.querySelector("#collection-prev").click());
   await page.waitForExpression(()=>document.querySelector("#collection-body")?.textContent.includes("Complete independent body A."));
   await page.evaluate(()=>document.querySelector('.collection-entry[data-entry="B"]').click());
   await page.waitForExpression(()=>document.querySelector("#collection-body")?.textContent.includes("No finalized version"));
   await page.evaluate(()=>document.querySelector('#collection-controls a[href*="view=draft"]').click());
   await page.waitForExpression(()=>document.querySelector("#collection-body")?.textContent.includes("Complete independent body B."));
   assert.match(await page.evaluate(()=>document.querySelector(".collection-version").textContent),/Working version/);
   await page.evaluate(()=>document.querySelector("#collection-next").click());
   await page.waitForExpression(()=>document.querySelector("#collection-body")?.textContent.includes("Complete independent body A."));
   await page.evaluate(()=>document.querySelector('#collection-controls a[href*="view=final"]').click());
   await page.waitForExpression(()=>document.querySelector(".collection-version")?.textContent.includes("Finalized version"));
   // Exercise the actual TOC click, history and precise-link button.
   await page.evaluate(()=>{
    Object.defineProperty(navigator,"clipboard",{configurable:true,value:{writeText:async text=>{window.__copiedCollectionLink=text;}}});
    document.querySelector("#collection-copy").click();
   });
   const copied=await page.evaluate(()=>window.__copiedCollectionLink);
   assert.match(copied,/revision=rev-A/);
   await page.evaluate(()=>document.querySelector('.collection-toc a[href*="section=details"]').click());
   await page.waitForExpression(()=>new URLSearchParams(location.hash.split("?")[1]).get("section")==="details");
   assert.match(await page.evaluate(()=>window.location.hash),/revision=rev-A/);
   await page.waitForExpression(()=>{const r=document.querySelector("#details")?.getBoundingClientRect();return r&&r.top<innerHeight&&r.bottom>0;});
   await page.evaluate(()=>history.back());
   await page.waitForExpression(()=>!new URLSearchParams(location.hash.split("?")[1]).has("section"));
   await page.evaluate(()=>history.forward());
   await page.waitForExpression(()=>new URLSearchParams(location.hash.split("?")[1]).get("section")==="details");
   fixtureOptions.collectionLatestRevision="rev-A2";
   await page.evaluate(()=>{location.hash="#/topics/demo?tab=documents&entry=A&view=final";});
   await page.waitForExpression(()=>document.querySelector(".collection-version")?.textContent.includes("rev-A2"));
   await page.evaluate(()=>{location.hash=new URL(window.__copiedCollectionLink).hash;});
   await page.waitForExpression(()=>document.querySelector(".collection-version")?.textContent.includes("rev-A")&&!document.querySelector(".collection-version")?.textContent.includes("rev-A2"));
   await page.evaluate(()=>{document.querySelector("#details").dataset.obsolete="true";document.querySelector('.collection-toc a[href*="section=details"]').click();});
   await page.waitForExpression(()=>new URLSearchParams(location.hash.split("?")[1]).get("section")==="details"&&document.querySelector("#details")&&!document.querySelector("#details").dataset.obsolete);
   // A later old search response must not replace the newest query results.
   await page.evaluate(()=>{document.querySelector(".collection-search").open=true;const q=document.querySelector("#collection-search-query");q.value="old";document.querySelector("#collection-search-form").requestSubmit();q.value="new";document.querySelector("#collection-search-form").requestSubmit();});
   await page.waitForExpression(()=>document.querySelector("#collection-search-results")?.textContent.includes("Result new")&&performance.getEntriesByType("resource").some(e=>e.name.includes("q=old")&&e.responseEnd>0));
   assert.doesNotMatch(await page.evaluate(()=>document.querySelector("#collection-search-results").textContent),/Result old/);
   await page.waitForExpression(()=>document.querySelector("#details")?.textContent==="Details");
   await page.reload();
   await page.waitForExpression(()=>document.querySelector("#details")?.textContent==="Details");
   assert.match(await page.evaluate(()=>window.location.hash),/entry=A.*revision=rev-A.*section=details/);
   assert.deepEqual(errors,[]);
  }finally{await browser.close();}
 });
 }
});


test("capture research replies answer both turns and survive a browser reload", async (t) => {
 if (!chromePath) {t.skip("Chrome executable not found");return;}
 const server=await startFixtureServer({enrichEnabled:true,enrichDelayMs:100,answerFirst:true});
 t.after(()=>server.close());
 const baseURL=`http://127.0.0.1:${server.address().port}`;
 const browser=await browserTargets.find(item=>item.name==="chrome").launch(viewports()[0]);
 try {
  const page=await connectPage(browser);
  await page.send("Page.enable");
  await page.navigate(`${baseURL}/?lang=zh-CN#/capture`);
  await page.waitForExpression(()=>document.querySelector("#page-capture")?.classList.contains("active"));
  await waitForFixtureEventClient(baseURL);
  await page.evaluate(()=>{document.querySelector("#capture-composer-input").value="为我调研isa95模型";document.querySelector("#capture-composer").requestSubmit();});
  await page.waitForExpression(()=>document.querySelector("#capture-conversation")?.textContent.includes("ERP 下达生产订单"));
  await page.evaluate(()=>{document.querySelector("#capture-composer-input").value="还有什么内容吗";document.querySelector("#capture-composer").requestSubmit();});
  await page.waitForExpression(()=>document.querySelector("#capture-conversation")?.textContent.includes("能力说明能够完成什么"));
  const before=await page.evaluate(()=>document.querySelector("#capture-conversation").textContent);
  assert.match(before,/ERP 下达生产订单/);
  assert.doesNotMatch(before,/ARCHIVE_METADATA_ONLY/);
  assert.equal(before.split("能力说明能够完成什么").length-1,1);
  await page.reload();
  await page.waitForExpression(()=>document.querySelector("#capture-conversation")?.textContent.includes("能力说明能够完成什么"));
  const after=await page.evaluate(()=>document.querySelector("#capture-conversation").textContent);
  assert.match(after,/ERP 下达生产订单/);
  assert.doesNotMatch(after,/ARCHIVE_METADATA_ONLY/);
  assert.equal(after.split("能力说明能够完成什么").length-1,1);
 } finally {await browser.close();}
});

// Scripted element.click() also activates controls inside hidden ancestors.
// Use browser input and hit testing for archive controls that users must reach.
async function clickVisibleCaptureControl(page, selector) {
 const point=await page.evaluate(async (selector)=>{
  const node=document.querySelector(selector);
  if(!node) throw new Error(`Missing control: ${selector}`);
  node.scrollIntoView({block:"center",behavior:"instant"});
  await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
  const rect=node.getBoundingClientRect();
  const style=getComputedStyle(node);
  if(node.disabled || node.closest('[hidden], [aria-hidden="true"]') || rect.width<=0 || rect.height<=0 || style.visibility!=="visible") throw new Error(`Control is not available: ${selector}`);
  const x=rect.x+rect.width/2,y=rect.y+rect.height/2;
  const hit=document.elementFromPoint(x,y);
  if(!hit || !node.contains(hit)) throw new Error(`Control is covered: ${selector}`);
  return {x,y};
 },selector);
 await page.send("Input.dispatchMouseEvent",{type:"mousePressed",button:"left",clickCount:1,...point});
 await page.send("Input.dispatchMouseEvent",{type:"mouseReleased",button:"left",clickCount:1,...point});
}

test("Markdown files import intact and open in a complete desktop and mobile reader", async (t) => {
  if (!chromePath) { t.skip("Chrome executable not found"); return; }
  for (const viewport of viewports()) await t.test(viewport.name, async (t) => {
    const original = "\ufeff---\r\ntitle: Original metadata\r\ncustom: keep-all\r\n---\r\n# Imported heading\r\n\r\n" +
      "A complete preserved paragraph.\r\n\r\n".repeat(150) + "## LAST_SECTION\r\n\r\nTAIL_CONTENT\r\n<script>window.importExecuted=true</script>\r\n[attachment](./file.pdf)\r\n";
    const server = await startFixtureServer({ markdownImport: true, importSource: original });
    t.after(() => server.close());
    const browser = await launchChrome(viewport);
    try {
      const page = await connectPage(browser);
      await page.send("Page.enable");
      await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/notes`);
      await page.waitForExpression(() => window.__thoughtflowReady === true, 30000);
      await clickVisibleCaptureControl(page, ".tf-import-panel summary");
      await page.evaluate((source) => {
        const files = new DataTransfer();
        files.items.add(new File([source], "source.md", { type: "text/markdown" }));
        files.items.add(new File(["wrong file type"], "skip.txt", { type: "text/plain" }));
        const input = document.querySelector("#thought-import-files");
        input.files = files.files;
        input.dispatchEvent(new Event("change", { bubbles: true }));
      }, original);
      await clickVisibleCaptureControl(page, "#thought-import-start");
      await page.waitForExpression(() => document.querySelector("#thought-import-results")?.textContent.includes("Processed 2 of 2 files"));
      assert.equal(server.importRequests.length, 1);
      assert.match(server.importRequests[0].contentType, /^multipart\/form-data; boundary=/);
      assert.ok(server.importRequests[0].raw.includes(Buffer.from(original)), "browser changed original bytes");
      assert.match(await page.evaluate(() => document.querySelector("#thought-import-results").textContent), /skip.txt/);
      await page.waitForExpression(()=>!!document.querySelector('#thought-list [data-read-thought="imported-1"]'));
      await page.evaluate(()=>document.querySelector('#thought-list [data-read-thought="imported-1"]').closest("details").open=true);
      await clickVisibleCaptureControl(page, '#thought-list [data-read-thought="imported-1"]');
      await page.waitForExpression(() => document.querySelector("#thought-reader-content")?.textContent.includes("TAIL_CONTENT"));
      assert.equal(await page.evaluate(() => window.importExecuted), undefined);
      assert.equal(await page.evaluate(() => document.querySelector("#thought-reader-original").hidden), false);
      assert.match(await page.evaluate(() => document.querySelector("#thought-reader-notice").textContent), /not imported/);
      const tocIndex = await page.evaluate(() => Array.from(document.querySelectorAll(".tf-reader-toc-item")).findIndex(button => button.textContent === "LAST_SECTION"));
      assert.ok(tocIndex >= 0);
      await clickVisibleCaptureControl(page, `.tf-reader-toc-item:nth-child(${tocIndex + 1})`);
      assert.equal(await page.evaluate(() => {
        const body = document.querySelector("#thought-reader-content").getBoundingClientRect();
        const heading = Array.from(document.querySelectorAll("#thought-reader-content h2")).find(node => node.textContent === "LAST_SECTION").getBoundingClientRect();
        return heading.top >= body.top - 2 && heading.top < body.bottom;
      }), true);
      await clickVisibleCaptureControl(page, '[data-reader-view="information"]');
      assert.match(await page.evaluate(() => document.querySelector("#thought-reader-content").textContent), /markdown_import/);
      await clickVisibleCaptureControl(page, '[data-reader-view="source"]');
      await page.waitForExpression(() => document.querySelector("#thought-reader-content pre")?.textContent.includes("id: imported-1"));
      assert.match(await page.evaluate(() => document.querySelector("#thought-reader-content").textContent), /custom: keep-all/);
      // A late source response cannot replace the reading mode selected after it.
      await clickVisibleCaptureControl(page, '[data-reader-view="source"]');
      await clickVisibleCaptureControl(page, '[data-reader-view="reading"]');
      await new Promise(resolve => setTimeout(resolve, 350));
      assert.equal(await page.evaluate(() => !!document.querySelector("#thought-reader-content h1")), true);
      await clickVisibleCaptureControl(page, "#thought-reader-expand");
      assert.equal(await page.evaluate(() => Math.abs(document.querySelector("#thought-reader").getBoundingClientRect().width - window.innerWidth) < 3), true);
      await clickVisibleCaptureControl(page, "#thought-reader-close");
      assert.equal(await page.evaluate(() => document.querySelector("#thought-reader").open), false);
    } finally { await browser.close(); }
  });
});

test("capture archives through chat and restores its result without context or preview panels", async (t) => {
 if (!chromePath) { t.skip("Chrome executable not found"); return; }
 for (const viewport of viewports()) await t.test(viewport.name, async (t) => {
  const server = await startFixtureServer({captureAutomaticArchive:true}); t.after(()=>server.close());
  const browser = await browserTargets.find(target=>target.name==="chrome").launch(viewport);
  try {
   const page = await connectPage(browser); const errors=[];
   page.onEvent("Runtime.exceptionThrown",event=>errors.push(event.exceptionDetails?.text));
   await page.send("Runtime.enable"); await page.send("Page.enable");
   await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/capture`);
   await page.waitForExpression(()=>window.__thoughtflowReady===true,30000);
   await page.evaluate(()=>{document.querySelector("#capture-composer-input").value="ISA-95 discussion";});
   await clickVisibleCaptureControl(page,"#capture-composer-send");
   await page.waitForExpression(()=>document.querySelector("#capture-conversation")?.textContent.includes("ISA-95 discussion"));
   await waitForCaptureComposerIdle(page);
   await page.evaluate(()=>{document.querySelector("#capture-composer-input").value="/save";});
   await clickVisibleCaptureControl(page,"#capture-composer-send");
   const assertChatOnly = async () => {
    await page.waitForExpression(()=>!!document.querySelector('#capture-conversation [data-kind="archive_status"][data-thought-id="thought-capture"] a'));
    const ui=await page.evaluate(()=>({
     panels:document.querySelectorAll('#capture-workbench, #capture-context-panel, #capture-archive-preview, [data-kind="archive_preview"], [data-capture-parameter]').length,
     status:document.querySelector('#capture-conversation [data-kind="archive_status"]').textContent,
     href:document.querySelector('#capture-conversation [data-kind="archive_status"] a').getAttribute("href"),
    }));
    assert.equal(ui.panels,0); assert.match(ui.status,/Archived/); assert.equal(ui.href,"#/notes?id=thought-capture");
   };
   await assertChatOnly();
   await page.reload(); await page.waitForExpression(()=>window.__thoughtflowReady===true,30000);
   await clickVisibleCaptureControl(page,"#capture-sessions-toggle");
   await page.waitForExpression(()=>!!document.querySelector('.tf-sessions-open[data-session-id="browser-session"]'));
   await clickVisibleCaptureControl(page,'.tf-sessions-open[data-session-id="browser-session"]');
   await assertChatOnly();
   await clickVisibleCaptureControl(page,'#capture-conversation [data-kind="archive_status"] a');
   await page.waitForExpression(()=>document.querySelector("#page-thoughts")?.classList.contains("active") && document.querySelector("#thought-detail")?.textContent.includes("thought-capture"));
   assert.deepEqual(errors,[]);
  } finally { await browser.close(); }
 });
});

test("capture shows current context type failure without an old archive failure after reload", async (t) => {
 if (!chromePath) { t.skip("Chrome executable not found"); return; }
 for (const viewport of viewports()) await t.test(viewport.name, async t => {
  const currentError = "document_parameters values must be strings. Request ID: capture-current-request";
  const server = await startFixtureServer({captureSeed:{session_id:"browser-session",input_generation:14,
   messages:[{role:"user",text:"归档"},{role:"ai",text:currentError}],
   archive_operation:{id:"old-archive",state:"failed",input_generation:12,error:"OLD_PLANNER_ERROR"}}});
  t.after(()=>server.close());
  const browser=await browserTargets.find(target=>target.name==="chrome").launch(viewport);
  try {
   const page=await connectPage(browser);await page.send("Page.enable");
   await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/capture`);
   for (let round=0;round<2;round++) {
    if(round)await page.reload();
    await page.waitForExpression(()=>window.__thoughtflowReady===true,30000);
    await page.waitForExpression(()=>document.querySelector("#capture-conversation")?.textContent.includes("capture-current-request"));
    const ui=await page.evaluate(()=>({text:document.querySelector("#capture-conversation").textContent,status:document.querySelectorAll('[data-kind="archive_status"]').length}));
    assert.match(ui.text,/document_parameters/);assert.doesNotMatch(ui.text,/OLD_PLANNER_ERROR/);assert.equal(ui.status,0);
   }
   const persisted=await page.evaluate(async()=> (await (await fetch("/api/capture/sessions/browser-session")).json()).data);
   assert.equal(persisted.archive_operation.error,"OLD_PLANNER_ERROR");
   assert.equal(persisted.input_generation,14);
  } finally { await browser.close(); }
 });
});

test("capture JSON capability failures require a supporting Provider after reload", async (t) => {
 if (!chromePath) { t.skip("Chrome executable not found"); return; }
 for (const viewport of viewports()) await t.test(viewport.name, async (t) => {
  const error = "plan document set: thoughtflow.ai.conversion_unsupported: status 400; request_id=archive-json-required; feature=text.format; unsupported_features=text.format";
  const server = await startFixtureServer({captureSeed:{session_id:"browser-session",input_generation:14,
   messages:[{role:"user",text:"Archive the discussed design."}],
   archive_operation:{id:"archive",state:"failed",input_generation:14,error}}});
  t.after(()=>server.close());
  const browser=await browserTargets.find(target=>target.name==="chrome").launch(viewport);
  try {
   const page=await connectPage(browser);await page.send("Page.enable");
   await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/capture`);
   for (let round=0;round<2;round++) {
    if(round)await page.reload();
    await page.waitForExpression(()=>window.__thoughtflowReady===true,30000);
    await page.waitForExpression(()=>document.querySelector("#capture-conversation")?.textContent.includes("archive-json-required"));
    const text=await page.evaluate(()=>document.querySelector("#capture-conversation").textContent);
    assert.match(text,/Switch to a model and Provider that support it/);
    assert.doesNotMatch(text,/Ask to archive again to retry/);
    assert.match(text,/Archive the discussed design/);
   }
  } finally { await browser.close(); }
 });
});

test("backend archive events report saved or missing information through bubbles without browser generation", async (t) => {
 if (!chromePath) { t.skip("Chrome executable not found"); return; }
 for (const status of ["saved", "needs_input"]) await t.test(status, async (t) => {
  const server=await startFixtureServer({enrichEnabled:true,enrichDelayMs:800,answerFirst:true,captureBackgroundArchive:status}); t.after(()=>server.close());
  const browser=await browserTargets.find(target=>target.name==="chrome").launch(viewports()[0]);
  try {
   const page=await connectPage(browser); const writes=[];
   await page.send("Network.enable"); await page.send("Page.enable");
   page.onEvent("Network.requestWillBeSent",event=>{if(event.request.method!=="GET") writes.push(event.request.url);});
   await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/capture`);
   await page.waitForExpression(()=>window.__thoughtflowReady===true,30000);
   await waitForFixtureEventClient(`http://127.0.0.1:${server.address().port}`);
   await page.evaluate(()=>{document.querySelector("#capture-composer-input").value="将 ISA-95 的讨论归档";});
   await clickVisibleCaptureControl(page,"#capture-composer-send");
   await page.waitForExpression(()=>!!document.querySelector('#capture-conversation [data-kind="archive_status"]'));
   const ui=await page.evaluate(()=>({text:document.querySelector("#capture-conversation").textContent,previews:document.querySelectorAll('#capture-context-panel, #capture-archive-preview, [data-kind="archive_preview"]').length}));
   assert.equal(ui.previews,0); assert.doesNotMatch(ui.text,/INTERNAL_ARCHIVE_PREVIEW|ARCHIVE_METADATA_ONLY/);
   assert.match(ui.text,status==="saved"?/Archived/:/Essential information is missing/);
   assert.equal(writes.filter(url=>/\/(archive|parameters|intent)(?:[/?]|$)/.test(url)).length,0);
   if(status==="needs_input") {
    await page.reload();
    await page.waitForExpression(()=>document.querySelector('#capture-conversation [data-kind="archive_status"]')?.textContent.includes("Essential information is missing"));
   }
  } finally { await browser.close(); }
 });
});


test("document set reader pins version, follows logical links and restores browser history on desktop and mobile", async t => {
 if(!chromePath){t.skip("Chrome executable not found");return;}
 for(const viewport of viewports()) await t.test(viewport.name,async t=>{
  const revision=id=>({set_revision_id:id,set_revision_hash:`hash-${id}`,plan:{profile:{name:"Feature design set"},shared_design:{facts:[]}},validation:{semantic_status:"model_reviewed",issues:[]},members:[
   {member_key:"architecture",document_id:"set-architecture",contract:{title:"Architecture"},body:`# Architecture ${id}\n\n## Scope\n\nArchitecture ${id}.\n\n[Order](docset://demo/module:ORDER#scope)\n\n## Verification\n\nReview architecture.`},
   {member_key:"module:ORDER",document_id:"set-order",contract:{title:"Order module"},body:`# Order ${id}\n\n## Scope\n\nOrder module ${id}.\n\n[Architecture](docset://demo/architecture#scope)\n\n## Verification\n\nReview order.`}
  ]});
  const data={head:{generation:4,working_set_revision:"set-r-2",finalized_set_revision:"set-r-1",finalization:{delivery_level:"ready_for_use"}},revisions:[revision("set-r-2"),revision("set-r-1")]};
  data.revisions[0].members.push({member_key:"storage",document_id:"set-storage",contract:{title:"Storage"},body:"# Storage new-only\n\n## Scope\n\nStorage introduced in set-r-2."});
  const server=await startFixtureServer({collection:true,documentSet:data});t.after(()=>server.close());
  const browser=await launchChrome(viewport);
  try {
   const page=await connectPage(browser);await page.send("Page.enable");await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/topics/demo?tab=documents&set_revision=set-r-1&member=architecture`);
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Architecture set-r-1"),30000);
   if(viewport.name==="mobile")await clickVisibleCaptureControl(page,"[data-toc-toggle]");
   await clickVisibleCaptureControl(page,viewport.name==="mobile"?'dialog[open] a[href*="section=scope"]':'[data-library-toc] a[href*="section=scope"]');
   await page.waitForExpression(()=>location.hash.includes("section=scope")&&document.querySelector("[data-library-body]")?.dataset.section==="scope");
   assert.equal(await page.evaluate(()=>new URLSearchParams(location.hash.split("?")[1]).get("section")),"scope");
   await clickVisibleCaptureControl(page,'[data-library-body] a[href*="member=module%3AORDER"]');
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Order module set-r-1"));
   assert.match(await page.evaluate(()=>location.hash),/version=set-r-1/);
   await page.evaluate(()=>history.back());
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Architecture set-r-1"));
   await page.evaluate(()=>{const select=document.querySelector("[data-library-version]");select.value=[...select.options].find(o=>o.textContent.includes("set-r-2")).value;select.dispatchEvent(new Event("change",{bubbles:true}));});
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Architecture set-r-2"));
   if(viewport.name==="mobile")await clickVisibleCaptureControl(page,"[data-directory-toggle]");
   await clickVisibleCaptureControl(page,viewport.name==="mobile"?'dialog[open] a[href*="member=storage"]':'.library-members a[href*="member=storage"]');
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Storage new-only"));
   await page.evaluate(()=>{const select=document.querySelector("[data-library-version]");select.value=[...select.options].find(o=>o.textContent.includes("set-r-1")).value;select.dispatchEvent(new Event("change",{bubbles:true}));});
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Architecture set-r-1"));
   assert.doesNotMatch(await page.evaluate(()=>location.hash),/member=storage/);
   await page.evaluate(()=>history.back());
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Storage new-only"));
   await page.evaluate(()=>history.forward());
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Architecture set-r-1"));
   await page.evaluate(()=>{const select=document.querySelector("[data-library-version]");select.value=[...select.options].find(o=>o.textContent.includes("set-r-2")).value;select.dispatchEvent(new Event("change",{bubbles:true}));});
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Architecture set-r-2"));
   await clickVisibleCaptureControl(page,"[data-management]>summary");await page.waitForExpression(()=>!!document.querySelector("[data-set-search]"));
   await page.evaluate(()=>{const form=document.querySelector("[data-set-search]");form.elements.q.value="old";form.requestSubmit();form.elements.q.value="new";form.requestSubmit();});
   await page.waitForExpression(()=>document.querySelector("[data-set-results]")?.textContent.includes("NEW_RESULT"));
   await new Promise(resolve=>setTimeout(resolve,350));assert.doesNotMatch(await page.evaluate(()=>document.querySelector("[data-set-results]").textContent),/OLD_RESULT/);
   await page.evaluate(()=>window.__docsetBeforeReload=true);await page.reload();await page.waitForExpression(()=>window.__docsetBeforeReload===undefined&&document.querySelector("[data-library-body]")?.textContent.includes("Architecture set-r-2"),30000);
   assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth+1),true);
  }finally{await browser.close();}
 });
});


test("engineering handoff previews preserve source channels and invalidate stale confirmations",async t=>{
 if(!chromePath){t.skip("Chrome executable not found");return;}
 const handoff={requests:[]};const data={head:{generation:2,working_set_revision:"engineering-r",finalized_set_revision:"engineering-r",finalization:{delivery_level:"ready_for_use"}},revisions:[{set_revision_id:"engineering-r",plan:{profile:{name:"Engineering design",purpose:"engineering-design-v1"},shared_design:{facts:[]}},validation:{semantic_status:"model_reviewed",issues:[]},members:[{member_key:"architecture",document_id:"engineering-document",contract:{title:"Engineering architecture"},body:"# Architecture\n\n## Scope\n\nAuthenticated orders survive restart."}]}]};
 const server=await startFixtureServer({collection:true,documentSet:data,handoff});t.after(()=>server.close());const browser=await launchChrome(viewports()[0]);
 try{const page=await connectPage(browser);await page.send("Page.enable");await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/topics/demo?tab=documents&set_revision=engineering-r&member=architecture`);
 await page.waitForExpression(()=>!!document.querySelector("[data-management]>summary"));await clickVisibleCaptureControl(page,"[data-management]>summary");
 await page.waitForExpression(()=>!!document.querySelector("[data-set-handoff]"));await clickVisibleCaptureControl(page,"[data-set-handoff]");
 await page.waitForExpression(()=>document.querySelector("dialog [data-preview]")?.textContent.includes("PENDING_TEMPLATE"));assert.equal(handoff.requests.length,1);assert.deepEqual(handoff.requests[0].direct_acceptance,[]);assert.equal(handoff.requests[0].input_revision,undefined);
 assert.match(await page.evaluate(()=>document.querySelector("dialog [data-preview]").textContent),/design_resource/);
 await page.evaluate(()=>{const box=document.querySelector('dialog input[name="confirmed"]');box.checked=true;box.dispatchEvent(new Event("input",{bubbles:true}));const goal=document.querySelector('dialog textarea[name="goal"]');goal.value="Changed scoped goal";goal.dispatchEvent(new Event("input",{bubbles:true}));});
 assert.equal(await page.evaluate(()=>document.querySelector('dialog input[name="confirmed"]').checked),false);assert.equal(await page.evaluate(()=>document.querySelector('dialog [data-export]').disabled),true);
 await page.evaluate(()=>{const direct=document.querySelector('dialog textarea[name="direct"]');direct.value="Explicit current acceptance";direct.dispatchEvent(new Event("input",{bubbles:true}));document.querySelector("dialog form").requestSubmit();});
 await page.waitForExpression(()=>document.querySelector("dialog [data-preview]")?.textContent.includes("Explicit current acceptance"));assert.equal(handoff.requests[1].goal_text,"Changed scoped goal");assert.deepEqual(handoff.requests[1].direct_acceptance,[{text:"Explicit current acceptance"}]);
 await clickVisibleCaptureControl(page,"dialog [data-close]");await page.waitForExpression(()=>!document.querySelector("dialog[open]"));
 }finally{await browser.close();}
});


test("capture archive in conversation automatically opens an engineering set without a generation dialog", async t => {
 if(!chromePath){t.skip("Chrome executable not found");return;}
 for(const viewport of viewports()) await t.test(viewport.name,async t=>{
  const revision={set_revision_id:"auto-r-1",set_revision_hash:"auto-hash",plan:{profile:{name:"Engineering design and delivery"},shared_design:{facts:[]}},validation:{semantic_status:"model_reviewed",issues:[]},members:[
   {member_key:"architecture",document_id:"auto-architecture",contract:{title:"Order architecture"},body:"# Order architecture\n\n## Scope\n\nAuthenticate and atomically commit orders. Restart preserves committed data."},
   {member_key:"verification",document_id:"auto-verification",contract:{title:"Order verification"},body:"# Order verification\n\n## Scope\n\nVerify HTTP failures and recovery."}
  ]};
  const server=await startFixtureServer({enrichEnabled:true,enrichDelayMs:300,captureAutomaticSet:true,collection:true,documentSet:{head:{generation:1,working_set_revision:revision.set_revision_id},revisions:[revision]}});t.after(()=>server.close());
  const browser=await launchChrome(viewport);
  try {
   const page=await connectPage(browser),writes=[];
   await page.send("Network.enable");await page.send("Page.enable");
   page.onEvent("Network.requestWillBeSent",event=>{if(event.request.method!=="GET")writes.push(event.request.url);});
   await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/capture`);
   await page.waitForExpression(()=>window.__thoughtflowReady===true,30000);
   assert.equal(await page.evaluate(()=>document.querySelectorAll('#capture-generate-set, #page-capture [data-i18n="docset.tools"], #page-capture [data-i18n="docset.generate"]').length),0);
   await waitForFixtureEventClient(`http://127.0.0.1:${server.address().port}`);
   await page.evaluate(()=>{document.querySelector("#capture-composer-input").value="完成订单管理的软件功能设计并归档";});
   await clickVisibleCaptureControl(page,"#capture-composer-send");
   await page.waitForExpression(()=>!!document.querySelector('#capture-conversation [data-kind="document_set"] a[href*="version=auto-r-1"]'));
   assert.equal(await page.evaluate(()=>document.querySelectorAll("dialog[open]").length),0);
   assert.equal(writes.filter(url=>/document-set-(plans|runs|markdown-previews)/.test(url)).length,0);
   await page.reload();await page.waitForExpression(()=>window.__thoughtflowReady===true,30000);
   assert.equal(await page.evaluate(()=>document.querySelectorAll('#capture-generate-set, #page-capture [data-i18n="docset.tools"], #page-capture [data-i18n="docset.generate"]').length),0);
   await page.waitForExpression(()=>!!document.querySelector('#capture-conversation [data-kind="document_set"] a[href*="version=auto-r-1"]'));
   await clickVisibleCaptureControl(page,'#capture-conversation [data-kind="document_set"] a');
   await page.waitForExpression(()=>!!document.querySelector(".library-directory"));
   await clickVisibleCaptureControl(page,'.library-directory a[href*="member=architecture"]');
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Authenticate and atomically commit orders."));
   assert.match(await page.evaluate(()=>location.hash),/version=auto-r-1/);
  } finally {await browser.close();}
 });
});

test("Capture clarification consolidates diagnostic cascades on desktop and mobile after reload", async t=>{
 if(!chromePath){t.skip("Chrome executable not found");return;}
 for(const viewport of viewports())for(const structured of [false,true])await t.test(`${viewport.name}-${structured?"structured":"legacy"}`,async t=>{
  const questions=[{id:"scope",kind:"question",message:"请确认本次接口范围？",blocking:true},
   ...["fact-REQ","condition-has_interfaces","modules","gap-one","gap-two"].map(id=>({id,message:"INTERNAL_DIAGNOSTIC_CASCADE",blocking:true}))];
  const raw=questions.map(q=>q.message).join("\n");
  const op={id:"archive",state:"needs_input",input_generation:7,error:raw};
  const current={role:"ai",text:`归档需要补充以下内容：\n${raw}`};
  if(structured){op.clarification={run_id:"automatic-design-run",questions:[questions[0].message],diagnostic_count:5};current.archive_operation_id=op.id;current.text="PERSISTED_SUMMARY";}
  const run={run_id:"automatic-design-run",state:"needs_clarification",state_version:2,calls:[],members:[{member_key:"architecture",state:"queued"}],plan:{capture:{session_id:"browser-session"},profile:{name:"工程设计与交付成果集"},members:[],shared_design:{open_questions:questions}}};
  const server=await startFixtureServer({captureSeed:{session_id:"browser-session",input_generation:7,messages:[{role:"user",text:"请按讨论的范围归档。"},current],document_set_run_id:run.run_id,archive_operation:op},captureAutomaticSetRun:run});t.after(()=>server.close());
  const browser=await launchChrome(viewport);
  try{
   const page=await connectPage(browser);await page.send("Page.enable");
   await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=zh-CN#/capture`);
   for(let pass=0;pass<2;pass++){
    if(pass)await page.reload();
    await page.waitForExpression(()=>document.querySelector('#capture-conversation [data-kind="archive_clarification"]')?.textContent.includes("请确认本次接口范围？"),30000);
    const ui=await page.evaluate(()=>({text:document.querySelector("#capture-conversation").textContent,bubbles:document.querySelectorAll('[data-kind="archive_clarification"]').length,status:document.querySelectorAll('[data-kind="archive_status"], [data-kind="document_set"]').length,composer:!document.querySelector("#capture-composer-input").disabled}));
    assert.equal(ui.text.split("请确认本次接口范围？").length-1,1);
    assert.equal(ui.bubbles,1);assert.equal(ui.status,0,JSON.stringify(ui));assert.equal(ui.composer,true);
    assert.match(ui.text,/回复后将自动继续归档/);
    assert.doesNotMatch(ui.text,/INTERNAL_DIAGNOSTIC|PERSISTED_SUMMARY|queued|Confirm shared fact/);
   }
  }finally{await browser.close();}
 });
});

test("Capture reads archived design drafts and their Thoughts in Notes after reload on desktop and mobile",async t=>{
 if(!chromePath){t.skip("Chrome executable not found");return;}
 for(const viewport of viewports())await t.test(viewport.name,async t=>{
  const run={run_id:"automatic-design-run",state:"draft_saved",state_version:4,archive_unconfirmed_draft:true,archive_draft:{notes_ready:true,source_hash:"source-frozen",members:[
   {thought_id:"archived-design-1",member_key:"architecture",filename:"architecture.md",title:"架构设计草稿",body:"# 自动抽取的架构设计\n\n## 状态恢复\n\n保留执行记录和检查点；这是模型设计建议，尚未批准。\n\n## 验证\n\n需求项与整体目标分别检查。"},
   {thought_id:"archived-design-2",member_key:"archive-source",filename:"capture-original.md",title:"原始对话",body:"# 原始对话\n\n用户：根据 Workspace Profile 完成需求。\n\nAI：保留执行记录和检查点。"}
  ]},calls:[],members:[],plan:{set_id:"set-design",capture:{session_id:"browser-session"},members:[],shared_design:{open_questions:[{kind:"question",id:"scope",message:"MUST_NOT_ASK_AGAIN",blocking:true}]}}};
  const archivedDesignNotes=run.archive_draft.members.map(member=>({thought:{id:member.thought_id,user_title:member.title,path:`thoughts/${member.thought_id}.md`,capture_draft:true,design_draft:{set_id:"set-design",run_id:run.run_id,member_key:member.member_key}},content:{ai_notes:member.body},jobs:[],git_commits:[]}));
  const server=await startFixtureServer({archivedDesignNotes,captureSeed:{session_id:"browser-session",input_generation:9,messages:[{role:"user",text:"对上述设计文档进行归档"}],document_set_run_id:run.run_id,archive_operation:{id:"auto-archive",state:"document_set",input_generation:9}},captureAutomaticSetRun:run});t.after(()=>server.close());
  const browser=await launchChrome(viewport);
  try{
   const page=await connectPage(browser);await page.send("Page.enable");await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=zh-CN#/capture`);
   await page.waitForExpression(()=>!!document.querySelector('[data-set-draft-run="automatic-design-run"]'),30000);
   const text=await page.evaluate(()=>document.querySelector("#capture-conversation").textContent);assert.doesNotMatch(text,/MUST_NOT_ASK_AGAIN|queued/);
   await clickVisibleCaptureControl(page,'[data-set-draft-run="automatic-design-run"]');
   await page.waitForExpression(()=>!!document.querySelector(".library-directory"),30000);
   assert.equal(await page.evaluate(()=>document.querySelectorAll(".library-directory li").length),1);
   await clickVisibleCaptureControl(page,'.library-directory a');
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("需求项与整体目标分别检查"));
   await page.reload();await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("需求项与整体目标分别检查"));
   assert.match(await page.evaluate(()=>location.hash),/kind=archive.*version=automatic-design-run/);
   assert.equal(await page.evaluate(()=>document.querySelectorAll("#library-set-detail form").length),0);
   await page.evaluate(()=>location.hash="#/notes");
   await page.waitForExpression(()=>document.querySelectorAll(".library-card").length===1);
   const list=await page.evaluate(()=>document.querySelector("#thought-list").textContent);
   assert.match(list,/1 篇正文.*1 份来源/);assert.doesNotMatch(list,/后台.*queued/);
   await page.evaluate(()=>{const select=document.querySelector("[data-layout]");select.value="flat";select.dispatchEvent(new Event("change",{bubbles:true}));});
   await page.waitForExpression(()=>document.querySelector(".library-card h3")?.textContent.includes("架构设计草稿"));
   assert.equal(await page.evaluate(()=>document.querySelectorAll(".library-card").length),1);
   assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth+1),true);
  }finally{await browser.close();}
 });
});

test("saved-content library groups sets, keeps final default on failed update and persists topic version policy",async t=>{
 if(!chromePath){t.skip("Chrome executable not found");return;}
 for(const viewport of viewports())await t.test(viewport.name,async t=>{
  const revision=(id,count)=>({set_revision_id:id,plan:{profile:{name:"Order platform"},shared_design:{facts:[]}},validation:{semantic_status:"model_reviewed",issues:[]},members:Array.from({length:count},(_,i)=>({member_key:["architecture","verification","storage"][i],document_id:`member-${i}`,contract:{title:["Architecture","Verification","Storage"][i]},body:`# ${id} document ${i}\n\n## Scope\n\nFixed ${id} body.`}))});
  const data={head:{generation:4,working_set_revision:"working-2",finalized_set_revision:"final-1"},revisions:[revision("working-2",3),revision("final-1",2)]};
  const server=await startFixtureServer({collection:true,documentSet:data,libraryTaskState:"failed_terminal"});t.after(()=>server.close());
  const browser=await launchChrome(viewport);
  try{const page=await connectPage(browser);await page.send("Page.enable");await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/notes`);
   await page.waitForExpression(()=>document.querySelectorAll(".library-card").length===3);
   assert.equal(await page.evaluate(()=>document.querySelectorAll('[data-library-set="demo"]').length),1);
   assert.match(await page.evaluate(()=>document.querySelector('[data-library-set="demo"]').textContent),/2 documents.*0 sources/);
   await clickVisibleCaptureControl(page,'[data-library-set="demo"] h3 a');
   await page.waitForExpression(()=>document.querySelectorAll(".library-directory li").length===2);
   assert.match(await page.evaluate(()=>location.hash),/version=final-1/);
   assert.match(await page.evaluate(()=>document.querySelector("#library-set-detail").textContent),/Previously saved content remains readable/);
   await clickVisibleCaptureControl(page,'.library-directory a');
   await page.waitForExpression(()=>document.querySelector("[data-library-body]")?.textContent.includes("Fixed final-1 body"));
   await page.evaluate(()=>location.hash="#/topics/demo");
   await page.waitForExpression(()=>document.querySelector('[data-reference="demo"]')?.value==="latest_finalized");
   await page.evaluate(()=>{const p=document.querySelector('[data-reference="demo"]');p.value="pinned";const v=document.querySelector('[data-reference-version="demo"]');v.value=[...v.options].find(o=>o.textContent.includes("working-2")).value;});
   await page.evaluate(()=>document.querySelector('.workspace-reference-policy').open=true);
   await clickVisibleCaptureControl(page,'[data-reference-save="demo"]');
   await page.waitForExpression(()=>document.querySelector('[data-reference="demo"]')?.value==="pinned"&&document.querySelector("#topic-content-library .library-card")?.textContent.includes("3 documents"));
   await page.reload();await page.waitForExpression(()=>document.querySelector('[data-reference="demo"]')?.value==="pinned");
   assert.match(await page.evaluate(()=>document.querySelector('#topic-content-library .library-card h3 a').href),/version=working-2/);
   assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth+1),true);
   await page.evaluate(()=>location.hash="#/notes?set=demo&kind=revision&version=final-1&member=storage");
   await page.waitForExpression(()=>!!document.querySelector('#library-set-detail [role="alert"]'));
   assert.equal(await page.evaluate(()=>!!document.querySelector("[data-library-body]")),false);
   if(viewport.name==="mobile"){
    await clickVisibleCaptureControl(page,"#mobile-navigation");
    await clickVisibleCaptureControl(page,'dialog[open] [data-nav="notes"]');
    await page.waitForExpression(()=>!document.querySelector("dialog[open]")&&document.querySelectorAll("#thought-list .library-card").length===3);
   }
  }finally{await browser.close();}
 });
});

test("unified workspace routes, global search and fixed source picker survive refresh", async t => {
  if (!chromePath) { t.skip("Chrome executable not found"); return; }
  for (const viewport of viewports()) await t.test(viewport.name, async t => {
    const server=await startFixtureServer({documentSet:{head:{generation:1,working_set_revision:"fixed-working"},revisions:[{set_revision_id:"fixed-working",plan:{profile:{name:"Order design"}},members:["architecture","verification"].map(key=>({member_key:key,document_id:`doc-${key}`,contract:{title:key},body:`# ${key}\n\nFrozen design body.`}))}]}});
    t.after(()=>server.close());
    const browser=await launchChrome(viewport);
    try {
      const page=await connectPage(browser);await page.send("Page.enable");
      await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=en-US#/overview`);
      await page.waitForExpression(()=>window.__thoughtflowReady&&document.querySelectorAll("#workspace-home-content .library-card").length===3);
      assert.deepEqual(await page.evaluate(()=>[...document.querySelectorAll(".tf-sider .tf-menu [data-nav]")].map(a=>a.dataset.nav)),["overview","capture","notes","topics"]);
      assert.equal(await page.evaluate(()=>document.querySelector(".workspace-health").open),false);
      await page.evaluate(()=>document.dispatchEvent(new KeyboardEvent("keydown",{key:"k",ctrlKey:true,bubbles:true,cancelable:true})));
      assert.equal(await page.evaluate(()=>document.activeElement.id),"workspace-search-input");
      await page.evaluate(()=>{document.querySelector("#workspace-search-input").value="browser";document.querySelector("#workspace-search").requestSubmit();});
      await page.waitForExpression(()=>location.hash==="#/search?q=browser"&&document.querySelectorAll("#search-results .result-item").length===1);
      await page.evaluate(()=>location.hash="#/write?tab=sources");
      await page.waitForExpression(()=>document.querySelector("#page-compose").classList.contains("active"));
      await clickVisibleCaptureControl(page,"#workspace-pick-sources");
      await page.waitForExpression(()=>document.querySelectorAll("dialog[open] .workspace-source-option").length===3);
      await page.evaluate(()=>{const input=[...document.querySelectorAll("dialog[open] [data-source-select]")].find(input=>JSON.parse(input.value).set_id==="demo");input.checked=true;input.dispatchEvent(new Event("change"));});
      await page.evaluate(()=>{const buttons=[...document.querySelector(".workspace-source-picker[open]").querySelectorAll("button,input")].filter(node=>!node.disabled&&node.offsetParent!==null);buttons.at(-1).focus();});
      await page.send("Input.dispatchKeyEvent",{type:"keyDown",key:"Tab",code:"Tab",windowsVirtualKeyCode:9});
      await page.send("Input.dispatchKeyEvent",{type:"keyUp",key:"Tab",code:"Tab",windowsVirtualKeyCode:9});
      assert.equal(await page.evaluate(()=>document.activeElement.hasAttribute("data-close-picker")),true);
      await clickVisibleCaptureControl(page,"[data-picker-add]");
      await page.waitForExpression(()=>!document.querySelector(".workspace-source-picker[open]")&&document.querySelector("#compose-source-count-sources").dataset.n==="2");
      await page.reload();
      await page.waitForExpression(()=>window.__thoughtflowReady&&document.querySelector("#compose-source-count-sources").dataset.n==="2");
      assert.match(await page.evaluate(()=>document.querySelector("#compose-sources-list").textContent),/fixed-working/);
      await page.evaluate(()=>location.hash="#/settings/models");
      await page.waitForExpression(()=>document.querySelector("#tab-settings-drawer-models").classList.contains("active"));
      assert.match(await page.evaluate(()=>document.querySelector("#tab-settings-drawer-models").textContent),/configuration file.*restart/);
      await page.evaluate(()=>location.hash="#/capture");
      await page.waitForExpression(()=>document.querySelector("#page-capture").classList.contains("active"));
      assert.equal(await page.evaluate(()=>!!document.querySelector("#capture-session-context, #capture-document-set-tools")),false);
      assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth+2),true);
    } finally {await browser.close();}
  });
});

test("overview follows the approved results-and-attention layout at desktop, wide and mobile widths", async t => {
  if(!chromePath){t.skip("Chrome executable not found");return;}
  const options={captureSeed:{session_id:"overview-conversation",session_context:{candidate_title:"订单平台设计讨论"}},overviewArchivedSessions:["overview-conversation"],documentSet:{head:{generation:1,working_set_revision:"v1",finalized_set_revision:"v1"},revisions:[{set_revision_id:"v1",plan:{profile:{name:"订单平台设计"}},members:[{member_key:"architecture",document_id:"architecture-note",contract:{title:"总体架构"},body:"# 总体架构\n\n## Scope\n\nFixed design body."}]}]},overviewAttention:[{kind:"questions",set_id:"demo",title:"订单平台设计",question_count:3,selection:{kind:"revision",id:"v1"}},{kind:"task_failed",set_id:"unsaved",title:"归档失败的设计",session_id:"overview-conversation",run_id:"missing-attempt"}]};
  const server=await startFixtureServer(options);t.after(()=>server.close());
  const browser=await launchChrome({width:1280,height:900});
  try {
    const page=await connectPage(browser);await page.send("Page.enable");
    const viewportsList = [{name:"desktop",width:1280,height:900},{name:"wide",width:1920,height:1080},{name:"ultrawide",width:2560,height:1440},{name:"mobile",width:390,height:844}];
    for(let idx = 0; idx < viewportsList.length; idx++) {
      const viewport = viewportsList[idx];
      await page.send("Emulation.setDeviceMetricsOverride",{width:viewport.width,height:viewport.height,deviceScaleFactor:1,mobile:false});
      if (idx === 0) {
        await page.navigate(`http://127.0.0.1:${server.address().port}/?lang=zh-CN#/overview`);
      } else {
        await page.reload();
      }
      await page.waitForExpression(()=>window.__thoughtflowReady&&document.querySelectorAll("#workspace-home-content .library-card").length===3&&document.querySelectorAll(".workspace-session-row").length===1);
      const layout=await page.evaluate(()=>{
        const rect=s=>{const r=document.querySelector(s).getBoundingClientRect();return {left:r.left,right:r.right,top:r.top,bottom:r.bottom};};
        return {container:rect("#page-container"),frame:rect(".tf-main"),workspaceCard:!!document.querySelector(".workspace-sidebar-workspace"),reading:!!document.querySelector(".tf-sider .workspace-sidebar-recent"),main:rect(".workspace-home-main"),aside:rect(".workspace-home-aside"),recent:rect("#workspace-home-content"),sessions:rect(".workspace-conversations"),heading:document.querySelector("#page-dashboard h2").textContent,stats:document.querySelectorAll("#workspace-home-stats a.workspace-stat").length,attention:document.querySelector("#workspace-home-attention").textContent,session:document.querySelector(".workspace-session-row").textContent,health:document.querySelector(".workspace-health").open,overflow:document.documentElement.scrollWidth>innerWidth+1};
      });
      assert.ok(layout.container.left-layout.frame.left<=37,viewport.name+" excessive left gutter");
      assert.ok(layout.frame.right-layout.container.right<=37,viewport.name+" excessive right gutter");
      assert.equal(layout.workspaceCard,false);assert.equal(layout.reading,true);
      if(viewport.width>1100)assert.ok(layout.aside.right-layout.aside.left<=341,"aside must leave wide screens to main content");
      assert.equal(layout.heading,"从讨论到完整成果");assert.equal(layout.stats,4);assert.equal(layout.health,false);assert.equal(layout.overflow,false,viewport.name);
      assert.ok(layout.sessions.top>=layout.recent.bottom-1);assert.match(layout.attention,/3 项设计选择待决/);assert.match(layout.session,/已有归档成果/);
      if(viewport.name==="mobile")assert.ok(layout.aside.top>=layout.main.bottom-1);else assert.ok(layout.aside.left>=layout.main.right-1);
      if(process.env.THOUGHTFLOW_SCREENSHOT_DIR){fs.mkdirSync(process.env.THOUGHTFLOW_SCREENSHOT_DIR,{recursive:true});const screenshot=await page.send("Page.captureScreenshot",{format:"png",captureBeyondViewport:true});fs.writeFileSync(path.join(process.env.THOUGHTFLOW_SCREENSHOT_DIR,`overview-${viewport.name}.png`),Buffer.from(screenshot.data,"base64"));}
    }
    await clickVisibleCaptureControl(page,"#mobile-navigation");
    await page.waitForExpression(()=>!!document.querySelector(".workspace-navigation-drawer[open]"));
    assert.equal(await page.evaluate(()=>!!document.querySelector(".workspace-navigation-drawer .workspace-sidebar-recent")),true);
    await clickVisibleCaptureControl(page,".workspace-navigation-drawer [data-close-navigation]");
    await page.waitForExpression(()=>!document.querySelector(".workspace-navigation-drawer[open]"));
    assert.equal(await page.evaluate(()=>document.activeElement.id),"mobile-navigation");
    await clickVisibleCaptureControl(page,'#workspace-home-attention a');
    await page.waitForExpression(()=>location.hash.includes("version=v1"));
    assert.match(await page.evaluate(()=>location.hash),/set=demo&kind=revision&version=v1/);
    options.overviewError=true;
    await page.evaluate(() => { location.hash = "#/overview"; });
    await page.reload();
    await page.waitForExpression(()=>window.__thoughtflowReady&&document.querySelector("#workspace-home-content [role=alert]"));
    assert.equal(await page.evaluate(()=>document.querySelectorAll(".workspace-session-row").length),1);
    assert.equal(await page.evaluate(()=>document.querySelectorAll("#workspace-home-stats strong").length),0);
    options.overviewError=false;
    await clickVisibleCaptureControl(page,"#workspace-home-content [data-reload-home]");
    await page.waitForExpression(()=>document.querySelectorAll("#workspace-home-content .library-card").length===3);
  } finally {await browser.close();}
});
