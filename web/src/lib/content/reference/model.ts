export type Section = 'statements' | 'clauses' | 'expressions';

// Slugs use the lower-case command name with hyphens. Use upper case for SQL
// words in syntax, lower case for placeholders. Prose is plain text.
export interface Topic {
  title: string;
  group: string;
  summary: string;
  syntax: string;
  parameters: Record<string, string>;
  result: string;
  example: string;
  setup?: string;
  difference?: string;
  see: string[]; // other topic slugs
  aliases?: string[]; // alternative spellings for index and search
  guide?: string; // existing slug under /docs/sql/
  error?: string; // SQLSTATE if demonstrating an intentional failure
}

export const indexes = {
  statements: 'Statements',
  clauses: 'Clauses',
  expressions: 'Expressions'
};

export function href(section: Section, slug: string) {
  return '/docs/reference/' + section + '/' + slug + '/';
}
