import type { Topic } from './model.ts';

const group = 'Transactions';

export const transactions: Record<string, Topic> = {
  begin: {
    group,
    title: 'BEGIN',
    aliases: ['START TRANSACTION'],
    summary: 'Start a transaction so several statements share one snapshot and finish together.',
    syntax: `BEGIN [ WORK | TRANSACTION ] [ READ WRITE | READ ONLY ]
START TRANSACTION [ READ WRITE | READ ONLY ]`,
    parameters: {
      'READ WRITE':
        'The default takes the single writer slot. Changes remain private until commit.',
      'READ ONLY':
        'Read a stable snapshot without taking the writer slot. A write fails with 25006.',
      'WORK, TRANSACTION': 'Optional after BEGIN. START always requires TRANSACTION.'
    },
    result:
      'No rows. Send subsequent statements through the same session until COMMIT or ROLLBACK. Outside an explicit transaction each successful statement commits automatically.',
    example: `BEGIN READ ONLY;
SELECT count(*) AS open_count FROM issues WHERE status = 1;
SELECT id, title FROM issues WHERE status = 1 ORDER BY id;
COMMIT;`,
    difference:
      'Starting a second transaction on the same session raises 25001 and leaves the first open. Use SAVEPOINT for a partial rollback. There is no choice of isolation level.',
    see: ['commit', 'rollback', 'savepoint']
  },
  commit: {
    group,
    title: 'COMMIT',
    aliases: ['END'],
    summary: 'Publish all changes made by a successful transaction together.',
    syntax: '{ COMMIT | END } [ WORK | TRANSACTION ]',
    parameters: {
      END: 'An alias for COMMIT.',
      'WORK, TRANSACTION': 'Either word can follow the command without changing its effect.'
    },
    result:
      'No rows. Ends the transaction and releases all savepoints. If a statement failed and you did not recover, COMMIT rolls back the entire transaction. With no transaction open it does nothing.',
    example: `BEGIN;
UPDATE issues SET priority = 2 WHERE id = 1;
INSERT INTO assignments VALUES (1, 17);
COMMIT;
SELECT i.title, i.priority, p.display_name
FROM issues i JOIN assignments a ON i.id = a.issue_id
JOIN people p ON a.person_id = p.id
WHERE i.id = 1 ORDER BY p.id;`,
    see: ['begin', 'rollback', 'release-savepoint']
  },
  rollback: {
    group,
    title: 'ROLLBACK',
    summary: 'Discard all changes in the current transaction and return to autocommit.',
    syntax: 'ROLLBACK [ WORK | TRANSACTION ]',
    parameters: {
      'WORK, TRANSACTION':
        'These optional words have the same meaning. To undo only part of the transaction, use ROLLBACK TO SAVEPOINT.'
    },
    result:
      'No rows. Clears a failed transaction and releases all its savepoints. With no transaction open it does nothing.',
    example: `BEGIN;
UPDATE issues SET status = 0 WHERE project_id = 2;
SELECT count(*) AS open_now FROM issues WHERE project_id = 2 AND status = 1;
ROLLBACK;
SELECT count(*) AS restored FROM issues WHERE project_id = 2 AND status = 1;`,
    difference:
      'Sequence advances are transactional. A value returned by nextval can be issued again after rollback.',
    see: ['begin', 'commit', 'rollback-to-savepoint', 'create-sequence']
  },
  savepoint: {
    group,
    title: 'SAVEPOINT',
    summary: 'Give a point in an open transaction a name so you can return to it later.',
    syntax: 'SAVEPOINT name',
    parameters: {
      name: 'An identifier local to this transaction. Reusing a name temporarily hides the older savepoint. Releasing the newer one makes the older one accessible again.'
    },
    result:
      'No rows. The transaction continues. Outside a transaction the command raises 25P01. In a failed transaction it raises 25P02.',
    example: `BEGIN;
UPDATE issues SET priority = 2 WHERE id = 1;
SAVEPOINT before_assignment;
INSERT INTO assignments VALUES (1, 17);
ROLLBACK TO before_assignment;
COMMIT;
SELECT i.id, i.priority, a.person_id
FROM issues i LEFT JOIN assignments a ON i.id = a.issue_id
WHERE i.id = 1;`,
    see: ['begin', 'rollback-to-savepoint', 'release-savepoint']
  },
  'release-savepoint': {
    group,
    title: 'RELEASE SAVEPOINT',
    aliases: ['RELEASE'],
    summary: 'Forget a savepoint and any later savepoints while keeping the changes.',
    syntax: 'RELEASE [ SAVEPOINT ] name',
    parameters: {
      name: 'Choose the most recent savepoint of this name. An unknown name raises 3B001.'
    },
    result:
      'No rows. The changes are still pending. An earlier savepoint or a full ROLLBACK can still undo them. Outside a transaction the command raises 25P01. After a statement error, recover before releasing a savepoint.',
    example: `BEGIN;
SAVEPOINT review;
UPDATE issues SET priority = 3 WHERE id = 8;
RELEASE SAVEPOINT review;
SELECT priority FROM issues WHERE id = 8;
ROLLBACK;
SELECT priority FROM issues WHERE id = 8;`,
    see: ['savepoint', 'rollback-to-savepoint', 'commit']
  },
  'rollback-to-savepoint': {
    group,
    title: 'ROLLBACK TO SAVEPOINT',
    aliases: ['ROLLBACK TO'],
    summary: 'Undo changes since a savepoint and keep the transaction open.',
    syntax: 'ROLLBACK [ WORK | TRANSACTION ] TO [ SAVEPOINT ] name',
    parameters: {
      name: 'Return to the most recent savepoint of this name. It remains available for reuse. Any later savepoints disappear. An unknown name raises 3B001.'
    },
    result:
      'No rows. A successful rollback to a savepoint also clears the failed state, so you can continue after an error. Outside a transaction the command raises 25P01.',
    example: `BEGIN;
SAVEPOINT try_title;
UPDATE issues SET title = 'Draft' WHERE id = 1;
ROLLBACK TO SAVEPOINT try_title;
UPDATE issues SET title = 'Explain dashboard refresh' WHERE id = 1;
COMMIT;
SELECT title FROM issues WHERE id = 1;`,
    difference:
      'Returning to a savepoint restores sequence counters as well as row and schema changes.',
    see: ['savepoint', 'release-savepoint', 'rollback']
  }
};
