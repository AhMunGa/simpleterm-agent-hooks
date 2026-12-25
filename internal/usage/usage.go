// Package usage reads what the agents' own files and answers say of an account's limits
// (SimpleTerm if/usage-report-agents) and keeps it in the host's cache (if/usage-cache).
// Numbers stay the text they came as. Nothing here keeps a token, a name or an error text.
package usage

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/jsonx"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// Window is one limit of an account. Reset 0: it has not started (Pct is 0).
type Window struct {
	ID, Pct    string
	Min, Reset int64
	Src        string // ask, file or vendor
	At         int64  // when the value was true, 0 unknown
}

// Report is what one source said of an account.
type Report struct {
	Windows []Window
	Plan    string
	Reached bool
}

// Context is how full a session's context window is.
type Context struct {
	Used, Win int64
	HasWin    bool
}

const (
	tailSmall = 256 << 10
	tailLarge = 2 << 20
	maxItems  = 24
)

var (
	reISO  = regexp.MustCompile("^([0-9]{4}-[0-9]{2}-[0-9]{2})[Tt ]([0-9]{2}:[0-9]{2}:[0-9]{2})(?:[.][0-9]+)?([Zz]|[+-][0-9]{2}:?[0-9]{2})$")
	rePlan = regexp.MustCompile("^[A-Za-z0-9_-]+$")
	reID   = regexp.MustCompile("^[A-Za-z0-9._-]{1,64}$")
)

func isoTime(s string) (time.Time, bool) {
	m := reISO.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}
	z := strings.ToUpper(m[3])
	if len(z) == 5 {
		z = z[:3] + ":" + z[3:]
	}
	t, err := time.Parse(time.RFC3339, m[1]+"T"+m[2]+z)
	return t, err == nil
}

// Epoch is an ISO 8601 date-time in epoch seconds, its fraction dropped.
func Epoch(s string) (int64, bool) {
	t, ok := isoTime(s)
	return t.Unix(), ok
}

// monthBefore is the minutes from a month before t to t; a day the earlier month lacks is
// its last one.
func monthBefore(t time.Time) int64 {
	y, m, d := t.Date()
	last := time.Date(y, m, 0, 0, 0, 0, 0, t.Location()).Day()
	h, mi, s := t.Clock()
	return int64(t.Sub(time.Date(y, m-1, min(d, last), h, mi, s, 0, t.Location())) / time.Minute)
}

// leftToUsed is 100 less the remaining part (its percentage when scale is 1, a fraction when
// 100), exactly, what is below 6 decimals dropped.
func leftToUsed(v string, scale int64) (string, bool) {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || !(f >= 0 && f*float64(scale) <= 100) || len(v) > 40 {
		return "", false
	}
	if strings.ContainsAny(v, "eE") {
		v = strconv.FormatFloat(f, 'f', 12, 64)
	}
	r, ok := new(big.Rat).SetString(v)
	if !ok {
		return "", false
	}
	const micro = 1000000
	r.Mul(r, big.NewRat(scale*micro, 1))
	n := 100*micro - new(big.Int).Quo(r.Num(), r.Denom()).Int64()
	s := strconv.FormatInt(n/micro, 10)
	if frac := strings.TrimRight(strconv.FormatInt(micro+n%micro, 10)[1:], "0"); frac != "" {
		s += "." + frac
	}
	return s, true
}

func isZero(pct string) bool { return strings.Trim(pct, "0.") == "" }

// pctOK: a decimal from 0 to 100, as the app takes it.
func pctOK(v string) bool {
	f, err := strconv.ParseFloat(v, 64)
	return jsonx.IsDec(v) && err == nil && f <= 100
}

func idPart(v string) string {
	return strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || strings.ContainsRune("_.-", r) {
			return r
		}
		return -1
	}, v)
}

