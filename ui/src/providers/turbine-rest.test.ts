import { describe, expect, it, vi } from "vitest";
import {
  MAX_PER_PAGE,
  buildKVQuery,
  buildWorkflowQuery,
  createTurbineRestProvider,
} from "./turbine-rest";

type Call = { path: string; options: { method?: string; query?: Record<string, string>; body?: unknown } };

function fakeClient(respond: (call: Call) => unknown) {
  const calls: Call[] = [];
  const send = vi.fn(async (path: string, options: Call["options"] = {}) => {
    const call = { path, options };
    calls.push(call);
    return respond(call);
  });
  return { client: { send } as never, calls };
}

describe("buildWorkflowQuery", () => {
  it("maps filters to query parameters", () => {
    const { query, ids } = buildWorkflowQuery([
      { field: "created_at_epoch_ms", operator: "gte", value: 100 },
      { field: "created_at_epoch_ms", operator: "lt", value: 200 },
      { field: "name", operator: "eq", value: "Alpha" },
      { field: "status", operator: "in", value: ["SUCCESS", "ERROR"] },
      { field: "tags", operator: "contains", value: '"a"' },
      { field: "queue_name", operator: "eq", value: "q1" },
      { field: "parent_workflow_id", operator: "eq", value: "w1" },
      { field: "id", operator: "in", value: ["w1", "w2"] },
    ]);
    expect(query).toEqual({
      created_from: "100",
      created_to: "200",
      name: "Alpha",
      status: "SUCCESS,ERROR",
      tag: "a",
      queue: "q1",
      parent: "w1",
    });
    expect(ids).toEqual(["w1", "w2"]);
  });

  it("maps a name search to q", () => {
    expect(buildWorkflowQuery([{ field: "name", operator: "contains", value: "alp" }]).query).toEqual({ q: "alp" });
  });

  it("maps the sorter, descending with a dash prefix", () => {
    expect(buildWorkflowQuery([], [{ field: "created_at_epoch_ms", order: "desc" }]).query.sort).toBe("-created_at_epoch_ms");
    expect(buildWorkflowQuery([], [{ field: "name", order: "asc" }]).query.sort).toBe("name");
  });

  it("rejects unknown filters, sort fields and duplicates", () => {
    expect(() => buildWorkflowQuery([{ field: "summary", operator: "eq", value: "x" }])).toThrow(/unsupported filter "summary"/);
    expect(() => buildWorkflowQuery([{ field: "status", operator: "ne", value: "x" }])).toThrow(/unsupported filter/);
    expect(() => buildWorkflowQuery([{ operator: "or", value: [] }])).toThrow(/unsupported filter/);
    expect(() => buildWorkflowQuery([], [{ field: "summary", order: "asc" }])).toThrow(/unsupported sort/);
    expect(() =>
      buildWorkflowQuery([], [
        { field: "name", order: "asc" },
        { field: "status", order: "asc" },
      ]),
    ).toThrow(/one field/);
    expect(() =>
      buildWorkflowQuery([
        { field: "status", operator: "eq", value: "A" },
        { field: "status", operator: "eq", value: "B" },
      ]),
    ).toThrow(/more than one filter/);
    expect(() => buildWorkflowQuery([{ field: "created_at_epoch_ms", operator: "gte", value: "x" }])).toThrow(/invalid epoch/);
  });
});

describe("buildKVQuery", () => {
  it("maps a key prefix and rejects the rest", () => {
    expect(buildKVQuery([{ field: "key", operator: "startswith", value: "app/" }])).toEqual({ q: "app/" });
    expect(() => buildKVQuery([{ field: "value", operator: "eq", value: "x" }])).toThrow(/unsupported filter/);
    expect(() => buildKVQuery([], [{ field: "key", order: "desc" }])).toThrow(/key ascending/);
  });
});

