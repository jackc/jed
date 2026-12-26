// Playwright config for the jed website's interactive-feature tests (the plan's "browser testing is
// first-class" contract). Like impl/ts, Playwright is a DEV-ONLY tool (CLAUDE.md §14): it drives
// headless Chromium against the BUILT static site — so the suite also catches
// prerender / base-path / worker-404 regressions, not just component behavior. Run with
// `npm run test:browser`, or `mise run e2e:web` (a `mise run ci` step); needs the Chromium binary
// (`mise run dev:browsers`; already in PLAYWRIGHT_BROWSERS_PATH in the devcontainer).

import { availableParallelism } from 'node:os';
import { defineConfig, devices } from '@playwright/test';

// This worktree's allocated preview port (port-tamer.toml -> .dev/ports.env), or the historical
// default when there is no allocation.
const PORT = Number(process.env.WEB_PREVIEW_PORT) || 4173;
// Exercise the production project prefix by default; BASE_PATH='' also supports root hosting.
const BASE = process.env.BASE_PATH ?? '/jed';

// The host's worker limit, if it sets one (scripts/lib/jobs.rb).
const JOBS = Number(process.env.JED_STEP_JOBS || process.env.JED_JOBS);

export default defineConfig({
  testDir: 'e2e',
  // Every test gets its own browser context, and Chromium partitions OPFS per context, so tests
  // never share files and can run in parallel, within a spec as well as across specs. A quarter of
  // the CPU threads (6 on a 24-thread machine) runs the suite in about a third of the serial time
  // (Dec 2026: ~25s vs ~85s); more gain little and add load while the rest of the gate runs.
  fullyParallel: true,
  workers: JOBS ? Math.min(JOBS, Math.max(1, Math.floor(availableParallelism() / 4))) : '25%',
  // Each live panel owns a database worker and autoruns independently. Pages with many examples
  // (the select page has 28, types 37) load and execute several workers concurrently, especially
  // expensive while the full gate is running. These bound how long a correct page may take;
  // a wrong answer still fails, just later. No retries: a flake stays visible. The test budget is
  // page load plus every assertion: under the full gate the indexes page (17 panels) once took ~60s
  // to load and show its first result, so the next assertion was cut off before its first poll
  // (Dec 2026); 120s leaves room for that while each assertion still has its own 20s bound.
  timeout: 120_000,
  expect: { timeout: 20_000 },
  use: { baseURL: `http://localhost:${PORT}${BASE}/` },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
  // Build (incl. the Pagefind index), then serve the `build/` artifact WHOLESALE via a tiny static
  // server (e2e/serve.mjs) — faithful to GitHub Pages, and unlike `vite preview` it serves the
  // post-build Pagefind files, so search is testable. Always build fresh so the tested artifact
  // belongs to this invocation and uses the requested base path.
  webServer: {
    command: `npm run build && PORT=${PORT} node e2e/serve.mjs`,
    env: { BASE_PATH: BASE, BASE },
    url: `http://localhost:${PORT}${BASE}/`,
    reuseExistingServer: false,
    timeout: 120_000
  }
});