// newest calls parse with the last 8 lines of a file that match, the newest first: those of
// its last 256 KiB, then of its last 2 MiB when parse was not content.
func newest(file string, match func(string) bool, parse func([]string) bool) {
	for _, n := range [...]int64{tailSmall, tailLarge} {
		s, cut, err := sys.Tail(file, n)
		if err != nil {
			return
		}
		if cut {
			_, s, _ = strings.Cut(s, "\n")
		}
		var ls []string
		for s = strings.TrimSuffix(s, "\n"); s != "" && len(ls) < 8; {
			k := strings.LastIndexByte(s, '\n')
			if l := s[k+1:]; match(l) {
				ls = append(ls, l)
			}
			s = s[:max(k, 0)]
		}
		if parse(ls) || !cut {
			return
		}
	}
}

// Claude reads a Claude Code transcript: the context of the newest main-thread answer (input,
// cache creation and cache read, the status line's formula) or, when a compaction came after
// it, what that left, and the model. Message text is not looked at.
func Claude(file string) (ctx int64, model string, ok bool) {
	newest(file, func(l string) bool {
		return strings.Contains(l, "\"compact_boundary\"") || (strings.Contains(l, "\"usage\":{") && strings.Contains(l, "\"type\":\"assistant\""))
	}, func(ls []string) bool {
		ctx, model, ok = 0, "", false
		for _, l := range ls {
			const u = "message.usage."
			g := jsonx.GetMap(l, "type", "isSidechain", "subtype", "message.model", u+"input_tokens", u+"cache_creation_input_tokens",
				u+"cache_read_input_tokens", u+"cache_creation.ephemeral_5m_input_tokens", u+"cache_creation.ephemeral_1h_input_tokens",
				"compactMetadata.postTokens")
			n := func(k string) int64 { v, _ := sys.Uint(g[k]); return v }
			if g["type"] == "system" {
				if v, is := sys.Uint(g["compactMetadata.postTokens"]); is && !ok && g["subtype"] == "compact_boundary" {
					ctx, ok = v, true
				}
				continue
			}
			if g["type"] != "assistant" || g["isSidechain"] == "true" || g["message.model"] == "<synthetic>" {
				continue
			}
			if !ok {
				in, is := sys.Uint(g[u+"input_tokens"])
				if !is {
					continue
				}
				made := n(u + "cache_creation_input_tokens")
				if made == 0 {
					made = n(u+"cache_creation.ephemeral_5m_input_tokens") + n(u+"cache_creation.ephemeral_1h_input_tokens")
				}
				ctx, ok = in+made+n(u+"cache_read_input_tokens"), true
			}
			if model = g["message.model"]; model != "" {
				break
			}
		}
		return ok && model != ""
	})
	return ctx, model, ok
}

// Codex reads a Codex rollout: the newest token_count with a context and the newest with rate
// limits. hasCtx is false without a context.
func Codex(file string) (c Context, r Report, hasCtx, hasLims bool) {
	newest(file, func(l string) bool { return strings.Contains(l, "\"token_count\"") }, func(ls []string) bool {
		c, r, hasCtx, hasLims = Context{}, Report{}, false, false
		for _, l := range ls {
			const in, rl = "payload.info.", "payload.rate_limits."
			g := jsonx.GetMap(l, "timestamp", "payload.type", in+"last_token_usage.total_tokens", in+"model_context_window", rl+"limit_id",
				rl+"primary.used_percent", rl+"primary.window_minutes", rl+"primary.resets_at", rl+"secondary.used_percent",
				rl+"secondary.window_minutes", rl+"secondary.resets_at", rl+"plan_type", rl+"rate_limit_reached_type")
			if g["payload.type"] != "token_count" {
				continue
			}
			if v, is := sys.Uint(g[in+"last_token_usage.total_tokens"]); is && !hasCtx {
				hasCtx = true
				c.Used = v
				c.Win, c.HasWin = sys.Uint(g[in+"model_context_window"])
			}
			_, used := g[rl+"primary.used_percent"]
			_, plan := g[rl+"plan_type"]
			if !hasLims && (used || plan) {
				hasLims = true
				// The record's time is when Codex learned these values.
				at, _ := Epoch(g["timestamp"])
				id := idPart(g[rl+"limit_id"])
				// (A null limit_id: the ask names that limit codex too.)
				if id == "" || id == "null" {
					id = "codex"
				}
				for _, w := range [...]string{"primary", "secondary"} {
					p := rl + w + "."
					r.add(id+"."+w, g[p+"used_percent"], g[p+"window_minutes"], g[p+"resets_at"], "file", at)
				}
				if v := g[rl+"plan_type"]; rePlan.MatchString(v) && v != "null" {
					r.Plan = v
				}
				v := g[rl+"rate_limit_reached_type"]
				r.Reached = v != "" && v != "null" && v != "false"
			}
			if hasCtx && hasLims {
				break
			}
		}
		return hasCtx
	})
	return c, r, hasCtx, hasLims
}

