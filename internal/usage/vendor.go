package usage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// The vendors' own usage addresses, asked with the login the agent keeps on this host: the
// fallback for what the cache does not have. A login is read for this one request and goes
// nowhere else. No address is asked through a redirect.

// Why the vendor gave no value (the words the app knows).
const (
	NoLogin   = "no_login"
	Expired   = "token_expired"
	Network   = "network"
	BadAnswer = "bad_answer"
)

// Vendor is one vendor's usage address.
type vendor struct{ url, agent string }

var vendors = map[string]vendor{
	"claude": {"https://api.anthropic.com/api/oauth/usage", "claude-code/2.1.337"},
	"codex":  {"https://chatgpt.com/backend-api/wham/usage", "codex-cli/0.173.0"},
	"grok":   {"https://cli-chat-proxy.grok.com/v1/billing?format=credits", "grok-cli/1.0.98"},
}

// VendorAnswer is what came of a request.
type VendorAnswer struct {
	Report
	Fail  string
	Retry int64  // seconds the vendor asked to wait (http_429)
	Login string // http_401: the expiry of the refused login, which tells it from the next one
}

// login is a token with its expiry and the headers it is sent with.
type login struct {
	token  string
	expiry string
	head   map[string]string
}

func readJSON(file string, v any) error {
	s, err := sys.Head(file, 65537)
	if err != nil {
		return err
	}
	if len(s) > 65536 {
		return errors.New("too large")
	}
	return json.Unmarshal([]byte(s), v)
}

type claudeItem struct {
	Oauth struct {
		Token  string  `json:"accessToken"`
		Expiry float64 `json:"expiresAt"`
	} `json:"claudeAiOauth"`
}

// The macOS keychain tool; only it is on the item's access list. Tests put another one here.
var securityTool = "/usr/bin/security"

var (
	reHexText  = regexp.MustCompile("^([0-9A-Fa-f]{2})+$")
	reUserName = regexp.MustCompile("^[A-Za-z0-9._-]+$")
)

// claudeKeychain reads Claude Code's login from the keychain. locked: it is there, but the
// keychain is not open to this session (status 36).
func claudeKeychain(a Account, account string) (it claudeItem, locked bool, err error) {
	service := "Claude Code-credentials"
	// A folder in CLAUDE_CONFIG_DIR has an item of its own, never the default one's: that is
	// another account.
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); a.Var != "" || v != "" {
		if v == "" {
			v = a.Dir
		}
		service += "-" + wire.Sha256(v)[:8]
	}
	args := []string{"find-generic-password"}
	if account != "" {
		args = append(args, "-a", account)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, securityTool, append(args, "-s", service, "-w")...)
	// Something it started that keeps the output open does not hold the hook.
	c.WaitDelay = 200 * time.Millisecond
	out, err := c.Output()
	if err != nil {
		var x *exec.ExitError
		return it, errors.As(err, &x) && x.ExitCode() == 36, err
	}
	out = bytes.TrimSpace(out)
	// A value with other than plain characters is printed in hex.
	if reHexText.Match(out) {
		if out, err = hex.DecodeString(string(out)); err != nil {
			return it, false, err
		}
	}
	return it, false, json.Unmarshal(out, &it)
}

// claudeLogin is the first login that is still valid. A locked keychain holds the login,
// whatever an old .credentials.json says of its own: that never hides the lock.
func claudeLogin(a Account, now time.Time) (l login, fail string) {
	fail = NoLogin
	take := func(it claudeItem, locked bool, err error) bool {
		o := it.Oauth
		switch {
		case locked:
			fail = Locked
		case err != nil || o.Token == "":
		case o.Expiry > float64(now.UnixMilli()):
			l = login{o.Token, strconv.FormatFloat(math.Floor(o.Expiry), 'f', 0, 64), map[string]string{"anthropic-beta": "oauth-2025-04-20"}}
			return true
		case fail != Locked:
			fail = Expired
		}
		return false
	}
	if runtime.GOOS == "darwin" {
		name := os.Getenv("USER")
		if u, err := user.Current(); name == "" && err == nil {
			name = u.Username
		}
		if !reUserName.MatchString(name) {
			name = "claude-code-user"
		}
		// A Mac can hold several items of that name: Claude Code's own account name first.
		for _, n := range [...]string{name, ""} {
			if take(claudeKeychain(a, n)) {
				return l, ""
			}
		}
	}
	var it claudeItem
	err := readJSON(filepath.Join(a.Dir, ".credentials.json"), &it)
	if take(it, false, err) {
		return l, ""
	}
	return l, fail
}

