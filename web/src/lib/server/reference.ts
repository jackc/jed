// Imported only by prerendered server loads. Individual pages receive their own
// entry and short links, never the other examples or the text of the grammar.
import grammar from '../../../../spec/grammar/grammar.ebnf?raw';
import mapping from '../../../../spec/grammar/reference.toml?raw';
import { parseSpecToml } from '../../../plugins/toml-lite.ts';
import { DOCS_NAV } from '../content/docs-nav.ts';
import type { Topic } from '../content/reference/model.ts';
import { topics } from '../content/reference/catalog.ts';
export { topics };

const bySlug = new Map(topics.map((t) => [t.slug, t]));
if (bySlug.size !== topics.length) throw new Error('Duplicate SQL topic slug');

export function link(slug: string) {
  if (slug === 'lexical')
    return { title: 'Unicode escapes', href: '/docs/reference/lexical/#strings' };
  const topic = bySlug.get(slug);
  if (!topic) throw new Error('Unknown SQL reference topic: ' + slug);
  return { title: topic.title, href: topic.href };
}

export const guides = DOCS_NAV.flatMap((section) => section.links).filter((item) =>
  item.href.startsWith('/docs/sql/')
);
export function guide(topic: Topic) {
  if (!topic.guide) return;
  const item = guides.find((item) => item.href === '/docs/sql/' + topic.guide + '/');
  if (!item) throw new Error('Unknown SQL guide: ' + topic.guide);
  return item;
}

export function compare(a: string, b: string) {
  const x = a.toUpperCase(),
    y = b.toUpperCase();
  return x < y ? -1 : x > y ? 1 : 0;
}

function coverage() {
  const { top, tables } = parseSpecToml(mapping);
  const source = grammar.replace(/\/\*[\s\S]*?\*\//g, '');
  const entry = source.match(/^sql_statement\s*::=([\s\S]*?)(?=^\w+\s*::=)/m);
  if (!entry) throw new Error('Missing sql_statement production');
  const commands = new Set<string>();
  for (const raw of entry[1]!.split('|')) {
    const rule = raw.trim();
    const targets = (top[rule] as string[] | undefined) ?? [rule.replaceAll('_', '-')];
    for (const slug of targets) {
      if (bySlug.get(slug)?.section !== 'statements')
        throw new Error('Missing statement page for ' + rule + ': ' + slug);
      commands.add(slug);
    }
  }

  const words = new Map<string, Set<string>>();
  function add(word: string, slug: string) {
    if (!words.has(word)) words.set(word, new Set());
    words.get(word)!.add(slug);
  }
  for (const t of topics) {
    if (t.section === 'statements' && !commands.has(t.slug))
      throw new Error('Unmapped statement: ' + t.slug);
    for (const dest of t.see) link(dest);
    guide(t);
    // Uppercase SQL in the reviewed synopsis names an accepted context.
    for (const word of t.syntax.match(/\b[A-Z][A-Z_0-9]+\b/g) ?? []) add(word, t.slug);
  }
  for (const context of tables.context ?? []) {
    for (const word of context.words as string[]) add(word, String(context.page));
  }
  const aliasOnly = top.alias_only as string[];
  const rejected = top.rejected as string[];
  const excluded = new Set([...aliasOnly, ...rejected]);
  const terminals = new Set(
    [...source.matchAll(/"([a-zA-Z][a-zA-Z_0-9]+)"/g)].map((m) => m[1]!.toUpperCase())
  );
  for (const word of excluded) {
    if (!terminals.has(word) || words.has(word))
      throw new Error('Review SQL keyword exception: ' + word);
  }
  const missing = [...terminals].filter((word) => !words.has(word) && !excluded.has(word));
  if (missing.length) throw new Error('Missing SQL keyword contexts: ' + missing.join(', '));

  const entries = [...words]
    .sort(([a], [b]) => compare(a, b))
    .map(([word, slugs]) => ({
      word,
      links: [...slugs].map(link).sort((a, b) => compare(a.title, b.title))
    }));
  return { entries, aliasOnly, rejected };
}
export const keywords = coverage();