// add takes a window given as text. Nothing used and no reset: it has not started, which
// counts only with the time of the value.
func (r *Report) add(id, pct, minutes, reset, src string, at int64) {
	m, ok := sys.Uint(minutes)
	e, started := sys.Uint(reset)
	if !ok || !jsonx.IsDec(pct) || (!started && !(at > 0 && isZero(pct) && (reset == "" || reset == "null"))) {
		return
	}
	r.Windows = append(r.Windows, Window{ID: id, Pct: pct, Min: m, Reset: e, Src: src, At: at})
}

// CopilotEvents reads the quota of the newest model call in a Copilot session's events. An
// item counts when it is not unlimited and has requests; the window is the month before its
// reset.
func CopilotEvents(file string) (r Report) {
	s, _, err := sys.Tail(file, tailSmall)
	if err != nil {
		return r
	}
	line := ""
	sys.Lines(s, func(l string) {
		if strings.Contains(l, "\"quotaSnapshots\"") && strings.Contains(l, "\"model.model_call_success\"") {
			line = l
		}
	})
	if line == "" {
		return r
	}
	const pre = "data.quotaSnapshots."
	facts := jsonx.Facts(line)
	m := jsonx.Map(facts)
	at, _ := Epoch(m["timestamp"].V)
	seen := map[string]bool{}
	for _, l := range facts {
		k, _, ok := strings.Cut(strings.TrimPrefix(l.P, pre), ".")
		if !ok || !strings.HasPrefix(l.P, pre) || seen[k] {
			continue
		}
		seen[k] = true
		v := func(f string) string { return m[pre+k+"."+f].V }
		n, _ := sys.Uint(v("entitlementRequests"))
		if v("isUnlimitedEntitlement") == "false" && n > 0 && jsonx.IsDec(v("remainingPercentage")) {
			r.month(k, v("remainingPercentage"), v("resetDate"), 0, at)
		}
	}
	return r
}

func (r *Report) month(item, left, date string, epoch, at int64) {
	t, ok := isoTime(date)
	if epoch > 0 {
		t, ok = time.Unix(epoch, 0).UTC(), true
	}
	pct, good := leftToUsed(left, 1)
	if id := idPart(item); id != "" && ok && good && len(r.Windows) < maxItems && t.Unix() > 0 {
		r.Windows = append(r.Windows, Window{ID: "copilot." + id, Pct: pct, Min: monthBefore(t), Reset: t.Unix(), Src: "file", At: at})
	}
}

// copilotCaches are the folders where Copilot CLI may keep its last account answer. Those of
// the user's cache folder belong to the default account.
func (a Account) copilotCaches() (out []string) {
	add := func(p ...string) {
		if p[0] != "" {
			out = append(out, filepath.Join(filepath.Join(p...), "copilot-user-cache.json"))
		}
	}
	add(os.Getenv("COPILOT_CACHE_HOME"))
	add(a.Dir)
	if a.Var != "" {
		return out
	}
	if sys.Windows {
		add(os.Getenv("LOCALAPPDATA"), "copilot")
	} else {
		add(sys.Home(), "Library", "Caches", "copilot")
		add(os.Getenv("XDG_CACHE_HOME"), "copilot")
	}
	add(sys.Home(), ".cache", "copilot")
	return out
}

