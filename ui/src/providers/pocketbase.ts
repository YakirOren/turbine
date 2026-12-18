import PocketBase, { LocalAuthStore } from "pocketbase";
import { dataProvider, authProvider, liveProvider } from "refine-pocketbase";
import { cfg } from "@/lib/config";
import { createTurbineRestProvider } from "./turbine-rest";
import { allowAllAccessControl } from "./oidc-access";
import { createOidcAuth, createUserManager, type OidcAuth } from "./oidc";

const isOidc = cfg.auth === "oidc";
const store = new LocalAuthStore(isOidc ? "__pb_oidc_auth__" : "__pb_superuser_auth__");
// basePath prefixes every SDK route (/api/collections, /api/realtime, /api/files, pb.send).
const pb = new PocketBase(cfg.basePath || "/", store);

export const pbClient = pb;
export const pbDataProvider = dataProvider(pb);
// Workflow and KV state is served by the REST endpoints backed by the system database.
export const turbineRestProvider = createTurbineRestProvider(pb);
const baseAuthProvider = authProvider(pb, {
  collection: "_superusers",
});

const pocketbaseAuthProvider = {
  ...baseAuthProvider,
  onError: async (error: any) => {
    if (error?.status === 401 || error?.status === 403) {
      pb.authStore.clear();
      return { redirectTo: "/login", logout: true, error };
    }
    return baseAuthProvider.onError(error);
  },
};

/** Set only in oidc mode. */
export const oidcAuth: OidcAuth | null = isOidc ? createOidcAuth(pb, cfg, createUserManager(cfg)) : null;

export const pbAuthProvider = oidcAuth ? oidcAuth.authProvider : pocketbaseAuthProvider;
export const accessControlProvider = oidcAuth ? oidcAuth.accessControlProvider : allowAllAccessControl;
export const pbLiveProvider = liveProvider(pb);
