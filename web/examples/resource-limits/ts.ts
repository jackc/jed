import { createDatabase, EngineError } from 'jed-ts';

const db = await createDatabase('app.jed');

try {
  // SELECT DISTINCT tag FROM events ORDER BY tag checks every tag for duplicates.
  // Only unique tags incur a sort charge when a sort is needed.
  // Serve untrusted queries through a session with independent work and memory limits:
  //   maxCost         — a per-STATEMENT ceiling: one runaway query aborts 54P01.
  //   lifetimeMaxCost — a per-SESSION budget: the session's cumulative cost is capped, so a flood of
  //                     cheap queries can't burn unbounded CPU. It aborts 54P02.
  const untrusted = await db.session({
    maxCost: 10000n,
    lifetimeMaxCost: 3n,
    maxScalarBytes: 8n * 1024n * 1024n, // covered scalar allocations; not total heap
    maxQueryMemoryBytes: 64n * 1024n * 1024n // rows and scratch, including GiST edit paths (54P05)
  });
  try {
    // The inner and outer SELECT each produce one row. Both meters count two units.
    await untrusted.execute('SELECT v FROM (SELECT 1 AS v) d');
    console.log('spent:', await untrusted.lifetimeCost()); // 2n

    // The next statement reaches the budget and aborts with 54P02. Its
    // partial cost still counts, so the session is now spent.
    try {
      await untrusted.execute('SELECT 1');
    } catch (e) {
      if (!(e instanceof EngineError) || e.code() !== '54P02') throw e;
      console.log('denied:', e.code()); // 54P02
    }
    console.log('spent:', await untrusted.lifetimeCost()); // 3n — the budget

    // Once spent, every further statement is rejected at admission — the session is done.
    try {
      await untrusted.execute('SELECT 1');
    } catch (e) {
      if (!(e instanceof EngineError) || e.code() !== '54P02') throw e;
      console.log('admission:', e.code()); // 54P02
    }
  } finally {
    await untrusted.close();
  }
} finally {
  await db.close();
}
