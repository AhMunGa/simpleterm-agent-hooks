package fault

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	"time"
)

const (
	sumKinds = "16060a736f6259602174783b3d2d01fc8c682701a6868b27ef6218609b0b3755"
	sumCases = "2f74e9f7d987d11dcd29399fea17ade0c14579bbfdd0116a4a5e55ea7cfbf824"
)

type fixture struct {
	Now   int64 `json:"now"`
	Cases []struct {
		Agent, Case, From, Text, Kind string
		Names                         []string
		Status, HTTP                  int
		Reset, At                     int64
	} `json:"cases"`
}

func cases(t *testing.T) (fixture, []byte) {
	b, err := os.ReadFile("../../tests/fixtures/errors/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f, b
}

// What six agents really told, each sorted into the kind it is.
func TestMeasured(t *testing.T) {
	f, _ := cases(t)
	if len(f.Cases) < 80 {
		t.Fatalf("%d cases", len(f.Cases))
	}
	for _, c := range f.Cases {
		got := Of(Told{Names: c.Names, Status: c.Status, Text: c.Text, Reset: c.Reset}, time.Unix(f.Now, 0).UTC())
		if want := (Fault{c.Kind, c.HTTP, c.At}); got != want {
			t.Errorf("%s %s (%s): %+v, want %+v: %s", c.Agent, c.Case, c.From, got, want, c.Text)
		}
	}
}

// The app reads the same bytes (simple-term test/core/agent_error_test.dart holds the same sums):
// change both repositories together.
func TestSameInTheApp(t *testing.T) {
	_, b := cases(t)
	for name, x := range map[string]struct {
		b    []byte
		want string
	}{"kinds.json": {table, sumKinds}, "cases.json": {b, sumCases}} {
		if s := sha256.Sum256(x.b); hex.EncodeToString(s[:]) != x.want {
			t.Errorf("%s changed: %x. Copy it to simple-term test/fixtures/agent_error and write this sum in both tests", name, s)
		}
	}
}

func TestTableIsWhole(t *testing.T) {
	var raw struct {
		Words [][2]string
	}
	if err := json.Unmarshal(table, &raw); err != nil {
		t.Fatal(err)
	}
	r := read(table)
	if len(r.words) != len(raw.Words) {
		t.Errorf("%d of %d patterns compile", len(r.words), len(raw.Words))
	}
	known := map[string]bool{Limit: true, Auth: true, Billing: true, Service: true, Network: true, Context: true, Config: true}
	for _, m := range []map[string]string{r.names, r.coarse, r.status} {
		for k, v := range m {
			if !known[v] {
				t.Errorf("%s: unknown kind %s", k, v)
			}
		}
	}
}

// Bedrock's throttling speaks of tokens, as a too long conversation does.
func TestThrottled(t *testing.T) {
	for _, text := range []string{"API Error: 429 Too many tokens, please wait before trying again.", "Too many tokens per day, please wait before trying again."} {
		if f := Of(Told{Text: text}, time.Now()); f.Kind != Limit {
			t.Errorf("%s: %s", text, f.Kind)
		}
	}
}

func TestReset(t *testing.T) {
	seoul, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		t.Skip(err)
	}
	now := time.Date(2026, 12, 23, 13, 20, 0, 0, seoul)
	for text, want := range map[string]time.Time{
		"You've hit your session limit · resets 3:45pm (Asia/Seoul)": time.Date(2026, 12, 23, 15, 45, 0, 0, seoul),
		"You've hit your session limit · resets 9am (Asia/Seoul)":    time.Date(2026, 12, 24, 9, 0, 0, 0, seoul),
		"weekly limit reached · resets Dec 27 at 12am (Asia/Seoul)":  time.Date(2026, 12, 27, 0, 0, 0, 0, seoul),
		"usage limit reached. Try again in 1d 2h":                    now.Add(26 * time.Hour),
		"rate limit reached. Please retry in 35.5s":                  now.Add(35 * time.Second),
		// Told, but not believed.
		"weekly limit reached · resets Mar 3 at 9am (Asia/Seoul)": {},
		"usage limit reached, \"resets_at\":1700000000":           {},
		"rate limit reached. Try again later":                     {},
	} {
		got := Of(Told{Text: text}, now)
		if got.Kind != Limit {
			t.Errorf("%s: %s", text, got.Kind)
		}
		if w := want.Unix(); (want.IsZero() && got.Reset != 0) || (!want.IsZero() && got.Reset != w) {
			t.Errorf("%s: %v, want %v", text, time.Unix(got.Reset, 0).In(seoul), want)
		}
	}
	if f := Of(Told{Status: 500, Text: "retry in 2h"}, now); f.Reset != 0 {
		t.Errorf("a reset without a limit: %+v", f)
	}
}
