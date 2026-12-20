package wire

import (
	"encoding/json"
	"strings"
	"testing"
)

// The vectors of SimpleTerm if/event-envelope#vectors and if/event-decision#vectors.
const (
	vEnc   = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	vMac   = "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"
	vRid   = "0123456789abcdef"
	vNonce = "ffeeddccbbaa99887766554433221100"
	vDmac  = "be8a617d1d79a5a3d616500f4926da3940466f5fe5f534b5fe13a33da4912561"
	dIV    = "b0b1b2b3b4b5b6b7b8b9babbbcbdbebf"
	dMac   = "6d7c00d381dca94abd9351584426aa1734ef339f43e74622fda877d8a533348a"
)

const dPlain = `{"v":1,"fmt":2,"rid":"0123456789abcdef","nonce":"ffeeddccbbaa99887766554433221100","decision":"allow","req":"st-0123456789abcdef","act":"allow_scope","scope":0,"ts":1793232000}`

var dCt = strings.Join([]string{
	"/x2FBqw5ieeEiW5VTyr/64o0LnyVtzhp5XnKHdls61InCIDSFaxW9hEPP59KDFMWy0+TVLn/xKOwOGq1qivvZJJfMxiaWhE2bYCnwwo1EnkSeR3T",
	"pYmQQ8vBT9bfvb5WvKqaXyPKbsB5S8inzqEYZcxKvguy4YtBJM2la7U62pZjjDuLipCa4bjbzq8Z5Q7flhmK1R8Lm4YSkJbr4EnrJFnxvjWxO8Ue",
	"P2sWacIiuJz8P91ZWfNVT9bhBHU5Sz37",
}, "")

func TestSeal(t *testing.T) {
	const plain = `{"v":1,"rid":"0123456789abcdef","ev":"permission","app":"claude-code","host":"dev-box","cwd":"api","msg":"approve Bash: npm test","nonce":"ffeeddccbbaa99887766554433221100","ts":1793232000}`
	var e struct {
		V           int
		IV, CT, Mac string
	}
	if err := json.Unmarshal([]byte(Seal(plain, vEnc, vMac, "a0a1a2a3a4a5a6a7a8a9aaabacadaeaf")), &e); err != nil {
		t.Fatal(err)
	}
	want := "IGcJ0hpKHLKXKqAWqhkBIR2M6Gc8O2mQra4nw0Hz/qfz1C4SvySV5tTcWcK5OB4dBICpB9xR4O1eOSrg5CeuvPBqSNVjaSuAMb4g" +
		"BkA35l6UWiZJb1LF/FqwPOfCFzrDYkodY4UQDejIMzlOND+3ZZJRXRskJzplFr7gCIeF3aM6Jsv2QMi3LLkXHWshS7kxPOgkw4PQ" +
		"s3W4gVOChnOYD2g+jneeuRSS0JNRNjoIBtcszk7kOrRoNyoVbuX5mNfI" +
		""
	if e.V != 1 || e.CT != want || e.Mac != "d67fad9ec88c5aa9193c98f5078d811249fd6f0013f3713fad3dcfeeb72b539b" {
		t.Errorf("got %+v", e)
	}
	if a, b := Seal(plain, vEnc, vMac, ""), Seal(plain, vEnc, vMac, ""); a == b || a == "" {
		t.Error("the same IV twice")
	}
	for _, k := range [][2]string{{"", vMac}, {vEnc[:62], vMac}, {vEnc, ""}, {"zz" + vEnc[2:], vMac}} {
		if s := Seal(plain, k[0], k[1], ""); s != "" {
			t.Errorf("sealed with the keys %q: %s", k, s)
		}
	}
}

func TestDecision(t *testing.T) {
	if !DecisionOK(vMac, vRid, "allow", vNonce, vDmac) {
		t.Error("the vector is refused")
	}
	for name, ok := range map[string]bool{
		"another decision": DecisionOK(vMac, vRid, "deny", vNonce, vDmac),
		"another request":  DecisionOK(vMac, "0123456789abcdee", "allow", vNonce, vDmac),
		"another nonce":    DecisionOK(vMac, vRid, "allow", strings.Repeat("0", 32), vDmac),
		"no signature":     DecisionOK(vMac, vRid, "allow", vNonce, ""),
		"no key":           DecisionOK("", vRid, "allow", vNonce, vDmac),
		"cut short":        DecisionOK(vMac, vRid, "allow", vNonce, vDmac[:62]),
	} {
		if ok {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestOpenDext(t *testing.T) {
	for _, ct := range []string{dCt, strings.ReplaceAll(dCt, "/", "\\/")} {
		if p, ok := OpenDext(vEnc, vMac, "1", dIV, ct, dMac); !ok || p != dPlain {
			t.Errorf("got %q %v", p, ok)
		}
	}
	// An event's own envelope is no extension.
	var e struct{ IV, CT, Mac string }
	if err := json.Unmarshal([]byte(Seal(dPlain, vEnc, vMac, dIV)), &e); err != nil {
		t.Fatal(err)
	}
	if _, ok := OpenDext(vEnc, vMac, "1", e.IV, e.CT, e.Mac); ok {
		t.Error("an event's envelope was taken for a decision's extension")
	}
	if _, ok := OpenDext(vEnc, vMac, "1", dIV, "A"+dCt[1:], dMac); ok {
		t.Error("a changed text was accepted")
	}
}