// CopilotCache reads Copilot CLI's copy of its account answer: JSON below // lines, an entry
// per login, of which the one fetched last counts. The file also names the logins: only the
// quota is taken.
func (a Account) CopilotCache() (r Report) {
	for _, f := range a.copilotCaches() {
		s, err := sys.Head(f, 1<<20)
		if err != nil {
			continue
		}
		var b strings.Builder
		sys.Lines(s, func(l string) {
			if !strings.HasPrefix(strings.TrimLeft(l, " \t\xef\xbb\xbf"), "//") {
				b.WriteString(l + "\n")
			}
		})
		var doc struct {
			Logins map[string]json.RawMessage `json:"copilotUserCache"`
		}
		if json.Unmarshal([]byte(b.String()), &doc) != nil {
			continue
		}
		var last int64
		for _, raw := range doc.Logins {
			var e struct {
				At       string `json:"retrievedAt"`
				Response struct {
					Reset string                     `json:"quota_reset_date_utc"`
					Items map[string]json.RawMessage `json:"quota_snapshots"`
				} `json:"response"`
			}
			if json.Unmarshal(raw, &e) != nil || len(e.Response.Items) == 0 {
				continue
			}
			at, ok := Epoch(e.At)
			if !ok || at <= last {
				continue
			}
			last, r = at, Report{}
			names := make([]string, 0, len(e.Response.Items))
			for k := range e.Response.Items {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				var q struct {
					Entitlement json.Number `json:"entitlement"`
					Left        json.Number `json:"percent_remaining"`
					Unlimited   *bool       `json:"unlimited"`
					Reset       json.Number `json:"quota_reset_at"`
				}
				if json.Unmarshal(e.Response.Items[k], &q) != nil || q.Unlimited == nil || *q.Unlimited {
					continue
				}
				n, _ := q.Entitlement.Float64()
				own, _ := q.Reset.Int64()
				if n > 0 && jsonx.IsDec(q.Left.String()) {
					r.month(k, q.Left.String(), e.Response.Reset, own, at)
				}
			}
		}
		if last > 0 {
			return r
		}
	}
	return r
}

// Merge takes the windows of o that are newer than those here, or not here yet.
func (r *Report) Merge(o Report) {
	for _, w := range o.Windows {
		k := 0
		for k < len(r.Windows) && r.Windows[k].ID != w.ID {
			k++
		}
		if k == len(r.Windows) {
			r.Windows = append(r.Windows, w)
		} else if w.At > r.Windows[k].At {
			r.Windows[k] = w
		}
	}
}

