// Package relay speaks with a relay: SimpleTerm if/relay-http and if/relay-bell. One call goes for one event and all
// links of that relay, and everything about a request that waits stands in its bell, which the hook reads. It keeps
// nothing and decides nothing: what an answer is worth, and what is written down before a call, is the hook's.
package relay

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/links"
	"github.com/AhMunGa/simpleterm-agent-hooks/internal/wire"
)

// What a call may bring back: a bell of 16 answers with their extensions, and a little.
const maxBell = 128 << 10

// Env is an event sealed for one link.
type Env struct {
	Link *links.Link
	Env  string
}

// Drop is an answer the hook refused: the call that asks its link again frees its place.
type Drop struct {
	Bell string `json:"bell"`
	Link string `json:"link"`
	ID   string `json:"id"`
}

// Event is one event for links of one relay. Wait is how many seconds the hook will read the bell, 0 for an event that
// nobody can answer there. Fast: the devices were asked another way already (if/relay-http#fast).
type Event struct {
	Rid, Ev string
	Wait    int64
	Fast    bool
	Drop    *Drop
	Seats   *Seats
	To      []Env
}

// Seats are the sessions of a host that may ring, all of them, and the one that an event is of (if/relay-seats#said).
type Seats struct {
	Host  string `json:"host"`
	At    int64  `json:"at"` // when that was read, milliseconds by this host's clock: of two words the later one counts
	Seats []Seat `json:"seats"`
	Seat  string `json:"seat,omitempty"`
}

// Seat is one of them: when the user picked it (0: never), and how many seconds ago a person last spoke to it.
type Seat struct {
	ID     string `json:"id"`
	Chosen int64  `json:"chosen"`
	Ago    int64  `json:"ago"`
}

// Over is the end of a request (if/relay-bell#ends). By and ID name the answer that was used, Read those that were judged.
type Over struct {
	Rid, Why, Bell, By, ID string
	Read                   []string
	To                     []Shown
}

// Shown is a link that may show the request, with the rid it was asked under last.
type Shown struct {
	Link *links.Link
	Rid  string
}

// Reply is what came of a call: its HTTP status (0: no answer), the relay's word for a refusal, and what it says of each
// link (if/relay-http#push-values). Unread: a window that was not ended, for these answers were not judged yet.
type Reply struct {
	Code   int
	Err    string
	Links  map[string]string
	Unread []Answer
}

// Again tells whether the same call is worth sending again: no answer or another's (a redirect), a limit, or a relay that stumbles. A switch that is
// off (service-disabled, status-disabled) says so itself.
func (r Reply) Again() bool {
	return r.Code == 0 || (r.Code > 200 && r.Code < 400) || r.Code == 408 || r.Code == 429 || (r.Code >= 500 && !r.Off())
}

// Off tells whether the operator of the relay has switched off what was asked.
func (r Reply) Off() bool {
	return r.Code == 503 && (r.Err == "service-disabled" || r.Err == "status-disabled")
}

// Answer is what a device answered.
type Answer struct {
	Link     string `json:"link"`
	ID       string `json:"id"`
	Decision string `json:"decision"`
	DMAC     string `json:"dmac"`
	Dext     *Dext  `json:"dext"`
	At       int64  `json:"at"`
}

// Dext is the extension of an answer, sealed.
type Dext struct {
	V   json.Number `json:"v"`
	IV  string      `json:"iv"`
	CT  string      `json:"ct"`
	MAC string      `json:"mac"`
}

// Bell is what stands in the bell of a request: its answers, the first one first, and how it ended.
type Bell struct {
	Answers []Answer
	End     string
}

// By puts links that speak with the same relay together, in the order they come.
func By[T any](all []T, link func(T) *links.Link) [][]T {
	var out [][]T
	at := map[string]int{}
	for _, x := range all {
		u := link(x).URL
		k, ok := at[u]
		if !ok {
			k = len(out)
			at[u], out = k, append(out, nil)
		}
		out[k] = append(out[k], x)
	}
	return out
}

