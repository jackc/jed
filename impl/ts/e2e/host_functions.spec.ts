import { expect, test } from "@playwright/test";

// opfs.spec.ts explains this budget: the demo outlasts expect's 5 s default on a busy machine.
const DEMO_READY_MS = 30_000;

test.beforeEach(async ({ page }) => {
  await page.goto("/");
  // The demo owns a worker during its initial OPFS write/read. Let it close before quota probes.
  await expect(page.locator("#out")).toContainText("read back", { timeout: DEMO_READY_MS });
});

test("public custom workers await registration and isolate function state", async ({ page }) => {
  const result = await page.evaluate(() => window.jedHostFunctions.isolatedFunctionsScenario());
  expect(result).toEqual({
    exact: "9007199254741034",
    bindings: ["42", "1", "-1", "1"],
    counters: ["1", "2", "1"],
    strict: null,
  });
});

test("custom workers register host functions when creating and reopening OPFS", async ({
  page,
}) => {
  const result = await page.evaluate(() =>
    window.jedHostFunctions.persistentFunctionsScenario("host-functions.jed"),
  );
  expect(result).toEqual({ persisted: "42", registeredAgain: "83" });
});

test("failed async configuration preserves storage and releases the worker and quota", async ({
  page,
}) => {
  const result = await page.evaluate(() =>
    window.jedHostFunctions.failedConfigurationScenario("host-config-failure.jed"),
  );
  expect(result).toEqual({
    code: "WORKER_FAILED",
    message: "application configuration failed",
    terminations: 1,
    recovered: "48",
  });
});

test("worker factories release failed reservations and transfer exclusive lifetime ownership", async ({
  page,
}) => {
  const result = await page.evaluate(() => window.jedHostFunctions.workerOwnershipScenario());
  expect(result).toEqual({
    preservedError: true,
    reused: "PROTOCOL",
    reusedClosed: "PROTOCOL",
    alive: "1",
    terminations: 1,
  });
});

test("worker factories accept dedicated workers from another same-origin realm", async ({
  page,
}) => {
  const result = await page.evaluate(() => window.jedHostFunctions.crossRealmWorkerScenario());
  expect(result).toEqual({ foreignRealm: true, value: "42" });
});

test("fresh same-origin realms start dedicated workers immediately", async ({ browser, page }) => {
  // Sixteen pages starting cross-realm workers at once load the browser enough that, without the
  // scenario's readiness wait, every run loses some workers (20 of 20 measured runs did). Each extra
  // page gets its own context so the demos' OPFS files do not collide.
  // The burst is load by design (800 realms, 1600 worker starts through one dev server), so its
  // wall time scales with how busy the machine is: about 8 s idle, 12 s with every core busy, and
  // 18 s at four busy loops per core beside e2e:web's Chromium. In the ci gate, which runs every step
  // at once, it once passed Playwright's default 30 s. It checks that no worker is lost, not speed.
  test.setTimeout(120_000);
  const { baseURL } = test.info().project.use;
  const contexts = await Promise.all(
    Array.from({ length: 15 }, () => browser.newContext({ baseURL })),
  );
  try {
    const others = await Promise.all(contexts.map((context) => context.newPage()));
    await Promise.all(others.map((other) => other.goto("/")));
    const failed = await Promise.all(
      [page, ...others].map((each) =>
        each.evaluate(() => window.jedHostFunctions.foreignRealmBurstScenario(50)),
      ),
    );
    expect(failed).toEqual(failed.map(() => 0));
  } finally {
    await Promise.all(contexts.map((context) => context.close()));
  }
});
