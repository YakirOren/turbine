/** Path of a Turbine REST endpoint under /api/pt, for PocketBase `send` (which prepends the base path). */
export function apiPt(path = ""): string {
  return `/api/pt${path}`;
}

/** Absolute-from-root URL of a Turbine REST endpoint, for raw fetch / EventSource / links. */
export function apiPtUrl(client: { buildURL(path: string): string }, path = ""): string {
  return client.buildURL(apiPt(path));
}
