import { error } from '@sveltejs/kit';
import { topics, compare } from '$lib/server/reference.ts';
import { indexes, type Section } from '$lib/content/reference/model.ts';
import type { PageServerLoad } from './$types';

export const load: PageServerLoad = ({ params }) => {
  const section = params.section;
  if (!Object.hasOwn(indexes, section)) error(404);
  const items = topics
    // WITH and VALUES also appear inside other queries. Keep one canonical page for each.
    .filter(
      (t) => t.section === section || (section === 'clauses' && ['with', 'values'].includes(t.slug))
    )
    .flatMap(({ title, href, group, summary, aliases }) => [
      { title, href, group, summary },
      ...(aliases ?? []).map((alias) => ({
        title: alias,
        href,
        group,
        summary: 'See ' + title + '. ' + summary
      }))
    ])
    .sort((a, b) => compare(a.title, b.title));
  return { name: indexes[section as Section], items };
};
