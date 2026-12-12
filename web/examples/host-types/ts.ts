// inet-extension.ts — shared registration code, imported inside the database worker.
// The public worker entry point is browser-safe and can also be imported on Node.
import type { EnvironmentBuilder } from 'jed-ts/browser/worker';
import { INET_COMPONENT_ID, registerInet } from 'jed-ts/hostext/inet';

export function configure(builder: EnvironmentBuilder): void {
  // registerInet adds PostgreSQL's inet and cidr as HOST TYPES: each is a text input and output
  // registered on the EnvironmentBuilder, plus functions (masklen, network, ...), casts, operator
  // overloads (<< <<= >> >>= &&) and the inet_ops GiST operator class. It uses only the public
  // host-type API (registerType, registerFunction, registerCast, registerOperator,
  // registerGistOpclass), so it doubles as a template for your own types.
  registerInet(builder);
  // Support equality and inet_same_family in the type owner's component. Each leaf holds
  // the address body. A subtree keeps the common prefix of its addresses.
  builder.component(INET_COMPONENT_ID, (b) => {
    b.registerNamedGistOpclass('inet', {
      name: 'gateway_eq_ops',
      operators: [{ symbol: '=', right: 'inet' }],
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
// const db = await createMemoryDatabase({
//   extensionModule: new URL('./inet-extension.ts', import.meta.url).href
// });
// await db.run('CREATE TABLE route (id i32 PRIMARY KEY, net cidr NOT NULL, gateway inet)');
// await db.run(`INSERT INTO route VALUES
//   (1, '10.0.0.0/8', '10.0.0.1'),
//   (2, '10.1.0.0/16', '10.1.0.1'),
//   (3, '10.1.2.0/24', '10.1.2.1'),
//   (4, '0.0.0.0/0', '192.168.0.1')`);
//
// // inet_ops is the default. Select the equality class explicitly for gateway.
// await db.run('CREATE INDEX route_net ON route USING gist (net inet_ops)');
// await db.run('CREATE INDEX route_gateway ON route USING gist (gateway gateway_eq_ops)');
// await db.run('CREATE INDEX route_prefix ON route USING gist (masklen(net))');
//
// // For a table of destinations, probe route_net once per outer row with
// // SELECT d.addr, r.net FROM destinations d LEFT JOIN route r ON d.addr <<= r.net
// // The declared commutator lets the index on the right serve this predicate.

// // Longest-prefix match: the routes whose network contains the address, most specific first.
// // `net >>= $1` is a host operator; the index bounds the scan. A host value reads as its text.
// const routes = await db.all(
//   'SELECT net, gateway FROM route WHERE net >>= $1 ORDER BY masklen(net) DESC', '10.1.2.77');
// for (const r of routes) console.log(`${r.net} via ${r.gateway}`);
// // 10.1.2.0/24 via 10.1.2.1, 10.1.0.0/16 via 10.1.0.1, 10.0.0.0/8 via 10.0.0.1,
// // 0.0.0.0/0 via 192.168.0.1
// await db.close();