func (a Account) login(now time.Time) (l login, fail string) {
	switch a.Agent {
	case "claude":
		return claudeLogin(a, now)
	case "codex":
		var f struct {
			Tokens struct {
				Access  string `json:"access_token"`
				Account string `json:"account_id"`
			} `json:"tokens"`
		}
		if readJSON(filepath.Join(a.Dir, "auth.json"), &f) != nil || f.Tokens.Account == "" {
			return l, NoLogin
		}
		p := strings.Split(f.Tokens.Access, ".")
		if len(p) < 2 {
			return l, NoLogin
		}
		var claims struct {
			Exp int64 `json:"exp"`
		}
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(p[1], "="))
		if err != nil || json.Unmarshal(b, &claims) != nil || claims.Exp == 0 {
			return l, NoLogin
		}
		if claims.Exp <= now.Unix() {
			return l, Expired
		}
		return login{f.Tokens.Access, strconv.FormatInt(claims.Exp, 10), map[string]string{"ChatGPT-Account-Id": f.Tokens.Account}}, ""
	case "grok":
		var f map[string]json.RawMessage
		if readJSON(filepath.Join(a.Dir, "auth.json"), &f) != nil {
			return l, NoLogin
		}
		fail = NoLogin
		for issuer, raw := range f {
			var i struct {
				Key    string `json:"key"`
				Expiry string `json:"expires_at"`
			}
			if (issuer != "https://auth.x.ai" && !strings.HasPrefix(issuer, "https://auth.x.ai::")) || json.Unmarshal(raw, &i) != nil || i.Key == "" {
				continue
			}
			if e, _ := Epoch(i.Expiry); e > now.Unix()+300 {
				return login{i.Key, strconv.FormatInt(e, 10), map[string]string{"X-XAI-Token-Auth": "xai-grok-cli"}}, ""
			}
			fail = Expired
		}
		return l, fail
	}
	return l, NoLogin
}

var reRetry = regexp.MustCompile("^[0-9A-Za-z ,:-]{1,128}$")

// retrySeconds reads Retry-After: seconds or a date, a day at most, 5 minutes without one.
func retrySeconds(v string, now time.Time) int64 {
	v = strings.TrimSpace(v)
	if !reRetry.MatchString(v) {
		return 300
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		t, err := http.ParseTime(v)
		if err != nil || t.Before(now) {
			return 300
		}
		n = int64(t.Sub(now) / time.Second)
	}
	return min(max(n, 0), 86400)
}

func fetch(ctx context.Context, url, agent string, l login) (data map[string]any, ans VendorAnswer) {
	q, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, VendorAnswer{Fail: Network}
	}
	for k, v := range l.head {
		q.Header.Set(k, v)
	}
	q.Header.Set("Authorization", "Bearer "+l.token)
	q.Header.Set("Accept", "application/json")
	q.Header.Set("User-Agent", agent)
	c := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, err := c.Do(q)
	if err != nil {
		return nil, VendorAnswer{Fail: Network}
	}
	defer r.Body.Close()
	switch code := r.StatusCode; {
	case code == 200:
	case code == 429:
		return nil, VendorAnswer{Fail: "http_429", Retry: retrySeconds(r.Header.Get("Retry-After"), time.Now())}
	case code == 401:
		return nil, VendorAnswer{Fail: "http_401", Login: l.expiry}
	case code == 403:
		return nil, VendorAnswer{Fail: "http_403"}
	default:
		return nil, VendorAnswer{Fail: "http_" + strconv.Itoa(code/100) + "xx"}
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 262145))
	if err != nil {
		return nil, VendorAnswer{Fail: Network}
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if len(b) > 262144 || d.Decode(&data) != nil || data == nil {
		return nil, VendorAnswer{Fail: BadAnswer}
	}
	return data, ans
}

// --- the answers --------------------------------------------------------------------------------

func obj(m map[string]any, k string) map[string]any { v, _ := m[k].(map[string]any); return v }
func str(m map[string]any, k string) string         { v, _ := m[k].(string); return v }
func objs(m map[string]any, k string) (out []map[string]any) {
	l, _ := m[k].([]any)
	for _, v := range l[:min(len(l), 32)] {
		if o, ok := v.(map[string]any); ok {
			out = append(out, o)
		}
	}
	return out
}

func num(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
}

// take adds a window of a vendor's answer. Nothing used and no reset: it has not started.
func (r *Report) take(id string, pct any, minutes float64, reset any, at int64) {
	p, ok := num(pct)
	var e int64
	switch v := reset.(type) {
	case string:
		e, _ = Epoch(v)
	case json.Number:
		f, _ := num(v)
		e = int64(f)
	}
	if !ok || p < 0 || p > 100 || (e <= 0 && p != 0) || !(minutes > 0 && minutes <= 576000) || len(r.Windows) >= maxItems {
		return
	}
	// A window a second too long is rounded up to one more minute.
	m := int64(math.Ceil(minutes))
	if m > 60 && m%60 == 1 {
		m--
	}
	r.Windows = append(r.Windows, Window{ID: id, Pct: strconv.FormatFloat(math.Round(p*1e6)/1e6, 'f', -1, 64), Min: m, Reset: max(e, 0), Src: "vendor", At: at})
}

