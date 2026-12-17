// Package ctl lets the app drive an agent's own control server (SimpleTerm
// if/ext-opencode-service#ctl). It is no daemon either: every call does one
// thing and ends, and watch ends when the app closes its channel. Only
// OpenCode's background service is known. Its password is read here and sent
// to the service on this host only: it is never printed.
package ctl

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Exit codes. The answer says the same in "ok" and "reason": the app reads
// that line, a person or a test the code.
const (
	ExitOK          = 0
	ExitFailed      = 1 // the outcome is not known (a timeout, a server error)
	ExitMisuse      = 2
	ExitUnavailable = 3 // no control here: the app uses the terminal
	ExitRefused     = 4 // the service took the call and said no (gone, conflict, invalid)
)

// Reasons for ExitUnavailable.
const (
	NoService   = "no_service"  // no registration file: no service ran, or only --standalone ones
	Disabled    = "disabled"    // the service is turned off in its config
	NotLocal    = "not_local"   // the registration names an address off this host
	UnsafeFile  = "unsafe_file" // the registration is not a private file of this user
	Unreachable = "unreachable"
	Auth        = "auth"
	Version     = "version"
	Schema      = "schema"
	Session     = "session" // the session is not in this service (a --standalone TUI)
	Agent       = "agent"   // an agent ctl does not know
)

// Reasons for ExitRefused and ExitFailed.
const (
	Gone     = "gone"     // the item, request or form is no longer pending
	Conflict = "conflict" // the service refused the change (an item being delivered)
	Invalid  = "invalid"  // the service refused the payload (a form answer)
	Failed   = "failed"
)

// Request is the call's input, base64url JSON in --b64 (or JSON in --json): no
// value reaches the login shell's command line as text (SimpleTerm DECISIONS §8).
type Request struct {
	Sid      string          `json:"sid"`
	Text     string          `json:"text"`
	Delivery string          `json:"delivery"`
	ID       string          `json:"id"`
	Item     string          `json:"item"`
	Resume   bool            `json:"resume"`
	Request  string          `json:"request"`
	Decision string          `json:"decision"`
	Message  string          `json:"message"`
	Form     string          `json:"form"`
	Answer   json.RawMessage `json:"answer"`
	Cancel   bool            `json:"cancel"`
	Model    string          `json:"model"`
	Provider string          `json:"provider"`
	Variant  string          `json:"variant"`
}

// MaxRequest bounds the decoded request; a longer prompt goes through the terminal.
const MaxRequest = 64 << 10

// MaxText bounds a prompt's text.
const MaxText = 48 << 10

var (
	reSid  = regexp.MustCompile("^ses_[0-9A-Za-z]{8,64}$")
	reMsg  = regexp.MustCompile("^msg_[0-9A-Za-z]{8,64}$")
	rePer  = regexp.MustCompile("^per_[0-9A-Za-z]{8,64}$")
	reForm = regexp.MustCompile("^frm_[0-9A-Za-z]{8,64}$")
)

// Usage is the help text of ctl.
const Usage = `usage: simpleterm-hook ctl <command> --agent opencode (--b64 <base64url JSON> | --json <JSON>) [--stop-on-eof]

  probe              is the agent's control server here, and does it have the session (sid)?
  send               a prompt (sid, text, delivery steer|queue, id)
  inbox-list         the session's state: running, pending input, permission requests, forms (sid)
  inbox-cancel       drop a pending item (sid, item)
  inbox-mode         switch an item between steer and queue (sid, item, delivery)
  interrupt          stop the running turn (sid, resume)
  permission-reply   answer a permission request (sid, request, decision once|always|reject, message)
  form-reply         answer a question form (sid, form, answer) or dismiss it (cancel, message)
  model-list         the models the session may use, and its own (sid)
  model-set          switch the session's model (sid, model, provider, variant)
  watch              the session's state as JSON lines until standard input ends
                     (--stop-on-eof) or the channel goes

One JSON line answers: {"v":1,"ok":true,...} or {"v":1,"ok":false,"reason":...}.
Exit 0 done, 1 not known, 2 misuse, 3 no control here (use the terminal), 4 refused.
`

// Out writes the answer lines.
type Out struct {
	W   io.Writer
	err error
}

