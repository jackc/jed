import { statements } from './statements.ts';
import { relations } from './relations.ts';
import { definitions } from './definitions.ts';
import { transactions } from './transactions.ts';
import { clauses } from './clauses.ts';
import { expressions } from './expressions.ts';
import { href, type Topic, type Section } from './model.ts';

function catalog(section: Section, entries: Record<string, Topic>) {
  return Object.entries(entries).map(([slug, topic]) => ({
    ...topic,
    slug,
    section,
    href: href(section, slug)
  }));
}

export const topics = [
  ...catalog('statements', statements),
  ...catalog('statements', relations),
  ...catalog('statements', definitions),
  ...catalog('statements', transactions),
  ...catalog('clauses', clauses),
  ...catalog('expressions', expressions)
];