// GrokCost is the cost object of a Grok session's usage.json, "" without one: its tokens, and what they
// cost where that is known. A session that went on from 1.x to 2.x, or back, has two files, and each counts
// from 0 what was used in its own [measured 1.0.104, 2.0.25: five turns, to and fro]: the numbers are
// added, and one that a file does not say is not told, for it would be less than was used. 2.x wrote no
// dollars so far. costUsdTicks are 10^-10 USD each; what is below a micro-dollar is dropped.
func GrokCost(home, sid string) string {
	var parts []map[string]string
	own, old := grokFiles(home, sid, "usage.json")
	for _, f := range [...]string{own, old} {
		if f != "" {
			parts = append(parts, jsonx.GetMap(grokHead(f), "session.costUsdTicks", "session.inputTokens", "session.outputTokens"))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	total := func(k string) string {
		sum := uint64(0)
		for _, p := range parts {
			n, err := strconv.ParseUint(p["session."+k], 10, 62)
			if err != nil {
				return ""
			}
			sum += n
		}
		return strconv.FormatUint(sum, 10)
	}
	var kv []string
	if t := total("costUsdTicks"); t != "" {
		t = strings.TrimLeft(t, "0")
		t = "0000000" + t[:max(len(t)-4, 0)]
		usd := strings.TrimLeft(t[:len(t)-6], "0")
		if usd == "" {
			usd = "0"
		}
		if f := strings.TrimRight(t[len(t)-6:], "0"); f != "" {
			usd += "." + f
		}
		kv = append(kv, "\"usd\":"+usd)
	}
	for _, k := range [...][2]string{{"tok_in", "inputTokens"}, {"tok_out", "outputTokens"}} {
		if v := total(k[1]); v != "" {
			kv = append(kv, "\""+k[0]+"\":"+v)
		}
	}
	if len(kv) == 0 {
		return ""
	}
	return ",\"cost\":{" + strings.Join(kv, ",") + ",\"scope\":\"session\"}"
}

// GrokModel is the model and the effort a Grok session runs on now, JSON-escaped as read: Grok writes
// both as the session starts and at every /model and /effort, 1.x into its summary.json [measured
// 1.0.104], 2.x into grok-session-effort, a line each [measured 2.0.25]. Each writes its own again as it
// goes on with a session of the other, so the one that changed last tells. The effort is "" for a model
// without one.
func GrokModel(home, sid string) (model, effort string) {
	own, _ := grokFiles(home, sid, "grok-session-effort")
	_, old := grokFiles(home, sid, "summary.json")
	if own != "" && !sys.Newer(old, own) {
		model, effort, _ = strings.Cut(strings.TrimRight(strings.ReplaceAll(grokHead(own), "\r", ""), "\n"), "\n")
		if reGrokModel.MatchString(model) {
			if !reGrokModel.MatchString(effort) {
				effort = ""
			}
			return model, effort
		}
	}
	g := jsonx.GetMap(grokHead(old), "current_model_id", "reasoning_effort")
	return g["current_model_id"], g["reasoning_effort"]
}

// GrokTitle is the title that Grok 2.x gave a session, JSON-escaped as read: in its meta.json since its
// first answer, "" before [measured 2.0.25].
func GrokTitle(home, sid string) string {
	own, _ := grokFiles(home, sid, "meta.json")
	return jsonx.GetMap(grokHead(own), "title")["title"]
}

// (A model's id is the user's own word for one in config.toml. No byte that JSON escapes.)
var reGrokModel = regexp.MustCompile(`^[^\x00-\x1f"\\]{1,200}$`)

// grokFiles are where file name of a Grok session is, "" where it is not: own in the folder that 2.x has
// for each session, old in 1.x's. One that went on from the one to the other has both.
func grokFiles(home, sid, name string) (own, old string) {
	if own = filepath.Join(home, "agent-host", "sessions", sid, name); !sys.IsFile(own) {
		own = ""
	}
	if fs, _ := filepath.Glob(filepath.Join(globQuote(home), "sessions", "*", sid, name)); len(fs) > 0 {
		old = fs[len(fs)-1]
	}
	return own, old
}

func grokHead(f string) string {
	if f == "" {
		return ""
	}
	s, _ := sys.Head(f, 262144)
	return s
}

func globQuote(p string) string {
	if sys.Windows {
		return p
	}
	return strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[").Replace(p)
}

// --- answers --------------------------------------------------------------------------------

// How an ask failed (uq.err of if/usage-ask#run). Spent is not sent: the answer shows that
// the ask used the model, so that version is never asked again.
const (
	NotSubscriber = "not-subscriber"
	Auth          = "auth"
	Locked        = "login_locked"
	Timeout       = "timeout"
	Failed        = "failed"
	Spent         = "spent"
)

var reZero = regexp.MustCompile("^0([.]0+)?$")

// ClaudeAnswer reads Claude Code's get_usage control response. Its error is a sentence: whether there is a sign-in
// says `claude auth status` (in).
func ClaudeAnswer(line string, in func() bool, at int64) (r Report, fail string) {
	facts := jsonx.Facts(line)
	m := jsonx.Map(facts)
	if m["response.subtype"].V != "success" {
		if !in() {
			return r, Auth
		}
		return r, Failed
	}
	const b = "response.response."
	// The ask's own session: any cost, API time or model use is model use.
	if !reZero.MatchString(m[b+"session.total_cost_usd"].V) || !reZero.MatchString(m[b+"session.total_api_duration_ms"].V) {
		return r, Spent
	}
	for _, l := range facts {
		if strings.HasPrefix(l.P, b+"session.model_usage.") {
			return r, Spent
		}
	}
	if m[b+"rate_limits_available"].V == "false" {
		return r, NotSubscriber
	}
	const lim = b + "rate_limits."
	has := func(p string) bool { _, ok := m[p]; return ok }
	// Limits there but not known now (traffic turned off, a failed refresh): nothing to show,
	// not 0 percent.
	if !has(lim+"five_hour.utilization") && !has(lim+"seven_day.utilization") && !has(lim+"model_scoped.0.utilization") {
		return r, Failed
	}
	if p := m[b+"subscription_type"]; p.T == 's' && rePlan.MatchString(p.V) {
		r.Plan = p.V
	}
	win := func(id, p, minutes string) {
		u, t := m[p+".utilization"], m[p+".resets_at"].V
		if e, ok := Epoch(t); ok {
			t = strconv.FormatInt(e, 10)
		} else if t != "" && t != "null" {
			return
		}
		if u.T == 'r' {
			r.add(id, u.V, minutes, t, "ask", at)
		}
	}
	win("five_hour", lim+"five_hour", "300")
	win("seven_day", lim+"seven_day", "10080")
	for k := range 16 {
		p := lim + "model_scoped." + strconv.Itoa(k)
		if !has(p + ".display_name") {
			break
		}
		if id := ModelID(m[p+".display_name"].V); id != "" {
			win(id, p, "10080")
		}
	}
	return r, ""
}

// ModelID is the window id of a model's weekly limit: every byte that an id cannot have as -.
func ModelID(name string) string {
	if name == "" {
		return ""
	}
	b := []byte("seven_day." + name)
	for i, c := range b {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && strings.IndexByte("._-", c) < 0 {
			b[i] = '-'
		}
	}
	return string(b[:min(len(b), 64)])
}

// CodexAnswer reads the reply of Codex's app-server to account/rateLimits/read; account is its reply to
// account/read, whose account.type says why there are no limits: null without a sign-in, and only chatgpt has
// some (openai/codex codex-rs/app-server-protocol v2/account.rs).
func CodexAnswer(line, account string, at int64) (r Report, fail string) {
	facts := jsonx.Facts(line)
	m := jsonx.Map(facts)
	_, msg := m["error.message"]
	_, code := m["error.code"]
	if msg || code {
		// (The message may hold the backend's answer: it goes nowhere.)
		a := jsonx.Map(jsonx.Facts(account))
		switch by := a["result.account.type"]; {
		case a["result.account"].T == 'r':
			return r, Auth
		case by.T == 's' && by.V != "chatgpt":
			return r, NotSubscriber
		}
		return r, Failed
	}
	snap := func(b, key string) {
		id := key
		if l := m[b+".limitId"]; l.T == 's' {
			id = l.V
		}
		if id = idPart(id); id == "" {
			id = "codex"
		}
		for _, w := range [...]string{"primary", "secondary"} {
			p := b + "." + w + "."
			r.add(id+"."+w, m[p+"usedPercent"].V, m[p+"windowDurationMins"].V, m[p+"resetsAt"].V, "ask", at)
		}
		if p := m[b+".planType"]; r.Plan == "" && p.T == 's' && rePlan.MatchString(p.V) {
			r.Plan = p.V
		}
		r.Reached = r.Reached || m[b+".rateLimitReachedType"].T == 's'
	}
	const by = "result.rateLimitsByLimitId."
	seen := map[string]bool{}
	for _, l := range facts {
		if k, ok := strings.CutPrefix(l.P, by); ok {
			if k, _, _ = strings.Cut(k, "."); !seen[k] {
				seen[k] = true
				snap(by+k, k)
			}
		}
	}
	if len(seen) == 0 {
		snap("result.rateLimits", "codex")
		if _, ok := m["result.rateLimits.limitId"]; !ok && len(r.Windows) == 0 && r.Plan == "" && !r.Reached {
			return r, Failed
		}
	}
	return r, ""
}

// agy's words for a keychain or keyring this session cannot open, and for no login.
var (
	reLocked    = regexp.MustCompile("(?i)interaction (is )?not allowed|-25308|(keychain|keyring|collection).*lock")
	reSignedOut = regexp.MustCompile("(?i)sign in|signed out|not (signed|logged) in|please log ?in|log ?in required|authentication required|unauthenticated|invalid_grant")
)

func agyLogin(s string) string {
	switch {
	case reLocked.MatchString(s):
		return Locked
	case reSignedOut.MatchString(s):
		return Auth
	}
	return ""
}

// AgyAnswer reads what agy usage --json printed. Its error output is only matched. keychain:
// macOS does not open the login keychain to this session, so agy's asking to sign in does not
// say that there is no login.
func AgyAnswer(out, errOut string, keychain bool, at int64) (r Report, fail string) {
	positive := func(v string) bool { f, err := strconv.ParseFloat(v, 64); return err == nil && f > 0 }
	docs := strings.Split(out, "\n")
	if json.Valid([]byte(out)) {
		docs = []string{out}
	}
	fail = agyLogin(errOut)
	for _, d := range docs {
		d = strings.TrimSpace(d)
		if !strings.HasPrefix(d, "{") {
			if e := agyLogin(d); e != "" && fail != Locked {
				fail = e
			}
			continue
		}
		facts := jsonx.Facts(d)
		m := jsonx.Map(facts)
		if v := m["conversation_id"]; v.T == 's' && v.V != "" {
			return r, Spent
		}
		for _, l := range facts {
			p, own := strings.CutPrefix(l.P, "usage.")
			switch {
			case strings.Contains(p, ".") || l.T != 'r' || !positive(l.V):
			case p == "num_turns", p == "cost", p == "cost_usd", p == "total_cost", p == "total_cost_usd", own && strings.HasSuffix(p, "_tokens"):
				return r, Spent
			}
		}
		if m["command.name"].V == "usage" {
			for _, l := range facts {
				p, ok := strings.CutSuffix(l.P, ".remaining_fraction")
				id, minutes := m[p+".id"], map[string]string{"5h": "300", "weekly": "10080"}[m[p+".window"].V]
				if !ok || !strings.HasPrefix(p, "command.data.groups.") || l.T != 'r' || id.T != 's' || len(id.V) > 60 || !reID.MatchString(id.V) ||
					minutes == "" || m[p+".disabled"].V == "true" || len(r.Windows) >= maxItems {
					continue
				}
				reset := ""
				if e, is := Epoch(m[p+".reset_time"].V); is && e > 0 {
					reset = strconv.FormatInt(e, 10)
				}
				if pct, good := leftToUsed(l.V, 100); good {
					r.add("agy."+id.V, pct, minutes, reset, "ask", at)
				}
			}
			return r, ""
		}
		if m["status"].V == "ERROR" {
			if e := agyLogin(m["error"].V); e != "" && fail != Locked {
				fail = e
			}
		}
	}
	switch {
	case fail == Auth && keychain:
		return r, Locked
	case fail == "":
		return r, Failed
	}
	return r, fail
}
