#!/usr/bin/env python3
"""Mock SimpleTerm relay for testing plugins/simpleterm/scripts (stdlib only).

Run with `python3 -I mock_relay.py [--port N]`. It prints `PORT <n>` on stdout
and serves the relay's host endpoints (protocol v1):

  POST /v1/ingest                 records the request, answers {"ok":true,"push":...}
                                  (push "held": {"ok":true,"push":"suppressed","held":true})
  GET  /v1/decision?rid=&wait=    long-polls; answers pending or decided
  GET  /v1/hold-check?rid=        the app's tunnel (SimpleTerm if/ssh-tunnel-http#hold-check): a link's
                                  hold_check (an object answered with 200, or an HTTP code); 404 without one

It also plays the device: for a link configured with a decision it decrypts the
envelope with `openssl` (the enc key is part of the test config), checks the MAC
and `nh == sha256(nonce)`, and signs the decision with the link's mac key
(`dmac`), exactly as the app would before calling /v1/decide.

It also makes decision extensions (`dext`, event format v2, SimpleTerm if/event-decision#format): a link (or one entry of its `decisions` plan) configured with
`dext: {act, scope?, mode?, reason?, answers?, seen?, req?, rid?, nonce?,
decision?, bad_mac?, raw?}` gets the extension sealed with the link's keys
(AES-256-CBC, MAC over "st1-dext." + iv + "." + ct) at the end of the decided
response. `req` defaults to the request's own req.id.

Test control endpoints (no auth, loopback only):
  POST /_ctl/config   {"links":{id:{secret,enc,mac,push,decision,after,decisions,
                        revoked,decision_http,ingest_delay,dext,unknown_error,
                        shown,qdec,push_seq,route,hold_check,refuse,refuse_seq,refuse_error}}}
                      refuse: {ev: HTTP code} for every ingest of that event; refuse_seq:
                      {ev: [codes]} for its first ingests, one code each; refuse_error: the
                      error word of those answers (default refused)
                      route: fields added to every 200 ingest answer (the tunnel's routing:
                      skip_all_relays, skip_relay_links, hold_sec)
  GET  /_ctl/records  every request seen, with decrypted plaintext and checks
  GET  /_ctl/busy     {"busy": requests to the host endpoints under way}
  POST /_ctl/reset
"""

import argparse
import base64
import hashlib
import hmac
import json
import os
import subprocess
import sys
import threading
import time
import socketserver
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

LOCK = threading.Lock()
STATE = {"links": {}, "records": [], "requests": {}, "busy": 0}
OPENSSL = "openssl"


def decrypt(env, enc_hex, mac_hex):
    """Returns (plaintext or None, mac_ok)."""
    msg = ("st1." + env["iv"] + "." + env["ct"]).encode("ascii")
    expect = hmac.new(bytes.fromhex(mac_hex), msg, hashlib.sha256).hexdigest()
    mac_ok = hmac.compare_digest(expect, env.get("mac", ""))
    if not mac_ok:
        return None, False
    out = subprocess.run(
        [OPENSSL, "enc", "-d", "-aes-256-cbc", "-K", enc_hex, "-iv", env["iv"]],
        input=base64.b64decode(env["ct"]),
        capture_output=True,
        check=False,
    )
    if out.returncode != 0:
        return None, True
    return out.stdout.decode("utf-8"), True


def seal_dext(plain, enc_hex, mac_hex, iv_hex=None, bad_mac=False):
    """The decision extension envelope (SimpleTerm if/event-decision#format) of plaintext `plain` (str)."""
    import os
    iv = iv_hex or os.urandom(16).hex()
    out = subprocess.run(
        [OPENSSL, "enc", "-aes-256-cbc", "-K", enc_hex, "-iv", iv],
        input=plain.encode("utf-8"), capture_output=True, check=True,
    )
    ct = base64.b64encode(out.stdout).decode()  # (not openssl's -a: Git for Windows 2.56.1.windows.2's crashes on it)
    mac = hmac.new(bytes.fromhex(mac_hex), ("st1-dext." + iv + "." + ct).encode("ascii"), hashlib.sha256).hexdigest()
    if bad_mac:
        mac = ("0" if mac[0] != "0" else "1") + mac[1:]
    return {"v": 1, "iv": iv, "ct": ct, "mac": mac}


def dext_plain(spec, rid, nonce, decision, req_id):
    if spec.get("raw") is not None:
        return spec["raw"]
    p = {"v": 1, "fmt": 2, "rid": spec.get("rid", rid), "nonce": spec.get("nonce", nonce),
         "decision": spec.get("decision", decision), "req": spec.get("req", req_id), "act": spec["act"]}
    for k in ("scope", "mode", "reason", "answers", "seen"):
        if k in spec:
            p[k] = spec[k]
    p["ts"] = int(time.time())
    return json.dumps(p, separators=(",", ":"), ensure_ascii=False)


