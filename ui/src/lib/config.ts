export type AuthMode = "pocketbase" | "oidc";

export interface AppConfig {
  /** URL prefix the server is mounted under ("" = root). */
  basePath: string;
  auth: AuthMode;
  issuer: string;
  clientId: string;
  viewerRoles: string[];
  operatorRoles: string[];
  /** Dotted path of the roles array inside the access token. */
  roleClaim: string;
}

export const DEFAULT_ROLE_CLAIM = "realm_access.roles";

export const DEFAULT_CONFIG: AppConfig = {
  basePath: "",
  auth: "pocketbase",
  issuer: "",
  clientId: "",
  viewerRoles: [],
  operatorRoles: [],
  roleClaim: DEFAULT_ROLE_CLAIM,
};

function normalizeBasePath(value: unknown): string {
  if (typeof value !== "string") return "";
  const trimmed = value.trim().replace(/\/+$/, "");
  if (trimmed === "") return "";
  return trimmed.startsWith("/") ? trimmed : `/${trimmed}`;
}

function stringList(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((v): v is string => typeof v === "string") : [];
}

/** Parses the content of the `turbine-config` meta tag; falls back to defaults on any problem. */
export function parseConfig(raw: string | null | undefined): AppConfig {
  if (!raw) return { ...DEFAULT_CONFIG };
  let data: unknown;
  try {
    data = JSON.parse(raw);
  } catch {
    return { ...DEFAULT_CONFIG };
  }
  if (typeof data !== "object" || data === null || Array.isArray(data)) return { ...DEFAULT_CONFIG };
  const obj = data as Record<string, unknown>;
  const basePath = normalizeBasePath(obj.basePath);
  if (obj.auth !== "oidc") return { ...DEFAULT_CONFIG, basePath };
  const issuer = typeof obj.issuer === "string" ? obj.issuer : "";
  const clientId = typeof obj.clientId === "string" ? obj.clientId : "";
  // OIDC without issuer/client cannot work; keep the pocketbase login instead of a dead screen.
  if (!issuer || !clientId) return { ...DEFAULT_CONFIG, basePath };
  return {
    basePath,
    auth: "oidc",
    issuer,
    clientId,
    viewerRoles: stringList(obj.viewerRoles),
    operatorRoles: stringList(obj.operatorRoles),
    roleClaim:
      typeof obj.roleClaim === "string" && obj.roleClaim ? obj.roleClaim : DEFAULT_ROLE_CLAIM,
  };
}

export function readConfig(doc: Pick<Document, "querySelector"> | undefined): AppConfig {
  const meta = doc?.querySelector('meta[name="turbine-config"]');
  return parseConfig(meta?.getAttribute("content"));
}

export const cfg: AppConfig = readConfig(typeof document === "undefined" ? undefined : document);

/** Router basename: the SPA lives under `<basePath>/_/turbine` (served from root by `vite dev`). */
export function routerBasename(config: AppConfig = cfg, dev: boolean = import.meta.env.DEV): string {
  return (config.basePath + (dev ? "" : "/_/turbine")) || "/";
}

/** Absolute URL of an SPA route (e.g. "/callback"), honoring basePath. */
export function appUrl(route: string, config: AppConfig = cfg, dev: boolean = import.meta.env.DEV): string {
  const base = routerBasename(config, dev).replace(/\/$/, "");
  return `${window.location.origin}${base}${route}`;
}
