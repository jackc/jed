import { openDatabase, EngineError, PrivilegeSet } from 'jed-ts';

const db = await openDatabase('tracker.jed');
try {
  // Serve untrusted queries through a SESSION granted ONLY read access: defaultPrivileges = {select}
  // (a read-only envelope) with DDL disabled. A session is a handle minted from the database that
  // shares its committed state. The engine enforces the envelope at name resolution — any write or
  // schema change resolves to 42501, with no in-database role catalog.
  const untrusted = await db.session({
    defaultPrivileges: PrivilegeSet.empty().with('select'),
    allowDdl: false
  });
  try {
    await untrusted.execute('SELECT title FROM issues'); // ok
    try {
      await untrusted.execute('DELETE FROM issues');
    } catch (e) {
      if (!(e instanceof EngineError) || e.code() !== '42501') throw e;
      console.log('denied'); // 42501 permission denied for table issues
    }
  } finally {
    await untrusted.close(); // release the session (and its reader pin)
  }
} finally {
  await db.close();
}
