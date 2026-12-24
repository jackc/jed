// inet-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import { arrayValue, float64Value, type EnvironmentBuilder } from 'jed-ts/browser/worker';
import { INET_COMPONENT_ID, registerInet } from 'jed-ts/hostext/inet';

// This illustrative distance counts mismatched bytes in the encoded addresses.
// Only the known prefix can contribute to a subtree's lower bound.
function prefixDifferences(prefix: Uint8Array, query: Uint8Array): number {
  let n = 0;
  for (let i = 0; i < prefix.length; i++) {
    if (i >= query.length || prefix[i] !== query[i]) n++;
  }
  return n;
}

export function configure(builder: EnvironmentBuilder): void {
  // registerInet adds PostgreSQL's inet and cidr as HOST TYPES: each is a text input and output
  // registered on the EnvironmentBuilder, plus functions (masklen, network, ...), casts, operator
  // overloads (<< <<= >> >>= &&) and the inet_ops GiST operator class. It uses only the public
  // host-type API (registerType, registerFunction, registerCast, registerOperator,
  // registerGistOpclass), so it doubles as a template for your own types.
  registerInet(builder);
  // Register distance, equality and inet_same_family in the type owner's component.
  // Each leaf holds the address body. A subtree keeps the common prefix of its addresses.
  builder.component(INET_COMPONENT_ID, (b) => {
    b.registerOperator({
      symbol: '~',
      function: 'inet_same_family',
      left: 'inet',
      right: 'inet',
      commutator: '~'
    });
    // Keep addresses in the gateway's family. The first byte identifies IPv4 or IPv6.
    b.registerFunction({
      name: 'gateway_peers',
      argTypes: ['inet', 'inet[]'],
      result: 'inet[]',
      volatility: 'immutable',
      kernel(_, [gateway, candidates]) {
        if (gateway?.kind !== 'host' || !gateway.body || candidates?.kind !== 'array') {
          throw new Error('expected an inet and an inet[]');
        }
        const family = gateway.body[0];
        return arrayValue(
          candidates.elements.filter((addr) => addr.kind === 'host' && addr.body?.[0] === family)
        );
      }
    });
    b.registerOperator({
      symbol: '->',
      function: 'gateway_peers',
      left: 'inet',
      right: 'inet[]'
    });
    b.registerFunction({
      name: 'gateway_distance',
      argTypes: ['inet', 'inet'],
      result: 'f64',
      strict: true,
      volatility: 'immutable',
      traps: false,
      kernel(_, args) {
        // Strict inet arguments always have encoded bodies.
        const a = (args[0] as { body: Uint8Array }).body;
        const q = (args[1] as { body: Uint8Array }).body;
        return float64Value(prefixDifferences(a, q) + Math.max(0, q.length - a.length));
      }
    });
    b.registerOperator({
      symbol: '<->',
      function: 'gateway_distance',
      left: 'inet',
      right: 'inet',
      commutator: '<->'
    });
    b.registerNamedGistOpclass('inet', {
      name: 'gateway_eq_ops',
      operators: [{ symbol: '=', right: 'inet' }],
      ordering: [
        {
          symbol: '<->',
          right: 'inet',
          prepare(query) {
            if (query.kind !== 'host' || !query.body) return null;
            const q = query.body;
            return (bound) => prefixDifferences(bound, q);
          }
        }
      ],
      predicateBounds: [
        {
          name: 'inet_same_family',
          args: ['inet', 'inet'],
          indexedArgs: [0, 1],
          prepare(_, [query]) {
            if (query?.kind !== 'host' || !query.body) return null;
            const family = query.body[0];
            return (bound) => bound.length === 0 || bound[0] === family;
          }
        }
      ],
      // Merging a prefix with any address below it keeps that prefix.
      canonicalUnion: true,
      union(a, b) {
        let i = 0;
        while (i < a.length && i < b.length && a[i] === b[i]) i++;
        return a.slice(0, i);
      },
      consistent(bound, _, query) {
        if (query.kind !== 'host' || !query.body) return false;
        const body = query.body;
        return bound.every((byte, i) => body[i] === byte);
      }
    });
  });
}

// In a separate Node application module:
// import { readFile } from 'node:fs/promises';
// import { createMemoryDatabase } from 'jed-ts';
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./inet-extension.ts', import.meta.url).href
// });
// await db.executeScript(await readFile('issue-tracker.sql', 'utf8'));
// await db.run('CREATE TABLE team_route (id i64 PRIMARY KEY REFERENCES teams(id), net cidr NOT NULL, gateway inet)');
// await db.run(`INSERT INTO team_route VALUES
//   (1, '10.0.0.0/8', '10.0.0.1'),
//   (2, '10.1.0.0/16', '10.1.0.1'),
//   (3, '10.1.2.0/24', '10.1.2.1'),
//   (4, '0.0.0.0/0', '192.168.0.1')`);
//
// // inet_ops is the default. Select the equality class explicitly for gateway.
// await db.run('CREATE INDEX route_net ON team_route USING gist (net inet_ops)');
// await db.run('CREATE INDEX route_gateway ON team_route USING gist (gateway gateway_eq_ops)');
// await db.run('CREATE INDEX route_prefix ON team_route USING gist (masklen(net))');
//
// // A clean report can still list indexes that the host could not check.
// const report = await db.integrityCheck('main');
// if (!report.ok || report.skipped.length) throw new Error(JSON.stringify(report));
//
// // The -> result is an inet[] so we can take the first matching address.
// const row = await db.get(
//   "SELECT host((gateway -> '{::1,NULL,10.1.0.1}'::inet[])[1]) AS peer FROM team_route WHERE id = 1"
// );
// console.log(row.peer); // 10.1.0.1
//
// // GiST checks the exact distance before returning the nearest gateway.
// const nearest = await db.all("SELECT id FROM team_route ORDER BY gateway <-> '10.1.0.1'::inet, id LIMIT 1");
// console.log(nearest[0].id); // 2n
//
// // For a table of destinations, probe route_net once per outer row with
// // SELECT d.addr, r.net FROM destinations d LEFT JOIN team_route r ON d.addr <<= r.net
// // The declared commutator lets the index on the right serve this predicate.

// // Longest-prefix match: the routes whose network contains the address, most specific first.
// // `net >>= $1` is a host operator; the index bounds the scan. A host value reads as its text.
// const routes = await db.all(
//   'SELECT net, gateway FROM team_route WHERE net >>= $1 ORDER BY masklen(net) DESC', '10.1.2.77');
// for (const r of routes) console.log(`${r.net} via ${r.gateway}`);
// // 10.1.2.0/24 via 10.1.2.1, 10.1.0.0/16 via 10.1.0.1, 10.0.0.0/8 via 10.0.0.1,
// // 0.0.0.0/0 via 192.168.0.1
// await db.close();
