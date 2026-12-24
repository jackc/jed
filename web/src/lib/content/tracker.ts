import { base } from '$app/paths';

export const dashboard = `SELECT p.project_name, count(i.id) AS open_count
FROM projects AS p
LEFT JOIN issues AS i ON i.project_id = p.id AND i.status = 1
GROUP BY p.id, p.project_name
ORDER BY open_count DESC, p.id;`;

// Only the immutable SQL text is shared. Every editor owns its database and session.
let sample: Promise<string> | undefined;
export function trackerSql() {
  return (sample ??= fetch(`${base}/issue-tracker.sql`)
    .then(async (response) => {
      if (!response.ok) throw new Error(`Cannot load issue tracker (${response.status})`);
      return response.text();
    })
    .catch((e) => {
      sample = undefined;
      throw e;
    }));
}
