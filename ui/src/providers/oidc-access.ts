import type { AccessControlProvider } from "@refinedev/core";
import type { AppConfig } from "@/lib/config";

/** Pseudo resource/action used by `useCanWrite` for ad-hoc mutating UI actions. */
export const WRITE_RESOURCE = "turbine";
export const WRITE_ACTION = "write";

export type AccessLevel = "operator" | "viewer" | "none";

type Claims = Record<string, unknown>;

/** Decodes the payload of a JWT without verifying it (the server does the verification). */
export function decodeJwtPayload(token: string): Claims {
  try {
    const part = token.split(".")[1];
    if (!part) return {};
    const b64 = part.replace(/-/g, "+").replace(/_/g, "/");
    const json = decodeURIComponent(
      atob(b64.padEnd(b64.length + ((4 - (b64.length % 4)) % 4), "="))
        .split("")
        .map((c) => `%${c.charCodeAt(0).toString(16).padStart(2, "0")}`)
        .join(""),
    );
    const parsed: unknown = JSON.parse(json);
    return typeof parsed === "object" && parsed !== null ? (parsed as Claims) : {};
  } catch {
    return {};
  }
}

function pick(claims: unknown, path: string[]): unknown {
  let cur: unknown = claims;
  for (const key of path) {
    if (typeof cur !== "object" || cur === null) return undefined;
    cur = (cur as Claims)[key];
  }
  return cur;
}

function strings(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((v): v is string => typeof v === "string") : [];
}

/** Roles from the configured claim plus realm_access.roles and resource_access.<clientId>.roles. */
export function extractRoles(claims: Claims, config: Pick<AppConfig, "roleClaim" | "clientId">): string[] {
  const roles = new Set<string>();
  const add = (v: unknown) => strings(v).forEach((r) => roles.add(r));
  add(pick(claims, config.roleClaim.split(".")));
  add(pick(claims, ["realm_access", "roles"]));
  if (config.clientId) add(pick(claims, ["resource_access", config.clientId, "roles"]));
  return [...roles];
}

export function accessLevel(
  roles: string[],
  config: Pick<AppConfig, "viewerRoles" | "operatorRoles">,
): AccessLevel {
  if (roles.some((r) => config.operatorRoles.includes(r))) return "operator";
  if (roles.some((r) => config.viewerRoles.includes(r))) return "viewer";
  return "none";
}

export function accessLevelOfToken(token: string, config: AppConfig): AccessLevel {
  return accessLevel(extractRoles(decodeJwtPayload(token), config), config);
}

const READ_ACTIONS = new Set(["list", "show", "field"]);

/**
 * Decides UI visibility only (the server enforces authorization): viewers may read,
 * every other action (create/edit/delete/custom write) needs the operator role.
 * `getLevel` returns the level of the current session.
 */
export function createAccessControlProvider(getLevel: () => AccessLevel): AccessControlProvider {
  return {
    can: async ({ action }) => {
      const level = getLevel();
      if (level === "operator") return { can: true };
      if (level === "viewer" && READ_ACTIONS.has(action)) return { can: true };
      return {
        can: false,
        reason: level === "none" ? "You do not have permission" : "Operator role required",
      };
    },
  };
}

/** pocketbase mode: the logged-in superuser may do everything. */
export const allowAllAccessControl: AccessControlProvider = {
  can: async () => ({ can: true }),
};
