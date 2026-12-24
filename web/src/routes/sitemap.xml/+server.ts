import { base } from '$app/paths';
import { DOCS_NAV } from '$lib/content/docs-nav.ts';
import { topics } from '$lib/server/reference.ts';

// Include the canonical SQL pages behind the indexes as well as sidebar links.
// Absolute URLs use SITE_URL when set (the deploy workflow sets it to
// the Pages URL); otherwise base-relative paths.
export const prerender = true;

const ROUTES: string[] = [
  '/',
  '/tool/',
  ...DOCS_NAV.flatMap((section) => section.links.map((link) => link.href)),
  ...topics.map((topic) => topic.href)
];

export function GET(): Response {
  const origin = (process.env.SITE_URL ?? '').replace(/\/$/, '');
  const urls = ROUTES.map((route) => `\n  <url><loc>${origin}${base}${route}</loc></url>`).join('');
  const body = `<?xml version="1.0" encoding="UTF-8"?>\n<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">${urls}\n</urlset>\n`;
  return new Response(body, { headers: { 'content-type': 'application/xml' } });
}
