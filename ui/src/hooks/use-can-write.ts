import { useCan } from "@refinedev/core";
import { WRITE_RESOURCE, WRITE_ACTION } from "@/providers/oidc-access";

/** True when the current user may run mutating actions (hidden for viewer-only OIDC users). */
export function useCanWrite(): boolean {
  const { data } = useCan({ resource: WRITE_RESOURCE, action: WRITE_ACTION });
  return data?.can ?? false;
}
