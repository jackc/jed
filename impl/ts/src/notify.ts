// Change notifications (spec/design/change-notifications.md): the post-commit hook's events, the
// per-handle queue that orders them, and their delivery with no session holding the writer gate.

// CommitEvent is one database's share of a commit, as the commit hook receives it
// (change-notifications.md §2).
export type CommitEvent = {
  // database is `main` or the attachment's name.
  database: string;
  // txid is the database's `txid` after the commit.
  txid: bigint;
  // tables are the tables and materialized views the commit changed, sorted by UTF-8 bytes (§2.1);
  // null for a commit another process made, whose table set this handle cannot know (§2.2).
  tables: string[] | null;
  // schemaChanged reports that the commit changed the database's catalog; true whenever tables is null.
  schemaChanged: boolean;
};

// CommitHook is the handle's commit hook (change-notifications.md §2). It runs on the call that
// delivers, with no session of this handle holding the writer gate, and may use the handle.
export type CommitHook = (event: CommitEvent) => void;

// PendingEvent is a local commit's event before its `txid` is known: the executor's commit computes
// it, the publication fills in the `txid`.
export type PendingEvent = {
  database: string;
  tables: string[];
  schemaChanged: boolean;
};

// Notifier is the handle's notification state (§4): the hook, the FIFO queue of events, the
// delivering flag, and per database the newest `txid` the hook has been (or will be) told of.
export class Notifier {
  private hook: CommitHook | null = null;
  private queue: CommitEvent[] = [];
  private delivering = false;
  private seen = new Map<string, bigint>();

  // on reports whether a hook is installed (the commit computes table sets only then).
  on(): boolean {
    return this.hook !== null;
  }

  // setHook installs, replaces or removes the hook. A new hook starts from current (each database's
  // committed `txid`); removing it discards the queue.
  setHook(hook: CommitHook | null, current: [string, bigint][]): void {
    this.queue = [];
    this.seen.clear();
    if (hook !== null) for (const [name, txid] of current) this.seen.set(name, txid);
    this.hook = hook;
  }

  // attached starts reporting an attached database from its `txid` at attach.
  attached(name: string, txid: bigint): void {
    if (!this.on()) return;
    this.seen.set(name, txid);
  }

  // detached stops reporting a detached database.
  detached(name: string): void {
    if (!this.on()) return;
    this.seen.delete(name);
  }

  // advanced records a commit the hook is not told of (the page-service maintenance commit) that
  // moved database to txid: no later begin reports it as another process's.
  advanced(database: string, txid: bigint): void {
    if (!this.on()) return;
    const seen = this.seen.get(database) ?? 0n;
    this.seen.set(database, txid > seen ? txid : seen);
  }

  // committed queues a local commit's events once it is durable, before its roots are visible (§4).
  // An event whose database was already observed at its `txid` (a page client's own commit a
  // concurrent read saw first) is dropped: the hook was told of it as an unknown-tables event.
  committed(events: [PendingEvent, bigint][]): void {
    if (this.hook === null || events.length === 0) return;
    for (const [event, txid] of events) {
      const seen = this.seen.get(event.database) ?? 0n;
      if (txid <= seen) {
        this.seen.set(event.database, seen);
        continue;
      }
      this.seen.set(event.database, txid);
      this.queue.push({
        database: event.database,
        txid,
        tables: event.tables,
        schemaChanged: event.schemaChanged,
      });
    }
  }

  // observed records that a begin pinned these databases at these `txid`s: it queues an
  // unknown-tables event for each one newer than the hook has been told of (another process's
  // commits, §2.2). pinned is main first, then the attachments in name (byte) order.
  observed(pinned: [string, bigint][]): void {
    if (this.hook === null) return;
    for (const [database, txid] of pinned) {
      const seen = this.seen.get(database);
      if (seen === undefined) {
        // First sight (an attachment is seeded when attached; this is a fallback): start from here.
        this.seen.set(database, txid);
        continue;
      }
      if (txid <= seen) continue;
      this.seen.set(database, txid);
      this.queue.push({ database, txid, tables: null, schemaChanged: true });
    }
  }

  // deliver runs the hook on the queued events, one at a time, unless a delivery is already in
  // progress (a hook that commits: the running delivery delivers its events after the hook returns).
  // A hook that throws propagates out of here; the events after it stay queued.
  deliver(): void {
    if (this.hook === null || this.delivering || this.queue.length === 0) return;
    this.delivering = true;
    try {
      for (;;) {
        const hook = this.hook;
        const event = this.queue.shift();
        if (hook === null || event === undefined) {
          this.queue = [];
          return;
        }
        hook(event);
      }
    } finally {
      this.delivering = false;
    }
  }
}
