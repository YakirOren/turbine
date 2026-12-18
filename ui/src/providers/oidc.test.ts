import PocketBase from "pocketbase";
import type { User } from "oidc-client-ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { DEFAULT_CONFIG, type AppConfig } from "@/lib/config";
import { createOidcAuth, type OidcClient } from "./oidc";
import { makeJwt } from "./test-jwt";

const config: AppConfig = {
  ...DEFAULT_CONFIG,
  basePath: "/turbine",
  auth: "oidc",
  issuer: "https://sso",
  clientId: "turbine-painel",
  viewerRoles: ["turbine-viewer"],
  operatorRoles: ["turbine-operator"],
};

function userWith(roles: string[], expired = false): User {
  const exp = Math.floor(Date.now() / 1000) + 3600;
  return {
    access_token: makeJwt({ sub: "u1", exp, realm_access: { roles } }),
    expired,
    profile: { sub: "u1", preferred_username: "ana", email: "ana@x" },
  } as unknown as User;
}

function fakeClient(user: User | null) {
  const handlers: Record<string, (...a: never[]) => void> = {};
  const client = {
    getUser: vi.fn(async () => user),
    signinRedirect: vi.fn(async () => {}),
    signinRedirectCallback: vi.fn(async () => user as User),
    signinSilent: vi.fn(async () => null),
    signoutRedirect: vi.fn(async () => {}),
    removeUser: vi.fn(async () => {}),
    events: {
      addUserLoaded: (cb: (u: User) => void) => (handlers.loaded = cb as never),
      addUserUnloaded: (cb: () => void) => (handlers.unloaded = cb as never),
      addAccessTokenExpired: (cb: () => void) => (handlers.expired = cb as never),
      addSilentRenewError: (cb: (e: Error) => void) => (handlers.renewError = cb as never),
    },
  };
  return { client: client as unknown as OidcClient & typeof client, handlers };
}

beforeEach(() => {
  vi.stubGlobal("window", { location: { origin: "https://h" } });
  vi.stubEnv("DEV", false); // production routing: SPA under <basePath>/_/turbine
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
});

describe("oidc authProvider", () => {
  it("stores the exchanged token in the PocketBase authStore", async () => {
    const user = userWith(["turbine-operator"]);
    const pb = new PocketBase("/turbine");
    const { client } = fakeClient(user);
    const auth = createOidcAuth(pb, config, client);

    await auth.handleCallback("https://h/turbine/_/turbine/callback?code=1");

    expect(client.signinRedirectCallback).toHaveBeenCalledOnce();
    expect(pb.authStore.token).toBe(user.access_token);
    expect(pb.authStore.isValid).toBe(true);
    expect(pb.authStore.record?.id).toBe("u1");
  });

  it("updates the store on renewal and clears it on expiry/unload", async () => {
    const pb = new PocketBase("/turbine");
    const { client, handlers } = fakeClient(null);
    createOidcAuth(pb, config, client);

    const renewed = userWith(["turbine-viewer"]);
    (handlers.loaded as (u: User) => void)(renewed);
    expect(pb.authStore.token).toBe(renewed.access_token);

    handlers.expired();
    expect(pb.authStore.token).toBe("");

    (handlers.loaded as (u: User) => void)(renewed);
    handlers.unloaded();
    expect(pb.authStore.token).toBe("");
  });

  it("check: authenticated with a role, syncing the store", async () => {
    const user = userWith(["turbine-viewer"]);
    const pb = new PocketBase("/turbine");
    const auth = createOidcAuth(pb, config, fakeClient(user).client);
    expect(await auth.authProvider.check!()).toEqual({ authenticated: true });
    expect(pb.authStore.token).toBe(user.access_token);
  });

  it("check: no session goes to login", async () => {
    const pb = new PocketBase("/turbine");
    const auth = createOidcAuth(pb, config, fakeClient(null).client);
    const res = await auth.authProvider.check!();
    expect(res.authenticated).toBe(false);
    expect(res.redirectTo).toBe("/login");
  });

  it("check: signed in without any role goes to forbidden", async () => {
    const pb = new PocketBase("/turbine");
    const auth = createOidcAuth(pb, config, fakeClient(userWith(["other"])).client);
    const res = await auth.authProvider.check!();
    expect(res.authenticated).toBe(false);
    expect(res.redirectTo).toBe("/forbidden");
    expect(res.logout).toBeFalsy();
  });

  it("onError 401: logs out and redirects to login", async () => {
    const pb = new PocketBase("/turbine");
    const { client } = fakeClient(userWith(["turbine-operator"]));
    const auth = createOidcAuth(pb, config, client);
    await auth.handleCallback();
    const res = await auth.authProvider.onError!({ status: 401 });
    expect(res).toMatchObject({ logout: true, redirectTo: "/login" });
    expect(pb.authStore.token).toBe("");
    expect(client.removeUser).toHaveBeenCalled();
  });

  it("onError 403 without role: forbidden screen, no logout, session kept", async () => {
    const pb = new PocketBase("/turbine");
    const { client } = fakeClient(userWith(["other"]));
    const auth = createOidcAuth(pb, config, client);
    await auth.handleCallback();
    const res = await auth.authProvider.onError!({ status: 403 });
    expect(res.redirectTo).toBe("/forbidden");
    expect(res.logout).toBeUndefined();
    expect(pb.authStore.token).not.toBe("");
    expect(client.removeUser).not.toHaveBeenCalled();
  });

  it("onError 403 for a viewer write: stays put without logout", async () => {
    const pb = new PocketBase("/turbine");
    const auth = createOidcAuth(pb, config, fakeClient(userWith(["turbine-viewer"])).client);
    await auth.handleCallback();
    const res = await auth.authProvider.onError!({ status: 403 });
    expect(res.logout).toBeUndefined();
    expect(res.redirectTo).toBeUndefined();
  });

  it("logout uses end_session via signoutRedirect with the app root", async () => {
    const pb = new PocketBase("/turbine");
    const { client } = fakeClient(userWith(["turbine-operator"]));
    const auth = createOidcAuth(pb, config, client);
    await auth.handleCallback();
    await auth.authProvider.logout({});
    expect(client.signoutRedirect).toHaveBeenCalledWith({
      post_logout_redirect_uri: "https://h/turbine/_/turbine/",
    });
    expect(pb.authStore.token).toBe("");
  });

  it("accessControl reflects the current session level", async () => {
    const pb = new PocketBase("/turbine");
    const { client } = fakeClient(userWith(["turbine-viewer"]));
    const auth = createOidcAuth(pb, config, client);
    await auth.handleCallback();
    const can = (action: string) => auth.accessControlProvider.can({ resource: "turbine", action });
    expect((await can("list")).can).toBe(true);
    expect((await can("write")).can).toBe(false);
  });
});
