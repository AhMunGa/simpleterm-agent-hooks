// Drives our mod in Claude Code (plugins/claude/hooks/register.js) with a fake `$` (tests only).
//   node tests/claude_harness.mjs <register.js as .mjs> <scenario, a JSON file>
// scenario: {env, sid, usage, steps: [{event, input?, sid?, usage?, env?, fail?: ["fs.rename", ...]}]}
// A step raises the event with its input; sid, usage and env hold from then on. fail: these calls reject in this step.
// $.fs works on the real disk as Claude Code's does: write and rename make the folders that are missing.
// Prints, as JSON on the last line, for each step the events the mod registered for, the calls it made on `$` and what
// its hook answered.
import * as fs from "node:fs/promises";
import { dirname } from "node:path";
import { pathToFileURL } from "node:url";

const [file, scenario] = process.argv.slice(2);
const now = JSON.parse(await fs.readFile(scenario, "utf8"));
const mod = await import(pathToFileURL(file).href);
let calls = [], fail = [];
const call = (name, run) => async (...args) => {
  calls.push([name, ...args]);
  if (fail.includes(name)) throw new Error(name + " failed: refused");
  return run(...args);
};
const $ = {
  env: { get: call("env.get", (k) => now.env[k]) },
  session: { id: call("session.id", () => now.sid), usage: call("session.usage", () => now.usage) },
  fs: {
    stat: call("fs.stat", async (p) => ({ kind: (await fs.stat(p)).isDirectory() ? "dir" : "file" })),
    write: call("fs.write", async (p, text) => {
      await fs.mkdir(dirname(p), { recursive: true });
      await fs.writeFile(p, text, { mode: 0o600 });
    }),
    rename: call("fs.rename", async (a, b) => {
      await fs.mkdir(dirname(b), { recursive: true });
      await fs.rename(a, b);
    }),
    remove: call("fs.remove", (p) => fs.rm(p)),
  },
};
const hooks = [];
mod.register((event, hook) => hooks.push({ event, hook }));
const out = [];
for (const step of now.steps) {
  for (const k of ["sid", "usage", "env"]) if (k in step) now[k] = step[k];
  [calls, fail] = [[], step.fail || []];
  const e = Object.freeze(step.input || {});
  let answer = "beneath";
  for (const h of hooks) {
    if (h.event === step.event) answer = await h.hook($, e, async (got) => (got === e ? "beneath" : "changed"));
  }
  out.push({ on: hooks.map((h) => h.event), calls, answer });
}
console.log(JSON.stringify(out));