describe("turbine rest provider", () => {
  it("lists one page", async () => {
    const { client, calls } = fakeClient(() => ({ page: 2, perPage: 5, totalItems: 12, totalPages: 3, items: [{ id: "a" }] }));
    const res = await createTurbineRestProvider(client).getList({
      resource: "pt_workflow_status",
      pagination: { currentPage: 2, pageSize: 5 },
      sorters: [{ field: "name", order: "asc" }],
      filters: [{ field: "status", operator: "eq", value: "SUCCESS" }],
    });
    expect(res).toEqual({ data: [{ id: "a" }], total: 12 });
    expect(calls[0].path).toBe("/api/pt/workflows");
    expect(calls[0].options.query).toEqual({ status: "SUCCESS", sort: "name", page: "2", perPage: "5" });
  });

  it("fetches every page when pagination is off", async () => {
    const { client, calls } = fakeClient((c) => {
      const page = Number(c.options.query?.page);
      return { page, perPage: MAX_PER_PAGE, totalItems: 3, totalPages: 2, items: page === 1 ? [{ id: "a" }, { id: "b" }] : [{ id: "c" }] };
    });
    const res = await createTurbineRestProvider(client).getList({ resource: "pt_kv", pagination: { mode: "off" } });
    expect(res.data.map((r) => r.id)).toEqual(["a", "b", "c"]);
    expect(res.total).toBe(3);
    expect(calls.map((c) => c.options.query?.page)).toEqual(["1", "2"]);
    expect(calls[0].options.query?.perPage).toBe(String(MAX_PER_PAGE));
  });

  it("chunks id filters and merges the results", async () => {
    const { client, calls } = fakeClient((c) => {
      const ids = (c.options.query?.ids ?? "").split(",");
      return { page: 1, perPage: MAX_PER_PAGE, totalItems: ids.length, totalPages: 1, items: ids.map((id) => ({ id, name: id })) };
    });
    const ids = Array.from({ length: MAX_PER_PAGE + 20 }, (_, i) => `w${String(i).padStart(4, "0")}`);
    const res = await createTurbineRestProvider(client).getList({
      resource: "pt_workflow_status",
      pagination: { mode: "off" },
      filters: [{ field: "id", operator: "in", value: ids }],
      sorters: [{ field: "name", order: "desc" }],
    });
    expect(calls).toHaveLength(2);
    expect(res.total).toBe(ids.length);
    expect(res.data[0].id).toBe(ids[ids.length - 1]);
    await expect(
      createTurbineRestProvider(client).getList({
        resource: "pt_workflow_status",
        filters: [{ field: "id", operator: "in", value: ids }],
      }),
    ).rejects.toThrow(/mode "off"/);
  });

  it("returns an empty list without a request for an empty id filter", async () => {
    const { client, calls } = fakeClient(() => ({}));
    const res = await createTurbineRestProvider(client).getList({
      resource: "pt_workflow_status",
      filters: [{ field: "id", operator: "in", value: [] }],
    });
    expect(res).toEqual({ data: [], total: 0 });
    expect(calls).toHaveLength(0);
  });

  it("serves detail, kv writes and deletes", async () => {
    const { client, calls } = fakeClient(() => ({ id: "x" }));
    const p = createTurbineRestProvider(client);
    await p.getOne({ resource: "pt_workflow_status", id: "w 1" });
    await p.create({ resource: "pt_kv", variables: { key: "k", value: 1 } });
    await p.update({ resource: "pt_kv", id: "x", variables: { value: 2 } });
    await p.deleteOne({ resource: "pt_kv", id: "x" });
    await p.deleteOne({ resource: "pt_workflow_status", id: "w1" });
    expect(calls.map((c) => `${c.options.method} ${c.path}`)).toEqual([
      "GET /api/pt/workflows/w%201",
      "POST /api/pt/kv",
      "PATCH /api/pt/kv/x",
      "DELETE /api/pt/kv/x",
      "DELETE /api/pt/workflows/w1",
    ]);
    expect(calls[1].options.body).toEqual({ key: "k", value: 1 });
    await expect(p.create({ resource: "pt_workflow_status", variables: {} })).rejects.toThrow(/not supported/);
    await expect(p.getOne({ resource: "other", id: "1" })).rejects.toThrow(/unknown resource/);
  });
});
