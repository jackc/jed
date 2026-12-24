import { error } from '@sveltejs/kit';
import { topics, guide, link } from '$lib/server/reference.ts';
import { indexes } from '$lib/content/reference/model.ts';
import type { PageServerLoad } from './$types';

export const load: PageServerLoad = ({ params }) => {
  const topic = topics.find((t) => t.section === params.section && t.slug === params.slug);
  if (!topic) error(404);
  return {
    topic,
    section: indexes[topic.section],
    related: topic.see.map(link),
    guide: guide(topic)
  };
};
