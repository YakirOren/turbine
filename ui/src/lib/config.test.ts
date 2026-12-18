import { describe, expect, it } from "vitest";
import { DEFAULT_CONFIG, appUrl, parseConfig, readConfig, routerBasename } from "./config";

const oidc = {
  basePath: "/turbine",
  auth: "oidc",
  issuer: "https://sso.example/realms/gms",
  clientId: "turbine-painel",
  viewerRoles: ["turbine-viewer"],
  operatorRoles: ["turbine-operator"],
  roleClaim: "realm_access.roles",
};

describe("parseConfig", () => {
  it("parses a valid oidc config", () => {
    expect(parseConfig(JSON.stringify(oidc))).toEqual(oidc);
  });

  it("uses defaults when the meta is missing", () => {
    expect(parseConfig(null)).toEqual(DEFAULT_CONFIG);
    expect(parseConfig(undefined)).toEqual(DEFAULT_CONFIG);
    expect(parseConfig("")).toEqual(DEFAULT_CONFIG);
  });

  it("falls back to defaults on malformed JSON or non-objects", () => {
    expect(parseConfig("{not json")).toEqual(DEFAULT_CONFIG);
    expect(parseConfig("[1]")).toEqual(DEFAULT_CONFIG);
    expect(parseConfig("42")).toEqual(DEFAULT_CONFIG);
  });

  it("keeps basePath for pocketbase mode and normalizes it", () => {
    expect(parseConfig('{"basePath":"/turbine/","auth":"pocketbase"}')).toEqual({
      ...DEFAULT_CONFIG,
      basePath: "/turbine",
    });
    expect(parseConfig('{"basePath":"turbine"}').basePath).toBe("/turbine");
    expect(parseConfig('{"basePath":""}').basePath).toBe("");
    expect(parseConfig('{"basePath":"/"}').basePath).toBe("");
  });

  it("treats missing role arrays as empty and defaults the role claim", () => {
    const c = parseConfig('{"auth":"oidc","issuer":"https://i","clientId":"c"}');
    expect(c.viewerRoles).toEqual([]);
    expect(c.operatorRoles).toEqual([]);
    expect(c.roleClaim).toBe("realm_access.roles");
  });

  it("rejects oidc without issuer or clientId", () => {
    expect(parseConfig('{"auth":"oidc","clientId":"c"}').auth).toBe("pocketbase");
    expect(parseConfig('{"auth":"oidc","issuer":"https://i"}').auth).toBe("pocketbase");
  });
});

describe("readConfig", () => {
  it("reads the turbine-config meta tag", () => {
    const doc = {
      querySelector: (sel: string) =>
        sel === 'meta[name="turbine-config"]' ? { getAttribute: () => JSON.stringify(oidc) } : null,
    } as unknown as Document;
    expect(readConfig(doc)).toEqual(oidc);
  });

  it("defaults without a document or tag", () => {
    expect(readConfig(undefined)).toEqual(DEFAULT_CONFIG);
    expect(readConfig({ querySelector: () => null } as unknown as Document)).toEqual(DEFAULT_CONFIG);
  });
});

describe("routerBasename / appUrl", () => {
  it("serves the SPA under <basePath>/_/turbine in production", () => {
    expect(routerBasename({ ...DEFAULT_CONFIG, basePath: "/turbine" }, false)).toBe("/turbine/_/turbine");
    expect(routerBasename(DEFAULT_CONFIG, false)).toBe("/_/turbine");
  });

  it("uses the root in dev", () => {
    expect(routerBasename(DEFAULT_CONFIG, true)).toBe("/");
  });

  it("builds absolute app URLs", () => {
    globalThis.window = { location: { origin: "https://h" } } as unknown as Window & typeof globalThis;
    expect(appUrl("/callback", { ...DEFAULT_CONFIG, basePath: "/turbine" }, false)).toBe(
      "https://h/turbine/_/turbine/callback",
    );
    expect(appUrl("/", DEFAULT_CONFIG, false)).toBe("https://h/_/turbine/");
    // @ts-expect-error cleanup of the stub
    delete globalThis.window;
  });
});
