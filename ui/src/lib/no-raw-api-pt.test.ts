import fs from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const SRC = path.resolve(__dirname, "..");
const HELPER = path.join(SRC, "lib", "api-pt.ts");

function walk(dir: string): string[] {
  return fs.readdirSync(dir, { withFileTypes: true }).flatMap((e) => {
    const full = path.join(dir, e.name);
    if (e.isDirectory()) return walk(full);
    return /\.(ts|tsx)$/.test(e.name) ? [full] : [];
  });
}

describe("api/pt literals", () => {
  it("only the apiPt helper may spell the /api/pt path", () => {
    const offenders = walk(SRC)
      .filter((f) => f !== HELPER && !/\.test\.(ts|tsx)$/.test(f))
      .filter((f) => /["'`]\/api\/pt/.test(fs.readFileSync(f, "utf8")))
      .map((f) => path.relative(SRC, f));
    expect(offenders).toEqual([]);
  });
});
