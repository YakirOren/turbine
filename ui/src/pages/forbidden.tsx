import { useLogout } from "@refinedev/core";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { TurbineLogo } from "@/components/turbine-logo";

/** Shown when the user is authenticated but holds none of the configured roles (HTTP 403). */
export function ForbiddenPage() {
  const { mutate: logout, isPending } = useLogout();
  return (
    <div className="flex h-screen items-center justify-center bg-background p-4">
      <Card className="w-full max-w-sm text-center">
        <CardHeader>
          <TurbineLogo className="mx-auto mb-2 h-10 w-10 text-primary" />
          <CardTitle>No permission</CardTitle>
        </CardHeader>
        <CardContent className="space-y-4">
          <p className="text-sm text-muted-foreground">
            Your account has no role that allows access to this dashboard. Ask an administrator to
            grant you the viewer or operator role, then sign in again.
          </p>
          <Button className="w-full" disabled={isPending} onClick={() => logout()}>
            Sign out
          </Button>
        </CardContent>
      </Card>
    </div>
  );
}
