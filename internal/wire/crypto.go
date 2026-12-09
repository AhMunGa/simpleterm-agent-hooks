// Package wire makes what goes over the wire: the encrypted envelope
// (SimpleTerm if/event-envelope), the plaintext of event format v2
// (if/event-v2) and the checks of a decision (if/event-decision).
package wire

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// IsHex tells whether v is n lower-case hex digits.
func IsHex(v string, n int) bool {
	if len(v) != n {
		return false
	}
	for i := 0; i < n; i++ {
		if c := v[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RandHex is n random bytes as hex.
func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// Sha256 is the hex SHA-256 of s.
func Sha256(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// Key is the short name a text has in file names: 16 hex digits of its SHA-256.
func Key(s string) string { return Sha256(s)[:16] }

func macHex(keyHex, msg string) string {
	if !IsHex(keyHex, 64) {
		return ""
	}
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		return ""
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

func sameMac(keyHex, msg, mac string) bool {
	want := macHex(keyHex, msg)
	return want != "" && IsHex(mac, 64) && hmac.Equal([]byte(want), []byte(mac))
}

// Seal encrypts plain (AES-256-CBC, PKCS#7) and signs "st1.<iv>.<ct>"
// (HMAC-SHA256): the envelope as JSON, "" when a key is not valid. iv: 32 hex
// digits, or "" for a random one.
func Seal(plain, encHex, macHexKey, iv string) string {
	if iv == "" {
		iv = RandHex(16)
	}
	key, e1 := hex.DecodeString(encHex)
	ivb, e2 := hex.DecodeString(iv)
	if e1 != nil || e2 != nil || len(key) != 32 || len(ivb) != aes.BlockSize {
		return ""
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return ""
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	b := make([]byte, len(plain)+pad)
	copy(b, plain)
	for i := len(plain); i < len(b); i++ {
		b[i] = byte(pad)
	}
	cipher.NewCBCEncrypter(blk, ivb).CryptBlocks(b, b)
	ct := base64.StdEncoding.EncodeToString(b)
	mac := macHex(macHexKey, "st1."+iv+"."+ct)
	if mac == "" {
		return ""
	}
	return "{\"v\":1,\"iv\":\"" + iv + "\",\"ct\":\"" + ct + "\",\"mac\":\"" + mac + "\"}"
}

// DecisionOK checks the signature of a decision on request rid.
func DecisionOK(macKey, rid, decision, nonce, dmac string) bool {
	return sameMac(macKey, "st1-dec."+rid+"."+decision+"."+nonce, dmac)
}

// OpenDext opens a decision extension. Its MAC has a domain of its own
// (st1-dext., not the event's st1.), so an event's envelope cannot be passed
// back as one. ct is JSON-escaped (\/ for /).
func OpenDext(encKey, macKey, v, iv, ct, mac string) (string, bool) {
	ct = strings.ReplaceAll(ct, "\\/", "/")
	if v != "1" || !IsHex(iv, 32) || ct == "" || len(ct) > 2944 || !sameMac(macKey, "st1-dext."+iv+"."+ct, mac) {
		return "", false
	}
	key, e1 := hex.DecodeString(encKey)
	ivb, e2 := hex.DecodeString(iv)
	b, e3 := base64.StdEncoding.DecodeString(ct)
	if e1 != nil || e2 != nil || e3 != nil || len(key) != 32 || len(b) == 0 || len(b)%aes.BlockSize != 0 {
		return "", false
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return "", false
	}
	cipher.NewCBCDecrypter(blk, ivb).CryptBlocks(b, b)
	pad := int(b[len(b)-1])
	if pad < 1 || pad > aes.BlockSize {
		return "", false
	}
	for _, c := range b[len(b)-pad:] {
		if int(c) != pad {
			return "", false
		}
	}
	p := strings.NewReplacer("\n", "", "\r", "").Replace(string(b[:len(b)-pad]))
	return p, p != ""
}
