// is-main.mjs — cross-platform ESM CLI entrypoint guard for render/*.mjs.
//
// Plain `import.meta.url === pathToFileURL(process.argv[1]).href` fails on
// Windows whenever drive-letter casing differs (`d:\` vs `D:\`), when a path
// crosses a junction/symlink, or when argv[1] is relative. Resolve both sides
// with realpathSync (falling back to path.resolve) and fold case on win32.
import { realpathSync } from "node:fs";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";

function canonicalPath(p) {
  const abs = resolve(p);
  let real = abs;
  try {
    real = realpathSync(abs);
  } catch {
    real = abs;
  }
  return process.platform === "win32" ? real.toLowerCase() : real;
}

export function isMainModule(metaUrl, argv1 = process.argv[1]) {
  if (!metaUrl || !argv1 || argv1 === "-") return false;
  let modPath;
  try {
    modPath = fileURLToPath(metaUrl);
  } catch {
    return false;
  }
  return canonicalPath(modPath) === canonicalPath(argv1);
}
