import type {
  BaseKey,
  BaseRecord,
  CrudFilter,
  CrudSort,
  DataProvider,
  Pagination,
} from "@refinedev/core";
import { apiPt } from "@/lib/api-pt";
import type PocketBase from "pocketbase";

/**
 * Refine data provider for the execution-state resources. They are served by
 * the superuser-only /api/pt REST endpoints (backed by the configured
 * SystemDatabase) instead of the PocketBase collections, which stay empty when
 * an external system database is used.
 */

const ENDPOINTS: Record<string, string> = {
  pt_workflow_status: apiPt("/workflows"),
  pt_kv: apiPt("/kv"),
};

/** Largest page size and `ids` list the endpoints accept. */
export const MAX_PER_PAGE = 500;

const WORKFLOW_SORT_FIELDS = new Set([
  "created_at_epoch_ms",
  "created_at",
  "updated_at_epoch_ms",
  "updated_at",
  "name",
  "status",
]);

type Query = Record<string, string>;

interface ListResponse<T> {
  page: number;
  perPage: number;
  totalItems: number;
  totalPages: number;
  items: T[];
}

type Send = Pick<PocketBase, "send">["send"];

function unsupported(resource: string, filter: CrudFilter): Error {
  const field = "field" in filter ? filter.field : filter.key ?? "(group)";
  return new Error(
    `turbine-rest: unsupported filter "${field}" ${filter.operator} on ${resource}`,
  );
}

function asList(value: unknown): string[] {
  const items = Array.isArray(value) ? value : [value];
  return items.map((v) => String(v)).filter((v) => v !== "");
}

/** Tags are stored as a JSON array, so callers filter with the quoted form. */
function unquote(tag: string): string {
  return tag.length >= 2 && tag.startsWith('"') && tag.endsWith('"')
    ? tag.slice(1, -1)
    : tag;
}

function epoch(value: unknown): string {
  const n = Number(value);
  if (!Number.isFinite(n) || n < 0) {
    throw new Error(`turbine-rest: invalid epoch value "${String(value)}"`);
  }
  return String(Math.trunc(n));
}

function setOnce(query: Query, param: string, value: string, resource: string) {
  if (param in query) {
    throw new Error(`turbine-rest: ${param} given by more than one filter on ${resource}`);
  }
  query[param] = value;
}

export interface WorkflowListQuery {
  query: Query;
  /** Workflow IDs, to be requested in chunks of MAX_PER_PAGE. */
  ids?: string[];
}

/** Translates Refine filters and sorters into the /api/pt/workflows query. */
export function buildWorkflowQuery(
  filters: CrudFilter[] = [],
  sorters: CrudSort[] = [],
): WorkflowListQuery {
  const resource = "pt_workflow_status";
  const query: Query = {};
  let ids: string[] | undefined;

  for (const filter of filters) {
    if (!("field" in filter)) throw unsupported(resource, filter);
    const { field, operator, value } = filter;
    const eqIn = operator === "eq" || operator === "in";
    if (field === "status" && eqIn) {
      setOnce(query, "status", asList(value).join(","), resource);
    } else if (field === "name" && eqIn) {
      setOnce(query, "name", asList(value).join(","), resource);
    } else if (field === "name" && operator === "contains") {
      setOnce(query, "q", String(value), resource);
    } else if (field === "id" && eqIn) {
      if (ids) throw new Error(`turbine-rest: id given by more than one filter on ${resource}`);
      ids = asList(value);
    } else if (field === "parent_workflow_id" && operator === "eq") {
      setOnce(query, "parent", String(value), resource);
    } else if (field === "queue_name" && operator === "eq") {
      setOnce(query, "queue", String(value), resource);
    } else if (field === "tags" && (operator === "contains" || operator === "eq")) {
      setOnce(query, "tag", asList(value).map(unquote).join(","), resource);
    } else if (field === "created_at_epoch_ms" && operator === "gte") {
      setOnce(query, "created_from", epoch(value), resource);
    } else if (field === "created_at_epoch_ms" && operator === "lt") {
      setOnce(query, "created_to", epoch(value), resource);
    } else {
      throw unsupported(resource, filter);
    }
  }

  const sort = buildSort(sorters, resource, WORKFLOW_SORT_FIELDS);
  if (sort) query.sort = sort;
  return { query, ids };
}

function buildSort(sorters: CrudSort[], resource: string, allowed: Set<string>): string {
  if (sorters.length === 0) return "";
  if (sorters.length > 1) {
    throw new Error(`turbine-rest: ${resource} can only be sorted by one field`);
  }
  const { field, order } = sorters[0];
  if (!allowed.has(field)) {
    throw new Error(`turbine-rest: unsupported sort field "${field}" on ${resource}`);
  }
  return `${order === "desc" ? "-" : ""}${field}`;
}

/** Translates Refine filters and sorters into the /api/pt/kv query. */
export function buildKVQuery(filters: CrudFilter[] = [], sorters: CrudSort[] = []): Query {
  const resource = "pt_kv";
  const query: Query = {};
  for (const filter of filters) {
    if ("field" in filter && filter.field === "key" && filter.operator === "startswith") {
      setOnce(query, "q", String(filter.value), resource);
    } else {
      throw unsupported(resource, filter);
    }
  }
  // The endpoint always orders by key ascending.
  if (sorters.some((s) => s.field !== "key" || s.order !== "asc")) {
    throw new Error(`turbine-rest: ${resource} is always sorted by key ascending`);
  }
  return query;
}

function chunk<T>(items: T[], size: number): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < items.length; i += size) out.push(items.slice(i, i + size));
  return out;
}

