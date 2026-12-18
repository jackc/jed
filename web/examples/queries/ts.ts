import { openDatabase, render } from 'jed-ts';

const db = await openDatabase('app.jed');
try {
  // Bind the same arguments to $1, $2, $3 for both calls. EXPLAIN leaves the table unchanged.
  const insert = 'INSERT INTO account (id, name, balance) VALUES ($1, $2, $3)';
  const args = [1, 'Ada', 100];
  const plan = await db.get(`EXPLAIN ${insert}`, ...args);
  console.log(plan?.node); // Insert account

  const { changes } = await db.run(insert, ...args);
  console.log(`inserted ${changes} row`);

  const row = await db.get('SELECT balance FROM account WHERE id = $1', 1);
  console.log(`balance = ${row?.balance}`);

  // A finite outer window can stop a single-use inline scan early.
  const sample = await db.get(
    'WITH a AS (SELECT name, balance FROM account) SELECT name FROM a WHERE balance > 0 LIMIT 1'
  );
  console.log('an account with a positive balance:', sample?.name);

  // Count positive balances among the first ten accounts by id.
  const firstTen = await db.get(
    'SELECT count(*) FROM (SELECT balance FROM account ORDER BY id LIMIT 10) a WHERE balance > 0'
  );
  console.log('positive balances in the first ten accounts', firstTen?.count);

  // Filter the first ten accounts, then group the survivors by name.
  const grouped = await db.all(
    'WITH sample AS (SELECT name, balance FROM account ORDER BY id LIMIT 10), positive AS (SELECT name FROM sample WHERE balance > 0) SELECT name, count(*) AS n FROM positive GROUP BY name ORDER BY name'
  );
  for (const row of grouped) console.log(row.name, row.n);

  // A LEFT JOIN keeps requests for unknown IDs. Count those with no match.
  const unmatched = `SELECT count(*) AS missing
FROM (VALUES ($1::i32), ($2::i32)) AS requested(id)
LEFT JOIN account AS a ON a.id = requested.id
WHERE a.id IS NULL`;
  const counts = await db.get(unmatched, 1, 2);
  console.log(`missing accounts = ${counts?.missing}`);

  // Collect one ordered column as an array and read its SQL text form.
  const ids = await db.get(
    'SELECT ARRAY(SELECT id FROM account WHERE balance > 0 ORDER BY id)::text AS ids'
  );
  console.log(`positive balances: ${ids?.ids}`);

  // Preparation lives in the worker. get/all/run accept native JS parameters;
  // query accepts typed Value[] and yields typed rows through async iteration.
  const stmt = await db.prepare('SELECT id, name FROM account ORDER BY id');
  try {
    for await (const acct of await stmt.query()) {
      console.log(`${render(acct[0])}: ${render(acct[1])}`);
    }
  } finally {
    await stmt.close();
  }
} finally {
  await db.close();
}