// Ingest sends e to its links, which are all of one relay.
func Ingest(ctx context.Context, e Event, limit time.Duration) Reply {
	type link struct {
		ID  string          `json:"id"`
		Key string          `json:"key"`
		Env json.RawMessage `json:"env"`
	}
	body := struct {
		V     int    `json:"v"`
		Rid   string `json:"rid"`
		Ev    string `json:"ev"`
		Links []link `json:"links"`
		Wait  int64  `json:"wait,omitempty"`
		Fast  bool   `json:"fast,omitempty"`
		Drop  *Drop  `json:"drop,omitempty"`
		*Seats
	}{V: 1, Rid: e.Rid, Ev: e.Ev, Wait: e.Wait, Fast: e.Fast, Drop: e.Drop, Seats: e.Seats}
	for _, t := range e.To {
		body.Links = append(body.Links, link{t.Link.ID, t.Link.Secret, json.RawMessage(t.Env)})
	}
	if len(e.To) == 0 {
		return Reply{Code: 400, Err: "nobody"}
	}
	return call(ctx, e.To[0].Link.URL+"/v1/ingest", body, limit)
}

// Tell says which sessions of this host may ring to links that are all of one relay.
func Tell(ctx context.Context, s *Seats, to []*links.Link, limit time.Duration) Reply {
	type link struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	body := struct {
		V     int    `json:"v"`
		Links []link `json:"links"`
		*Seats
	}{V: 1, Seats: s}
	for _, l := range to {
		body.Links = append(body.Links, link{l.ID, l.Secret})
	}
	if len(to) == 0 {
		return Reply{Code: 400, Err: "nobody"}
	}
	return call(ctx, to[0].URL+"/v1/seats", body, limit)
}

// End says how a request ended to links that are all of one relay.
func End(ctx context.Context, o Over, limit time.Duration) Reply {
	type link struct {
		ID  string `json:"id"`
		Key string `json:"key"`
		Rid string `json:"rid,omitempty"`
	}
	body := struct {
		V     int      `json:"v"`
		Rid   string   `json:"rid"`
		Links []link   `json:"links"`
		Why   string   `json:"why"`
		Bell  string   `json:"bell,omitempty"`
		ID    string   `json:"id,omitempty"`
		By    string   `json:"by,omitempty"`
		Read  []string `json:"read,omitempty"`
	}{V: 1, Rid: o.Rid, Why: o.Why, Bell: o.Bell, ID: o.ID, By: o.By, Read: o.Read}
	for _, t := range o.To {
		l := link{ID: t.Link.ID, Key: t.Link.Secret}
		if t.Rid != o.Rid {
			l.Rid = t.Rid
		}
		body.Links = append(body.Links, l)
	}
	if len(o.To) == 0 {
		return Reply{Code: 400, Err: "nobody"}
	}
	return call(ctx, o.To[0].Link.URL+"/v1/end", body, limit)
}

func call(ctx context.Context, url string, body any, limit time.Duration) Reply {
	b, err := json.Marshal(body)
	if err != nil {
		return Reply{Code: 400, Err: "body"}
	}
	code, text := links.Call(ctx, "POST", url, "", string(b), limit, maxBell)
	var a struct {
		Error  string            `json:"error"`
		Links  map[string]string `json:"links"`
		Unread []Answer          `json:"unread"`
	}
	if json.Unmarshal([]byte(text), &a) != nil && code == 200 {
		// Something between here and the relay answered in its place.
		return Reply{}
	}
	return Reply{Code: code, Err: a.Error, Links: a.Links, Unread: sound(a.Unread)}
}

// Read asks the relay at base for a bell.
func Read(ctx context.Context, base, bell string, limit time.Duration) (Bell, int) {
	code, text := links.Call(ctx, "GET", base+"/v1/bell", bell, "", limit, maxBell)
	if code != 200 {
		return Bell{}, code
	}
	b, ok := parse(text)
	if !ok {
		return Bell{}, 0
	}
	return b, code
}

func parse(text string) (Bell, bool) {
	var a struct {
		OK      bool              `json:"ok"`
		Answers map[string]Answer `json:"answers"`
		End     struct {
			Why string `json:"why"`
		} `json:"end"`
	}
	if json.Unmarshal([]byte(text), &a) != nil || !a.OK {
		return Bell{}, false
	}
	all := make([]Answer, 0, len(a.Answers))
	for link, x := range a.Answers {
		x.Link = link
		all = append(all, x)
	}
	return Bell{Answers: sound(all), End: a.End.Why}, true
}

// sound are the answers in their form, in the order they came.
func sound(all []Answer) []Answer {
	all = slices.DeleteFunc(all, func(a Answer) bool {
		return !wire.IsHex(a.Link, 32) || !wire.IsHex(a.ID, 32) || (a.Decision != "allow" && a.Decision != "deny")
	})
	slices.SortFunc(all, func(a, b Answer) int { return cmp.Or(cmp.Compare(a.At, b.At), strings.Compare(a.Link, b.Link)) })
	return all
}
