import type { AuthProvider } from "@refinedev/core";
import type PocketBase from "pocketbase";
import { UserManager, WebStorageStateStore } from "oidc-client-ts";
import type { User } from "oidc-client-ts";
import { appUrl, type AppConfig } from "@/lib/config";
import { accessLevelOfToken, createAccessControlProvider, extractRoles, decodeJwtPayload, type AccessLevel } from "./oidc-access";

/** Subset of oidc-client-ts `UserManager` used here (eases testing). */
export interface OidcClient {
  getUser(): Promise<User | null>;
  signinRedirect(): Promise<void>;
  signinRedirectCallback(url?: string): Promise<User>;
  signinSilent(): Promise<User | null>;
  signoutRedirect(args?: { post_logout_redirect_uri?: string }): Promise<void>;
  removeUser(): Promise<void>;
  events: {
    addUserLoaded(cb: (user: User) => void): void;
    addUserUnloaded(cb: () => void): void;
    addAccessTokenExpired(cb: () => void): void;
    addSilentRenewError(cb: (err: Error) => void): void;
  };
}

export const FORBIDDEN_PATH = "/forbidden";
export const LOGIN_PATH = "/login";

export function createUserManager(config: AppConfig): UserManager {
  return new UserManager({
    authority: config.issuer,
    client_id: config.clientId,
    redirect_uri: appUrl("/callback", config),
    post_logout_redirect_uri: appUrl("/", config),
    response_type: "code",
    scope: "openid profile",
    automaticSilentRenew: true,
    userStore: new WebStorageStateStore({ store: window.localStorage }),
  });
}

export interface OidcAuth {
  authProvider: AuthProvider;
  accessControlProvider: ReturnType<typeof createAccessControlProvider>;
  client: OidcClient;
  /** Completes the redirect flow (callback route); stores the token in the PocketBase auth store. */
  handleCallback(url?: string): Promise<User>;
  level(): AccessLevel;
}

export function createOidcAuth(pb: PocketBase, config: AppConfig, client: OidcClient): OidcAuth {
  const level = (): AccessLevel =>
    pb.authStore.token ? accessLevelOfToken(pb.authStore.token, config) : "none";

  const sync = (user: User) => {
    const claims = user.profile as Record<string, unknown>;
    pb.authStore.save(user.access_token, {
      id: String(claims.sub ?? ""),
      collectionId: "oidc",
      collectionName: "oidc",
      email: typeof claims.email === "string" ? claims.email : "",
      name: String(claims.preferred_username ?? claims.name ?? claims.sub ?? ""),
    });
  };

  client.events.addUserLoaded(sync);
  client.events.addUserUnloaded(() => pb.authStore.clear());
  client.events.addAccessTokenExpired(() => pb.authStore.clear());
  client.events.addSilentRenewError(() => pb.authStore.clear());

  const accessControlProvider = createAccessControlProvider(level);

  const authProvider: AuthProvider = {
    login: async () => {
      await client.signinRedirect();
      return { success: true };
    },

    logout: async () => {
      pb.authStore.clear();
      try {
        await client.signoutRedirect({ post_logout_redirect_uri: appUrl("/", config) });
        return { success: true };
      } catch {
        // No end_session_endpoint (or IdP unreachable): drop the local session only.
        await client.removeUser();
        return { success: true, redirectTo: LOGIN_PATH };
      }
    },

    check: async () => {
      let user = await client.getUser();
      if (user?.expired) {
        user = await client.signinSilent().catch(() => null);
      }
      if (!user || user.expired) {
        pb.authStore.clear();
        return { authenticated: false, redirectTo: LOGIN_PATH, logout: true };
      }
      if (pb.authStore.token !== user.access_token) sync(user);
      if (level() === "none") {
        return {
          authenticated: false,
          redirectTo: FORBIDDEN_PATH,
          error: { name: "Forbidden", message: "You do not have permission to use this dashboard" },
        };
      }
      return { authenticated: true };
    },

    onError: async (error) => {
      const status = (error as { status?: number } | undefined)?.status;
      if (status === 401) {
        pb.authStore.clear();
        await client.removeUser();
        return { logout: true, redirectTo: LOGIN_PATH, error };
      }
      if (status === 403 && level() === "none") {
        // No role at all: dedicated screen, never back to the IdP (no login loop).
        return { redirectTo: FORBIDDEN_PATH, error };
      }
      return { error };
    },

    getIdentity: async () => {
      const record = pb.authStore.record;
      if (!record) return null;
      return { id: record.id, name: String(record.name ?? record.email ?? record.id) };
    },

    getPermissions: async () =>
      pb.authStore.token ? extractRoles(decodeJwtPayload(pb.authStore.token), config) : [],
  };

  const handleCallback = async (url?: string) => {
    const user = await client.signinRedirectCallback(url);
    sync(user);
    return user;
  };

  return { authProvider, accessControlProvider, client, handleCallback, level };
}