def dmac_for(mac_hex, rid, decision, nonce):
    msg = ("st1-dec." + rid + "." + decision + "." + nonce).encode("ascii")
    return hmac.new(bytes.fromhex(mac_hex), msg, hashlib.sha256).hexdigest()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):  # keep test output clean
        pass

    def _send(self, code, obj):
        data = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def _auth(self):
        auth = self.headers.get("Authorization", "")
        if not auth.startswith("Bearer ") or "." not in auth:
            return None, None
        lid, secret = auth[7:].split(".", 1)
        with LOCK:
            link = STATE["links"].get(lid)
        if not link or hashlib.sha256(secret.encode()).hexdigest() != hashlib.sha256(
            link["secret"].encode()
        ).hexdigest():
            return None, None
        return lid, link

    def _counted(self, fn):
        """Runs fn; /_ctl/busy tells how many of the host endpoints' requests are under way."""
        mine = self.path.startswith("/v1/")
        with LOCK:
            STATE["busy"] += mine
        try:
            return fn()
        finally:
            with LOCK:
                STATE["busy"] -= mine

    def do_POST(self):
        return self._counted(self._post)

    def do_GET(self):
        return self._counted(self._get)

    def _post(self):
        url = urlparse(self.path)
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length) if length else b""
        if url.path == "/_ctl/config":
            cfg = json.loads(raw or b"{}")
            with LOCK:
                STATE["links"] = cfg.get("links", {})
            return self._send(200, {"ok": True})
        if url.path == "/_ctl/reset":
            with LOCK:
                STATE["records"].clear()
                STATE["requests"].clear()
            return self._send(200, {"ok": True})
        if url.path != "/v1/ingest":
            return self._send(404, {"ok": False, "error": "not-found"})
        received = time.time()
        lid, link = self._auth()
        rec = {
            "path": url.path,
            "link": lid,
            "received": received,
            "auth_ok": bool(lid),
            "ua": self.headers.get("User-Agent", ""),
            "size": len(raw),
        }
        if not lid:
            rec["status"] = 401
            with LOCK:
                STATE["records"].append(rec)
            return self._send(401, {"ok": False, "error": "unauthorized"})
        if link.get("revoked"):
            rec["status"] = 410
            with LOCK:
                STATE["records"].append(rec)
            return self._send(410, {"ok": False, "error": "revoked"})
        if len(raw) > int(link.get("max_body", 4096)):
            rec["status"] = 413
            with LOCK:
                STATE["records"].append(rec)
            return self._send(413, {"ok": False, "error": "too-large"})
        body = json.loads(raw)
        rec["body"] = body
        # Optional refusal of an event: links[id].refuse = {"permission": 400, ...}; of its first requests only,
        # one code each: links[id].refuse_seq = {"notify": [502, 503]} (a relay that fails for a moment).
        refuse = (link.get("refuse") or {}).get(body.get("ev"))
        if not refuse:
            with LOCK:
                seq = (link.get("refuse_seq") or {}).get(body.get("ev")) or []
                refuse = seq.pop(0) if seq else None
        if refuse:
            rec["status"] = int(refuse)
            with LOCK:
                STATE["records"].append(rec)
            return self._send(int(refuse), {"ok": False, "error": link.get("refuse_error", "refused")})
        if body.get("ev") == "question" and body.get("nh") is not None and link.get("qdec") is False:
            # A relay before R1 (or rolled back): no nh on a question.
            rec["status"] = 400
            with LOCK:
                STATE["records"].append(rec)
            return self._send(400, {"ok": False, "error": "invalid-nh"})
        plain, mac_ok = decrypt(body["env"], link["enc"], link["mac"])
        rec["mac_ok"] = mac_ok
        rec["plain"] = plain
        nonce = None
        if plain:
            p = json.loads(plain)
            rec["plain_json"] = p
            nonce = p.get("nonce")
            if nonce is not None:
                rec["nh_ok"] = (
                    hashlib.sha256(nonce.encode()).hexdigest() == body.get("nh")
                )
        req_id = None
        if plain:
            try:
                req_id = (json.loads(plain).get("req") or {}).get("id")
            except (ValueError, AttributeError):
                req_id = None
        with LOCK:
            req = {"created": received, "nonce": nonce, "ev": body.get("ev"), "req_id": req_id}
            # Optional per-request plan: links[id].decisions = [{"decision", "after", "dext"}, ...]
            if nonce is not None and link.get("decisions"):
                plan = link["decisions"].pop(0)
                req["decision"], req["after"] = plan.get("decision"), plan.get("after", 0)
                if "dext" in plan:
                    req["dext"] = plan["dext"]
            STATE["requests"][(lid, body["rid"])] = req
            # Optional push answers in order: links[id].push_seq = ["sent", "suppressed", ...]
            push = link.get("push", "sent")
            if link.get("push_seq"):
                push = link["push_seq"].pop(0)
        time.sleep(float(link.get("ingest_delay", 0)))
        rec["status"] = 200
        rec["responded"] = time.time()
        rec["push"] = push
        with LOCK:
            STATE["records"].append(rec)
        route = dict(link.get("route") or {})
        if push == "held":
            # A v2 app's tunnel holding the request back for a wait the user is looking at
            # (SimpleTerm if/ssh-tunnel-wait#open-window): suppressed, and asked to tell it again.
            return self._send(200, dict({"ok": True, "push": "suppressed", "held": True}, **route))
        return self._send(200, dict({"ok": True, "push": push}, **route))

    def _get(self):
        url = urlparse(self.path)
        if url.path == "/_ctl/busy":
            with LOCK:
                return self._send(200, {"busy": STATE["busy"]})
        if url.path == "/_ctl/records":
            with LOCK:
                recs = list(STATE["records"])
            return self._send(200, {"records": recs})
        if url.path == "/v1/hold-check":
            return self._hold_check(url)
        if url.path != "/v1/decision":
            return self._send(404, {"ok": False, "error": "not-found"})
        q = parse_qs(url.query)
        rid = q.get("rid", [""])[0]
        wait = min(int(q.get("wait", ["0"])[0] or 0), 25)
        lid, link = self._auth()
        rec = {"path": url.path, "link": lid, "received": time.time(), "rid": rid, "wait": wait}
        with LOCK:
            STATE["records"].append(rec)
        if not lid:
            return self._send(401, {"ok": False, "error": "unauthorized"})
        if link.get("revoked"):
            return self._send(410, {"ok": False, "error": "revoked"})
        time.sleep(float(link.get("decision_delay", 0)))
        if link.get("decision_http"):
            return self._send(int(link["decision_http"]), {"ok": False, "error": link.get("decision_error", "expired")})
        with LOCK:
            req = STATE["requests"].get((lid, rid))
        if not req:
            # The relay says not-found; the app's tunnel says unknown, and a v2
            # app adds whether it can show anything (SimpleTerm if/ssh-tunnel-http#probe).
            obj = {"ok": False, "error": link.get("unknown_error", "not-found")}
            if "shown" in link:
                obj["shown"] = link["shown"]
            return self._send(404, obj)
        decision = req["decision"] if "decision" in req else link.get("decision")
        after = req["after"] if "after" in req else link.get("after", 0)
        end = time.time() + wait
        while True:
            ready = decision and time.time() >= req["created"] + float(after)
            if ready and req["nonce"]:
                mac_key = link["mac"]
                if decision == "bad_dmac":
                    d, mac_key = "allow", "ff" * 32
                else:
                    d = decision
                obj = {
                    "ok": True,
                    "status": "decided",
                    "decision": d,
                    "dmac": dmac_for(mac_key, rid, d, req["nonce"]),
                }
                spec = req["dext"] if "dext" in req else link.get("dext")
                if spec:
                    plain = dext_plain(spec, rid, req["nonce"], d, req.get("req_id"))
                    obj["dext"] = seal_dext(plain, link["enc"], link["mac"], iv_hex=spec.get("iv"), bad_mac=spec.get("bad_mac", False))
                return self._send(200, obj)
            if time.time() >= end:
                return self._send(200, {"ok": True, "status": "pending"})
            time.sleep(0.1)


