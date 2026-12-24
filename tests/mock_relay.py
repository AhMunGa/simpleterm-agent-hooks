#!/usr/bin/env python3
"""Mock SimpleTerm relay for testing plugins/simpleterm/scripts (stdlib only).

Run with `python3 -I mock_relay.py [--port N]`. It prints `PORT <n>` on stdout
and serves the relay's host endpoints (protocol v1):

  POST /v1/ingest                 records the request, answers {"ok":true,"push":...}
  GET  /v1/decision?rid=&wait=    long-polls; answers pending or decided

as the app's end of a tunnel (if/ssh-tunnel-http), and as a relay (if/relay-http, if/relay-bell), told apart by the
links in the body of a call:

  POST /v1/ingest                 one record for every link of the call, answers {"ok":true,"links":{id: what push says}}
  GET  /v1/bell                   the answers of the devices to the request of that bell, no sockets (426)
  POST /v1/end                    one record for every link: what its device comes to show, as the tunnel's `resolved`
                                  says it (ev resolved, res.out and res.rrid; a window is recorded as /v1/end); a window
                                  that an answer was not read before is answered with it (unread)
  POST /v1/seats                  one record: which sessions of that host may ring (if/relay-seats)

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
                        shown,qdec,push_seq,route,refuse,refuse_seq,refuse_error}}}
                      refuse: {ev: HTTP code} for every ingest of that event; refuse_seq:
                      {ev: [codes]} for its first ingests, one code each; refuse_error: the
                      error word of those answers (default refused)
                      route: fields added to every 200 ingest answer (the tunnel's routing,
                      skip_relay_links, or fields no app answers now that the hook must not read)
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
STATE = {"links": {}, "records": [], "requests": {}, "busy": 0, "dropped": set()}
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
                STATE["dropped"].clear()
            return self._send(200, {"ok": True})
        if url.path not in ("/v1/ingest", "/v1/end", "/v1/seats"):
            return self._send(404, {"ok": False, "error": "not-found"})
        received = time.time()
        try:
            call = json.loads(raw)
        except ValueError:
            call = {}
        if isinstance(call.get("links"), list):
            if url.path == "/v1/seats":
                with LOCK:
                    STATE["records"].append({"path": url.path, "received": received, "body": {k: v for k, v in call.items() if k != "links"},
                                             "links": [x["id"] for x in call["links"]]})
                return self._send(200, {"ok": True, "links": {x["id"]: "taken" for x in call["links"]}})
            return self._relay_ingest(call, received, len(raw)) if url.path == "/v1/ingest" else self._relay_end(call, received)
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
        return self._send(200, dict({"ok": True, "push": push}, **route))

    def _refusal(self, link, ev):
        """The HTTP code an event is refused with (refuse, refuse_seq), or None."""
        refuse = (link.get("refuse") or {}).get(ev)
        if not refuse:
            with LOCK:
                seq = (link.get("refuse_seq") or {}).get(ev) or []
                refuse = seq.pop(0) if seq else None
        return int(refuse) if refuse else None

    def _links(self, call):
        """The links of a relay call: [(id, their config or None when unknown or with another key, their entry)]."""
        out = []
        for x in call["links"]:
            with LOCK:
                link = STATE["links"].get(x.get("id"))
            out.append((x.get("id"), link if link and link["secret"] == x.get("key") else None, x))
        return out

    def _relay_ingest(self, call, received, size):
        ev, rid = call.get("ev"), call.get("rid")
        links, said, recs = self._links(call), {}, []
        if call.get("drop"):
            with LOCK:
                STATE["dropped"].add(call["drop"].get("id"))
        code = next((c for _, link, _ in links if link for c in [self._refusal(link, ev)] if c), None)
        for lid, link, x in links:
            body = {k: call[k] for k in ("v", "rid", "ev", "wait", "fast", "drop", "host", "seats", "seat") if k in call}
            rec = {"path": "/v1/ingest", "link": lid, "received": received, "auth_ok": bool(link), "ua": self.headers.get("User-Agent", ""),
                   "size": size, "body": dict(body, env=x.get("env")), "of": len(links)}
            recs.append(rec)
            if not link or link.get("revoked"):
                said[lid] = "revoked" if link else "unauthorized"
                rec["status"] = 410 if link else 401
                continue
            plain, rec["mac_ok"] = decrypt(x["env"], link["enc"], link["mac"])
            rec["plain"] = plain
            p = json.loads(plain) if plain else {}
            if plain:
                rec["plain_json"] = p
            if call.get("wait"):
                # An answer to it can be checked, and read: a nonce and a bell of its own.
                rec["nh_ok"] = len(p.get("nonce") or "") == 32 and len(p.get("bell") or "") == 64
            if code:
                rec["status"] = code
                continue
            with LOCK:
                req = {"created": received, "nonce": p.get("nonce"), "ev": ev, "req_id": (p.get("req") or {}).get("id"), "plain": p, "bell": p.get("bell") if call.get("wait") else None}
                if call.get("wait") and link.get("decisions"):
                    plan = link["decisions"].pop(0)
                    req["decision"], req["after"] = plan.get("decision"), plan.get("after", 0)
                    if "dext" in plan:
                        req["dext"] = plan["dext"]
                # A request that comes again (the same rid) is the one that is there.
                STATE["requests"].setdefault((lid, rid), req)
                push = link.get("push", "sent")
                if link.get("push_seq"):
                    push = link["push_seq"].pop(0)
            said[lid] = rec["push"] = push
            rec["status"] = 200
        with LOCK:
            STATE["records"].extend(recs)
        time.sleep(max([float(link.get("ingest_delay", 0)) for _, link, _ in links if link] or [0]))
        with LOCK:
            for rec in recs:
                rec["responded"] = time.time()
        if code:
            word = next((link.get("refuse_error") for _, link, _ in links if link and link.get("refuse_error")), "refused")
            return self._send(code, {"ok": False, "error": word})
        return self._send(200, {"ok": True, "links": said})

    def _answers(self, bell):
        """What the devices left in a bell until now, [{link, id, decision, dmac, dext, at}], one for each link: to the
        request it was asked last."""
        with LOCK:
            asked = {}
            for (lid, rid), req in STATE["requests"].items():
                if bell and req.get("bell") == bell:
                    asked[lid] = (rid, req, STATE["links"].get(lid) or {})
            dropped = set(STATE["dropped"])
        out = []
        for lid, (rid, req, link) in asked.items():
            decision = req["decision"] if "decision" in req else link.get("decision")
            after = req["after"] if "after" in req else link.get("after", 0)
            x = {"link": lid, "id": hashlib.sha256((lid + rid).encode()).hexdigest()[:32], "at": int((req["created"] + float(after)) * 1000)}
            if not decision or time.time() < req["created"] + float(after) or x["id"] in dropped:
                continue
            d, mac_key = ("allow", "ff" * 32) if decision == "bad_dmac" else (decision, link["mac"])
            x.update(decision=d, dmac=dmac_for(mac_key, rid, d, req["nonce"]))
            spec = req["dext"] if "dext" in req else link.get("dext")
            if spec:
                x["dext"] = seal_dext(dext_plain(spec, rid, req["nonce"], d, req.get("req_id")), link["enc"], link["mac"],
                                      iv_hex=spec.get("iv"), bad_mac=spec.get("bad_mac", False))
            out.append(x)
        return sorted(out, key=lambda x: x["at"])

    def _relay_end(self, call, received):
        with LOCK:
            hang = max([float((STATE["links"].get(x.get("id")) or {}).pop("end_delay", 0)) for x in call["links"]] or [0])  # once
        time.sleep(hang)
        why, unread = call.get("why"), []
        if why == "window":
            unread = [x for x in self._answers(call.get("bell")) if x["id"] not in (call.get("read") or [])]
        if unread:
            return self._send(200, {"ok": True, "unread": unread})
        said = {}
        for lid, link, x in self._links(call):
            if not link or link.get("revoked"):
                said[lid] = "revoked" if link else "unauthorized"
                continue
            said[lid] = "skipped" if why == "window" else "sent"
            rid = x.get("rid") or call["rid"]
            out = "other" if why == "applied" and call.get("by") != lid else why
            with LOCK:
                asked = (STATE["requests"].get((lid, rid)) or {}).get("plain") or {}  # the card it closes, if it has one
            body = {"ev": "resolved", "rid": call["rid"], "rrid": rid}
            if out == "applied":
                body["applied"] = True  # it was answered there: no closing push
            rec = {"path": "/v1/end" if why == "window" else "/v1/ingest", "link": lid, "received": received, "responded": time.time(), "auth_ok": True,
                   "status": 200, "end": {k: v for k, v in call.items() if k != "links"}, "body": body,
                   "plain_json": dict({k: asked[k] for k in ("app", "sid", "cwd") if k in asked}, ev="resolved",
                                      # (An alert without a request is named by its own rid, if/event-v2-request#res.)
                                      res={"scope": "req", "req": (asked.get("req") or {}).get("id") or (rid if asked else None), "rrid": rid, "out": out})}
            with LOCK:
                STATE["records"].append(rec)
        return self._send(200, {"ok": True, "links": said})

    def _bell(self):
        if self.headers.get("Upgrade"):
            return self._send(426, {"ok": False, "error": "no-sockets"})
        bell = self.headers.get("Authorization", "")[7:]
        with LOCK:
            asked = [lid for (lid, _), req in STATE["requests"].items() if req.get("bell") == bell]
            STATE["records"].append({"path": "/v1/bell", "link": asked[-1] if asked else None, "received": time.time(), "bell": bell})
            code = next((STATE["links"][lid]["decision_http"] for lid in asked if STATE["links"].get(lid, {}).get("decision_http")), None)
        if code:
            return self._send(int(code), {"ok": False, "error": "refused"})
        return self._send(200, {"ok": True, "answers": {x["link"]: x for x in self._answers(bell)}})

    def _get(self):
        url = urlparse(self.path)
        if url.path == "/v1/bell":
            return self._bell()
        if url.path == "/_ctl/busy":
            with LOCK:
                return self._send(200, {"busy": STATE["busy"]})
        if url.path == "/_ctl/records":
            with LOCK:
                recs = list(STATE["records"])
            return self._send(200, {"records": recs})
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


class LocalServer(ThreadingHTTPServer):
    """A server on a loopback address. HTTPServer's own bind looks the address's name up (socket.getfqdn), which takes
    half a minute on a machine whose lookups time out (GitHub's macOS runners)."""

    # Several agents connect at once; of Python's 5 waiting ones a busy machine turned some away.
    request_queue_size = 128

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