function compareBy(sorter: CrudSort | undefined) {
  if (!sorter) return () => 0;
  const dir = sorter.order === "desc" ? -1 : 1;
  const field = sorter.field.replace(/^(created|updated)_at$/, "$1_at_epoch_ms");
  return (a: BaseRecord, b: BaseRecord) => {
    const x = a[field];
    const y = b[field];
    return x === y ? 0 : (x < y ? -1 : 1) * dir;
  };
}

function endpoint(resource: string): string {
  const url = ENDPOINTS[resource];
  if (!url) throw new Error(`turbine-rest: unknown resource "${resource}"`);
  return url;
}

function unsupportedWrite(op: string, resource: string): Error {
  return new Error(`turbine-rest: ${op} is not supported on ${resource}`);
}

export function createTurbineRestProvider(client: { send: Send }): DataProvider {
  const send = <T>(path: string, options: Record<string, unknown> = {}) =>
    // Several lists of the same endpoint run at once, so never auto-cancel.
    client.send<T>(path, { requestKey: null, ...options });

  async function fetchPage<T>(resource: string, query: Query, page: number, perPage: number) {
    return send<ListResponse<T>>(endpoint(resource), {
      method: "GET",
      query: { ...query, page: String(page), perPage: String(perPage) },
    });
  }

  async function fetchAll<T>(resource: string, query: Query): Promise<T[]> {
    const items: T[] = [];
    for (let page = 1; ; page++) {
      const res = await fetchPage<T>(resource, query, page, MAX_PER_PAGE);
      items.push(...res.items);
      if (page >= res.totalPages) return items;
    }
  }

  async function list<T extends BaseRecord>(
    resource: string,
    query: Query,
    pagination: Pagination | undefined,
  ) {
    if (pagination?.mode === "off") {
      const items = await fetchAll<T>(resource, query);
      return { data: items, total: items.length };
    }
    const res = await fetchPage<T>(
      resource,
      query,
      pagination?.currentPage ?? 1,
      Math.min(pagination?.pageSize ?? 10, MAX_PER_PAGE),
    );
    return { data: res.items, total: res.totalItems };
  }

  async function listWorkflowsByIds<T extends BaseRecord>(
    query: Query,
    ids: string[],
    sorters: CrudSort[],
    pagination: Pagination | undefined,
  ) {
    const resource = "pt_workflow_status";
    if (ids.length === 0) return { data: [] as T[], total: 0 };
    if (ids.length <= MAX_PER_PAGE) return list<T>(resource, { ...query, ids: ids.join(",") }, pagination);
    if (pagination?.mode !== "off") {
      throw new Error(
        `turbine-rest: filtering by more than ${MAX_PER_PAGE} ids requires pagination mode "off"`,
      );
    }
    const parts = await Promise.all(
      chunk(ids, MAX_PER_PAGE).map((part) => fetchAll<T>(resource, { ...query, ids: part.join(",") })),
    );
    const data = parts.flat().sort(compareBy(sorters[0]));
    return { data, total: data.length };
  }

  const provider: DataProvider = {
    getApiUrl: () => apiPt(),

    async getList<TData extends BaseRecord = BaseRecord>({
      resource,
      pagination,
      filters,
      sorters,
    }: Parameters<DataProvider["getList"]>[0]) {
      endpoint(resource);
      if (resource === "pt_kv") {
        return list<TData>(resource, { ...buildKVQuery(filters, sorters) }, pagination);
      }
      const { query, ids } = buildWorkflowQuery(filters, sorters);
      if (ids) return listWorkflowsByIds<TData>(query, ids, sorters ?? [], pagination);
      return list<TData>(resource, query, pagination);
    },

    async getOne<TData extends BaseRecord = BaseRecord>({
      resource,
      id,
    }: Parameters<DataProvider["getOne"]>[0]) {
      const data = await send<TData>(`${endpoint(resource)}/${encodeURIComponent(id)}`, {
        method: "GET",
      });
      return { data };
    },

    async getMany<TData extends BaseRecord = BaseRecord>({
      resource,
      ids,
    }: Parameters<NonNullable<DataProvider["getMany"]>>[0]) {
      if (resource === "pt_workflow_status") {
        const { data } = await listWorkflowsByIds<TData>({}, ids.map(String), [], { mode: "off" });
        return { data };
      }
      const data = await Promise.all(
        ids.map((id: BaseKey) =>
          send<TData>(`${endpoint(resource)}/${encodeURIComponent(id)}`, { method: "GET" }),
        ),
      );
      return { data };
    },

    async create<TData extends BaseRecord = BaseRecord, TVariables = object>({
      resource,
      variables,
    }: Parameters<DataProvider["create"]>[0] & { variables: TVariables }) {
      if (resource !== "pt_kv") throw unsupportedWrite("create", resource);
      const data = await send<TData>(endpoint(resource), { method: "POST", body: variables });
      return { data };
    },

    async update<TData extends BaseRecord = BaseRecord, TVariables = object>({
      resource,
      id,
      variables,
    }: Parameters<DataProvider["update"]>[0] & { variables: TVariables }) {
      if (resource !== "pt_kv") throw unsupportedWrite("update", resource);
      const data = await send<TData>(`${endpoint(resource)}/${encodeURIComponent(id)}`, {
        method: "PATCH",
        body: variables,
      });
      return { data };
    },

    async deleteOne<TData extends BaseRecord = BaseRecord>({
      resource,
      id,
    }: Parameters<DataProvider["deleteOne"]>[0]) {
      await send(`${endpoint(resource)}/${encodeURIComponent(id)}`, { method: "DELETE" });
      return { data: { id } as unknown as TData };
    },
  };
  return provider;
}