func claudeWindows(d map[string]any, at int64) (r Report) {
	r.take("five_hour", obj(d, "five_hour")["utilization"], 300, obj(d, "five_hour")["resets_at"], at)
	r.take("seven_day", obj(d, "seven_day")["utilization"], 10080, obj(d, "seven_day")["resets_at"], at)
	type model struct {
		name       string
		pct, reset any
	}
	var ms []model
	for _, w := range objs(d, "limits") {
		if str(w, "kind") == "weekly_scoped" {
			ms = append(ms, model{str(obj(obj(w, "scope"), "model"), "display_name"), w["percent"], w["resets_at"]})
		}
	}
	if len(ms) == 0 {
		for _, w := range objs(d, "model_scoped") {
			ms = append(ms, model{str(w, "display_name"), w["utilization"], w["resets_at"]})
		}
	}
	if len(ms) == 0 {
		for _, n := range [...]string{"Fable", "Opus", "Sonnet"} {
			w := obj(d, "seven_day_"+strings.ToLower(n))
			if w == nil {
				w = obj(d, strings.ToLower(n)+"_weekly")
			}
			ms = append(ms, model{n, w["utilization"], w["resets_at"]})
		}
	}
	for _, m := range ms[:min(len(ms), 16)] {
		if id := ModelID(m.name); id != "" {
			r.take(id, m.pct, 10080, m.reset, at)
		}
	}
	return r
}

func codexWindows(d map[string]any, at int64) (r Report) {
	slots := func(limits map[string]any, name string) {
		for _, s := range [...]string{"primary", "secondary"} {
			w := obj(limits, s+"_window")
			if sec, ok := num(w["limit_window_seconds"]); ok {
				r.take(name+"."+s, w["used_percent"], sec/60, w["reset_at"], at)
			}
		}
	}
	slots(obj(d, "rate_limit"), "codex")
	own := obj(obj(d, "spend_control"), "individual_limit")
	if left, ok := num(own["remaining_percent"]); ok && len(r.Windows) == 0 {
		r.take("codex.individual", json.Number(strconv.FormatFloat(100-left, 'f', -1, 64)), 43200, own["reset_at"], at)
	}
	extra := objs(d, "additional_rate_limits")
	for _, w := range extra[:min(len(extra), 8)] {
		if n := idPart(str(w, "metered_feature")); n != "" && len(n) <= 50 {
			slots(obj(w, "rate_limit"), n)
		}
	}
	if p := str(d, "plan_type"); rePlan.MatchString(p) && len(p) <= 24 {
		r.Plan = p
	}
	return r
}

func grokWindows(d map[string]any, at int64) (r Report) {
	c := obj(d, "config")
	if c == nil {
		c = d
	}
	reset := obj(c, "currentPeriod")["end"]
	if reset == nil || reset == "" {
		reset = c["billingPeriodEnd"]
	}
	// Numbers come as text too.
	val := func(k string) (float64, bool) {
		v := obj(c, k)["val"]
		if s, ok := v.(string); ok {
			v = json.Number(s)
		}
		return num(v)
	}
	limit, _ := val("monthlyLimit")
	used, hasUsed := val("used")
	if _, ok := num(c["creditUsagePercent"]); ok {
		r.take("grok.weekly", c["creditUsagePercent"], 10080, reset, at)
	} else if limit > 0 && hasUsed {
		r.take("grok.monthly", json.Number(strconv.FormatFloat(100*used/limit, 'f', -1, 64)), 43200, reset, at)
	}
	return r
}

// AskVendor asks the vendor's usage address once (10 seconds at most). refused is the expiry
// of a login the vendor refused: it is not sent again.
func AskVendor(a Account, refused string) (ans VendorAnswer) {
	v, ok := vendors[a.Agent]
	if !ok {
		return VendorAnswer{Fail: NoLogin}
	}
	if u := sys.TestEnv("VENDOR_URL"); u != "" {
		v.url = u
	}
	l, fail := a.login(time.Now())
	if fail != "" {
		return VendorAnswer{Fail: fail}
	}
	if l.expiry == refused {
		return VendorAnswer{Fail: "http_401", Login: refused}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, ans := fetch(ctx, v.url, v.agent, l)
	if ans.Fail != "" {
		return ans
	}
	at := time.Now().Unix()
	switch a.Agent {
	case "claude":
		ans.Report = claudeWindows(d, at)
	case "codex":
		ans.Report = codexWindows(d, at)
	case "grok":
		ans.Report = grokWindows(d, at)
		if base, _, two := strings.Cut(v.url, "?"); two && len(ans.Windows) == 0 {
			// Some accounts have their monthly budget only in the default view.
			if d, ans = fetch(ctx, base, v.agent, l); ans.Fail == "" {
				ans.Report = grokWindows(d, at)
			}
		}
	}
	return ans
}