// Line writes one JSON object with "v":1 first.
func (o *Out) Line(fields map[string]any) error {
	if o.err != nil {
		return o.err
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	_, o.err = o.W.Write(append(append([]byte(`{"v":1,`), b[1:]...), '\n'))
	return o.err
}

// answer writes the result line of a one-shot call and gives its exit code.
func answer(o *Out, r result) int {
	f := map[string]any{"ok": r.code == ExitOK}
	if r.code != ExitOK {
		f["reason"] = r.reason
		if r.status != 0 {
			f["status"] = r.status
		}
		if r.detail != "" {
			f["detail"] = r.detail
		}
	}
	for k, v := range r.fields {
		f[k] = v
	}
	_ = o.Line(f)
	return r.code
}

// result is how a call went.
type result struct {
	code   int
	reason string
	status int    // the service's HTTP status, when it gave one
	detail string // the service's error tag: no text of the request, no secret
	fields map[string]any
}

func ok(fields map[string]any) result { return result{code: ExitOK, fields: fields} }

func unavailable(reason string) result { return result{code: ExitUnavailable, reason: reason} }

// Run is "simpleterm-hook ctl ...". stdin matters to watch --stop-on-eof only.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, _ = fmt.Fprint(stderr, Usage)
		if len(args) == 0 {
			return ExitMisuse
		}
		return ExitOK
	}
	cmd := args[0]
	flags := map[string]string{}
	for k := 1; k < len(args); k++ {
		n, v, has := strings.Cut(strings.TrimPrefix(args[k], "--"), "=")
		switch {
		case !strings.HasPrefix(args[k], "--"):
			return misuse(stderr, "unexpected "+args[k])
		case n == "stop-on-eof" && !has:
			flags[n] = "1"
		case n == "agent" || n == "b64" || n == "json":
			if !has {
				if k+1 >= len(args) {
					return misuse(stderr, "--"+n+" needs a value")
				}
				k++
				v = args[k]
			}
			flags[n] = v
		default:
			return misuse(stderr, "unknown option --"+n)
		}
	}
	var req Request
	raw := []byte(flags["json"])
	if b := flags["b64"]; b != "" {
		var err error
		if raw, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(b, "=")); err != nil {
			return misuse(stderr, "--b64 is not base64url")
		}
	}
	if len(raw) > MaxRequest {
		return misuse(stderr, "the request is too long")
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return misuse(stderr, "the request is not a JSON object")
		}
	}
	o := &Out{W: stdout}
	switch cmd {
	case "probe", "send", "inbox-list", "inbox-cancel", "inbox-mode", "interrupt", "permission-reply", "form-reply",
		"model-list", "model-set", "watch":
	default:
		return misuse(stderr, "unknown command "+cmd)
	}
	if a := flags["agent"]; a != "opencode" {
		if a == "" {
			return misuse(stderr, "--agent is needed")
		}
		return answer(o, unavailable(Agent))
	}
	if msg := check(cmd, &req); msg != "" {
		return misuse(stderr, msg)
	}
	if cmd == "watch" {
		return watch(o, req, stopOnEOF(flags["stop-on-eof"] != "", stdin))
	}
	return answer(o, oneShot(cmd, req))
}

func misuse(stderr io.Writer, msg string) int {
	_, _ = fmt.Fprintf(stderr, "simpleterm-hook ctl: %s\n%s", msg, Usage)
	return ExitMisuse
}

// check validates what each command needs. Ids go into the service's paths, so only
// their own shapes pass.
func check(cmd string, r *Request) string {
	if cmd != "probe" || r.Sid != "" {
		if !reSid.MatchString(r.Sid) {
			return "sid must be an OpenCode session id (ses_...)"
		}
	}
	switch cmd {
	case "send":
		if strings.TrimSpace(r.Text) == "" || len(r.Text) > MaxText {
			return "text must be 1 to 48 KiB"
		}
		if r.Delivery == "" {
			r.Delivery = "steer"
		}
		if r.Delivery != "steer" && r.Delivery != "queue" {
			return "delivery must be steer or queue"
		}
		if r.ID != "" && !reMsg.MatchString(r.ID) {
			return "id must be a message id (msg_...)"
		}
	case "inbox-cancel", "inbox-mode":
		if !reMsg.MatchString(r.Item) {
			return "item must be an inbox id (msg_...)"
		}
		if cmd == "inbox-mode" && r.Delivery != "steer" && r.Delivery != "queue" {
			return "delivery must be steer or queue"
		}
	case "permission-reply":
		if !rePer.MatchString(r.Request) {
			return "request must be a permission request id (per_...)"
		}
		if r.Decision != "once" && r.Decision != "always" && r.Decision != "reject" {
			return "decision must be once, always or reject"
		}
	case "form-reply":
		if !reForm.MatchString(r.Form) {
			return "form must be a form id (frm_...)"
		}
		if !r.Cancel {
			var a map[string]json.RawMessage
			if json.Unmarshal(r.Answer, &a) != nil || a == nil || len(a) > 64 {
				return "answer must be a JSON object of at most 64 fields"
			}
		}
	case "model-set":
		if !plain(r.Model, maxModelID) || !plain(r.Provider, maxModelID) {
			return "model and provider must be 1 to 256 printable ASCII characters, no spaces"
		}
		if r.Variant != "" && !plain(r.Variant, maxVariant) {
			return "variant must be at most 64 printable ASCII characters, no spaces"
		}
	}
	if len(r.Message) > 4096 {
		return "message must be at most 4 KiB"
	}
	return ""
}

// plain: 1 to n bytes of printable ASCII, no space: a model's id, provider or variant.
func plain(s string, n int) bool {
	if s == "" || len(s) > n {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}
