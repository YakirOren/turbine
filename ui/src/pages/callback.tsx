import { useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { oidcAuth } from "@/providers/pocketbase";

/** OIDC redirect target: exchanges the authorization code and returns to the dashboard. */
export function CallbackPage() {
  const navigate = useNavigate();
  const [error, setError] = useState<string | null>(null);
  const started = useRef(false);

  useEffect(() => {
    if (started.current) return; // the code is single-use; guard against StrictMode double effects
    started.current = true;
    if (!oidcAuth) {
      navigate("/login", { replace: true });
      return;
    }
    oidcAuth
      .handleCallback()
      .then(() => navigate("/", { replace: true }))
      .catch((err: unknown) => setError(err instanceof Error ? err.message : "Sign-in failed"));
  }, [navigate]);

  if (!error) {
    return (
      <div className="flex h-screen items-center justify-center bg-background text-sm text-muted-foreground">
        Signing in...
      </div>
    );
  }
  return (
    <div className="flex h-screen items-center justify-center bg-background p-4">
      <Card className="w-full max-w-sm text-center">
        <CardHeader>
          <CardTitle>Sign-in failed</CardTitle>
        </CardHeader>
        <CardContent className="space-y-4">
          <p className="text-sm text-muted-foreground">{error}</p>
          <Button className="w-full" onClick={() => navigate("/login", { replace: true })}>
            Back to sign in
          </Button>
        </CardContent>
      </Card>
    </div>
  );
}