def _hold_check(self, url):
    """GET /v1/hold-check?rid= (SimpleTerm if/ssh-tunnel-http#hold-check): whether the user saw an event the tunnel
    answered with hold_sec. A link's hold_check: {"seen": bool} answers 200, {"http": n} that code; none: 404
    not-found, as an app without the check."""
    q = parse_qs(url.query)
    lid, link = self._auth()
    rec = {"path": url.path, "link": lid, "received": time.time(), "rid": q.get("rid", [""])[0]}
    with LOCK:
        STATE["records"].append(rec)
    if not lid:
        return self._send(401, {"ok": False, "error": "unauthorized"})
    hc = link.get("hold_check")
    if not hc:
        return self._send(404, {"ok": False, "error": "not-found"})
    if "http" in hc:
        return self._send(int(hc["http"]), {"ok": False, "error": "unknown"})
    return self._send(200, {"ok": True, "seen": bool(hc.get("seen"))})


Handler._hold_check = _hold_check


class LocalServer(ThreadingHTTPServer):
    """A server on a loopback address. HTTPServer's own bind looks the address's name up (socket.getfqdn), which takes
    half a minute on a machine whose lookups time out (GitHub's macOS runners)."""

    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address[0], self.server_address[1]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=0)
    ap.add_argument("--openssl", default="openssl")
    ap.add_argument("--parent-pipe", action="store_true",
                    help="end when stdin closes: the runner holds its other end, so a runner that is killed (KILL, a crash, "
                         "Windows) leaves no relay behind")
    args = ap.parse_args()
    global OPENSSL
    OPENSSL = args.openssl
    srv = LocalServer(("127.0.0.1", args.port), Handler)
    srv.handle_error = lambda request, client_address: None  # hooks kill curl on exit
    srv.daemon_threads = True
    print("PORT", srv.server_address[1], flush=True)
    if args.parent_pipe:
        def watch_parent():
            try:
                while sys.stdin.buffer.read(4096):
                    pass
            except OSError:
                pass
            os._exit(0)
        threading.Thread(target=watch_parent, daemon=True).start()
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    sys.exit(0)


if __name__ == "__main__":
    main()
