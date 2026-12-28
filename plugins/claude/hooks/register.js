// Runs inside Claude Code, the only place that knows what its context is made of, and writes that for the SimpleTerm
// app: ~/.simpleterm/run/context.claude.<session>.json (SimpleTerm if/context-breakdown). Names and sizes alone: no text
// of a message, of a tool's input or of its output is read or written, and no model is asked. What fails here changes
// nothing: the app then shows the size of the whole.
//
// (Claude Code reads this file before it runs it: a function that is given $ is declared at the top of the file, and the
// name of a variable of the environment is written out.)

const MOST = 500 // names in a part
const LONGEST = 300 // characters of a name
const LARGEST = 512 * 1024 // bytes the app reads

// The new file, until it takes the place of the old one. One name for each process.
const fresh = '.new-' + Math.random().toString(36).slice(2)

export function register(on) {
  // After each turn of the session itself: a subagent's raises none [measured 2.1.358].
  on('session.measure', async ($, e, next) => {
    if (e.agentId === undefined) await put($)
    return next(e)
  })
  // A compaction raises none either, and counts only once its hooks are through [measured 2.1.358]. (session.compact
  // would hand us the conversation.)
  on('classic.SessionStart', { source: 'compact' }, async ($, e, next) => {
    const done = await next(e)
    if (e.agent_id === undefined) $.clock.after(1000, () => put($, e.session_id))
    return done
  })
}

// put writes the file of the session. compacted: the id of the one that was compacted just now.
async function put($, compacted) {
  try {
    // A worker of another session, or one that only asks for the limits, tells nothing (the program's own rule).
    if ((await $.env.get('SIMPLETERM_SUBAGENT')) === '1' || (await $.env.get('SIMPLETERM_TEAM'))) return
    if ((await $.env.get('SIMPLETERM_PROBE')) === '1') return
    const windows = (await $.env.get('OS')) === 'Windows_NT'
    const home = windows ? await $.env.get('USERPROFILE') : await $.env.get('HOME')
    const sid = await $.session.id()
    if (!home || !/^[A-Za-z0-9-]{8,64}$/.test(sid) || (compacted && compacted !== sid)) return
    // $.fs.write would make the folder: without it SimpleTerm is not set up here.
    const run = home + '/.simpleterm/run'
    if ((await $.fs.stat(run)).kind !== 'dir') return
    const { context } = await $.session.usage({ breakdown: 'summary' })
    const text = breakdown(sid, context, compacted !== undefined)
    if (text === undefined) return
    const file = run + '/context.claude.' + sid + '.json'
    try {
      await $.fs.write(file + fresh, text)
      await $.fs.rename(file + fresh, file)
    } catch {
      await $.fs.remove(file + fresh)
    }
  } catch {
    // (No folder, a disk that is full, a call that was refused.)
  }
}

// breakdown is the text of the file, undefined where there is nothing to tell. Until the first answer after a
// compaction Claude Code has no count of the whole, only its estimate: estimated takes that.
export function breakdown(sid, context, estimated) {
  const b = context?.breakdown
  const used = size(context?.tokens) || (estimated ? size(b?.totalTokens) : 0)
  // (Not rawMaxTokens: that is the smaller window a user can set for auto-compact.)
  const win = size(context?.window)
  if (!b || !used || !win) return undefined
  const at = size(b.autoCompactThreshold)
  const compact = b.isAutoCompactEnabled === false ? false : at && at <= win ? at : undefined
  let text
  for (const most of [MOST, 50, 0]) {
    text = JSON.stringify({ v: 1, sid, used, win, compact, parts: parts(b, most) })
    // (A character is 3 bytes of UTF-8 at most.)
    if (text.length * 3 <= LARGEST) break
  }
  return text
}

function size(n) {
  return Number.isFinite(n) && n > 0 ? Math.round(n) : 0
}

// parts are what takes room now. What is loaded on demand only, the free space and the room kept for a compaction are
// not in the whole, and not here.
function parts(b, most) {
  const row = (...ids) => (b.categories ?? []).reduce((sum, c) => sum + (ids.includes(c.id) ? size(c.tokens) : 0), 0)
  const said = b.messageBreakdown
  const tools = said ? size(said.toolCallTokens) + size(said.toolResultTokens) : 0
  const servers = new Map()
  for (const t of b.mcpTools ?? []) {
    if (t.isLoaded) servers.set(t.serverName, (servers.get(t.serverName) ?? 0) + size(t.tokens))
  }
  const all = [
    ['tool_results', tools, said?.toolCallsByType?.map((t) => [t.name, size(t.callTokens) + size(t.resultTokens)])],
    [said ? 'messages' : 'conversation', row('messages') - tools],
    ['mcp', row('mcp_tools', 'mcp_instructions'), [...servers]],
    ['tools', row('system_tools')],
    ['instructions', row('memory_files'), b.memoryFiles?.map((f) => [f.path, size(f.tokens)])],
    ['skills', row('skills'), b.skills?.skillFrontmatter?.map((s) => [s.name, size(s.tokens)])],
    ['subagents', row('custom_agents'), b.agents?.map((a) => [a.agentType, size(a.tokens)])],
    ['system', row('system_prompt')],
  ]
  return all.filter(([, tok]) => tok > 0).map(([id, tok, named]) => {
    const items = (named ?? []).filter(([name, n]) => typeof name === 'string' && name.trim() && n > 0)
      .sort((x, y) => y[1] - x[1]).slice(0, most).map(([name, n]) => [name.slice(0, LONGEST), n])
    return items.length > 0 ? { id, tok, items } : { id, tok }
  })
}
