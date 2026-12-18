import { describe, expect, it } from "vitest";
import {
  accessLevel,
  accessLevelOfToken,
  createAccessControlProvider,
  decodeJwtPayload,
  extractRoles,
} from "./oidc-access";
import { makeJwt } from "./test-jwt";
import { DEFAULT_CONFIG, type AppConfig } from "@/lib/config";

const config: AppConfig = {
  ...DEFAULT_CONFIG,
  auth: "oidc",
  issuer: "https://sso",
  clientId: "turbine-painel",
  viewerRoles: ["turbine-viewer"],
  operatorRoles: ["turbine-operator"],
};

describe("roles", () => {
  it("reads realm_access roles", () => {
    expect(extractRoles({ realm_access: { roles: ["turbine-viewer"] } }, config)).toEqual(["turbine-viewer"]);
  });

  it("reads resource_access.<clientId> roles", () => {
    const claims = { resource_access: { "turbine-painel": { roles: ["turbine-operator"] }, other: { roles: ["x"] } } };
    expect(extractRoles(claims, config)).toEqual(["turbine-operator"]);
  });

  it("merges both and the custom roleClaim", () => {
    const claims = {
      realm_access: { roles: ["a"] },
      resource_access: { "turbine-painel": { roles: ["b"] } },
      groups: { list: ["c"] },
    };
    expect(extractRoles(claims, { ...config, roleClaim: "groups.list" }).sort()).toEqual(["a", "b", "c"]);
  });

  it("tolerates garbage", () => {
    expect(extractRoles({ realm_access: "x", resource_access: null }, config)).toEqual([]);
    expect(decodeJwtPayload("not-a-jwt")).toEqual({});
  });

  it("derives the access level", () => {
    expect(accessLevel(["turbine-operator"], config)).toBe("operator");
    expect(accessLevel(["turbine-viewer", "turbine-operator"], config)).toBe("operator");
    expect(accessLevel(["turbine-viewer"], config)).toBe("viewer");
    expect(accessLevel(["other"], config)).toBe("none");
    expect(accessLevelOfToken(makeJwt({ realm_access: { roles: ["turbine-viewer"] } }), config)).toBe("viewer");
  });
});

describe("accessControlProvider", () => {
  const decide = async (level: "operator" | "viewer" | "none", action: string) =>
    (await createAccessControlProvider(() => level).can({ resource: "turbine", action })).can;

  it("operator can do everything", async () => {
    for (const a of ["list", "show", "create", "edit", "delete", "write"]) expect(await decide("operator", a)).toBe(true);
  });

  it("viewer can only read", async () => {
    expect(await decide("viewer", "list")).toBe(true);
    expect(await decide("viewer", "show")).toBe(true);
    for (const a of ["create", "edit", "delete", "write", "cancel"]) expect(await decide("viewer", a)).toBe(false);
  });

  it("no role can do nothing", async () => {
    expect(await decide("none", "list")).toBe(false);
  });
});
