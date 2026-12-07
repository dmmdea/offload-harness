// node --test render/is-main.test.mjs
import { test } from "node:test";
import assert from "node:assert";
import { writeFileSync } from "node:fs";
import { join, relative } from "node:path";
import { pathToFileURL } from "node:url";
import { isMainModule } from "./is-main.mjs";
import { scratchDir } from "./test-scratch.mjs";

test("isMainModule matches exact path, relative path, and win32 drive-letter case", (t) => {
  const dir = scratchDir(t, "is-main-");
  const script = join(dir, "entry.mjs");
  writeFileSync(script, "// test\n");
  const url = pathToFileURL(script).href;

  assert.equal(isMainModule(url, script), true);
  assert.equal(isMainModule(url, relative(process.cwd(), script)), true);
  assert.equal(isMainModule(url, ""), false);
  assert.equal(isMainModule(url, undefined), false);
  assert.equal(isMainModule(url, "-"), false);
  assert.equal(isMainModule("file:///nonexistent/[eval1]", "-"), false);
  assert.equal(isMainModule(url, join(dir, "other.mjs")), false);

  if (process.platform === "win32" && /^[A-Za-z]:/.test(script)) {
    const flipped = (script[0] === script[0].toUpperCase() ? script[0].toLowerCase() : script[0].toUpperCase()) + script.slice(1);
    assert.equal(isMainModule(url, flipped), true, "drive-letter case flip must still match on Windows");
  }
});
