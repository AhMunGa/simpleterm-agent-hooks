// Drives our mod in Claude Code (plugins/claude/hooks/register.js) with a fake `$` (tests only).
//   node tests/claude_harness.mjs <register.js as .mjs> <scenario, a JSON file>
// scenario: {env, sid, usage, steps: [{event, input?, sid?, usage?, env?, fail?: ["fs.rename", ...], after?: {sid?, usage?}}]}
// A step raises the event with its input; sid, usage and env hold from then on, after: from when the hooks beneath the
// mod are through. fail: these calls reject in this step. The timers a step set run at its end. $.fs works on the real
// disk as Claude Code's does: write and rename make the folders that are missing.
// Prints, as JSON on the last line, for each step the calls the mod made on `$`, the milliseconds of its timers and
// what the hook answered.
import * as fs from "node:fs/promises";
import { dirname } from "node:path";
import { pathToFileURL } from "node:url";

const [file, scenario] = process.argv.slice(2);
const now = JSON.parse(await fs.readFile(scenario, "utf8"));
const mod = await import(pathToFileURL(file).href);
let calls = [], timers = [], fail = [];
const call = (name, run) => async (...args) => {
  calls.push([name, ...args.filter((a) => typeof a !== "function")]);
  if (fail.includes(name)) throw new Error(name + " failed: refused");
  return run(...args);
};
const $ = {
  env: { get: call("env.get", (k) => now.env[k]) },
  session: { id: call("session.id", () => now.sid), usage: call("session.usage", () => now.usage) },
  clock: { after: (ms, fn) => { timers.push([ms, fn]); return { cancel() {} }; } },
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
mod.register((event, matcher, hook) => hooks.push(hook ? { event, matcher, hook } : { event, matcher: {}, hook: matcher }));
const out = [];
for (const step of now.steps) {
  for (const k of ["sid", "usage", "env"]) if (k in step) now[k] = step[k];
  [calls, timers, fail] = [[], [], step.fail || []];
  const e = Object.freeze(step.input || {});
  let answer = "beneath";
  for (const h of hooks) {
    if (h.event !== step.event || Object.entries(h.matcher).some(([k, v]) => e[k] !== v)) continue;
    answer = await h.hook($, e, async (got) => {
      Object.assign(now, step.after || {});
      return got === e ? "beneath" : "changed";
    });
  }
  const waits = timers.map(([ms]) => ms);
  for (const [, fn] of timers) await fn();
  out.push({ calls, waits, answer });
}
console.log(JSON.stringify(out));
