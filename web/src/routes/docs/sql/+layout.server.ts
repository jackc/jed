import { topics, link } from '$lib/server/reference.ts';
import type { LayoutServerLoad } from './$types';

export const load: LayoutServerLoad = ({ url }) => {
  const slug = url.pathname.split('/').at(-2);
  return { references: topics.filter((t) => t.guide === slug).map((t) => link(t.slug)) };
};
