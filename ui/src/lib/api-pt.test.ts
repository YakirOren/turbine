import PocketBase from "pocketbase";
import { describe, expect, it } from "vitest";
import { apiPt, apiPtUrl } from "./api-pt";

describe("apiPt", () => {
  it("builds the SDK path", () => {
    expect(apiPt()).toBe("/api/pt");
    expect(apiPt("/queues")).toBe("/api/pt/queues");
  });

  it("resolves to the root without basePath", () => {
    const pb = new PocketBase("/");
    expect(apiPtUrl(pb, "/workflows")).toBe("/api/pt/workflows");
  });

  it("is prefixed with basePath", () => {
    const pb = new PocketBase("/turbine");
    expect(apiPtUrl(pb, "/workflows")).toBe("/turbine/api/pt/workflows");
  });

  it("pb.send applies basePath to the helper path exactly once", async () => {
    const pb = new PocketBase("/turbine");
    const urls: string[] = [];
    pb.beforeSend = (url, options) => {
      urls.push(url);
      return { url, options: { ...options, fetch: async () => new Response("{}") } };
    };
    await pb.send(apiPt("/queues"), { method: "GET" });
    expect(urls).toEqual(["/turbine/api/pt/queues"]);
  });
});
