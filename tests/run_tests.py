#!/usr/bin/env python3
"""Tests of simpleterm-hook, the plugins' manifests and the OpenCode bridge (stdlib only). Run with `python3 -I`.

  python3 -I tests/run_tests.py                 # builds the program (go) and runs every case
  python3 -I tests/run_tests.py --only t_name   # repeatable
  python3 -I tests/run_tests.py --race          # the program with Go's race detector (needs a C compiler)
  python3 -I tests/run_tests.py --bin PATH      # a program built before
  py -3 -I tests\\run_tests.py --openssl "C:\\Program Files\\Git\\usr\\bin\\openssl.exe"   # on Windows

The cases run side by side in --jobs suites, each with its own temporary HOME (with ~/.simpleterm/links/*.conf)
and its own mock_relay.py process. On Windows every folder of the user's is in the suite's (win_env); a check
before any case stops the run otherwise (Suite.home_gate). WIN_SKIP lists the cases left out there.
Cases wait for what they look for (wait_for, Suite.settle), not for a set time. On a CI machine a case or a run that
takes far too long ends the run and says where it stands (Watchdog; --case-limit, --run-limit).

The program's test-only overrides (SIMPLETERM_HOOK_TEST=1 with SIMPLETERM_HOOK_TEST_IV/NONCE/RID/TS) pin the
random values so the envelope can be compared byte for byte with the relay protocol's test vectors.
"""

import argparse
import base64
import faulthandler
import hashlib
import http.server
import importlib.util
import json
import os
import queue
import re
import select
import shutil
import socketserver
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
import zlib
from pathlib import Path

# Windows has no pty, fork, process groups, signals or ps (see "Windows" below). Everything this module runs at import, and every case
# Windows runs, keeps to Python 3.7 (the Windows 10 device's py -3).
IS_WIN = os.name == "nt"
if not IS_WIN:
    import pty  # notify_pty

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
EXE = ".exe" if IS_WIN else ""
BIN = None  # the program under test (main)
MOCK = HERE / "mock_relay.py"

# --- the processes a run starts ------------------------------------------------------
# Every process group a case starts (Suite.popen, notify_pty), with its suite, for reap(), settle() and
# the check that a run leaves nothing. A group id names a group only while one of its processes exists
# (the id of a live group is never handed out): a look at every process that finds none of a group's
# drops it, since its id may be anyone's later. observe() looks at least once a second (watch()), and
# ids come round only after tens of thousands of new processes, so a group is dropped long before its id
# could name another run's processes (two runs at once counted each other's: AhMunGa/simple-term#449).
GROUPS = {}  # group id -> (Suite, time.monotonic() when added, Windows FILETIME or None)
GROUPS_LOCK = threading.Lock()
# Windows: FILETIME (100-ns ticks since 1601-01-01 UTC) 5 s before this run started; older processes are the host's.
WIN_RUN_START_FT = int((time.time() + 11644473600) * 10_000_000) - 50_000_000 if IS_WIN else 0
SUITES = []  # every suite of the run: a process whose command names a suite's folder is the run's
# A `sleep` this long or longer is a timer no case waits out (the 15 s watchdog of
# a version measurement), and so is a background process of the program that only waits (busy()).
LONG_TIMER = 15
PARKED_AGE = 3


def track(pgid, suite, ct=None):
    with GROUPS_LOCK:
        GROUPS[pgid] = (suite, time.monotonic(), ct)


# --- Windows ---------------------------------------------------------------------------
# No process groups, ps or signals: every process is a group of its own (its pid) and what it starts is
# added by observe() (parent pid), or found by its command line (Suite.marks). One PowerShell that stays
# lists every process with Get-CimInstance Win32_Process (a start costs about a second); win_end() ends one.
WIN_LIST = r"""
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false
while ($null -ne [Console]::In.ReadLine()) {
    $now = Get-Date
    foreach ($p in @(Get-CimInstance Win32_Process)) {
        $age = 0
        $ct = 0
        if ($p.CreationDate) {
            $age = [int][Math]::Floor(($now - $p.CreationDate).TotalSeconds)
            $ct = [int64]$p.CreationDate.ToFileTimeUtc()
        }
        $c = ([string]$p.CommandLine) -replace '[\r\n\t]', ' '
        [Console]::Out.WriteLine([string]$p.ProcessId + "`t" + [string]$p.ParentProcessId + "`t" + [string]$age + "`t" + [string]$ct + "`t" + $c)
    }
    [Console]::Out.WriteLine('.')
    [Console]::Out.Flush()
}
"""


def win_system32(name=""):
    return os.path.join(os.environ.get("SystemRoot") or r"C:\Windows", "System32", name)


def win_powershell():
    """Windows PowerShell 5.1, which every Windows 10 and 11 has."""
    return shutil.which("powershell.exe") or win_system32(r"WindowsPowerShell\v1.0\powershell.exe")


def ps_encoded(script):
    """A script for PowerShell's -EncodedCommand (no quoting)."""
    return base64.b64encode(script.encode("utf-16-le")).decode("ascii")


class WinProcs:
    """The process lister of a Windows run (WIN_LIST), one look at a time."""

    LOOK = 30  # seconds a look may take (it takes one or two): WMI can hang, and every suite with it

    def __init__(self):
        self.lock = threading.Lock()
        self.proc = None

    def look(self):
        """[(pid, ppid, seconds running, command, FILETIME of its start)] of every process but the lister's, or None
        (in minutes, not never: the others wait here)."""
        if not self.lock.acquire(timeout=4 * self.LOOK):
            return None
        try:
            for _ in range(2):
                late = None
                try:
                    if self.proc is None or self.proc.poll() is not None:
                        self.proc = subprocess.Popen(
                            [win_powershell(), "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
                             "-EncodedCommand", ps_encoded(WIN_LIST)],
                            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
                    late = threading.Timer(self.LOOK, self.proc.kill)  # readline() below then finds the end
                    late.daemon = True
                    late.start()
                    self.proc.stdin.write(b"\n")
                    self.proc.stdin.flush()
                    rows = []
                    while True:
                        line = self.proc.stdout.readline()
                        if not line:
                            raise OSError("the process lister ended")
                        line = line.decode("utf-8", "replace").rstrip("\r\n")
                        if line == ".":
                            break
                        f = line.split("\t", 4)
                        if len(f) == 5 and f[0].isdigit() and f[1].isdigit():
                            rows.append((int(f[0]), int(f[1]), int(f[2]) if f[2].isdigit() else 0, f[4],
                                         int(f[3]) if f[3].isdigit() else 0))
                    return [r for r in rows if r[0] != self.proc.pid]
                except OSError:
                    self._stop()
                finally:
                    if late is not None:
                        late.cancel()
            return None
        finally:
            self.lock.release()

    def _stop(self):
        if self.proc is not None:
            try:
                self.proc.kill()
                self.proc.wait(5)
            except (OSError, subprocess.SubprocessError):
                pass
            self.proc = None

    def close(self):
        with self.lock:
            self._stop()


def win_snapshot():
    """[(pid, ppid, name of the program)] of every process on Windows, from the system itself: no PowerShell and no WMI,
    which may be what hangs (hang_report)."""
    import ctypes
    from ctypes import wintypes as w

    class Entry(ctypes.Structure):  # PROCESSENTRY32W
        _fields_ = [("size", w.DWORD), ("usage", w.DWORD), ("pid", w.DWORD), ("heap", ctypes.c_size_t), ("module", w.DWORD),
                    ("threads", w.DWORD), ("ppid", w.DWORD), ("priority", w.LONG), ("flags", w.DWORD), ("exe", w.WCHAR * 260)]
    k = ctypes.WinDLL("kernel32")
    k.CreateToolhelp32Snapshot.restype = w.HANDLE
    k.CreateToolhelp32Snapshot.argtypes = [w.DWORD, w.DWORD]
    k.CloseHandle.argtypes = [w.HANDLE]
    for fn in (k.Process32FirstW, k.Process32NextW):
        fn.argtypes = [w.HANDLE, ctypes.POINTER(Entry)]
    snap = k.CreateToolhelp32Snapshot(2, 0)  # TH32CS_SNAPPROCESS
    if not snap or snap == w.HANDLE(-1).value:
        return []
    try:
        e, rows = Entry(size=ctypes.sizeof(Entry)), []
        more = k.Process32FirstW(snap, ctypes.byref(e))
        while more:
            rows.append((e.pid, e.ppid, e.exe))
            more = k.Process32NextW(snap, ctypes.byref(e))
        return rows
    finally:
        k.CloseHandle(snap)


def win_kernel32():
    """kernel32 with what win_started() and win_end() call."""
    import ctypes
    from ctypes import wintypes as w
    k = ctypes.WinDLL("kernel32")
    k.OpenProcess.restype = w.HANDLE
    k.OpenProcess.argtypes = [w.DWORD, w.BOOL, w.DWORD]
    k.GetProcessTimes.argtypes = [w.HANDLE] + [ctypes.POINTER(w.FILETIME)] * 4
    k.TerminateProcess.argtypes = [w.HANDLE, w.UINT]
    k.CloseHandle.argtypes = [w.HANDLE]
    return k


def win_started(handle):
    """The FILETIME at which the process of an open handle started, None when Windows does not say."""
    import ctypes
    from ctypes import wintypes as w
    t = [w.FILETIME() for _ in range(4)]
    if not win_kernel32().GetProcessTimes(handle, *[ctypes.byref(x) for x in t]):
        return None
    return t[0].dwHighDateTime << 32 | t[0].dwLowDateTime


def same_start(a, b):
    """Whether two FILETIMEs are the start of one process (the lister's is cut to the microsecond)."""
    return abs(a - b) < 1000000


def win_end(pid, ct):
    """Ends process `pid` on Windows if it is still the one that started at FILETIME `ct` (ids come round fast there).
    Not taskkill /T: that ends whatever names `pid` as its parent, also the machine's own processes whose parent of that
    id ended long ago (a CI machine's session and its runner; a run lost that way takes its log along)."""
    k = win_kernel32()
    h = k.OpenProcess(0x1001, False, pid)  # PROCESS_TERMINATE, PROCESS_QUERY_LIMITED_INFORMATION
    if not h:
        return
    try:
        born = win_started(h)
        if born is not None and same_start(born, ct):
            k.TerminateProcess(h, 1)
    finally:
        k.CloseHandle(h)


WIN_PROCS = WinProcs() if IS_WIN else None
# Python on Windows: UTF-8 files and pipes as elsewhere (3.7 reads and writes the ANSI code page otherwise).
PY_FLAGS = ["-X", "utf8"] if IS_WIN else []
RUN_HOME = None  # Windows: the run's own user folders (main)
REAL_PROFILE = os.environ.get("USERPROFILE") if IS_WIN else None  # Windows: the user's, which no case may touch

if IS_WIN:
    def _write_text(self, data, encoding=None, errors=None):
        """Path.write_text as on the other systems: no "\r" before each "\n" (no newline= before Python 3.10)."""
        with open(str(self), "w", encoding=encoding or "utf-8", errors=errors, newline="") as f:
            return f.write(data)
    Path.write_text = _write_text

    def _retried(fn):
        """fn again for up to 3 s while Windows refuses it (PermissionError: a hook or its background child has the
        file open; .NET opens files without delete sharing)."""
        def run(*a, **kw):
            end = time.monotonic() + 3
            while True:
                try:
                    return fn(*a, **kw)
                except PermissionError:
                    if time.monotonic() >= end:
                        raise
                    time.sleep(0.1)
        return run
    Path.write_text = _retried(Path.write_text)
    Path.write_bytes = _retried(Path.write_bytes)
    Path.unlink = _retried(Path.unlink)


def kill_pids(pids, hard):
    """TERM (hard: KILL) to every one of `pids` ({pid: row}, ours(): what runs under each is there too); on Windows
    win_end()."""
    if IS_WIN:
        for pid, row in pids.items():
            win_end(pid, row[5])
        return
    for pid in pids:
        try:
            os.kill(pid, signal.SIGKILL if hard else signal.SIGTERM)
        except OSError:
            pass


def pid_alive(pid):
    """Whether process `pid` runs (os.kill(pid, 0) ends the process on Windows)."""
    try:
        pid = int(pid)
    except (TypeError, ValueError):
        return False
    if IS_WIN:
        import ctypes
        k = ctypes.windll.kernel32
        h = k.OpenProcess(0x1000, False, pid)  # PROCESS_QUERY_LIMITED_INFORMATION
        if not h:
            return False
        try:
            code = ctypes.c_ulong()
            return bool(k.GetExitCodeProcess(h, ctypes.byref(code))) and code.value == 259  # STILL_ACTIVE
        finally:
            k.CloseHandle(h)
    try:
        os.kill(pid, 0)
        return True
    except OSError:
        return False


def ps_rows(command=False):
    """(pid, ppid, pgid, stat, command, ct) of every process (the command only when asked: it costs twice
    as much), or None when `ps` failed (a machine out of processes). On Windows `ct` is the process's
    CreationDate FILETIME (0 on POSIX), and processes started before this run are excluded."""
    if IS_WIN:  # every process its own group (see Windows above); the command always
        rows = WIN_PROCS.look()
        return None if rows is None else [
            (pid, ppid, pid, "S", cmd, ct) for pid, ppid, _, cmd, ct in rows if ct >= WIN_RUN_START_FT]
    cols = "pid=,ppid=,pgid=,stat=" + (",command=" if command else "")
    me = os.getpid()
    for _ in range(3):
        try:
            out = subprocess.run(["ps", "-A", "-o", cols], capture_output=True, timeout=30).stdout.decode("utf-8", "replace")
        except (OSError, subprocess.SubprocessError):
            out = ""
        rows = []
        for line in out.splitlines():
            f = line.split(None, 4)
            if len(f) >= 4 and f[0].isdigit() and f[1].isdigit() and f[2].isdigit():
                rows.append((int(f[0]), int(f[1]), int(f[2]), f[3], f[4] if len(f) > 4 else "", 0))
        if any(r[0] == me for r in rows):
            return rows
        time.sleep(0.2)
    return None


def observe(command=False):
    """One look at every process (ps_rows): drops the groups none is left of (added before the look
    began) and adds those this run's processes started (an ask leads a group of its own, SimpleTerm
    if/usage-ask#run). Returns the rows, or None."""
    t = time.monotonic()
    rows = ps_rows(command)
    if rows is None:
        return None
    present = {r[2] for r in rows}
    by_pid = {r[0]: r for r in rows}
    with GROUPS_LOCK:
        for g, (suite, added, seen_ct) in list(GROUPS.items()):
            if g not in present:
                if added < t:
                    del GROUPS[g]
                continue
            if IS_WIN:
                cur_ct = by_pid[g][5]
                if seen_ct is None:
                    GROUPS[g] = (suite, added, cur_ct)
                elif not same_start(cur_ct, seen_ct):
                    # Windows reused this PID for a newer process; stop tracking the old one.
                    del GROUPS[g]
        owner = {r[0]: (GROUPS[r[2]][0], r[5]) for r in rows if r[2] in GROUPS and not r[3].startswith("Z")}
        for pid, ppid, pgid, stat, _, ct in rows:
            if pgid not in GROUPS and ppid in owner and not stat.startswith("Z"):
                suite, p_ct = owner[ppid]
                # Windows never reparents orphans: ignore a pre-existing process with a stale PPID.
                if IS_WIN and ct < p_ct:
                    continue
                GROUPS[pgid] = (suite, t, ct if IS_WIN else None)
    return rows


def watch(stop):
    """observe() once a second until `stop` is set, so that no group outlives its id unseen."""
    while not stop.wait(1):
        observe()


def ours(rows, suites=None, but=(), groups=()):
    """This run's processes (not zombies) among `rows`, {pid: row}: those in a group of `suites` (every
    suite: None) or in `groups`, those whose command names a suite's folder (a stand-in agent), and what
    they started; but not the processes `but` (pids) and what runs under them."""
    me = os.getpid()
    with GROUPS_LOCK:
        mine_g = {g: seen_ct for g, (o, _, seen_ct) in GROUPS.items() if suites is None or o in suites}
        for g in groups:
            mine_g.setdefault(g, None)
    marks = [str(x.tmp) for x in (SUITES if suites is None else suites)]
    if IS_WIN:
        # Command lines there: any case.
        marks = [m.lower() for m in marks]

        def marked(cmd):
            c = cmd.lower()
            return any(m in c for m in marks)
    else:
        def marked(cmd):
            return any(m in cmd for m in marks)
    live = {r[0]: r for r in rows if not r[3].startswith("Z") and r[0] != me and not (r[1] == me and r[4].startswith("ps "))}
    kids = {}
    for r in live.values():
        p = live.get(r[1])
        if IS_WIN and p is not None and r[5] < p[5]:
            continue
        kids.setdefault(r[1], []).append(r[0])

    def under(pids):
        found, todo = set(pids), list(pids)
        while todo:
            for k in kids.get(todo.pop(), ()):
                if k not in found:
                    found.add(k)
                    todo.append(k)
        return found
    skip = under([p for p in but if p in live])
    mine = {
        pid for pid, r in live.items()
        if (r[2] in mine_g and (not IS_WIN or mine_g[r[2]] is None or same_start(mine_g[r[2]], r[5])))
        or (r[4] and marked(r[4]))
    }
    return {pid: live[pid] for pid in under(mine - skip) - skip}


def etime_s(text):
    """Seconds of a `ps -o etime` value ([[dd-]hh:]mm:ss)."""
    days, _, rest = text.strip().rpartition("-")
    total = 0
    for part in rest.split(":"):
        total = total * 60 + int(part)
    return total + int(days or 0) * 86400


def busy(procs, home=None, quiet=None):
    """`procs` ({pid: row}) without the timers no case waits out (LONG_TIMER) and the shells that only wait for
    such. The program's background process (`__bg`) that holds a pause's timer looks like one that sends, so it is
    taken for a pause only when it is PARKED_AGE old, no mock relay has a request under way (`quiet`) and the HOME
    `home` holds a pause's file (<sid>.bg, written before the pause starts, gone once a turn ends it): no more of
    them, the oldest first, than there are such files. The one that reads a Codex turn's record for Esc says so by its
    file's name (watch.*). A send that is merely slow is waited for."""
    if not procs:
        return procs
    if IS_WIN:
        info = [(str(pid), age, cmd) for pid, _, age, cmd, _ in (WIN_PROCS.look() or []) if pid in procs]
    else:
        out = subprocess.run(["ps", "-o", "pid=,etime=,command=", "-p", ",".join(map(str, procs))],
                             capture_output=True).stdout.decode("utf-8", "replace")
        info = [line.split(None, 2) for line in out.splitlines()]
    parked = set()
    waits, watches = [], set()
    for f in info:
        if len(f) < 3 or not f[0].isdigit() or int(f[0]) not in procs:
            continue
        if IS_WIN and re.match(r"(?:\S*\\)?conhost\.exe\b", f[2].strip(), re.I):
            # A console host: no work of its own, it ends with its program. Every background child of the hook has one
            # under it, and is not a shell that only waits for it.
            procs = {pid: r for pid, r in procs.items() if pid != int(f[0])}
            continue
        m = re.match(r"(?:\S*/)?sleep (\d+)$", f[2].strip())
        try:
            age = f[1] if IS_WIN else etime_s(f[1])
        except ValueError:
            age = 0
        if m and int(m.group(1)) >= LONG_TIMER:
            parked.add(int(f[0]))
        elif " __bg " in f[2] and age >= PARKED_AGE:
            if "watch." in f[2]:
                watches.add(int(f[0]))
            else:
                waits.append((age, int(f[0])))
    if (waits or watches) and home is not None and (quiet is None or quiet()):
        pauses = len(list((Path(home) / ".simpleterm" / "run").glob("*.bg")))
        parked |= watches
        parked.update(pid for _, pid in sorted(waits, reverse=True)[:pauses])
    grew = True
    while grew:
        grew = False
        for pid in procs:
            kids = [k for k, r in procs.items() if r[1] == pid]
            if pid not in parked and kids and all(k in parked for k in kids):
                parked.add(pid)
                grew = True
    return {pid: r for pid, r in procs.items() if pid not in parked}


def commands(pids):
    """'pid command' lines of `pids` (for messages)."""
    if not pids:
        return []
    if IS_WIN:
        return ["%d %s" % (pid, cmd[:140]) for pid, _, _, cmd, _ in sorted(WIN_PROCS.look() or []) if pid in pids]
    out = subprocess.run(["ps", "-o", "pid=,command=", "-p", ",".join(map(str, sorted(pids)))],
                         capture_output=True).stdout.decode("utf-8", "replace")
    return [line.strip()[:140] for line in out.splitlines() if line.strip()]

# Relay protocol v1 test vectors (envelope: AES-256-CBC + HMAC-SHA256).
V_ENC = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
V_MAC = "202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f"
V_IV = "a0a1a2a3a4a5a6a7a8a9aaabacadaeaf"
V_RID = "0123456789abcdef"
V_NONCE = "ffeeddccbbaa99887766554433221100"
V_TS = "1793232000"
V_PLAIN = (
    '{"v":1,"rid":"0123456789abcdef","ev":"permission","app":"claude-code",'
    '"host":"dev-box","cwd":"api","msg":"approve Bash: npm test",'
    '"nonce":"ffeeddccbbaa99887766554433221100","ts":1793232000}'
)
V_CT = (
    "IGcJ0hpKHLKXKqAWqhkBIR2M6Gc8O2mQra4nw0Hz/qfz1C4SvySV5tTcWcK5OB4dBICpB9xR4O1eOSrg5Ceu"
    "vPBqSNVjaSuAMb4gBkA35l6UWiZJb1LF/FqwPOfCFzrDYkodY4UQDejIMzlOND+3ZZJRXRskJzplFr7gCIeF"
    "3aM6Jsv2QMi3LLkXHWshS7kxPOgkw4PQs3W4gVOChnOYD2g+jneeuRSS0JNRNjoIBtcszk7kOrRoNyoVbuX5mNfI"
)
V_ENV_MAC = "d67fad9ec88c5aa9193c98f5078d811249fd6f0013f3713fad3dcfeeb72b539b"
V_BELL = "7c" * 32

LINK_A = {"id": "a1" * 16, "secret": "b2" * 32, "enc": V_ENC, "mac": V_MAC, "label": "dev-box"}
LINK_B = {"id": "c3" * 16, "secret": "d4" * 32, "enc": "e5" * 32, "mac": "f6" * 32, "label": "box-b"}
# The app's end of an SSH tunnel (kind=tunnel); its file sorts after LINK_A.
LINK_T = {"id": "e7" * 16, "secret": "f8" * 32, "enc": "a9" * 32, "mac": "ba" * 32, "label": "dev-box"}

# Utilities the stand-in agents need (the program needs none).
SH_UTILS = [
    "awk", "head", "date", "tr", "sed", "cut", "cksum", "wc", "tail", "mv", "rm",
    "mkdir", "chmod", "find", "sleep", "cat", "dd", "ls", "ps", "printf", "touch", "readlink",
    "perl", "setsid",
]


def perm_input(command="npm test", cwd="/home/u/api", session="sess-1", tool="Bash", event="PermissionRequest"):
    return json.dumps({
        "session_id": session,
        "transcript_path": "/home/u/.claude/projects/x/t.jsonl",
        "cwd": cwd,
        "permission_mode": "default",
        "hook_event_name": event,
        "tool_name": tool,
        "tool_input": {"command": command, "description": "Run tests"},
        "permission_suggestions": [{"type": "addRules", "behavior": "allow"}],
    })


def start_mock(openssl):
    """A mock relay: (its process, its port)."""
    p = subprocess.Popen(
        [sys.executable, "-I"] + PY_FLAGS + [str(MOCK), "--openssl", openssl or "/usr/bin/openssl", "--parent-pipe"],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True,
    )
    late = threading.Timer(60, p.kill)  # readline() then finds the end
    late.daemon = True
    late.start()
    f = p.stdout.readline().split()
    late.cancel()
    if len(f) != 2:
        raise RuntimeError("the mock relay did not start")
    return p, int(f[1])


class Suite:
    """One HOME with the program in its place, and its own relay."""

    def __init__(self, name, openssl=None):
        self.name = name
        self.argv = [str(BIN), "hook"]
        self.openssl = openssl
        self.results = []
        # Every terminalSequence a hook printed (screen_check): how many, and what Claude Code would refuse.
        self.case = None
        self.seq_n = 0
        self.seq_bad = {}
        self.seq_lock = threading.Lock()
        self.tmp = Path(tempfile.mkdtemp(prefix="st-hooktest-"))
        self.home = self.tmp / "home"
        self.bin = self.tmp / "bin"
        for d in (self.home, self.bin):
            d.mkdir()
        for u in SH_UTILS + ["sh"] if not IS_WIN else ():
            src = shutil.which(u, path="/usr/bin:/bin")
            if src:
                os.symlink(src, self.bin / u)
        self.bin_had = set(p.name for p in self.bin.iterdir())
        self.relay = None
        self.mocks = []  # the addresses of the case's mock relays
        SUITES.append(self)
        self.start_relay()

    def start_relay(self):
        """A fresh relay on a new port: a background send left over from the previous case
        (late under load) then fails instead of landing in this case's records."""
        if self.relay:
            self.relay.terminate()
            self.relay.wait(5)
        self.relay, self.port = start_mock(self.openssl)
        self.url = "http://127.0.0.1:%d" % self.port
        self.mocks = [self.url]

    def quiet(self):
        """Whether no mock relay of the case has a request under way."""
        for u in list(self.mocks):
            try:
                with urllib.request.urlopen(u + "/_ctl/busy", timeout=5) as r:
                    if json.loads(r.read())["busy"]:
                        return False
            except OSError:
                pass  # it ended with its part of the case
        return True

    def close(self):
        self.reap()
        self.relay.terminate()
        self.relay.wait(5)
        shutil.rmtree(self.tmp, ignore_errors=True)

    # --- relay control ----------------------------------------------------
    def ctl(self, path, obj=None):
        data = None if obj is None else json.dumps(obj).encode()
        req = urllib.request.Request(self.url + path, data=data, method="POST" if data is not None else "GET")
        with urllib.request.urlopen(req, timeout=10) as r:
            return json.loads(r.read())

    def record_count(self):
        """How many requests the relay recorded so far (-1 when it cannot say)."""
        try:
            return len(self.records())
        except Exception:  # no relay in this case, or it is down
            return -1

    def records(self, path=None):
        """The relay's records; "/v1/decision": how a hook hears of an answer, which is a relay's bell too."""
        recs = self.ctl("/_ctl/records")["records"]
        return [r for r in recs if path is None or r["path"] == path or (path == "/v1/decision" and r["path"] == "/v1/bell")]

    def setup(self, links, conf=None, relay_extra=None):
        """Writes link files and configures the relay. links: [(link, opts)]."""
        st = self.home / ".simpleterm"
        shutil.rmtree(st, ignore_errors=True)
        (st / "links").mkdir(parents=True, exist_ok=True)
        # Where the hook commands and the OpenCode bridge call it. (On Windows a program that still runs from
        # there, a background child of the case before, cannot be removed: it is the same file.)
        (st / "bin").mkdir(exist_ok=True)
        prog = st / "bin" / ("simpleterm-hook" + EXE)
        if not (prog.exists() and os.path.samefile(str(prog), str(BIN))):
            if IS_WIN:
                os.link(str(BIN), str(prog))
            else:
                os.symlink(str(BIN), prog)
        self.start_relay()
        cfg = {}
        for link, opts in links:
            lines = [
                "v=1", "relay=" + opts.get("relay_url", self.url), "link=" + link["id"], "secret=" + link["secret"],
                "enc=" + link["enc"], "mac=" + link["mac"], "label=" + link["label"], "device=Test iPad",
            ]
            if opts.get("kind"):
                lines.append("kind=" + opts["kind"])
            if opts.get("tunnel_routing"):
                lines.append("tunnel_routing=" + str(opts["tunnel_routing"]))
            text = "\n".join(lines + [""])
            p = st / "links" / (link["id"] + ".conf")
            p.write_text(text)
            p.chmod(0o600)
            cfg[link["id"]] = dict(link, **opts)
        # A done waits done_delay seconds for a newer event (done_later); the suite runs with 0 so
        # that timing checks stay short. conf={"done_delay": None} leaves the shipped default (3).
        # A session's done or error reaches the relays once within relay_cooldown seconds; the suite
        # runs with 0 so that a case can send several (t_relay_cooldown checks the default, 45).
        conf = dict({"done_delay": 0, "relay_cooldown": 0}, **(conf or {}))
        conf_lines = ["%s=%s" % kv for kv in conf.items() if kv[1] is not None]
        (st / "agent-hook.conf").write_text("\n".join(conf_lines) + "\n")
        self.ctl("/_ctl/reset", {})
        self.ctl("/_ctl/config", {"links": cfg})

    def spawn_mock(self):
        """Another mock relay (the app's end of a tunnel); returns (process, ctl)."""
        proc, port = start_mock(self.openssl)
        url = "http://127.0.0.1:%d" % port

        def ctl(path, obj=None):
            data = None if obj is None else json.dumps(obj).encode()
            req = urllib.request.Request(url + path, data=data, method="POST" if data is not None else "GET")
            with urllib.request.urlopen(req, timeout=10) as r:
                return json.loads(r.read())

        ctl.url = url
        self.mocks.append(url)
        return proc, ctl

    def log_text(self):
        p = self.home / ".simpleterm" / "agent-hook.log"
        return p.read_text() if p.exists() else ""

    # --- running the hook ---------------------------------------------------
    def env(self, extra=None):
        env = {
            "HOME": str(self.home),
            "PATH": str(self.bin),
            "LANG": "en_US.UTF-8",
            "TZ": "UTC",
            "TMPDIR": str(self.tmp),
            # The tab identity (SimpleTerm if/hook-tab-identity) reads no other process and no tmux
            # server here: on the machine running the suite they are the user's. t_v2_tab hands it stand-ins.
            "SIMPLETERM_HOOK_TEST_IDBIN": "none",
            # Nor does it find the agents installed for the whole machine (/opt/homebrew/bin, /usr/local/bin).
            "SIMPLETERM_HOOK_TEST_ALONE": "1",
            # A session without a session-alerts line is silent but in a place left over (if/session-alerts-hook#places). The suite runs
            # at all, so that a case's relay sees every event; a case of the levels themselves passes NEEDS_REPLY or OWN_RULE.
            "SIMPLETERM_HOOK_TEST_RELAY_LEVEL": "all",
            # One long poll is 25 s (poll_wait is no key since 0.19.0); the mock relays answer a poll the hook gave up only
            # when it is over, and every case waits for them at its end, so the suite polls 2 s at a time (a test build only).
            "SIMPLETERM_HOOK_TEST_POLL_WAIT": "2",
            # An event that nobody waits on goes to a relay 4 s after it happened, once the app had its time to say that it
            # showed it (if/relay-seen#seen): t_relay_seen checks that.
            "SIMPLETERM_HOOK_TEST_SEEN": "0",
            "SIMPLETERM_HOOK_TEST_SEATS_WAIT": "0.1",
        }
        if IS_WIN:
            env.update(win_env(self.home, self.tmp, self.bin))
        env.update(extra or {})
        # The agents' own folders, when a case names them, are the suite's too (the user's real ones exist there).
        for k in ("CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME", "COPILOT_HOME", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA"):
            v = env.get(k)
            if v and IS_WIN and not os.path.normcase(os.path.abspath(v)).startswith(os.path.normcase(os.path.abspath(str(self.tmp))) + os.sep):
                raise RuntimeError("%s=%s is outside the suite's folder: not run" % (k, v))
        return env

    def home_gate(self):
        """None when the folders the program works in (its own and the agents') are this suite's, else what is not.
        No case runs before this passes."""
        try:
            p = subprocess.run([str(BIN), "__test", "home", "claude"], capture_output=True, env=self.env({"SIMPLETERM_HOOK_TEST": "1"}),
                               cwd=str(self.tmp), timeout=60, stdin=subprocess.DEVNULL)
        except (OSError, subprocess.SubprocessError) as e:
            return "the program did not run: %r" % e
        got = p.stdout.decode("utf-8", "replace").splitlines()
        root = os.path.normcase(os.path.abspath(str(self.home))) + os.sep
        bad = [v for v in got if not os.path.normcase(os.path.abspath(v)).startswith(root)]
        if len(got) != 6 or bad:
            return "outside %s: %s" % (self.home, bad or got)
        return None

    def popen(self, argv, **kw):
        """subprocess.Popen in a session (and process group) of its own, kept for reap(): what a
        hook leaves running in the background (a send, a done that waits up to 600 s, an ask) is
        in that group. What it prints goes through screen_check() when read with communicate()."""
        if IS_WIN:
            kw.setdefault("creationflags", subprocess.CREATE_NEW_PROCESS_GROUP)
        p = subprocess.Popen(argv, start_new_session=True, **kw)
        # (Windows: its start too, or a run that ended before the first look at it leaves its id to another suite's.)
        track(p.pid, self, win_started(int(p._handle)) if IS_WIN else None)
        talk = p.communicate

        def communicate(*a, **k):
            out, err = talk(*a, **k)
            self.screen_check(out)
            return out, err
        p.communicate = communicate
        return p

    def screen_check(self, out):
        """Every terminalSequence in a hook's output against what Claude Code passes on (allowlist_problems);
        what it would refuse becomes a failed check of the case (run_suite)."""
        if not out:
            return
        text = out.decode("utf-8", "replace") if isinstance(out, bytes) else out
        for seq in term_seqs(text):
            bad = allowlist_problems(seq) if isinstance(seq, str) else ["terminalSequence that is not a JSON string on one line"]
            with self.seq_lock:
                self.seq_n += 1
                for why in bad:
                    self.seq_bad.setdefault((self.case, why), []).append(seq)

    def screen_report(self):
        """The case's refused terminalSequences as failed checks, one per case and reason."""
        with self.seq_lock:
            bad, self.seq_bad = self.seq_bad, {}
        for (case, why), seqs_ in sorted(bad.items(), key=lambda kv: (str(kv[0][0]), kv[0][1])):
            self.check("terminalSequence allowlist (%s): %s" % (case, why), False,
                       "%d output(s); first %r" % (len(seqs_), seqs_[0]))

    def proc_run(self, argv, input=None, timeout=60, **kw):
        """subprocess.run with capture_output, by popen()."""
        kw.pop("capture_output", None)
        kw.pop("start_new_session", None)
        p = self.popen(argv, stdin=subprocess.PIPE if input is not None else kw.pop("stdin", None),
                       stdout=subprocess.PIPE, stderr=subprocess.PIPE, **kw)
        try:
            out, err = p.communicate(input, timeout=timeout)
        except subprocess.TimeoutExpired:
            # (Not read to the end: what it started may hold its output open, and run on. reap() ends that.)
            p.kill()
            raise
        return subprocess.CompletedProcess(argv, p.returncode, out, err)

    def running(self, but=()):
        """This suite's processes that run now (ours()), {pid: row}; None when `ps` failed."""
        # With the commands: the engine's background child leads a session of its own from its start, and what
        # names it as this suite's is the job file on its command line.
        rows = observe(command=True)
        return None if rows is None else ours(rows, [self], but)

    def pending(self):
        """The background children not started yet: their job files (the child removes it first thing)."""
        try:
            run = self.home / ".simpleterm" / "run"
            return sorted(p.name for g in ("job.*", "watch.*") for p in run.glob(g))
        except OSError:
            return []

    def reap(self):
        """Ends what the case left running (TERM, then KILL to what is left 2 seconds later): nothing a
        case leaves in the background outlives it. Only this suite's processes are touched (ours())."""
        if IS_WIN:
            # A child still starting would outlive the reap and run in the next case.
            wait_for(lambda: not self.pending(), 20, 0.2)
        for hard in (False, True):
            pids = self.running() or {}
            kill_pids(pids, hard)
            if not pids or hard:
                break
            wait_for(lambda: self.running() == {}, 2, 0.2)

    def tidy(self):
        """Takes the agents a case put on the suite's PATH away again, with the files that say what a stand-in answers
        and when (FAKE_ASKER): left there, the hooks of every later case ask it for the usage, and wait out its delay."""
        for p in self.bin.iterdir():
            if p.name not in self.bin_had:
                unlink_q(p)
        for name in ASKER_FILES:
            unlink_q(self.tmp / name)

    def settle(self, what, but=(), timeout=60):
        """Waits until what this case started has ended (the hooks and what they left in the background:
        the sends, a done's wait), but the processes `but` (Popen objects: a hook that still waits, a
        stand-in agent) and what runs under them, and the timers no case waits out (busy()). A send's
        record is in the relay once its curl ended (mock_relay.py records before it answers). After
        `timeout` seconds a failed check says what was waited for and what still ran. Returns whether
        all ended."""
        skip = [p.pid for p in but]
        end = time.monotonic() + timeout
        # Windows: a child may not be seen as running for a moment. Done there once nothing ran and the relay heard
        # nothing new for WIN_QUIET seconds.
        quiet = WIN_QUIET if IS_WIN else 0
        since, seen = None, None
        # Elsewhere once nothing ran at two looks in a row. `ps` takes the list first and each command line after: a
        # background child that starts another for its last send and ends in between is there without the command that
        # names it as this suite's, and the other is not in the list.
        nothing = False
        while True:
            left = self.running(skip)
            if left is not None:
                left = busy(left, self.home, self.quiet)
                if not left and self.pending():
                    left = {0: None}
                if not left:
                    if not quiet:
                        if nothing:
                            return True
                        nothing = True
                        continue
                    n = self.record_count()
                    if self.pending():
                        since = None
                    elif since is None or n != seen:
                        since, seen = time.monotonic(), n
                    elif time.monotonic() - since >= quiet:
                        return True
                else:
                    since, nothing = None, False
            if time.monotonic() >= end:
                break
            time.sleep(0.2)
        self.check("settle: %s within %d s" % (what, timeout), False, "still running: %s" % commands({k: v for k, v in (left or {}).items() if v})
                   + ("; children not started: %s" % self.pending() if self.pending() else ""))
        return False

    def start(self, agent, stdin="", extra=None, args=()):
        if agent == "claude" and "GROK_HOOK_EVENT" in (extra or {}):
            agent = "grok"  # Grok Build has a file of its own from us, with its own command
        cmd = list(self.argv) + [agent] + list(args)
        if args and args[0].startswith("__"):  # a test mode: simpleterm-hook __test <mode> <agent> [arguments]
            cmd = [str(BIN), "__test", args[0][2:], agent] + list(args[1:])
        p = self.popen(
            cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            env=self.env(extra), cwd=str(self.tmp),
        )
        p.t0 = time.time()
        if stdin:
            try:
                p.stdin.write(stdin if isinstance(stdin, bytes) else stdin.encode())
            except OSError as e:  # a hook that does not read its input (Windows: EINVAL)
                if not (IS_WIN or isinstance(e, BrokenPipeError)):
                    raise
        p.stdin.close()
        p.stdin = None
        return p

    def finish(self, p, timeout=90):
        out, err = p.communicate(timeout=timeout)
        return p.returncode, out.decode(), err.decode(), time.time() - p.t0

    def run(self, agent, stdin="", extra=None, args=(), timeout=90):
        return self.finish(self.start(agent, stdin, extra, args), timeout)

    def cli(self, *args, **kw):
        """simpleterm-hook <args>: (exit code, output, error output)."""
        p = self.proc_run([str(BIN)] + [str(a) for a in args], env=self.env(kw.get("env")), cwd=str(self.tmp), timeout=kw.get("timeout", 60),
                          stdin=subprocess.DEVNULL)
        return p.returncode, p.stdout.decode("utf-8", "replace"), p.stderr.decode("utf-8", "replace")

    def check(self, name, cond, detail=""):
        self.results.append((name, bool(cond), detail))


# What Claude Code passes on in a hook's terminalSequence (if/terminal-signals-bg#bytes):
# only OSC 0, 1, 2, 9, 99 and 777 and BEL, the whole field 4096 bytes at most, and (2.1.295+) no OSC 9 whose body starts
# with a digit but 9;4 (progress). One sequence outside drops the whole field, the hook's OSC 9 with it.
ALLOWED_OSC = {"0", "1", "2", "9", "99", "777"}


def allowlist_problems(seq):
    """Why Claude Code would drop terminalSequence `seq` ([] when it passes it on)."""
    bad = []
    if len(seq.encode("utf-8")) > 4096:
        bad.append("over 4096 bytes")
    i = 0
    while i < len(seq):
        if seq[i] == "\x07":
            i += 1
            continue
        m = re.match(r"\x1b\]([0-9]*)", seq[i:])
        if not m:
            bad.append("something other than OSC or BEL")
            break
        num, k = m.group(1), i + m.end()
        ends = [e for e in (seq.find("\x07", k), seq.find("\x1b\\", k)) if e >= 0]
        if not ends:
            bad.append("an OSC without its end")
            break
        e = min(ends)
        body = seq[k:e]
        if num not in ALLOWED_OSC:
            bad.append("OSC %s (not on the allowlist)" % (num or "without a number"))
        elif body and not body.startswith(";"):
            bad.append("OSC %s%s (not on the allowlist)" % (num, body[:4]))
        elif num == "9" and body[1:2].isdigit() and not (body == ";4" or body.startswith(";4;")):
            bad.append("OSC 9 body that starts with a digit")
        i = e + (1 if seq[e] == "\x07" else 2)
    return bad


def term_seqs(text):
    """The terminalSequence values in a hook's output (a JSON object per line; the key at any depth). A line that
    names the key but is no JSON gives None."""
    found = []
    if "terminalSequence" not in text:
        return found

    def walk(o):
        if isinstance(o, dict):
            for k, v in o.items():
                if k == "terminalSequence":
                    found.append(v if isinstance(v, str) else None)
                else:
                    walk(v)
        elif isinstance(o, list):
            for v in o:
                walk(v)
    for line in text.splitlines():
        if "terminalSequence" not in line:
            continue
        try:
            walk(json.loads(line))
        except ValueError:
            found.append(None)
    return found


def wait_for(fn, timeout=10, step=0.1):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        v = fn()
        if v:
            return v
        time.sleep(step)
    return fn()


def decision_json(out):
    for line in out.splitlines():
        line = line.strip()
        if line.startswith("{"):
            try:
                return json.loads(line)
            except ValueError:
                return {"_invalid": line}
    return None


# --- test cases ----------------------------------------------------------------

def openssl_seal(plain, enc, mac, iv, openssl, prefix="st1."):
    """The envelope of `plain` under the vector keys, made with openssl itself (the reference)."""
    import hmac as _hmac
    ct = base64.b64encode(subprocess.run([openssl, "enc", "-aes-256-cbc", "-K", enc, "-iv", iv], input=plain.encode("utf-8"),
                                         capture_output=True, check=True).stdout).decode()
    m = _hmac.new(bytes.fromhex(mac), (prefix + iv + "." + ct).encode("ascii"), hashlib.sha256).hexdigest()
    return ct, m


def t_vectors(s):
    """Relay protocol v1 vectors (SimpleTerm if/event-envelope#vectors): the v1 fields of the plaintext are those of the vector,
    byte for byte, and the v2 fields come after them, before `ts` (SimpleTerm if/event-v2#fields);
    and the bell after it (if/relay-bell#address); the envelope is what openssl makes of the plaintext with the vector keys and IV."""
    s.setup([(LINK_A, {"push": "disabled"})])
    extra = {
        "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_IV": V_IV,
        "SIMPLETERM_HOOK_TEST_NONCE": V_NONCE, "SIMPLETERM_HOOK_TEST_RID": V_RID,
        "SIMPLETERM_HOOK_TEST_TS": V_TS, "SIMPLETERM_HOOK_TEST_BELL": V_BELL,
    }
    rc, out, err, el = s.run("claude", perm_input(), extra)
    recs = s.records("/v1/ingest")
    s.check("vectors: one ingest", len(recs) == 1, str(recs)[:300])
    if not recs:
        return
    body = recs[0]["body"]
    plain = recs[0]["plain"] or ""
    v1 = V_PLAIN[:V_PLAIN.index(',"ts":')]
    s.check("vectors: v1 fields as the vector", plain.startswith(v1 + ',"fmt":2,') and plain.endswith(',"ts":%s,"bell":"%s"}' % (V_TS, V_BELL)), plain)
    ct, mac = openssl_seal(plain, V_ENC, V_MAC, V_IV, s.openssl or "/usr/bin/openssl")
    s.check("vectors: ct", body["env"]["ct"] == ct, body["env"]["ct"])
    s.check("vectors: mac", body["env"]["mac"] == mac, body["env"]["mac"])
    s.check("vectors: the v1 vector itself", openssl_seal(V_PLAIN, V_ENC, V_MAC, V_IV, s.openssl or "/usr/bin/openssl") == (V_CT, V_ENV_MAC))
    s.check("vectors: iv", body["env"]["iv"] == V_IV)
    s.check("vectors: how long it waits, no hash of its nonce", 535 <= body.get("wait", 0) <= 540 and "nh" not in body, str(body)[:200])
    s.check("vectors: rid/ev", body["rid"] == V_RID and body["ev"] == "permission")
    s.check("vectors: push disabled -> no decision, no poll", out.strip() == "" and not s.records("/v1/decision"), out)
    s.check("vectors: exit 0", rc == 0, err)


def t_background(s):
    # Against the relay's delay, not a fixed time: Windows PowerShell 5.1 alone takes a second or two to start. A hook
    # that waited for the relay would take the whole delay (and the done's own wait) or more.
    delay = 8
    s.setup([(LINK_A, {"ingest_delay": delay})])
    stop = json.dumps({"session_id": "s2", "cwd": "/w/proj", "hook_event_name": "Stop",
                       "stop_hook_active": False, "last_assistant_message": "All tests pass."})
    rc, out, err, el = s.run("claude", stop)
    s.check("background: hook returns before the relay answers (well within its %d s delay)" % delay, el < delay / 2, "%.2fs" % el)
    s.check("background: no stdout without SIMPLETERM", out == "", out)
    rec = wait_for(lambda: [r for r in s.records("/v1/ingest") if r.get("responded")], 30)
    s.check("background: ingest completed after exit", rec, str(s.records())[:300])
    if rec:
        p = rec[0].get("plain_json") or {}
        s.check("background: ev done + msg", p.get("ev") == "done" and p.get("msg") == "All tests pass." and p.get("cwd") == "proj", str(p))
        s.check("background: nothing to answer in a done", not {"nonce", "bell"} & set(p) and "wait" not in rec[0]["body"])
    s.check("background: log has result",
            wait_for(lambda: "ingest ev=done" in s.log_text(), 5), s.log_text())


def t_relay_seen(s):
    """if/relay-seen#seen: an event that nobody waits on goes to a relay a while after it happened, so that the app can say
    first that it showed it. One that is answered before that rings no phone."""
    st = {"SIMPLETERM_HOOK_TEST_SEEN": "3000"}
    asks = cc_event("seen", "Notification", message="Claude Code needs your input", notification_type="elicitation_dialog")
    s.setup([(LINK_A, {})])
    t0 = time.time()
    s.run("claude", asks, st)
    rec = wait_for(lambda: ingests(s, "question"), 20) or []
    s.check("seen: the relay gets it after its while", len(rec) == 1 and rec[0]["received"] - t0 >= 2.9, str([r["received"] - t0 for r in rec]))
    s.setup([(LINK_A, {})])
    s.run("claude", asks, st)
    s.run("claude", cc_event("seen", "UserPromptSubmit", prompt="go on"), st)
    s.settle("what was answered at once")
    s.check("seen: answered before that, it is taken back", not ingests(s), str(ingests(s))[:300])


def t_allow_deny(s):
    for verdict in ("allow", "deny"):
        s.setup([(LINK_A, {"decision": verdict, "after": 1})])
        rc, out, err, el = s.run("claude", perm_input(), {"SIMPLETERM": "1"})
        d = decision_json(out) or {}
        beh = d.get("hookSpecificOutput", {}).get("decision", {}).get("behavior")
        s.check("permission %s: decision printed" % verdict, beh == verdict, out + err)
        s.check("permission %s: hookEventName" % verdict,
                d.get("hookSpecificOutput", {}).get("hookEventName") == "PermissionRequest")
        if verdict == "deny":
            s.check("permission deny: message", d["hookSpecificOutput"]["decision"].get("message") == "Denied from SimpleTerm" if beh else False)
        s.check("permission %s: terminalSequence running (SIMPLETERM=1)" % verdict,
                d.get("terminalSequence") == "\x1b]9;simpleterm:state=running\x07", repr(d.get("terminalSequence")))
        # Typically ~2.2 s; the bound only shows it did not wait out claude_wait (slow under parallel load).
        s.check("permission %s: within time" % verdict, el < 20, "%.2fs" % el)
        recs = s.records("/v1/ingest")
        s.check("permission %s: a nonce and a bell of its own" % verdict, recs and recs[0].get("nh_ok") is True, str(recs)[:200])


def t_codex_allow(s):
    s.setup([(LINK_A, {"decision": "allow", "after": 1})])
    inp = json.dumps({"session_id": "c1", "turn_id": "t1", "transcript_path": None, "cwd": "/w/repo",
                      "hook_event_name": "PermissionRequest", "model": "m", "permission_mode": "default",
                      "tool_name": "Bash", "tool_input": {"command": "echo hi > x", "description": "May I run it?"}})
    rc, out, err, el = s.run("codex", inp, {"SIMPLETERM": "1"})
    d = decision_json(out) or {}
    s.check("codex: allow printed", d.get("hookSpecificOutput", {}).get("decision", {}).get("behavior") == "allow", out + err)
    s.check("codex: no terminalSequence (schema forbids it)", "terminalSequence" not in d, out)
    recs = s.records("/v1/ingest")
    p = recs[0].get("plain_json", {}) if recs else {}
    s.check("codex: app=codex", p.get("app") == "codex" and p.get("msg") == "approve Bash: echo hi > x", str(p))


def t_invalid_dmac(s):
    s.setup([(LINK_A, {"decision": "bad_dmac", "after": 1})])
    rc, out, err, el = s.run("claude", perm_input())
    s.check("invalid dmac: no decision", out.strip() == "", out)
    s.check("invalid dmac: logged", "result=invalid" in s.log_text(), s.log_text())
    s.check("invalid dmac: returns promptly", el < 20, "%.2fs" % el)


def t_timeout(s):
    s.setup([(LINK_A, {})], conf={"claude_wait": 3})
    rc, out, err, el = s.run("claude", perm_input())
    s.check("timeout: no decision", out.strip() == "", out)
    s.check("timeout: honours claude_wait", 1.5 < el < 9, "%.2fs" % el)
    s.check("timeout: logged", "permission timeout" in s.log_text(), "rc=%s %.2fs err=%r log=%s" % (rc, el, err[-300:], s.log_text()))
    s.check("timeout: polled", len(s.records("/v1/decision")) >= 1)


def t_multi_link(s):
    s.setup([(LINK_A, {}), (LINK_B, {"decision": "allow", "after": 1})])
    rc, out, err, el = s.run("claude", perm_input())
    d = decision_json(out) or {}
    s.check("multi-link: decision from second device", d.get("hookSpecificOutput", {}).get("decision", {}).get("behavior") == "allow", out + err)
    # (After the decision both links hear how the request ended, in the background: resolved.)
    recs = [r for r in s.records("/v1/ingest") if r["body"]["ev"] == "permission"]
    links = sorted(r["link"] for r in recs)
    s.check("multi-link: one request per link", links == sorted([LINK_A["id"], LINK_B["id"]]), str(links))
    hosts = sorted((r.get("plain_json") or {}).get("host", "") for r in recs)
    s.check("multi-link: per-link labels", hosts == ["box-b", "dev-box"], str(hosts))
    s.check("multi-link: one bell for all of them", len({(r.get("plain_json") or {}).get("bell") for r in recs}) == 1)
    s.check("multi-link: same rid", len({r["body"]["rid"] for r in recs}) == 1)


def t_tunnel(s):
    tun, tctl = s.spawn_mock()
    try:
        def tunnel(opts, conf=None, more=()):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})] + list(more), conf)
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, **opts)}})

        def tunnel_ingests():
            return [r for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest"]

        tunnel({"decision": "allow", "after": 1})
        rc, out, err, el = s.run("claude", perm_input())
        d = decision_json(out) or {}
        s.check("tunnel: the app's decision is printed",
                d.get("hookSpecificOutput", {}).get("decision", {}).get("behavior") == "allow", out + err)

        # The app's connection ends while the hook waits: stop, don't wait out claude_wait. (Without the wait for
        # the app's next connection, 20 s: SIMPLETERM_HOOK_TEST_RECONNECT 0 here, the wait is in t_replay_reconnect.)
        tunnel({}, conf={"claude_wait": 40})
        p = s.start("claude", perm_input(), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_RECONNECT": "0"})
        s.check("tunnel gone: request reached the tunnel", wait_for(tunnel_ingests, 10))
        # Ended while the hook waits: its decision poll has arrived (recorded on arrival). Ended as soon as the ingest
        # is recorded, a slow hook (Windows PowerShell 5.1) can still be reading the ingest's answer and never wait.
        s.check("tunnel gone: the hook waits on the tunnel",
                wait_for(lambda: [r for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/decision"], 10))
        tun.terminate()
        tun.wait(5)
        rc, out, err, el = s.finish(p, 60)
        s.check("tunnel gone: no decision", out.strip() == "", out)
        s.check("tunnel gone: stops waiting soon", el < 25, "%.2fs" % el)
        s.check("tunnel gone: logged", "tunnel-gone" in s.log_text(), s.log_text())
    finally:
        tun.terminate()
        tun.wait(5)

    # A dead tunnel (nothing on the port) does not hold up the relay's device.
    probe = __import__("socket").socket()
    probe.bind(("127.0.0.1", 0))
    closed = probe.getsockname()[1]
    probe.close()
    s.setup([(LINK_T, {"kind": "tunnel", "relay_url": "http://127.0.0.1:%d" % closed}),
             (LINK_A, {"decision": "allow", "after": 1})])
    rc, out, err, el = s.run("claude", perm_input())
    d = decision_json(out) or {}
    s.check("dead tunnel: relay decision still arrives",
            d.get("hookSpecificOutput", {}).get("decision", {}).get("behavior") == "allow", out + err)
    s.check("dead tunnel: within time", el < 20, "%.2fs" % el)

    # Background events reach a tunnel before the relay, which holds its answer.
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {"ingest_delay": 3}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
        stop = json.dumps({"session_id": "s3", "cwd": "/w/proj", "hook_event_name": "Stop",
                           "stop_hook_active": False, "last_assistant_message": "done"})
        s.run("claude", stop)
        got = wait_for(lambda: [r for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest"], 10, 0.05)
        rel = wait_for(lambda: [r for r in s.records("/v1/ingest") if "responded" in r], 20)
        # An order, not a time limit (a loaded machine does not change it): the tunnel's copy came
        # before the relay answered (it holds its answer 3 s). Sent after the relay's answer, it
        # would come later.
        s.check("tunnel first: background event reaches the tunnel before the relay answers",
                got and rel and got[0]["received"] < rel[0]["responded"],
                "tunnel %s relay %s" % ([round(r["received"] - rel[0]["received"], 2) for r in got] if got and rel else got,
                                         round(rel[0]["responded"] - rel[0]["received"], 2) if rel else rel))
        s.check("tunnel first: relay still gets it", rel, str(s.records())[:200])
    finally:
        tun.terminate()
        tun.wait(5)


def t_revoked(s):
    s.setup([(LINK_A, {"revoked": True}), (LINK_B, {"push": "disabled"})])
    rc, out, err, el = s.run("claude", perm_input())
    s.check("revoked: 410 logged", "http=410" in s.log_text(), s.log_text())
    s.check("revoked: marker written", (s.home / ".simpleterm" / "run" / (LINK_A["id"] + ".revoked")).exists())
    s.ctl("/_ctl/reset", {})
    s.run("claude", perm_input())
    links = [r["link"] for r in s.records("/v1/ingest")]
    s.check("revoked: link skipped next time", links == [LINK_B["id"]], str(links))


def t_simpleterm_gating(s):
    s.setup([(LINK_A, {"push": "disabled"})])
    stop = json.dumps({"session_id": "s", "hook_event_name": "Stop", "cwd": "/x", "last_assistant_message": "ok"})
    _, out1, _, _ = s.run("claude", stop)
    _, out2, _, _ = s.run("claude", stop, {"SIMPLETERM": "1"})
    s.check("gating: nothing without SIMPLETERM", out1 == "", out1)
    try:
        j = json.loads(out2)
    except ValueError:
        j = {}
    s.check("gating: done sequence with SIMPLETERM=1", j.get("terminalSequence") == "\x1b]9;simpleterm:state=done\x07", out2)
    _, out3, _, _ = s.run("claude", perm_input(), {"SIMPLETERM": "1"}, args=("signal",))
    try:
        j3 = json.loads(out3)
    except ValueError:
        j3 = {}
    s.check("gating: signal handler prints waiting at once",
            j3.get("terminalSequence") == "\x1b]9;simpleterm:state=waiting approve Bash: npm test\x07", out3)
    _, out3, _, _ = s.run("claude", json.dumps(dict(json.loads(perm_input()), agent_id="a42a3936ffcdae563", agent_type="general-purpose")),
                          {"SIMPLETERM": "1"}, args=("signal",))
    s.check("gating: signal handler prints nothing for a subagent's request", out3 == "", out3)
    _, out4, _, _ = s.run("codex", stop, {"SIMPLETERM": "1"})
    s.check("gating: codex never prints a sequence", out4 == "", out4)
    s.ctl("/_ctl/reset", {})
    shutil.rmtree(s.home / ".simpleterm" / "links")
    _, out5, _, el = s.run("claude", stop, {"SIMPLETERM": "1"})
    s.check("gating: no links + SIMPLETERM=1 still signals", "state=done" in out5, out5)
    _, out6, _, el6 = s.run("claude", stop)
    s.check("gating: no links + no SIMPLETERM prints nothing, and is quick", out6 == "" and el6 < 1.5, "%.2fs" % el6)


def t_hook_needs(s):
    """hook <agent>@<version>: the hooks of a plugin that needs a newer program do nothing on this one
    (SimpleTerm if/hook-binary#hook-needs): exit 0, nothing on standard output but Antigravity's answer of every
    run, nothing sent, no wait. A need this program meets runs as the bare agent word."""
    s.setup([(LINK_A, {"decision": "allow", "after": 1})])
    above = "99.0.0"
    stop = json.dumps({"session_id": "s", "hook_event_name": "Stop", "cwd": "/x", "last_assistant_message": "ok"})
    rc, out, err, el = s.run("claude@" + above, stop, {"SIMPLETERM": "1"})
    s.check("needs: a newer program -> no sequence, exit 0", rc == 0 and out == "", out + err)
    rc, out, err, el = s.run("claude@" + above, perm_input(), {"SIMPLETERM": "1"})
    s.check("needs: a permission request -> no decision and no wait", rc == 0 and out == "" and el < 5, "%s %.2fs" % (out, el))
    rc, out, err, el = s.run("codex@" + above, perm_input(), {"SIMPLETERM": "1"})
    s.check("needs: codex too", rc == 0 and out == "", out + err)
    rc, out, err, el = s.run("agy@" + above, agy_input(), args=("PreToolUse",))
    s.check("needs: agy PreToolUse -> allow, its policy decides", rc == 0 and out.strip() == '{"decision":"allow"}', out + err)
    rc, out, err, el = s.run("agy@" + above, agy_stop(), args=("Stop",))
    s.check("needs: agy Stop -> {}", rc == 0 and out.strip() == "{}", out + err)
    rc, out, err, el = s.run("claude@latest", stop, {"SIMPLETERM": "1"})
    s.check("needs: a word that is no version is never met", rc == 0 and out == "", out + err)
    rc, out, err, el = s.run("claude@" + above, json.dumps({"session_id": "s", "hook_event_name": "PostToolUse", "x": "a" * 400000}))
    s.check("needs: an event larger than the pipe is read to its end", rc == 0 and out == "", err[:300])
    s.check("needs: nothing sent", not ingests(s), str(ingests(s))[:300])
    rc, out, err, el = s.run("claude@" + engine_version(), stop, {"SIMPLETERM": "1"})
    s.check("needs: met by this program -> runs", rc == 0 and "state=done" in out, out + err)
    rc, out, err, el = s.run("claude@0.12.0", stop, {"SIMPLETERM": "1"})
    s.check("needs: an older need is met", rc == 0 and "state=done" in out, out + err)


def t_local_answer(s):
    s.setup([(LINK_A, {})], conf={"claude_wait": 60})
    p = s.start("claude", perm_input(command="make deploy", session="loc-1"))
    wait_for(lambda: s.records("/v1/decision"), 15)
    other = perm_input(command="ls", session="loc-1", event="PostToolUse")
    s.run("claude", other)
    # (A set time on purpose: the waiting hook looks once a second (request_flow), and that it went on
    # waiting is all there is to see. 2.5 s is two looks and more.)
    time.sleep(2.5)
    s.check("local answer: other tool does not cancel", p.poll() is None)
    same = perm_input(command="make deploy", session="loc-1", event="PostToolUse")
    t = time.time()
    s.run("claude", same)
    rc, out, err, el = s.finish(p, 30)
    s.check("local answer: same tool cancels the wait", time.time() - t < 5 and out == "", "%.2fs %s" % (time.time() - t, out))
    s.check("local answer: logged", "answered-at-terminal" in s.log_text(), s.log_text())
    # A new prompt also ends the wait.
    n = len(s.records("/v1/decision"))
    p = s.start("claude", perm_input(command="make deploy", session="loc-2"))
    # Its first poll: it waits now, and what it found at its start (RES_BASE) is behind it. (The hook above
    # polled too: count from here.)
    wait_for(lambda: len(s.records("/v1/decision")) > n, 15)
    t = time.time()
    s.run("claude", json.dumps({"session_id": "loc-2", "hook_event_name": "UserPromptSubmit", "prompt": "next", "cwd": "/x"}))
    rc, out, err, el = s.finish(p, 30)
    s.check("local answer: new prompt cancels the wait", time.time() - t < 5 and out == "", "%.2fs" % (time.time() - t))


def t_same_second_prompt(s):
    # The prompt that started the turn and the permission request can land in
    # the same wall-clock second: that prompt must not read as "answered at
    # the terminal" (plugin measurement 2026-10-29).
    s.setup([(LINK_A, {"decision": "allow", "after": 1})])
    while time.time() % 1 > 0.3:
        time.sleep(0.01)
    s.run("claude", json.dumps({"session_id": "same-1", "hook_event_name": "UserPromptSubmit", "prompt": "go", "cwd": "/x"}))
    rc, out, err, el = s.run("claude", perm_input(session="same-1"))
    d = decision_json(out) or {}
    beh = d.get("hookSpecificOutput", {}).get("decision", {}).get("behavior")
    s.check("same-second prompt: still waits for the device decision", beh == "allow", out + err + s.log_text())


def t_notifications(s):
    """One relay event per agent wait: permission waits come only from PermissionRequest."""
    s.setup([(LINK_A, {})], conf={"claude_wait": 20})
    p = s.start("claude", perm_input(session="nd-1"))
    wait_for(lambda: s.records("/v1/decision"), 15)
    note = json.dumps({"session_id": "nd-1", "hook_event_name": "Notification", "cwd": "/x",
                       "message": "Claude needs your permission", "notification_type": "permission_prompt"})
    _, out, _, _ = s.run("claude", note, {"SIMPLETERM": "1"})
    s.settle("the Notification hook's sends", but=[p])
    evs = [r["body"]["ev"] for r in s.records("/v1/ingest") if r.get("body")]
    s.check("notification: permission_prompt adds no relay event", evs == ["permission"], str(evs))
    s.check("notification: permission_prompt prints nothing", out == "", out)
    s.run("claude", json.dumps({"session_id": "nd-1", "hook_event_name": "UserPromptSubmit", "prompt": "x"}))
    s.finish(p, 30)
    # Its end goes to the relay too, in the background (SimpleTerm if/relay-wait-ends#decidable).
    s.settle("the first hook's end")
    s.ctl("/_ctl/reset", {})
    s.run("claude", note.replace("nd-1", "nd-2"))
    s.settle("the Notification hook's sends")
    s.check("notification: permission_prompt ignored without a waiting hook too", not s.records("/v1/ingest"))
    s.ctl("/_ctl/reset", {})
    _, out, _, _ = s.run("claude", json.dumps({"session_id": "q", "hook_event_name": "Notification",
                                               "message": "Claude is waiting for your input", "notification_type": "idle_prompt"}),
                         {"SIMPLETERM": "1"})
    s.settle("the Notification hook's sends")
    s.check("notification: idle_prompt -> no relay push (a question to the SSH tunnel only: t_relay_cost)", not s.records("/v1/ingest"),
            str(s.records("/v1/ingest"))[:200])
    s.check("notification: idle_prompt keeps the done badge (no sequence)", out == "", out)
    s.ctl("/_ctl/reset", {})
    _, out, _, _ = s.run("claude", json.dumps({"session_id": "q", "hook_event_name": "Notification", "message": "MCP needs input",
                                               "notification_type": "elicitation_dialog"}), {"SIMPLETERM": "1"})
    rec = wait_for(lambda: s.records("/v1/ingest"), 20)
    s.check("notification: elicitation -> question", rec and rec[0]["body"]["ev"] == "question", str(rec)[:200])
    s.check("notification: elicitation -> waiting", "state=waiting" in out, out)


def t_background_work(s):
    """A Claude Code turn that ends with background work in flight is not done.

    Measured on Claude Code 2.1.316: the Stop after `run_in_background` lists the
    shell in `background_tasks`, idle_prompt follows 60 s later while it runs, the
    shell's completion comes back as a UserPromptSubmit, and the Stop after that
    has `background_tasks: []`."""
    tun, tctl = s.spawn_mock()
    try:
        background_work(s, tctl)
    finally:
        tun.terminate()
        tun.wait(5)


def background_work(s, tctl):
    # A tunnel too: an idle_prompt's question goes to the tunnels only.
    s.setup([(LINK_A, {}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
    tctl("/_ctl/reset", {})
    tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
    st = {"SIMPLETERM": "1"}
    sid = "bgw"

    def ev(name, **kw):
        return json.dumps(dict({"session_id": sid, "cwd": "/w/proj", "hook_event_name": name}, **kw))

    shell = {"id": "bhk40d9z9", "type": "shell", "status": "running",
             "description": "Run the test suite", "command": "npm test"}
    agent = {"id": "a1b2c3d4e", "type": "subagent", "status": "running",
             "description": "Review the diff", "agent_type": "code-reviewer"}
    _, out, _, _ = s.run("claude", ev("Stop", stop_hook_active=False, last_assistant_message="Waiting for the tests.",
                                      background_tasks=[shell, agent], session_crons=[]), st)
    s.check("background work: Stop shows a background state, not done",
            seqs(out) == "\x1b]9;simpleterm:state=background shell: Run the test suite (+1 more)\x07", repr(out))
    _, out2, _, _ = s.run("claude", ev("Notification", notification_type="idle_prompt",
                                       message="Claude is waiting for your input"), st)
    _, out3, _, _ = s.run("claude", ev("PostToolUse", tool_name="Read", tool_input={"file_path": "/w/proj/a.dart"}), st)
    s.check("background work: idle_prompt meanwhile prints nothing", out2 == "", out2)
    s.check("background work: a background subagent's tool keeps the background state",
            seqs(out3).startswith("\x1b]9;simpleterm:state=background shell: Run the test suite"), repr(out3))
    s.settle("the hooks' background work")
    s.check("background work: no relay event for that Stop or idle_prompt", not ingests(s), str(ingests(s))[:300])

    _, out4, _, _ = s.run("claude", ev("UserPromptSubmit", prompt="<task-notification>\n<status>completed</status>"), st)
    s.check("background work: the wake-up turn is running", seqs(out4) == "\x1b]9;simpleterm:state=running\x07", repr(out4))
    _, out5, _, _ = s.run("claude", ev("Stop", stop_hook_active=False, last_assistant_message="Tests pass.",
                                       background_tasks=[], session_crons=[]), st)
    s.check("background work: the Stop with nothing in flight is done",
            seqs(out5) == "\x1b]9;simpleterm:state=done\x07", repr(out5))
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("background work: one done event, with the last message",
            len(rec) == 1 and rec[0]["plain_json"].get("msg") == "Tests pass.", str(ingests(s))[:300])
    s.ctl("/_ctl/reset", {})
    s.run("claude", ev("Notification", notification_type="idle_prompt", message="Claude is waiting for your input"), st)
    s.settle("the Notification hook's sends")
    s.check("background work: idle_prompt after a done turn repeats it: no question", not ingests(s), str(ingests(s))[:200])

    many = [dict(shell, id="b%08d" % i) for i in range(12)]
    _, out6, _, _ = s.run("claude", ev("Stop", stop_hook_active=False, last_assistant_message="x",
                                       background_tasks=many), st)
    s.check("background work: ten or more tasks", seqs(out6).endswith("(+9 or more)\x07"), repr(out6))
    s.run("claude", ev("StopFailure", error="server_error", last_assistant_message="x"), st)
    s.ctl("/_ctl/reset", {})
    tctl("/_ctl/reset", {})
    s.run("claude", ev("Notification", notification_type="idle_prompt", message="Claude is waiting for your input"), st)
    s.settle("the idle_prompt hook")
    s.check("background work: a failed turn told its error: idle_prompt adds no question",
            not ingests(s, "question", tctl) and not ingests(s, "question"), str(ingests(s, None, tctl))[:200])


def t_background_work_kinds(s):
    """Which background work holds back `done` (Claude Code 2.1.316 type labels)."""
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1"}

    def stop(sid, tasks, last="x"):
        return s.run("claude", json.dumps({"session_id": sid, "cwd": "/w/proj", "hook_event_name": "Stop",
                                           "last_assistant_message": last, "background_tasks": tasks}), st)[1]

    def task(kind, desc, **kw):
        return dict({"id": "t" + kind.replace(" ", ""), "type": kind, "status": "running", "description": desc}, **kw)

    # Housekeeping that never wakes the agent: done at once.
    out = stop("k1", [task("dream", "Consolidate memory"), task("auto-mode scan", "Scan")], last="All set.")
    s.check("kinds: dream and auto-mode scan only -> done", seqs(out) == "\x1b]9;simpleterm:state=done\x07", repr(out))
    s.check("kinds: ... and the done event", wait_for(lambda: ingests(s, "done"), 20))
    s.ctl("/_ctl/reset", {})
    # The first task that counts names the pause.
    out = stop("k2", [task("dream", "Consolidate memory"), task("subagent", "Review the diff", agent_type="code-reviewer")])
    s.check("kinds: the message skips housekeeping", seqs(out) == "\x1b]9;simpleterm:state=background subagent: Review the diff\x07",
            repr(out))
    # The agent wakes from each of these by itself, however long it takes: the list says that it waits, nothing rings
    # (the user's decision, AhMunGa/simple-term#2237).
    s.ctl("/_ctl/reset", {})
    for sid, tasks in (("k3", [task("shell", "Run the tests", command="npm test")]),
                       ("k4", [task("shell", "Run tests", command="npm test"), task("subagent", "Review")]),
                       ("k5", [task("monitor", "Watch the deploy")]), ("k6", [task("teammate", "Review the diff")]),
                       ("k7", [task("cloud session", "Try it")]), ("k8", [task("a kind to come", "Do it")])):
        out = stop(sid, tasks, last="Waiting.")
        s.check("kinds: %s alone -> background" % tasks[0]["type"], seqs(out).startswith("\x1b]9;simpleterm:state=background"), repr(out))
    s.settle("the Stop hooks' background work")
    s.check("kinds: ... and nothing rings", not ingests(s), str(ingests(s))[:200])


def t_teammates(s):
    """Claude Code's agent teams: a teammate that works wakes the lead when it goes idle; an idle one wakes nobody, so the
    lead's turn is over. The team's file tells which (members.isActive)."""
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1"}
    mates = [{"id": "m%d" % k, "type": "teammate", "status": "running", "description": "mate%d" % k} for k in (1, 2)]

    def stop(sid, active):
        members = [{"agentId": "team-lead@x", "name": "team-lead", "agentType": "team-lead"}]
        for k, a in enumerate(active):
            members.append(dict({"agentId": "mate%d@x" % k, "name": "mate%d" % k, "prompt": "isActive: false"},
                                **({} if a is None else {"isActive": a})))
        write(s.home / ".claude" / "teams" / ("session-" + sid[:8]) / "config.json", json.dumps({"name": "x", "members": members}))
        return s.run("claude", cc_event(sid, "Stop", stop_hook_active=False, last_assistant_message="All is done.",
                                        background_tasks=mates, session_crons=[]), st)[1]

    for n, (active, over) in enumerate((((True, False), False), ((None, False), False), ((), False), ((False, False), True))):
        s.ctl("/_ctl/reset", {})
        out = stop("%08d-5d2f-46e7-a616-84f3f940ae53" % n, active)
        s.check("teammates %s -> %s" % (active, "done" if over else "background"),
                seqs(out).startswith("\x1b]9;simpleterm:state=" + ("done" if over else "background")), repr(out))
        s.settle("the Stop hook's background work")
        s.check("teammates %s: %s" % (active, "one done, that names none" if over else "nothing rings"),
                [(r["plain_json"].get("msg"), r["plain_json"]["turn"].get("bg")) for r in ingests(s)] == ([("All is done.", [])] if over else []),
                str(ingests(s))[:300])


def bg_payload(body):
    """A structured payload as the app reads it (SimpleTerm if/terminal-signals#structured, if/terminal-signals-bg#fields):
    `simpleterm:state=<value>[<sep><message>]`, the prefix without regard to case and only at the start, the value
    a-z and _ in lower case, <sep> a run of white space or `;`. (value, message or None); None when not a payload."""
    m = re.match(r"(?i)simpleterm:state=([a-z_]+)(?:([\s;]+)(.*))?$", body, re.S)
    if not m:
        return None
    return m.group(1).lower(), (m.group(3) or None)


def screen_values(seq):
    """The OSC 9 payloads of a terminalSequence, in order: [(value, message)]."""
    return [bg_payload(b) for b in re.findall(r"\x1b\]9;(.*?)\x07", seq, re.S)]


def t_background_screen_values(s):
    """The background pause on the screen (SimpleTerm if/terminal-signals-bg#plugin, #vectors; issue #804). Claude
    Code 2.1.295+ reports `done` for its own turn through OSC 7501 even while a background shell runs, and drops a
    hook's OSC 7501 from terminalSequence. Where it speaks 7501 itself (claude_speaks_7501)
    the hook writes the pause as one more OSC 9 value after the old one: bg_working, bg_question when the turn asks,
    bg_clear in the first output of the next turn; elsewhere the old values only."""
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1"}
    shell = {"id": "bhk40d9z9", "type": "shell", "status": "running",
             "description": "Run the test suite", "command": "npm test"}

    def transcript(version):
        return write(s.tmp / ("t-%s.jsonl" % version), "\n".join(
            json.dumps({"type": t, "version": version, "message": {"role": t, "content": "x"}})
            for t in ("user", "assistant")) + "\n")

    def stop(sid, tr, extra=None, tasks=(shell,), last="x"):
        ev = {"session_id": sid, "cwd": "/w/proj", "hook_event_name": "Stop", "stop_hook_active": False,
              "last_assistant_message": last, "transcript_path": str(tr), "background_tasks": list(tasks)}
        return s.run("claude", json.dumps(ev), dict(st, **(extra or {})))[1]

    def prompt(sid, extra=None):
        return s.run("claude", json.dumps({"session_id": sid, "hook_event_name": "UserPromptSubmit", "prompt": "x"}),
                     dict(st, **(extra or {})))[1]

    tr = transcript("2.1.316")
    # The plugin output vectors of SimpleTerm if/terminal-signals-bg#vectors, byte for byte as the hook prints them.
    sleep20 = {"id": "b20", "type": "shell", "status": "running", "command": "sleep 20"}
    out = stop("bv1", tr, tasks=[sleep20])
    s.check("screen: vector Stop, pause",
            out.strip() == r'{"terminalSequence":"\u001b]9;simpleterm:state=background shell: sleep 20\u0007\u001b]9;simpleterm:state=bg_working shell: sleep 20\u0007"}',
            repr(out))
    out = prompt("bv1")
    s.check("screen: vector UserPromptSubmit",
            out.strip() == r'{"terminalSequence":"\u001b]9;simpleterm:state=running\u0007\u001b]9;simpleterm:state=bg_clear\u0007"}', repr(out))
    out = stop("bv2", tr, tasks=[SUBAGENT], last="Use option A or B?")
    s.check("screen: vector Stop, pause ask",
            out.strip() == r'{"terminalSequence":"\u001b]9;simpleterm:state=waiting Use option A or B?\u0007\u001b]9;simpleterm:state=bg_question Use option A or B?\u0007"}',
            repr(out))
    s.check("screen: the outputs parse to the rows of #vectors",
            screen_values(seqs(out)) == [("waiting", "Use option A or B?"), ("bg_question", "Use option A or B?")], str(screen_values(seqs(out))))
    out = prompt("bv2")
    s.check("screen: bg_clear parses as bg_clear, no message", screen_values(seqs(out)) == [("running", None), ("bg_clear", None)],
            str(screen_values(seqs(out))))
    wait_for(lambda: ingests(s, "question"), 20)  # the pause ask's send lands before the next case

    out = stop("b75", tr)
    s.check("screen: Claude Code 2.1.316 -> bg_working after the background state",
            seqs(out) == "\x1b]9;simpleterm:state=background shell: Run the test suite\x07"
            "\x1b]9;simpleterm:state=bg_working shell: Run the test suite\x07", repr(out))
    out2 = prompt("b75")
    s.check("screen: the next turn says bg_clear",
            seqs(out2) == "\x1b]9;simpleterm:state=running\x07\x1b]9;simpleterm:state=bg_clear\x07", repr(out2))
    out3 = prompt("b75")
    s.check("screen: bg_clear once", seqs(out3) == "\x1b]9;simpleterm:state=running\x07", repr(out3))

    # The first output of the next turn may be a Stop: done then bg_clear; or a Stop that pauses again: the new value
    # replaces the record (no bg_clear); or a StopFailure: error, then bg_clear.
    stop("b76", tr)
    out = stop("b76", tr, tasks=[])
    s.check("screen: a Stop first -> done, bg_clear", seqs(out) == "\x1b]9;simpleterm:state=done\x07\x1b]9;simpleterm:state=bg_clear\x07", repr(out))
    stop("b77", tr)
    out = stop("b77", tr, tasks=[dict(shell, id="b77b", description="Build the docs")])
    s.check("screen: a Stop that pauses again -> its bg_working, no bg_clear",
            seqs(out) == "\x1b]9;simpleterm:state=background shell: Build the docs\x07\x1b]9;simpleterm:state=bg_working shell: Build the docs\x07",
            repr(out))
    stop("b78", tr)
    _, out, _, _ = s.run("claude", cc_event("b78", "StopFailure", error="server_error", last_assistant_message="API Error"), st)
    s.check("screen: a StopFailure first -> error, bg_clear",
            seqs(out) == "\x1b]9;simpleterm:state=error\x07\x1b]9;simpleterm:state=bg_clear\x07", repr(out))
    # A pause written by 0.3.1-0.6.0 (`7501` on the note's second line): its record never reached the screen,
    # so there is nothing to clear.
    run = s.home / ".simpleterm" / "run"
    write(run / "b79.bg", "shell: x\n7501\n%s\n\n" % ("a" * 16))
    out = prompt("b79")
    s.check("screen: a 0.6.0 pause -> no bg_clear", seqs(out) == "\x1b]9;simpleterm:state=running\x07", repr(out))

    for label, trx, extra in (("2.1.294 (no OSC 7501 of its own)", transcript("2.1.294"), None),
                              ("inside tmux", tr, {"TMUX": "/tmp/tmux-1/default,1,0"}),
                              ("inside screen", tr, {"STY": "123.pts-1.host"}),
                              ("terminal title writes off", tr, {"CLAUDE_CODE_DISABLE_TERMINAL_TITLE": "1"}),
                              ("no transcript", s.tmp / "missing.jsonl", None)):
        sid = "b75-" + label.split()[0] + label.split()[-1]
        out = stop(sid, trx, extra)
        s.check("screen: none for %s" % label, "bg_" not in seqs(out) and "state=background" in seqs(out), repr(out))
        _, out4, _, _ = s.run("claude", json.dumps({"session_id": sid, "hook_event_name": "Stop",
                                                    "last_assistant_message": "x", "background_tasks": []}),
                              dict(st, **(extra or {})))
        s.check("screen: nothing to clear for %s" % label, seqs(out4) == "\x1b]9;simpleterm:state=done\x07", repr(out4))
    # Zellij sends an OSC 9 of any pane on to its terminal: no value at all.
    out = stop("b75-zellij", tr, {"ZELLIJ": "0", "ZELLIJ_PANE_ID": "3"})
    s.check("screen: inside Zellij no value goes out", seqs(out) == "", repr(out))
    # herdr: TMUX and STY are not set there, so the check holds and the value goes out (it changes nothing there:
    # SimpleTerm if/terminal-signals-bg#plugin).
    out = stop("b75-herdr", tr, {"HERDR_ENV": "1", "HERDR_PANE_ID": "w2:p1"})
    s.check("screen: inside herdr the value goes out", seqs(out).endswith("\x1b]9;simpleterm:state=bg_working shell: Run the test suite\x07"), repr(out))

    # The message is the old value's, cut the same way: JSON escapes and a long text.
    out = stop("b75-esc", tr, tasks=[dict(shell, description='Run "npm test" — all')])  # JSON: \" and —
    s.check("screen: a message with escapes is the old value's",
            seqs(out) == '\x1b]9;simpleterm:state=background shell: Run "npm test" — all\x07'
            '\x1b]9;simpleterm:state=bg_working shell: Run "npm test" — all\x07', repr(out))
    out = stop("b75-long", tr, tasks=[dict(shell, description="한" * 120)])
    v = screen_values(seqs(out))
    s.check("screen: a long message is cut as the old value (80 characters)",
            len(v) == 2 and v[1][0] == "bg_working" and v[1][1] == v[0][1] and len(v[0][1]) <= 80, str(v)[:200])


def t_background_screen_clear(s):
    """A pause whose screen value went out stays on the screen until an output writes bg_clear, however the pause
    ended meanwhile, without an output (SimpleTerm if/terminal-signals-bg#plugin; review of plugin PR #15): the next
    turn's first output writes it also after the late done of a server, in the
    new session of /clear, /resume or /branch (a new session id in the same process: SessionEnd reason clear or
    resume, then SessionStart source clear, resume or fork, Claude Code hooks reference), and
    for a pause older than the day the run files are kept."""
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1"}
    tr = write(s.tmp / "tc.jsonl", "\n".join(json.dumps({"type": t, "version": "2.1.316", "message": {"role": t, "content": "x"}})
                                             for t in ("user", "assistant")) + "\n")
    shell = {"id": "bc1", "type": "shell", "status": "running", "description": "Start the dev server", "command": "node worker.js"}
    run = s.home / ".simpleterm" / "run"
    clear = "\x1b]9;simpleterm:state=running\x07\x1b]9;simpleterm:state=bg_clear\x07"
    running = "\x1b]9;simpleterm:state=running\x07"

    def ev(sid, name, cwd="/w/proj", **kw):
        return json.dumps(dict({"session_id": sid, "cwd": cwd, "hook_event_name": name, "transcript_path": str(tr)}, **kw))

    def stop(sid, tasks=(shell,), last="x", cwd="/w/proj"):
        return s.run("claude", ev(sid, "Stop", cwd, stop_hook_active=False, last_assistant_message=last,
                                  background_tasks=list(tasks)), st)[1]

    def prompt(sid, cwd="/w/proj"):
        return seqs(s.run("claude", ev(sid, "UserPromptSubmit", cwd, prompt="x"), st)[1])

    def paused(sid):
        out = stop(sid)
        s.check("clear paths: %s pauses with bg_working" % sid, "simpleterm:state=bg_working shell: Start the dev server" in seqs(out), repr(out))

    # The late done of a server: the pause file goes, the screen still shows it.
    s.ctl("/_ctl/reset", {})
    if not IS_WIN:
        file, server = left_running(s, "bc", chosen_port())
        s.run("claude", ev("bc-late", "PostToolUse", tool_name="Bash", tool_input={"command": "node worker.js"},
                           tool_response={"backgroundTaskId": "bc1", "backgroundOutputPath": str(file)}), st)
        st.update(SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_LOOK="0.05")
        paused("bc-late")
        wait_for(lambda: ingests(s, "done"), 20)
        end_group(server)
        s.check("clear paths: the late done comes", ingests(s, "done"), str(ingests(s))[:200])
        s.settle("the late done's send")
        s.check("clear paths: ... and the pause file is gone", not (run / "bc-late.bg").exists())
        out = prompt("bc-late")
        s.check("clear paths: after the late done the next turn says running, bg_clear", out == clear, repr(out))
        out = prompt("bc-late")
        s.check("clear paths: ... once", out == running, repr(out))
    # /clear and /resume: the new session's first turn clears the old one's pause.
    for reason, source in (("clear", "clear"), ("resume", "resume"), ("resume", "fork")):
        old, new = "bc-%s-%s-a" % (reason, source), "bc-%s-%s-b" % (reason, source)
        paused(old)
        s.run("claude", ev(old, "SessionEnd", reason=reason), st)
        s.run("claude", ev(new, "SessionStart", source=source), st)
        out = prompt(new)
        s.check("clear paths: SessionEnd %s, SessionStart %s -> the new session's turn says running, bg_clear" % (reason, source),
                out == clear, repr(out))
    # Not handed over: a session that ends for good (another one starts later), another folder, an old hand-over.
    paused("bc-exit-a")
    s.run("claude", ev("bc-exit-a", "SessionEnd", reason="prompt_input_exit"), st)
    s.run("claude", ev("bc-exit-b", "SessionStart", source="startup"), st)
    out = prompt("bc-exit-b")
    s.check("clear paths: a session that ends for good hands nothing to the next one", out == running, repr(out))
    paused("bc-dir-a")
    s.run("claude", ev("bc-dir-a", "SessionEnd", reason="clear"), st)
    s.run("claude", ev("bc-dir-b", "SessionStart", cwd="/w/other", source="clear"), st)
    out = prompt("bc-dir-b", cwd="/w/other")
    s.check("clear paths: /clear in another folder takes nothing", out == running, repr(out))
    old = time.time() - 300
    for f in run.glob("bgclr.*"):
        os.utime(f, (old, old))
    s.run("claude", ev("bc-dir-c", "SessionStart", source="clear"), st)
    out = prompt("bc-dir-c")
    s.check("clear paths: a hand-over five minutes old is not taken", out == running, repr(out))
    # The run files are kept a day; a pause on the screen is cleared however late its next turn comes.
    for sid, days, want in (("bc-old2", 2, clear), ("bc-old31", 31, running)):
        paused(sid)
        t = time.time() - days * 86400
        for f in run.glob(sid + ".*"):
            os.utime(f, (t, t))
        stop("bc-other-%d" % days, tasks=[])  # another session's turn end keeps house
        s.settle("the other session's done")
        out = prompt(sid)
        s.check("clear paths: a pause %d days old -> %s" % (days, "running, bg_clear" if want == clear else "running only (gone after 30 days)"),
                out == want, repr(out))
    s.settle("the hooks' background work")


def t_codex_goal(s):
    """Codex `/goal`: while a goal is active Codex starts the next turn itself; each
    turn's Stop is not done (measured on Codex 0.165.0 with a local model stub)."""
    s.setup([(LINK_A, {})], conf={"codex_goal_check": 2})
    sid = "019a0000-0000-7000-8000-000000000001"
    goal = {"type": "event_msg", "payload": {"type": "thread_goal_updated", "threadId": sid,
                                             "goal": {"threadId": sid, "objective": "finish", "status": "active"}}}
    call = {"type": "response_item", "payload": {"type": "function_call", "name": "update_goal",
                                                 "arguments": "{\"status\": \"complete\"}", "call_id": "g1"}}
    meta = {"type": "session_meta", "payload": {"id": sid}}
    tr = s.tmp / "rollout-goal.jsonl"

    def stop(lines, then=None, wait=4):
        tr.write_text("".join(json.dumps(x, separators=(",", ":")) + "\n" for x in lines))
        s.ctl("/_ctl/reset", {})
        s.run("codex", json.dumps({"session_id": sid, "turn_id": "t", "transcript_path": str(tr), "cwd": "/w/repo",
                                   "hook_event_name": "Stop", "last_assistant_message": "step done"}))
        if then:  # Codex starts the goal's next turn within milliseconds
            with open(tr, "a", newline="") as fh:
                fh.write("".join(json.dumps(x, separators=(",", ":")) + "\n" for x in then))
        return wait_for(lambda: ingests(s, "done"), wait)

    s.check("codex goal: no done while the goal is active (next turn started)",
            not stop([meta, goal], then=[{"type": "event_msg", "payload": {"type": "task_started", "turn_id": "t2"}}]))
    s.check("codex goal: done when no next turn starts (blocked, budget, cleared)", stop([meta, goal], wait=6))
    s.check("codex goal: done after update_goal", stop([meta, goal, call]))
    s.check("codex goal: a later goal is active again", not stop([meta, goal, call, goal],
                                                                 then=[{"type": "event_msg", "payload": {"type": "task_started"}}]))
    s.check("codex goal: done without a goal", stop([meta]))
    paused = json.loads(json.dumps(goal))
    paused["payload"]["goal"]["status"] = "paused"
    s.check("codex goal: done when the goal is not active", stop([meta, goal, paused]))


def cc_event(sid, name, **kw):
    """A Claude Code hook event (the shapes captured from 2.1.316 are in hooks.jsonl of the research notes)."""
    return json.dumps(dict({"session_id": sid, "cwd": "/w/proj", "hook_event_name": name}, **kw))


def cc_transcript(s, version="2.1.316"):
    return write(s.tmp / ("tr-%s.jsonl" % version), "\n".join(
        json.dumps({"type": t, "version": version, "message": {"role": t, "content": "x"}}) for t in ("user", "assistant")) + "\n")


def b64(text):
    return base64.b64encode(text.encode()).decode()


SUBAGENT = {"id": "a42a3936ffcdae563", "type": "subagent", "status": "running", "description": "Review the diff",
            "agent_type": "code-reviewer"}
SHELL = {"id": "b4y66jodr", "type": "shell", "status": "running", "description": "Sleep 45 seconds then echo shell-done",
         "command": "sleep 45; echo shell-done"}


def t_words_ring_nobody(s):
    """The agent ends its turn while background work runs: no word of its last message decides anything (SimpleTerm
    if/event-v2#basis), in no language. A question mark at the end alone does (t_question_while_background)."""
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1"}

    def stop(sid, last, tasks=(SUBAGENT,), env=None, ascii_json=True):
        ev = cc_event(sid, "Stop", stop_hook_active=False, last_assistant_message=last, background_tasks=list(tasks), session_crons=[])
        if not ascii_json:
            ev = json.dumps(json.loads(ev), ensure_ascii=False)
        return s.run("claude", ev, dict(st, **(env or {})))[1]

    # The same turn's end in other words and languages: the same state.
    want = "\x1b]9;simpleterm:state=background subagent: Review the diff"
    for name, last, ascii_json in (
            ("report", "The reviewer is still running.", True),
            ("English question without its mark", "The reviewer is still running. Should I also fix the lint warnings meanwhile.", True),
            ("English request", "The reviewer is running. Let me know which option you prefer.", True),
            ("English sign-off", "The reviewer is running. Let me know if you need anything else.", True),
            ("Korean question without its mark", "리뷰어가 아직 돌고 있습니다. 린트 경고도 고칠까요", True),
            ("Korean request", "리뷰가 끝나면 결과를 확인해 주세요", False),
            ("Korean sign-off (#2237)", "더 필요한 것이 있으면 말씀해 주세요. 급하지는 않습니다.", False),
            ("Korean wait", "리뷰가 끝나면 알려드릴게요. 잠시만 기다려 주세요.", True),
            ("Japanese request", "レビューはまだ実行中です。教えてください。", False),
            ("question in a code block", "Waiting.\n```\nwhy = a ?\n```\nStanding by.", True),
            ("question before the last sentence", "Should I continue? The tests go on meanwhile.", True),
            ("Korean question before the last sentence", "계속할까요? 시험은 그동안 돕니다.", False),
            ("url with a query", "See https://example.com/?a=1 for the details of the run.", True),
            ("question mark in inline code", "The helper returns `user?.name` while the reviewer runs.", True),
            ("question mark in inline code at the end", "The reviewer is running. Is it `a ?`", True),
            ("question mark in a table cell", "Results so far:\n| check | ok? |\n| lint | yes |", True),
            ("optional chaining", "The reviewer checks a?.b for me.", True),
            ("no words", "", True)):
        out = stop("qb1", last, ascii_json=ascii_json)
        s.check("words ring nobody: %s -> background" % name, seqs(out).startswith(want) and "waiting" not in seqs(out), repr(out))
    _, out2, _, _ = s.run("claude", cc_event("qb1", "Notification", notification_type="idle_prompt",
                                             message="Claude is waiting for your input"), st)
    s.check("words ring nobody: idle_prompt meanwhile prints nothing", out2 == "", out2)
    s.settle("the hooks' background work")
    s.check("words ring nobody: ... and no event", not ingests(s), str(ingests(s))[:300])


def t_question_while_background(s):
    """The agent ends its turn with a question mark while background work runs: the user is told (question), not left
    waiting for work that cannot finish before they answer. The mark alone counts (the user's decision,
    AhMunGa/simple-term#2237)."""
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1"}

    def stop(sid, last, tasks=(SUBAGENT,), env=None, ascii_json=True):
        ev = cc_event(sid, "Stop", stop_hook_active=False, last_assistant_message=last, background_tasks=list(tasks), session_crons=[])
        if not ascii_json:
            ev = json.dumps(json.loads(ev), ensure_ascii=False)
        return s.run("claude", ev, dict(st, **(env or {})))[1]

    q = "The reviewer is still running. Should I also fix the lint warnings meanwhile?"
    out = stop("qb1", q)
    s.check("question while waiting: the badge says waiting, with the question",
            seqs(out) == "\x1b]9;simpleterm:state=waiting " + q + "\x07", repr(out))
    rec = wait_for(lambda: ingests(s, "question"), 20)
    s.check("question while waiting: a question event with the message",
            len(rec) == 1 and rec[0]["plain_json"].get("msg") == q, str(ingests(s))[:300])
    _, out2, _, _ = s.run("claude", cc_event("qb1", "Notification", notification_type="idle_prompt",
                                             message="Claude is waiting for your input"), st)
    s.check("question while waiting: idle_prompt meanwhile prints nothing", out2 == "", out2)
    s.settle("the hooks' background work")
    s.check("question while waiting: no done and no second question", len(ingests(s)) == 1, str(ingests(s))[:300])

    # Claude Code 2.1.295+: bg_question instead of bg_working; bg_clear at the next turn.
    s.ctl("/_ctl/reset", {})
    tr = cc_transcript(s)
    out = s.run("claude", cc_event("qb2", "Stop", stop_hook_active=False, last_assistant_message=q, background_tasks=[SUBAGENT],
                                   session_crons=[], transcript_path=str(tr)), st)[1]
    s.check("question while waiting: bg_question after waiting, no bg_working",
            seqs(out) == "\x1b]9;simpleterm:state=waiting " + q + "\x07\x1b]9;simpleterm:state=bg_question " + q + "\x07", repr(out))
    wait_for(lambda: ingests(s, "question"), 20)  # its send must land before the reset below
    _, out3, _, _ = s.run("claude", cc_event("qb2", "UserPromptSubmit", prompt="yes, fix them"), st)
    s.check("question while waiting: the next turn says bg_clear",
            seqs(out3) == "\x1b]9;simpleterm:state=running\x07\x1b]9;simpleterm:state=bg_clear\x07", repr(out3))

    # In every language, escaped or not.
    for name, last, ascii_json in (
            ("Korean (escaped)", "리뷰어가 아직 돌고 있습니다. 린트 경고도 고칠까요?", True),
            ("Korean (raw UTF-8)", "리뷰어가 아직 돌고 있습니다. 린트 경고도 고칠까요?", False),
            ("full-width question mark", "レビューはまだ実行中です。続けますか？", False)):
        s.ctl("/_ctl/reset", {})
        out = stop("qb4", last, ascii_json=ascii_json)
        rec = wait_for(lambda: ingests(s, "question"), 20)
        s.check("question while waiting: %s" % name, len(rec) == 1 and "state=waiting" in seqs(out), str(ingests(s))[:200] + repr(out))

    # Beside a shell alone.
    s.ctl("/_ctl/reset", {})
    out = stop("qb5", "The server is up. Should I open the browser?", tasks=(dict(SHELL, command="node worker.js"),))
    wait_for(lambda: ingests(s, "question"), 20)
    s.settle("the Stop hook's background work")
    s.check("question while waiting: shell only -> question, and no done",
            [r["body"]["ev"] for r in ingests(s)] == ["question"], str([r["body"]["ev"] for r in ingests(s)]))

    # Grok Build: camelCase, lastAssistantMessage, backgroundTasks.
    s.ctl("/_ctl/reset", {})
    gtask = {"id": "48d7f629-d7ca-4ac8-94ac-419eb88970a7", "type": "subagent", "status": "running", "description": "sleep sub",
             "agentType": "general-purpose"}
    inp, env = grok_input("Stop", reason="end_turn", promptId="g1", timestamp="2026-11-02T10:00:00.000Z",
                          lastAssistantMessage="Subagent still running. Want me to start on the docs?", backgroundTasks=[gtask], sessionCrons=[])
    s.run("claude", inp, env)
    rec = wait_for(lambda: ingests(s, "question"), 20)
    s.check("question while waiting: Grok Build", len(rec) == 1 and rec[0]["plain_json"].get("app") == "grok-build"
            and rec[0]["plain_json"].get("msg") == "Subagent still running. Want me to start on the docs?", str(ingests(s))[:300])


def t_interrupt(s):
    """Esc ends a turn, also before the first word: Claude Code says so with Interrupt, Codex in its record. The session is at
    rest, once, though the stopped tool said it too; a late one of the turn before ends nothing."""
    tun, tctl = s.spawn_mock()
    tun2, tctl2 = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
        tctl2("/_ctl/config", {"links": {LINK_T2["id"]: dict(LINK_T2, unknown_error="unknown")}})

        def states(ctl=tctl):
            return [(p.get("st"), (p.get("turn") or {}).get("end")) for p in (json.loads(r["plain"]) for r in ctl("/_ctl/records")["records"]
                                                                              if r["path"] == "/v1/ingest" and r["body"]["ev"] == "state")]

        def run(agent, sid, name, **kw):
            out = s.run(agent, cc_event(sid, name, **dict({"transcript_path": None}, **kw)), {"SIMPLETERM": "1"})[1]
            s.settle("the hook's sends")
            return out

        def claude(name, turn, **kw):
            return run("claude", "int-cc", name, prompt_id=turn, **kw)

        claude("UserPromptSubmit", "t1", prompt="go")
        time.sleep(1.1)  # (states of one second are one)
        out = claude("Interrupt", "t1", source="user", reason="stop", via="terminal")
        s.check("interrupt: Claude Code -> at rest", states() == [("running", None), ("idle", "interrupt")], str(states()))
        s.check("interrupt: the badge", seqs(out) == "\x1b]9;simpleterm:state=idle\x07", repr(out))
        # The next turn's prompt came first: its Interrupt is of the turn before.
        tctl("/_ctl/reset", {})
        time.sleep(1.1)
        claude("UserPromptSubmit", "t2", prompt="next")
        time.sleep(1.1)
        claude("Interrupt", "t1", source="user", reason="stop")
        s.check("interrupt: a late one ends nothing", states() == [("running", None)], str(states()))
        claude("PostToolUseFailure", "t2", tool_name="Bash", tool_input={"command": "npm test"}, is_interrupt=True)
        time.sleep(1.1)
        out = claude("Interrupt", "t2", source="user", reason="stop", via="terminal")
        s.check("interrupt: the stopped tool said it -> once", states() == [("running", None), ("idle", "interrupt")] and seqs(out) == "",
                str(states()) + repr(out))
        # Codex: the line of its record, of this turn alone (measured on 0.180.0).
        roll = s.tmp / "rollout-int.jsonl"

        def codex(name, turn, sid="int-cx", **kw):
            return run("codex", sid, name, turn_id=turn, transcript_path=str(roll), **kw)

        def watched():
            return any("watch." in (r[4] or "") for r in (s.running() or {}).values()) or any(n.startswith("watch.") for n in s.pending())

        def record(kind, turn, **kw):
            with open(roll, "a", encoding="utf-8") as f:
                f.write(json.dumps({"timestamp": "2026-12-25T07:59:45.194Z", "type": "event_msg", "payload": dict({"type": kind, "turn_id": turn}, **kw)},
                                   separators=(",", ":")) + "\n")

        tctl("/_ctl/reset", {})
        record("turn_aborted", "c0", reason="interrupted")
        record("task_started", "c1")
        codex("UserPromptSubmit", "c1", prompt="go")
        record("turn_aborted", "c0", reason="interrupted")
        time.sleep(2.5)
        s.check("interrupt: Codex, another turn's line ends nothing", states() == [("running", None)] and watched(), str(states()))
        record("turn_aborted", "c1", reason="interrupted")
        s.check("interrupt: Codex -> at rest", wait_for(lambda: states() == [("running", None), ("idle", "interrupt")], 20), str(states()))
        s.check("interrupt: Codex, the watch is over", wait_for(lambda: not watched(), 10), "")
        record("task_started", "c2")
        codex("UserPromptSubmit", "c2", prompt="again")
        codex("Stop", "c2", last_assistant_message="Done.")
        s.check("interrupt: Codex, a turn that ends ends its watch", wait_for(lambda: not watched(), 10), "")
        s.settle("the turns' sends")
        s.check("interrupt: nothing rings but the turn that ended", [r["body"]["ev"] for r in ingests(s)] == ["done"], str(ingests(s))[:300])
        # A line of more than is read at once.
        tctl("/_ctl/reset", {})
        codex("UserPromptSubmit", "c3", prompt="go")
        with open(roll, "a", encoding="utf-8") as f:
            f.write('{"type":"compacted","payload":{"x":"' + "a" * (17 << 20) + '"}}\n')
        record("turn_aborted", "c3", reason="interrupted")
        s.check("interrupt: Codex, after a line of 17 MiB", wait_for(lambda: ("idle", "interrupt") in states(), 20), str(states()))
        roll.write_text("")
        # A turn that failed has no Stop.
        codex("UserPromptSubmit", "f1", sid="int-cf", prompt="go")
        s.check("interrupt: Codex, a turn is watched", watched(), "")
        record("task_complete", "f1", error={"message": "boom", "codex_error_info": "server_overloaded"})
        s.check("interrupt: Codex, a turn that failed ends its watch", wait_for(lambda: not watched(), 10), "")
        # A /goal starts its next turns itself, with no prompt of their own.
        tctl("/_ctl/reset", {})
        record("thread_goal_updated", None, status="active")
        record("task_started", "g1")
        codex("UserPromptSubmit", "g1", sid="int-cg", prompt="/goal")
        time.sleep(1.1)
        s.run("codex", cc_event("int-cg", "Stop", turn_id="g1", transcript_path=str(roll), last_assistant_message="step 1"), {"SIMPLETERM": "1"})
        record("task_complete", "g1")
        record("task_started", "g2")
        time.sleep(2.5)
        s.check("interrupt: Codex, a goal's next turn is watched", watched(), str(states()))
        record("turn_aborted", "g2", reason="interrupted")
        s.check("interrupt: Codex, Esc in a goal's next turn",
                wait_for(lambda: states() == [("running", None), ("background", "background"), ("idle", "interrupt")], 20), str(states()))
        s.check("interrupt: Codex, its watch is over", wait_for(lambda: not watched(), 10), "")
        # Esc after the turn's Stop, while another Stop hook still ran: the turn's done stays.
        for name, stopped in (("alone", False), ("then Esc", True)):
            s.ctl("/_ctl/reset", {})
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {})], conf={"done_delay": None})
            claude("UserPromptSubmit", "t3", prompt="go")
            s.run("claude", cc_event("int-cc", "Stop", prompt_id="t3", transcript_path=None, last_assistant_message="Done.", background_tasks=[],
                                     session_crons=[]), {"SIMPLETERM": "1"})
            if stopped:
                s.run("claude", cc_event("int-cc", "Interrupt", prompt_id="t3", transcript_path=None, source="user", reason="stop"), {"SIMPLETERM": "1"})
            s.check("interrupt: a Stop, %s -> done" % name, bool(wait_for(lambda: ingests(s, "done"), 20)), str(ingests(s))[:300])
            s.settle("the done's sends")
        # Another Stop hook keeps the agent going (/goal): its next tool opens the turn again, and Esc ends it, once.
        tctl("/_ctl/reset", {})
        claude("UserPromptSubmit", "t4", prompt="go")
        time.sleep(1.1)
        s.run("claude", cc_event("int-cc", "Stop", prompt_id="t4", transcript_path=None, last_assistant_message="Step 1.", background_tasks=[],
                                 session_crons=[]), {"SIMPLETERM": "1"})
        claude("PostToolUse", "t4", tool_name="Bash", tool_input={"command": "npm test"}, tool_response={"stdout": ""}, tool_use_id="toolu_9")
        time.sleep(1.1)
        claude("Interrupt", "t4", source="user", reason="stop", via="terminal")
        want = [("running", None), ("running", None), ("idle", "interrupt")]
        s.check("interrupt: a turn that went on after its Stop", wait_for(lambda: states() == want, 10), str(states()))
        claude("PostToolUse", "t4", tool_name="Bash", tool_input={"command": "sleep 9"}, tool_response={"stdout": ""}, tool_use_id="toolu_10")
        time.sleep(1.1)
        s.check("interrupt: a tool that tells late opens none", states() == want, str(states()))
        # The app comes back with another link while the turn runs, or was not there at its prompt.
        links = s.home / ".simpleterm" / "links"
        for sid, there in (("int-cn", True), ("int-co", False)):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})] if there else [])
            tctl2("/_ctl/reset", {})
            codex("UserPromptSubmit", "n1", sid=sid, prompt="go")
            if there:
                (links / (LINK_T["id"] + ".conf")).unlink()
            links.mkdir(parents=True, exist_ok=True)
            link_file(s, LINK_T2, tctl2.url)
            record("turn_aborted", "n1", reason="interrupted")
            s.check("interrupt: Codex, the app %s" % ("came back with another link" if there else "came in the middle of the turn"),
                    wait_for(lambda: states(tctl2) == [("idle", "interrupt")], 20), str(states(tctl2)))
            s.settle("the watch's sends")
    finally:
        for t in (tun, tun2):
            t.terminate()
            t.wait(5)


def t_notified(s):
    """An agent's own notice (OSC 9, 99, 777) comes with its Notification hook, seconds after the event it is about: the tunnel
    hears of that moment each time, and it is no state of the session."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})

        def told():
            return [(r["body"]["ev"], json.loads(r["plain"]).get("st")) for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest"]

        def run(agent, name, **kw):
            sid, env = "nt-" + agent, {"SIMPLETERM": "1"}
            if agent == "claude":
                inp = cc_event(sid, name, transcript_path=None, **{k: v for k, v in kw.items() if k != "at"})
            else:
                inp, env = grok_input(name, timestamp="2026-10-29T11:00:%02d.000Z" % kw.pop("at"),
                                      **({"promptId": "p1", "prompt": "go"} if name == "UserPromptSubmit" else {"notificationType": kw["notification_type"], "message": kw["message"]}))
            out = s.run("claude", inp, env)[1]
            s.settle("the hook's sends")
            return out

        for agent in ("claude", "grok"):
            tctl("/_ctl/reset", {})
            s.ctl("/_ctl/reset", {})
            run(agent, "UserPromptSubmit", prompt="go", at=1)
            time.sleep(1.1)
            kinds = ("permission_prompt", "permission_prompt") if agent == "claude" else ("auth_success",)
            for k, kind in enumerate(kinds):
                out = run(agent, "Notification", notification_type=kind, message="Claude needs your permission", at=2 + k)
                s.check("notified: %s prints nothing" % kind, out == "", repr(out))
            s.check("notified: %s, each time, beside the session's state" % agent,
                    told() == [("state", "running")] + [("state", "notified")] * len(kinds), str(told()))
            s.check("notified: the relay hears nothing", not ingests(s), str(ingests(s))[:300])
    finally:
        tun.terminate()
        tun.wait(5)


CHOSEN_PORTS = iter(range(20000 + os.getpid() % 5000, 30000))


def chosen_port():
    """A free port outside the range from which the system gives them, each once in a run (the cases run side by side)."""
    while True:
        with GROUPS_LOCK:
            p = next(CHOSEN_PORTS, None)
        if p is None:
            raise RuntimeError("no free port")
        with socket.socket() as k:
            try:
                k.bind(("127.0.0.1", p))
                return p
            except OSError:
                pass


def serving(port=None, busy=False):
    """A program that listens on port (None: on none, 0: on one that the system gives) and rests, or computes all the time (busy)."""
    code = "import socket, time\nk = socket.socket()\n"
    if port is not None:
        code += "k.bind(('127.0.0.1', %d))\nk.listen()\n" % port
    # (It ends by itself should this run be killed.)
    return code + "print('ready', flush=True)\nend = time.time() + 1200\nwhile time.time() < end:\n    %s\n" % ("pass" if busy else "time.sleep(1)")


# Antigravity as far as a command goes: it runs each on a terminal of its own, reads what it prints itself, and runs the
# hooks it is handed (a line of JSON each: cmd, input).
AGY_STAND_IN = """
import fcntl, json, os, pty, subprocess, sys, termios

def lead():
    os.setsid()
    fcntl.ioctl(0, termios.TIOCSCTTY, 0)

kept = []
for code in json.loads(sys.argv[1]):
    a, b = pty.openpty()
    kept.append((a, subprocess.Popen(["/bin/sh", "-c", '"$0" -I -c "$1"; true', sys.executable, code], stdin=b, stdout=b, stderr=b, preexec_fn=lead)))
    os.close(b)
    os.read(a, 5)
print("ready", flush=True)
for l in sys.stdin:
    j = json.loads(l)
    subprocess.run(j["cmd"], input=j["input"].encode(), stdout=subprocess.DEVNULL)
    print("ran", flush=True)
"""


def left_running(s, name, port=None, busy=False):
    """A command as an agent leaves it in the background: a shell that leads its group and writes to a file, and the child it
    waits for (serving). (file, process)"""
    file = s.tmp / (name + ".output")
    with open(file, "wb") as f:
        p = subprocess.Popen(["/bin/sh", "-c", '"$0" -I -c "$1"; true', sys.executable, serving(port, busy)], stdin=subprocess.DEVNULL, stdout=f,
                             stderr=f, start_new_session=True)
    if not wait_for(lambda: file.read_text().startswith("ready"), 20):
        end_group(p)
        raise RuntimeError("the command did not start: " + file.read_text()[:300])
    return file, p


def end_group(p):
    try:
        os.killpg(p.pid, signal.SIGKILL)
    except (ProcessLookupError, PermissionError):  # (macOS: a group that is over and not collected yet)
        pass
    p.wait()


def t_servers(s):
    """A turn that leaves a server is over: nothing wakes the agent again. A server is told by its state, no word of its
    command: a process of it holds a port that was chosen before it ran, and rests (internal/sys/serves.go)."""
    if IS_WIN:
        return  # not shown there
    tun, tctl = s.spawn_mock()
    tun2, tctl2 = s.spawn_mock()
    tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
    tctl2("/_ctl/config", {"links": {LINK_T2["id"]: dict(LINK_T2, unknown_error="unknown")}})
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1", "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_LOOK": "0.01"}  # looks after 0, 0.1, 0.2, 0.4, 0.8 ... 6 s
    procs = {}

    def left(name, **kw):
        file, procs[name] = left_running(s, name, **kw)
        return file

    def task(tid, desc="Start it", cmd="./run.sh"):
        return {"id": tid, "type": "shell", "status": "running", "description": desc, "command": cmd}

    def began(sid, tid, file):
        s.run("claude", cc_event(sid, "PostToolUse", tool_name="Bash", tool_input={"command": "./run.sh", "run_in_background": True},
                                 tool_response={"stdout": "", "stderr": "", "interrupted": False, "backgroundTaskId": tid,
                                                "backgroundOutputPath": str(file)}, tool_use_id="toolu_1"), st)

    def stop(sid, tasks, last="Started.", **kw):
        return s.run("claude", cc_event(sid, "Stop", **dict({"stop_hook_active": False, "last_assistant_message": last,
                                                             "background_tasks": tasks, "session_crons": []}, **kw)), st)[1]

    def is_bg(out):
        return seqs(out).startswith("\x1b]9;simpleterm:state=background")

    def looked(what):
        """Until the last look of every pause is over (settle takes a child that waits in a pause for a timer)."""
        but = [p.pid for p in procs.values()]
        s.check("server: %s ended" % what, wait_for(lambda: not s.running(but), 120), str(commands(s.running(but))))

    try:
        web, api = left("web", port=chosen_port()), left("api", port=chosen_port())
        began("sv1", "bweb", web)
        out = stop("sv1", [task("bweb", "Start the dev server")])
        s.check("server: not known at the turn's end -> background", is_bg(out), repr(out))
        rec = wait_for(lambda: ingests(s, "done"), 20)
        turn = rec[0]["plain_json"].get("turn") if rec else {}
        s.check("server: then done, saying what still runs", rec and rec[0]["plain_json"].get("msg")
                == "Started. (still running in the background: shell: Start the dev server)" and turn.get("late") is True
                and [b.get("svc") for b in turn.get("bg", [])] == [True], str(rec)[:500])
        s.settle("the look's sends", but=procs.values())
        s.check("server: ... once", len(ingests(s)) == 1, str(ingests(s))[:300])
        # Known from then on: done at the next turn's end. A long last message gives way; the note of what runs stays.
        s.ctl("/_ctl/reset", {})
        s.run("claude", cc_event("sv1", "UserPromptSubmit", prompt="<task-notification>", source="system"), st)
        out = stop("sv1", [task("bweb", "Start the dev server")], last="All of this was done. " * 40)
        s.check("server: known -> done at once", seqs(out).startswith("\x1b]9;simpleterm:state=done"), repr(out))
        rec = wait_for(lambda: ingests(s, "done"), 20)
        msg = rec[0]["plain_json"].get("msg", "") if rec else ""
        s.check("server: a long message keeps the note whole",
                msg.endswith("(still running in the background: shell: Start the dev server)") and len(msg) <= 200, repr(msg))
        # Beside work the agent waits for, it holds nothing back and ends nothing.
        s.ctl("/_ctl/reset", {})
        out = stop("sv1", [task("bweb"), SUBAGENT])
        s.check("server: a sub-agent beside it -> waits", is_bg(out) and "subagent: Review the diff" in seqs(out), repr(out))
        # What never rings: a test run with a server of its own (a port the system gave), one that computes, a command
        # that holds no port, one that is over, one whose output was not told, and one server of two still unknown.
        plain = left("plain")
        gone = left("gone", port=chosen_port())
        end_group(procs["gone"])
        for sid, tasks in (("sv2", [("b1", left("given", port=0))]), ("sv3", [("b1", left("busy", port=chosen_port(), busy=True))]),
                           ("sv4", [("b1", plain)]), ("sv5", [("b1", gone)]), ("sv6", [("b1", None)]),
                           ("sv7", [("b1", api), ("b2", plain)])):
            for tid, file in tasks:
                if file:
                    began(sid, tid, file)
            out = stop(sid, [task(tid, cmd="npm run dev") for tid, _ in tasks])
            s.check("server: %s waits" % sid, is_bg(out), repr(out))
        looked("the looks")
        s.check("server: a given port, one that computes, no port, over, not told, one of two -> nothing rings", not ingests(s),
                str([(r["plain_json"] or {}).get("sid") for r in ingests(s)])[:300])
        # Two servers, one of them known only now.
        found = s.home / ".simpleterm" / "run" / "sv7.serve"
        s.check("server: one of two is found", found.exists() and found.read_text() == "b1\n", str(found.exists()))
        out = stop("sv7", [task("b1")])
        s.check("server: one of two that was found -> known at the next turn's end", not is_bg(out), repr(out))
        s.settle("its done", but=procs.values())
        # The next turn begins before the second look: that pause is over, and no late done comes.
        s.ctl("/_ctl/reset", {})
        began("sv8", "b1", api)
        slow, st["SIMPLETERM_HOOK_TEST_LOOK"] = st["SIMPLETERM_HOOK_TEST_LOOK"], "3"
        stop("sv8", [task("b1")])
        s.run("claude", cc_event("sv8", "UserPromptSubmit", prompt="go on", source="user"), st)
        st["SIMPLETERM_HOOK_TEST_LOOK"] = slow
        looked("the look of a pause that is over")
        s.check("server: a new turn before it is known -> no late done", not ingests(s), str(ingests(s))[:300])
        # A turn that a schedule started waits for the schedule as well.
        began("sv9", "b1", api)
        cron = {"id": "c1", "schedule": "*/5 * * * *", "recurring": True, "prompt": "check it"}
        stop("sv9", [], session_crons=[cron])
        s.settle("the first turn's done", but=procs.values())
        s.ctl("/_ctl/reset", {})
        s.run("claude", cc_event("sv9", "UserPromptSubmit", prompt="check it", source="loop_wakeup"), st)
        stop("sv9", [task("b1")], session_crons=[cron])
        looked("the looks of a scheduled turn")
        s.check("server: a scheduled turn beside it rings nothing", not ingests(s), str(ingests(s))[:300])
        # The app comes back with another link between the turn's end and the done (a phone does so all day), or was away then.
        links = s.home / ".simpleterm" / "links"
        for sid, there in (("sv10", True), ("sv11", False)):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})] if there else [])
            tctl2("/_ctl/reset", {})
            began(sid, "b1", api)
            stop(sid, [task("b1")])
            if there:
                (links / (LINK_T["id"] + ".conf")).unlink()
            links.mkdir(parents=True, exist_ok=True)
            link_file(s, LINK_T2, tctl2.url)
            s.check("server: the late done, the app %s" % ("back with another link" if there else "there again only now"),
                    bool(wait_for(lambda: ingests(s, "done", tctl2), 20)), str(tctl2("/_ctl/records"))[:300])
            s.settle("its sends", but=procs.values())
        s.setup([(LINK_A, {})])
        # Grok Build 2.x: the file of the command's output names its process.
        base = s.home / ".grok" / "agent-host" / "projects" / "w-proj"
        gsid = "93953714-159b-4517-b82a-de2e31cbd4b5"
        record = write(base / "agent-transcripts" / gsid / (gsid + ".jsonl"), "")
        write(base / "terminals" / "553813.txt", '---\npid: %d\ncwd: "/w/proj"\ncommand: "./run.sh"\nstatus: running\n---\nready\n' % procs["api"].pid)
        s.ctl("/_ctl/reset", {})
        inp, env = grok_input("Stop", reason="end_turn", promptId="sv-g", timestamp="2026-11-02T10:01:00.000Z", transcriptPath=str(record),
                              lastAssistantMessage="Serving.", sessionCrons=[],
                              backgroundTasks=[{"id": "553813", "type": "shell", "status": "running", "description": "Serve it"}])
        s.run("claude", inp, dict(env, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_LOOK="0.01"))
        rec = wait_for(lambda: ingests(s, "done"), 20)
        s.check("server: Grok Build", rec and rec[0]["plain_json"].get("msg") == "Serving. (still running in the background: shell: Serve it)",
                str(ingests(s))[:500])
        # Antigravity: its record names the command, which is the process that it runs on a terminal of its own.
        conv = "0f1d0a52-6c55-4a5a-8d2c-1d7e3c0c5b11"
        base = s.home / "brain" / conv / ".system_generated"
        write(base / "logs" / "transcript_full.jsonl", "\n".join(json.dumps(x, separators=(",", ":")) for x in (
            {"step_index": 0, "source": "USER", "type": "USER_INPUT", "content": "start it"},
            {"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE", "tool_calls": [{"name": "run_command", "args": {}}]},
            {"step_index": 2, "source": "MODEL", "type": "GENERIC", "content":
             "Tool is running as a background task with task id: %s/task-3\nTask Description: ./run.sh\nTask logs are available at: x" % conv},
            {"step_index": 3, "source": "MODEL", "type": "PLANNER_RESPONSE", "content": "Started."})) + "\n")
        stopped = {"conversationId": conv, "workspacePaths": ["/w/agyproj"], "executionNum": 0, "terminationReason": "NO_TOOL_CALL",
                   "error": "", "fullyIdle": False, "transcriptPath": str(base / "logs" / "transcript_full.jsonl")}
        for name, ports in (("two commands, one of them known", (chosen_port(), chosen_port())), ("one", (chosen_port(),))):
            s.ctl("/_ctl/reset", {})
            procs[name] = agent = s.popen([sys.executable, "-I", "-c", AGY_STAND_IN, json.dumps([serving(p) for p in ports])], stdin=subprocess.PIPE,
                                          stdout=subprocess.PIPE, env=s.env(st), cwd=str(s.tmp))
            s.check("server: the stand-in of Antigravity, %s" % name, agent.stdout.readline() == b"ready\n", "")
            agent.stdin.write(json.dumps({"cmd": list(s.argv) + ["agy", "Stop"], "input": json.dumps(stopped)}).encode() + b"\n")
            agent.stdin.flush()
            agent.stdout.readline()
            if len(ports) > 1:
                looked("the looks beside a command that no record names")
                s.check("server: Antigravity, as many as the record has or none is known", not ingests(s), str(ingests(s))[:300])
                end_group(procs.pop(name))
        rec = wait_for(lambda: ingests(s, "done"), 20)
        s.check("server: Antigravity", rec and rec[0]["plain_json"].get("msg") == "(still running in the background: shell: ./run.sh)"
                and [(b.get("kind"), b.get("id"), b.get("svc")) for b in rec[0]["plain_json"]["turn"].get("bg", [])] == [("shell", "task-3", True)],
                str(ingests(s))[:500])
        # A person's next prompt is answered, though a command of an earlier turn still runs; one of its own is waited for.
        for n, more, over in ((2, [], True), (3, [{"type": "PLANNER_RESPONSE", "tool_calls": [{"name": "run_command", "args": {}}]},
                                                  {"type": "GENERIC", "content": "Tool is running as a background task with task id: "
                                                   "%s/task-9\nTask Description: npm test" % conv}], False)):
            s.settle("the hooks' background work", but=procs.values())
            s.ctl("/_ctl/reset", {})
            with open(base / "logs" / "transcript_full.jsonl", "a", encoding="utf-8") as f:
                for x in [{"type": "USER_INPUT", "content": "what is next?"}] + more + [{"type": "PLANNER_RESPONSE", "content": "This."}]:
                    f.write(json.dumps(x, separators=(",", ":")) + "\n")
            for g in s.home.glob(".simpleterm/run/*.serve"):
                g.unlink()
            s.run("agy", json.dumps({"conversationId": conv, "workspacePaths": ["/w/agyproj"], "executionNum": n, "terminationReason": "NO_TOOL_CALL",
                                     "error": "", "fullyIdle": False, "transcriptPath": str(base / "logs" / "transcript_full.jsonl")}),
                  st, args=("Stop",))
            s.settle("the Stop hook's background work", but=procs.values())
            s.check("Antigravity: a command left from %s -> %s" % (("an earlier turn", "done") if over else ("this turn", "waits")),
                    [r["body"]["ev"] for r in ingests(s)] == (["done"] if over else []), str(ingests(s))[:300])
    finally:
        for p in procs.values():
            end_group(p)
        for t in (tun, tun2):
            t.terminate()
            t.wait(5)


def t_user_prompt_old_tasks(s):
    """A turn a person started, with only tasks that ran before it left: done. A turn the agent started
    itself (a task's report, a schedule) keeps waiting. (cmux issue 24387: a question answered while an
    older task runs is not held back.)"""
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1"}
    old = dict(SUBAGENT)
    new = dict(SUBAGENT, id="n9n9n9n9n", description="Write the docs")

    def run(sid, name, **kw):
        return s.run("claude", cc_event(sid, name, **kw), st)[1]

    def stop(sid, tasks, last="Report."):
        return run(sid, "Stop", stop_hook_active=False, last_assistant_message=last, background_tasks=tasks, session_crons=[])

    def waits(out):
        return seqs(out).startswith("\x1b]9;simpleterm:state=background")

    # Turn 1 starts the subagent: waits. Turn 2, typed by the person, ends with only that subagent left: done.
    run("uo1", "UserPromptSubmit", prompt="review the diff in the background")
    s.check("user turn: the turn that starts the task waits", waits(stop("uo1", [old])))
    run("uo1", "UserPromptSubmit", prompt="what is the status?", prompt_id="p2")
    out = stop("uo1", [old], last="The reviewer is still working.")
    s.check("user turn: typed prompt, only the older task left -> done", seqs(out) == "\x1b]9;simpleterm:state=done\x07", repr(out))
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("user turn: ... with the note of what runs", len(rec) == 1 and rec[0]["plain_json"].get("msg")
            == "The reviewer is still working. (still running in the background: subagent: Review the diff)", str(ingests(s))[:300])
    # A task started by that turn keeps it waiting.
    s.ctl("/_ctl/reset", {})
    run("uo1", "UserPromptSubmit", prompt="also write the docs")
    s.check("user turn: a task started by this turn -> waits", waits(stop("uo1", [old, new])))
    # A turn started by the task's report (no source in 2.1.316): waits for the other task.
    run("uo1", "UserPromptSubmit", prompt="<task-notification>\n<task-id>a42a3936ffcdae563</task-id>\n<status>completed</status>")
    s.check("auto turn: task-notification prompt -> waits for the rest", waits(stop("uo1", [new])))
    run("uo1", "UserPromptSubmit", prompt="<agent-message from=\"n9n9n9n9n\">\n[Subagent hand-back] ...")
    s.check("auto turn: agent-message prompt -> waits", waits(stop("uo1", [new])))
    s.settle("the hooks' background work")
    s.check("auto turn: no event from the waiting turns", not ingests(s), str(ingests(s))[:300])
    # The `source` field, where Claude Code sends it.
    for source, expect_wait in (("loop_wakeup", True), ("schedule_wakeup", True), ("system", True), ("poll_event", True),
                                ("user", False), ("sdk", False)):
        s.ctl("/_ctl/reset", {})
        run("uo2", "UserPromptSubmit", prompt="start")
        stop("uo2", [old])
        run("uo2", "UserPromptSubmit", prompt="next", source=source)
        out = stop("uo2", [old])
        s.check("source %s: %s" % (source, "waits" if expect_wait else "done"), waits(out) == expect_wait, repr(out))
    # Who gave the prompt says the record (origin.kind), whatever the prompt's text looks like.
    for kind, text, expect_wait in (("human", "<task-notification> is what I see here, why?", False), ("task-notification", "next", True),
                                    ("a kind to come", "next", False)):
        s.ctl("/_ctl/reset", {})
        rec = write(s.tmp / "uo6.jsonl", "".join(json.dumps(x, separators=(",", ":")) + "\n" for x in (
            {"type": "user", "promptId": "p1", "origin": {"kind": "human"}, "message": {"role": "user", "content": "start"}},
            {"type": "user", "promptId": "p2", "origin": {"kind": kind}, "message": {"role": "user", "content": text}},
            {"type": "user", "promptId": "p2", "message": {"role": "user", "content": [{"type": "tool_result", "content": "origin"}]}})))
        tr = {"transcript_path": str(rec)}
        run("uo6", "UserPromptSubmit", prompt="start", prompt_id="p1", **tr)
        run("uo6", "Stop", prompt_id="p1", stop_hook_active=False, last_assistant_message="x", background_tasks=[old], session_crons=[], **tr)
        run("uo6", "UserPromptSubmit", prompt=text, prompt_id="p2", **tr)
        out = run("uo6", "Stop", prompt_id="p2", stop_hook_active=False, last_assistant_message="x", background_tasks=[old], session_crons=[], **tr)
        s.check("record's origin %s: %s" % (kind, "waits" if expect_wait else "done"), waits(out) == expect_wait, repr(out))
    # Tasks without an id cannot be proven old: waits (older Claude Code).
    s.ctl("/_ctl/reset", {})
    noid = {k: v for k, v in old.items() if k != "id"}
    run("uo3", "UserPromptSubmit", prompt="start")
    stop("uo3", [noid])
    run("uo3", "UserPromptSubmit", prompt="status?")
    s.check("user turn: tasks without an id -> waits", waits(stop("uo3", [noid])))
    # A turn whose start the hook never saw is a person's, but its tasks are all new: waits.
    s.check("user turn: no earlier Stop -> the tasks are new -> waits", waits(stop("uo-fresh", [old])))
    # A schedule's own prompt, found by the prompt listed at the last Stop (no `source`, no marker).
    s.ctl("/_ctl/reset", {})
    cron = {"id": "c1", "schedule": "*/5 * * * *", "recurring": True, "prompt": "check the deploy and report"}
    run("uo4", "UserPromptSubmit", prompt="every 5 minutes check the deploy")
    run("uo4", "Stop", stop_hook_active=False, last_assistant_message="Scheduled.", background_tasks=[old], session_crons=[cron])
    run("uo4", "UserPromptSubmit", prompt="check the deploy and report")
    out = run("uo4", "Stop", stop_hook_active=False, last_assistant_message="Still deploying.", background_tasks=[old], session_crons=[cron])
    s.check("auto turn: a prompt equal to a schedule's -> waits", waits(out), repr(out))
    # Grok Build: the prompt id says who started the turn.
    s.settle("the sends of the cases above")
    s.ctl("/_ctl/reset", {})
    gt = {"id": "48d7f629-d7ca-4ac8-94ac-419eb88970a7", "type": "subagent", "status": "running", "description": "sleep sub",
          "agentType": "general-purpose"}

    def gstop(promptid, ts):
        inp, env = grok_input("Stop", reason="end_turn", promptId=promptid, timestamp=ts, lastAssistantMessage="Report from grok.",
                              backgroundTasks=[gt], sessionCrons=[])
        s.run("claude", inp, env)

    def gprompt(promptid, ts):
        inp, env = grok_input("UserPromptSubmit", promptId=promptid, timestamp=ts, prompt="x")
        s.run("claude", inp, dict(env, GROK_HOOK_EVENT="user_prompt_submit"))

    gprompt("0773d809-9300-4d94-aa8b-bed0ee67f947", "2026-11-02T10:10:00.000Z")
    gstop("0773d809-9300-4d94-aa8b-bed0ee67f947", "2026-11-02T10:10:05.000Z")
    s.settle("the Grok hooks' background work")
    s.check("grok user turn: the turn that starts the task waits", not ingests(s), str(ingests(s))[:200])
    gprompt("scheduler-fired-7", "2026-11-02T10:11:00.000Z")
    gstop("scheduler-fired-7", "2026-11-02T10:11:05.000Z")
    s.settle("the Grok hooks' background work")
    s.check("grok scheduled turn: waits", not ingests(s), str(ingests(s))[:200])
    gprompt("11111111-9300-4d94-aa8b-bed0ee67f947", "2026-11-02T10:12:00.000Z")
    gstop("11111111-9300-4d94-aa8b-bed0ee67f947", "2026-11-02T10:12:05.000Z")
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("grok user turn: only the older task left -> done", len(rec) == 1 and rec[0]["plain_json"].get("msg")
            == "Report from grok. (still running in the background: subagent: sleep sub)", str(ingests(s))[:300])


def t_schedules(s):
    """/loop, CronCreate and ScheduleWakeup (session_crons / sessionCrons): the turns a schedule starts do not
    each send done. A person's own prompt always does; the Stop that finds the schedule gone is the done."""
    s.setup([(LINK_A, {})])
    st = {"SIMPLETERM": "1"}
    cron = [{"id": "c1", "schedule": "*/5 * * * *", "recurring": True, "prompt": "check the deploy"},
            {"id": "c2", "schedule": "0 9 * * 1-5", "recurring": True, "prompt": "morning report"}]

    def stop(sid, crons, last, extra=None):
        return s.run("claude", cc_event(sid, "Stop", stop_hook_active=False, last_assistant_message=last, background_tasks=[],
                                        session_crons=crons, **(extra or {})), st)[1]

    s.run("claude", cc_event("sc1", "UserPromptSubmit", prompt="/loop 5m check the deploy"), st)
    out = stop("sc1", cron, "Scheduled the check.")
    s.check("schedule: typed turn with a schedule -> done as usual", seqs(out) == "\x1b]9;simpleterm:state=done\x07", repr(out))
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("schedule: ... one done event", len(rec) == 1, str(ingests(s))[:300])
    s.ctl("/_ctl/reset", {})
    for i in range(3):
        s.run("claude", cc_event("sc1", "UserPromptSubmit", prompt="check the deploy", source="schedule_wakeup"), st)
        out = stop("sc1", cron, "Deploy still running (%d)." % i)
        s.check("schedule: iteration %d (source) -> background, scheduled" % i,
                seqs(out) == "\x1b]9;simpleterm:state=background scheduled: */5 * * * * (+1 more)\x07", repr(out))
    # The prompt alone says it too (no `source`, as 2.1.316).
    s.run("claude", cc_event("sc1", "UserPromptSubmit", prompt="morning report"), st)
    out = stop("sc1", cron, "Report.")
    s.check("schedule: a prompt equal to a schedule's -> background", seqs(out).startswith("\x1b]9;simpleterm:state=background scheduled:"), repr(out))
    s.settle("the hooks' background work")
    s.check("schedule: no event from the scheduled turns", not ingests(s), str(ingests(s))[:300])
    # Claude Code 2.1.295+: bg_working, with the schedule as its text.
    tr = cc_transcript(s)
    s.run("claude", cc_event("sc2", "UserPromptSubmit", prompt="x", source="loop_wakeup"), st)
    out = stop("sc2", cron[:1], "Check.", extra={"transcript_path": str(tr)})
    s.check("schedule: bg_working", seqs(out) == "\x1b]9;simpleterm:state=background scheduled: */5 * * * *\x07"
            "\x1b]9;simpleterm:state=bg_working scheduled: */5 * * * *\x07", repr(out))
    # A question in a scheduled turn is still told.
    s.ctl("/_ctl/reset", {})
    s.run("claude", cc_event("sc3", "UserPromptSubmit", prompt="x", source="schedule_wakeup"), st)
    out = stop("sc3", cron[:1], "The deploy failed. Should I roll back?")
    rec = wait_for(lambda: ingests(s, "question"), 20)
    s.check("schedule: a question in a scheduled turn -> question", len(rec) == 1 and "state=waiting" in seqs(out), str(ingests(s))[:300])
    # The Stop that finds the schedule gone is the done, once: to the tunnels only, and the screen says it was a
    # scheduled turn (SimpleTerm if/hook-events-scheduled#scheduled-end; the tunnel side is t_schedule_end).
    s.ctl("/_ctl/reset", {})
    s.run("claude", cc_event("sc3", "UserPromptSubmit", prompt="x", source="loop_wakeup"), st)
    out = stop("sc3", [], "The deploy finished; the loop ended.")
    s.settle("the hooks' background work")
    s.check("schedule: no schedule left -> done_scheduled on the screen, nothing to the relay",
            not ingests(s) and seqs(out) == "\x1b]9;simpleterm:state=done_scheduled\x07", repr(out) + str(ingests(s))[:300])
    # Grok Build.
    s.ctl("/_ctl/reset", {})
    gcron = [{"id": "g1", "schedule": "every 5 minutes", "recurring": True, "prompt": "check it"}]
    inp, env = grok_input("UserPromptSubmit", promptId="scheduler-fired-1", timestamp="2026-11-02T11:00:00.000Z", prompt="check it")
    s.run("claude", inp, dict(env, GROK_HOOK_EVENT="user_prompt_submit"))
    inp, env = grok_input("Stop", reason="end_turn", promptId="scheduler-fired-1", timestamp="2026-11-02T11:00:03.000Z",
                          lastAssistantMessage="Still fine.", backgroundTasks=[], sessionCrons=gcron)
    s.run("claude", inp, env)
    s.settle("the Grok hooks' background work")
    s.check("schedule: Grok Build scheduled turn -> nothing", not ingests(s), str(ingests(s))[:200])
    inp, env = grok_input("UserPromptSubmit", promptId="22222222-9300-4d94-aa8b-bed0ee67f947", timestamp="2026-11-02T11:05:00.000Z", prompt="hi")
    s.run("claude", inp, dict(env, GROK_HOOK_EVENT="user_prompt_submit"))
    inp, env = grok_input("Stop", reason="end_turn", promptId="22222222-9300-4d94-aa8b-bed0ee67f947", timestamp="2026-11-02T11:05:03.000Z",
                          lastAssistantMessage="Hello.", backgroundTasks=[], sessionCrons=gcron)
    s.run("claude", inp, env)
    s.check("schedule: Grok Build typed turn -> done", wait_for(lambda: ingests(s, "done"), 20))
    # Grok Build 1.0.77 (measured, SimpleTerm if/hook-events-turn#turn-end): each scheduled run is a background
    # subagent; the turn its result opens has promptId subagent-completed-<task>, names the schedule in its prompt
    # (scheduler_delete("<id>")) and its Stop still lists the schedule. Not a task's report: no done per run.
    sid1 = "01a1c998-e899-7942-881d-11d6b12c1b49"
    mcron = [{"id": sid1, "schedule": "every 1 minute", "recurring": True, "prompt": "say tick"}]

    def grok_run(i, crons, sched=sid1):
        pid = "subagent-completed-01a1c998-e8a0-7f71-a9cd-1cb9175eda%02d" % i
        prompt = ("<system-reminder>\nWhile you were idle, 1 background subagent completed:\n- [general-purpose] \"loop: say tick "
                  "(every 1 minute)\" — completed successfully (1.2s, 0 tool calls)\n=== Output ===\ntick\n\n")
        if sched:
            prompt += ("If this schedule is no longer relevant, run scheduler_delete(\"%s\"). If it is outdated, you can update "
                       "it with scheduler_create(new_prompt, interval, \"%s\").\n" % (sched, sched))
        prompt += "</system-reminder>"
        inp, env = grok_input("UserPromptSubmit", promptId=pid, timestamp="2026-11-11T07:5%d:25.586Z" % i, prompt=prompt)
        s.run("claude", inp, dict(env, GROK_HOOK_EVENT="user_prompt_submit"))
        inp, env = grok_input("Stop", reason="end_turn", promptId=pid, timestamp="2026-11-11T07:5%d:25.982Z" % i,
                              lastAssistantMessage="Tick result %d received." % i, backgroundTasks=[], sessionCrons=crons)
        s.run("claude", inp, env)

    s.ctl("/_ctl/reset", {})
    grok_run(1, mcron)
    grok_run(2, mcron)
    s.settle("the Grok hooks' background work (a done's wait, if one started)")
    s.check("schedule: Grok Build scheduled runs (subagent-completed-, schedule named) -> nothing",
            not ingests(s), str([(r.get("body") or {}).get("ev") for r in ingests(s)])[:200])
    # The run whose turn dropped the schedule (its Stop lists none) is the last: no relay push either.
    grok_run(3, [])
    s.settle("the Grok hooks' background work (a done's wait, if one started)")
    s.check("schedule: Grok Build last scheduled run -> nothing to the relay", not ingests(s),
            str([(r.get("body") or {}).get("ev") for r in ingests(s)])[:200])
    # A background subagent the agent started itself (no schedule named) still reports as a task: done.
    s.ctl("/_ctl/reset", {})
    grok_run(4, mcron, sched=None)
    s.check("schedule: Grok Build task report with a schedule set -> done", wait_for(lambda: ingests(s, "done"), 20))

    # The report of work that a scheduled turn started is the schedule's too (SimpleTerm if/hook-events-background#background);
    # the report of work a person's turn started still ends in done. Prompt shapes measured.
    def cc(sid, name, **kw):
        return s.run("claude", cc_event(sid, name, **kw), st)[1]

    agent = {"type": "subagent", "status": "running", "description": "run the checks"}
    s.ctl("/_ctl/reset", {})
    cc("sw1", "UserPromptSubmit", prompt="run the checks in a background agent", source="schedule_wakeup")
    cc("sw1", "Stop", stop_hook_active=False, last_assistant_message="Started the checks.",
       background_tasks=[dict(agent, id="a5c0ffee000000001")], session_crons=cron)
    cc("sw1", "UserPromptSubmit", prompt="<task-notification>\n<task-id>a5c0ffee000000001</task-id>\n<status>completed</status>")
    out = cc("sw1", "Stop", stop_hook_active=False, last_assistant_message="All checks passed.", background_tasks=[],
             session_crons=cron)
    s.settle("the hooks' background work (a done's wait, if one started)")
    s.check("schedule: the report of a loop turn's background agent rests with the loop (no done)",
            not ingests(s) and seqs(out).startswith("\x1b]9;simpleterm:state=background scheduled:"), repr(out) + str(ingests(s))[:200])
    s.ctl("/_ctl/reset", {})
    cc("sw2", "UserPromptSubmit", prompt="run the checks in a background agent", source="user")
    cc("sw2", "Stop", stop_hook_active=False, last_assistant_message="Started the checks.",
       background_tasks=[dict(agent, id="a5c0ffee000000002")], session_crons=cron)
    cc("sw2", "UserPromptSubmit", prompt="<task-notification>\n<task-id>a5c0ffee000000002</task-id>\n<status>completed</status>")
    cc("sw2", "Stop", stop_hook_active=False, last_assistant_message="All checks passed.", background_tasks=[], session_crons=cron)
    s.check("schedule: the report of a person's background agent with the loop set -> done", wait_for(lambda: ingests(s, "done"), 20))
    s.check("schedule: ... its report came after the person's turn ended: a turn of its own (task)",
            (s.home / ".simpleterm" / "run" / "sw2.turn").read_text().split("\n")[0] == "task",
            (s.home / ".simpleterm" / "run" / "sw2.turn").read_text())
    # A chain: the loop turn starts agent A, A's report turn starts agent B; B's report rests with the loop too.
    s.ctl("/_ctl/reset", {})
    cc("sw3", "UserPromptSubmit", prompt="run the checks in a background agent", source="schedule_wakeup")
    cc("sw3", "Stop", stop_hook_active=False, last_assistant_message="Started the checks.",
       background_tasks=[dict(agent, id="a5c0ffee00000000a")], session_crons=cron)
    cc("sw3", "UserPromptSubmit", prompt="<task-notification>\n<task-id>a5c0ffee00000000a</task-id>\n<status>completed</status>")
    cc("sw3", "Stop", stop_hook_active=False, last_assistant_message="Checks failed; a fixer runs.",
       background_tasks=[dict(agent, id="a5c0ffee00000000b", description="fix the checks")], session_crons=cron)
    cc("sw3", "UserPromptSubmit", prompt="<task-notification>\n<task-id>a5c0ffee00000000b</task-id>\n<status>completed</status>")
    out = cc("sw3", "Stop", stop_hook_active=False, last_assistant_message="Fixed.", background_tasks=[], session_crons=cron)
    s.settle("the hooks' background work (a done's wait, if one started)")
    s.check("schedule: a chain of reports from a loop turn (agent A starts agent B) rests with the loop (no done)",
            not ingests(s) and seqs(out).startswith("\x1b]9;simpleterm:state=background scheduled:"), repr(out) + str(ingests(s))[:200])

    # Work that ends inside the running turn: Claude Code hands its <task-notification> to that turn as a prompt,
    # between its tool calls (shapes: the orca fixture claude-task-notification-hooks.jsonl, shell-ends-mid-turn
    # and subagent-ends-mid-turn). It does not start a turn: the mark stays, the loop turn ends quiet.
    def mark(sid):
        return (s.home / ".simpleterm" / "run" / (sid + ".turn")).read_text().split("\n")

    note = "<task-notification>\n<task-id>bwaw14qyq</task-id>\n<status>completed</status>\n</task-notification>"
    s.ctl("/_ctl/reset", {})
    cc("sw4", "UserPromptSubmit", prompt="run the checks", source="schedule_wakeup")
    cc("sw4", "PostToolUse", tool_name="Bash", tool_input={"command": "sleep 2", "run_in_background": True})
    cc("sw4", "UserPromptSubmit", prompt=note)
    m = mark("sw4")
    out = cc("sw4", "Stop", stop_hook_active=False, last_assistant_message="Checks passed.", background_tasks=[], session_crons=cron)
    s.settle("the hooks' background work (a done's wait, if one started)")
    s.check("schedule: a report inside a loop turn keeps the loop's mark -> quiet (no done)",
            m[0] == "schedule" and not ingests(s) and seqs(out).startswith("\x1b]9;simpleterm:state=background scheduled:"),
            repr(m) + repr(out) + str(ingests(s))[:200])
    s.check("schedule: ... and the Stop closes the turn (no open line)", mark("sw4")[3:4] in ([], [""]), repr(mark("sw4")))
    s.ctl("/_ctl/reset", {})
    cc("sw5", "UserPromptSubmit", prompt="run the checks", source="user")
    cc("sw5", "UserPromptSubmit", prompt=note)
    s.check("schedule: a report inside a person's turn keeps the person's mark", mark("sw5")[0] == "user", repr(mark("sw5")))
    # Once the turn is over (Esc during a tool call, or a failed turn), a report starts its own turn.
    cc("sw6", "UserPromptSubmit", prompt="run the checks", source="schedule_wakeup")
    cc("sw6", "PostToolUseFailure", tool_name="Bash", tool_input={"command": "ls"}, is_interrupt=True, error="interrupted")
    cc("sw6", "UserPromptSubmit", prompt=note)
    s.check("schedule: after Esc, a report starts a turn of its own (task)", mark("sw6")[0] == "task", repr(mark("sw6")))
    cc("sw7", "UserPromptSubmit", prompt="run the checks", source="schedule_wakeup")
    cc("sw7", "StopFailure", error="server_error", last_assistant_message="API Error: 500")
    cc("sw7", "UserPromptSubmit", prompt=note)
    s.check("schedule: after a failed turn, a report starts a turn of its own (task)", mark("sw7")[0] == "task", repr(mark("sw7")))
    # Esc while Claude Code writes (or runs a tool) runs no hook at all (measured on 2.1.319 and 2.1.325,
    # AhMunGa/simple-term#685). Every hook of a turn carries its prompt_id, a report
    # inside the running turn included; a report after the stopped turn has a prompt_id of its own: a turn of its own.
    # Here a person's turn starts an agent, a loop turn is stopped with Esc, and the agent's
    # report comes: its done is told although the loop remains.
    pa, pb, pc = ("7381fea8-eab8-4422-8076-855ff02b371a", "0f9589d0-a898-4288-a7f1-59dcea053a80",
                  "d6f4c338-0510-43e5-b216-d47ba50d4979")
    s.ctl("/_ctl/reset", {})
    cc("sw8", "UserPromptSubmit", prompt="run the checks in a background agent", source="user", prompt_id=pc)
    cc("sw8", "Stop", stop_hook_active=False, last_assistant_message="Started the checks.", prompt_id=pc,
       background_tasks=[dict(agent, id="a5c0ffee000000008")], session_crons=cron)
    cc("sw8", "UserPromptSubmit", prompt="check the deploy", source="loop_wakeup", prompt_id=pa)
    cc("sw8", "UserPromptSubmit", prompt="<task-notification>\n<task-id>a5c0ffee000000008</task-id>\n<status>completed</status>",
       prompt_id=pb)
    m = mark("sw8")
    out = cc("sw8", "Stop", stop_hook_active=False, last_assistant_message="All checks passed.", background_tasks=[],
             session_crons=cron, prompt_id=pb)
    s.check("schedule: after an Esc that ran no hook, a report with its own prompt_id starts a turn (task, id kept)",
            m[0] == "task" and m[3:5] == ["open", pb], repr(m))
    s.check("schedule: ... and its end is a done though the loop remains", wait_for(lambda: ingests(s, "done"), 20),
            repr(out) + str(ingests(s))[:200])
    s.check("schedule: ... the Stop closes the turn and keeps its id", mark("sw8")[3:5] == ["", pb], repr(mark("sw8")))
    # The same prompt_id: work that ended inside the running loop turn, whose mark stays (quiet).
    s.ctl("/_ctl/reset", {})
    cc("sw9", "UserPromptSubmit", prompt="check the deploy", source="loop_wakeup", prompt_id=pa)
    cc("sw9", "UserPromptSubmit", prompt=note, prompt_id=pa)
    m = mark("sw9")
    out = cc("sw9", "Stop", stop_hook_active=False, last_assistant_message="Checks passed.", background_tasks=[],
             session_crons=cron, prompt_id=pa)
    s.settle("the hooks' background work (a done's wait, if one started)")
    s.check("schedule: a report with the running turn's prompt_id keeps the loop's mark -> quiet",
            m[0] == "schedule" and m[3:5] == ["open", pa] and not ingests(s)
            and seqs(out).startswith("\x1b]9;simpleterm:state=background scheduled:"), repr(m) + repr(out) + str(ingests(s))[:200])
    # Grok Build: a scheduled run's turn starts a background command; its task-completed- report rests too.
    s.ctl("/_ctl/reset", {})
    grok_run(5, mcron)
    pid = "subagent-completed-01a1c998-e8a0-7f71-a9cd-1cb9175eda06"
    inp, env = grok_input("UserPromptSubmit", promptId=pid, timestamp="2026-11-11T08:00:00.000Z",
                          prompt="<system-reminder>\nscheduler_delete(\"%s\")\n</system-reminder>" % sid1)
    s.run("claude", inp, dict(env, GROK_HOOK_EVENT="user_prompt_submit"))
    inp, env = grok_input("Stop", reason="end_turn", promptId=pid, timestamp="2026-11-11T08:00:01.000Z", lastAssistantMessage="Running it.",
                          backgroundTasks=[{"id": "gbash01", "type": "bash", "status": "running", "command": "npm test"}], sessionCrons=mcron)
    s.run("claude", inp, env)
    inp, env = grok_input("UserPromptSubmit", promptId="task-completed-gbash01", timestamp="2026-11-11T08:00:30.000Z", prompt="npm test finished")
    s.run("claude", inp, dict(env, GROK_HOOK_EVENT="user_prompt_submit"))
    inp, env = grok_input("Stop", reason="end_turn", promptId="task-completed-gbash01", timestamp="2026-11-11T08:00:31.000Z",
                          lastAssistantMessage="Tests pass.", backgroundTasks=[], sessionCrons=mcron)
    s.run("claude", inp, env)
    s.settle("the Grok hooks' background work (a done's wait, if one started)")
    s.check("schedule: Grok Build report of a scheduled run's command -> nothing", not ingests(s),
            str([(r.get("body") or {}).get("ev") for r in ingests(s)])[:200])


def t_schedule_end(s):
    """The end of a turn a schedule started (SimpleTerm if/hook-events-scheduled#scheduled-end, AhMunGa/simple-term#469): with no
    schedule left it is a done to the tunnels only, at once, and Claude's screen says done_scheduled; one that ended
    asking is a plain done on the screen, the tunnels and the relay. A turn a task's report started ends in done
    while a schedule remains (SimpleTerm if/hook-events-background#background). A StopFailure writes error alone
    (SimpleTerm if/terminal-signals#structured): no green done; a login error too, while its event says auth."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})], conf={"done_delay": None})
        st = {"SIMPLETERM": "1"}
        cron = [{"id": "c1", "schedule": "*/5 * * * *", "recurring": True, "prompt": "check the deploy"}]

        def reset():
            s.ctl("/_ctl/reset", {})
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})

        def stop(sid, crons, last):
            return s.run("claude", cc_event(sid, "Stop", stop_hook_active=False, last_assistant_message=last,
                                            background_tasks=[], session_crons=crons), st)[1]

        def tunnel(ev):
            return [r for r in ingests(s, ctl=tctl) if (r.get("body") or {}).get("ev") == ev]

        def turn(rec):
            return (rec[0].get("plain_json") or {}).get("turn", {}) if rec else {}

        reset()
        s.run("claude", cc_event("se1", "UserPromptSubmit", prompt="check the deploy", source="loop_wakeup"), st)
        t0 = time.time()
        out = stop("se1", [], "The deploy finished; the loop ended.")
        # No done_delay: the hook left no se1.pend, the file a done that waits keeps until it goes (both hooks).
        # (Not a time bound: on a loaded machine a PowerShell send alone takes seconds to start.)
        waited = (s.home / ".simpleterm" / "run" / "se1.pend").exists()
        s.check("schedule end: the screen says done_scheduled", seqs(out) == "\x1b]9;simpleterm:state=done_scheduled\x07", repr(out))
        d = wait_for(lambda: tunnel("done"), 10)
        s.check("schedule end: one done with by schedule to the tunnel, at once (no done_delay)",
                len(d) == 1 and turn(d).get("by") == "schedule" and not waited,
                "waited %s %s" % (waited, str([(turn([r]), round(r["received"] - t0, 2)) for r in d])[:300]))
        s.settle("the Stop hook's background work (the shipped done_delay, 3 s, if a done waits)")
        s.check("schedule end: nothing to the relay", not ingests(s), str(ingests(s))[:300])

        # Decision 9: a scheduled turn that ended asking is a plain done everywhere.
        reset()
        s.run("claude", cc_event("se2", "UserPromptSubmit", prompt="check the deploy", source="loop_wakeup"), st)
        out = stop("se2", [], "The deploy failed. Should I roll back?")
        s.check("schedule end asking: done on the screen", seqs(out) == "\x1b]9;simpleterm:state=done\x07", repr(out))
        r = wait_for(lambda: ingests(s, "done"), 20)
        s.check("schedule end asking: done to the relay, by schedule, asks", len(r) == 1 and turn(r).get("by") == "schedule"
                and turn(r).get("asks") is True, str(r)[:300])
        s.check("schedule end asking: and to the tunnel", wait_for(lambda: tunnel("done"), 10), str(ingests(s, ctl=tctl))[:300])

        # A task's report woke the agent while a schedule is still set: its end is a done (it is no scheduled turn).
        reset()
        s.run("claude", cc_event("se3", "UserPromptSubmit",
                                 prompt="<task-notification>\n<task-id>b4y66jodr</task-id>\n<status>completed</status>"), st)
        out = stop("se3", cron, "The tests passed.")
        s.check("task turn with a schedule set: done on the screen", seqs(out) == "\x1b]9;simpleterm:state=done\x07", repr(out))
        r = wait_for(lambda: ingests(s, "done"), 20)
        s.check("task turn with a schedule set: done to the relay, by task", len(r) == 1 and turn(r).get("by") == "task", str(r)[:300])
        # A turn the schedule started with the schedule still set stays a pause (the loop stays quiet).
        reset()
        s.run("claude", cc_event("se3", "UserPromptSubmit", prompt="check the deploy", source="loop_wakeup"), st)
        out = stop("se3", cron, "Still deploying.")
        s.check("scheduled turn with a schedule set: still background", seqs(out).startswith("\x1b]9;simpleterm:state=background scheduled:"), repr(out))
        st_ev = wait_for(lambda: [x for x in tunnel("state") if (x.get("plain_json") or {}).get("st") == "scheduled"], 10)
        s.settle("the Stop hook's background work (the shipped done_delay, 3 s, if a done waits)")
        s.check("scheduled turn with a schedule set: state scheduled, no done anywhere",
                st_ev and not tunnel("done") and not ingests(s, "done"), str(ingests(s, ctl=tctl))[:300])

        # StopFailure: error alone on the screen (no idle before it); the event goes as before.
        failed = "\x1b]9;simpleterm:state=error\x07"
        reset()
        out = s.run("claude", cc_event("se4", "StopFailure", error="server_error", error_details="overloaded",
                                       last_assistant_message=""), st)[1]
        s.check("StopFailure: the screen says error", seqs(out) == failed, repr(out))
        s.check("StopFailure: the error goes", wait_for(lambda: ingests(s, "error"), 20), str(ingests(s))[:300])
        # A login error is no other screen value: error there, auth as the event.
        reset()
        out = s.run("claude", cc_event("se5", "StopFailure", error="authentication_failed",
                                       last_assistant_message=""), st)[1]
        s.check("StopFailure login: the screen says error", seqs(out) == failed, repr(out))
        s.check("StopFailure login: the event says auth", wait_for(lambda: ingests(s, "auth"), 20), str(ingests(s))[:300])
    finally:
        tun.terminate()
        tun.wait(5)


def t_done_delay(s):
    """A done waits done_delay seconds (default 3) for another Stop hook that keeps the agent going."""
    s.setup([(LINK_A, {})], conf={"done_delay": None})
    t0 = time.time()
    stop = cc_event("dd1", "Stop", stop_hook_active=False, last_assistant_message="Implemented it.", background_tasks=[], session_crons=[])
    rc, out, err, el = s.run("claude", stop, {"SIMPLETERM": "1"})
    # At once: before the 3 s wait ends (Windows PowerShell 5.1 alone takes a second or two to start).
    s.check("done delay: the badge changes at once", seqs(out) == "\x1b]9;simpleterm:state=done\x07" and el < (2.8 if IS_WIN else 2), "%r %.2fs" % (out, el))
    rec = wait_for(lambda: ingests(s, "done"), 20)
    # (By the relay's clock.)
    s.check("done delay: no event yet after 1.2 s", all(r["received"] - t0 >= 1.2 for r in ingests(s)),
            str([(r["body"]["ev"], round(r["received"] - t0, 2)) for r in ingests(s)])[:200])
    s.check("done delay: sent after about 3 s", len(rec) == 1 and 2.7 <= rec[0]["received"] - t0 <= 12,
            str([round(r["received"] - t0, 2) for r in rec]))
    s.check("done delay: the event is made then (its time is the send time)",
            rec and abs(rec[0]["plain_json"]["ts"] - rec[0]["received"]) < 3, str(rec[0].get("plain_json") if rec else None))
    # Another Stop hook blocked, the agent works on: any newer event of the session ends the wait.
    s.ctl("/_ctl/reset", {})
    s.run("claude", stop, {"SIMPLETERM": "1"})
    s.run("claude", cc_event("dd1", "PostToolUse", tool_name="Bash", tool_input={"command": "npm test"}), {"SIMPLETERM": "1"})
    s.settle("the done's wait (done_delay, 3 s)")
    s.check("done delay: a newer event of the session -> no done", not ingests(s), str(ingests(s))[:200])
    # ... and the Stop that follows replaces it: one done, with its message.
    s.ctl("/_ctl/reset", {})
    s.run("claude", cc_event("dd2", "Stop", stop_hook_active=False, last_assistant_message="First.", background_tasks=[], session_crons=[]))
    s.run("claude", cc_event("dd2", "Stop", stop_hook_active=True, last_assistant_message="Second.", background_tasks=[], session_crons=[]))
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.settle("both dones' waits (done_delay, 3 s)")
    d = ingests(s, "done")
    s.check("done delay: a second Stop replaces the first", len(d) == 1 and d[0]["plain_json"].get("msg") == "Second.", str(d)[:300])
    s.check("done delay: stop_hook_active is passed on", d and d[0]["plain_json"].get("stop_hook_active") is True, str(d[0].get("plain") if d else None))
    # Another session's events do not cancel it.
    s.ctl("/_ctl/reset", {})
    s.run("claude", cc_event("dd3", "Stop", stop_hook_active=False, last_assistant_message="Mine.", background_tasks=[], session_crons=[]))
    s.run("claude", cc_event("dd4", "PostToolUse", tool_name="Bash", tool_input={"command": "ls"}))
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("done delay: another session's event does not cancel it", len(rec) == 1 and rec[0]["plain_json"].get("msg") == "Mine.", str(ingests(s))[:200])
    s.check("done delay: no stop_hook_active when it was not set", "stop_hook_active" not in (rec[0]["plain"] if rec else "x"), str(rec[0].get("plain") if rec else None))
    # Codex and Grok send it the same way; done_delay=0 sends at once.
    # "At once": without the 3 s wait the default gives in the same environment (the PowerShell hook's send starts a
    # child process, which Windows PowerShell 5.1 takes a second or two to start: no fixed limit holds there).
    took = []
    for delay in (0, None):
        s.setup([(LINK_A, {})], conf={"done_delay": delay})
        t0 = time.time()
        s.run("claude", stop)
        rec = wait_for(lambda: ingests(s, "done"), 20)
        took.append(rec[0]["received"] - t0 if rec else None)
    s.check("done delay: done_delay=0 -> at once (2 s or more before the default's 3 s wait)",
            None not in took and took[0] <= took[1] - 2,
            "done_delay=0 %s, default %s" % tuple(None if t is None else round(t, 2) for t in took))
    s.setup([(LINK_A, {})], conf={"done_delay": None})
    t0 = time.time()
    # Codex registers no event that would come within moments to cancel the wait: at once (0), the flag still passed on.
    s.run("codex", json.dumps({"session_id": "dd-cx", "turn_id": "t", "transcript_path": None, "cwd": "/w/repo",
                               "hook_event_name": "Stop", "last_assistant_message": "Codex done.", "stop_hook_active": True}))
    # (a newer event of the session would have cancelled a pending done: it is not pending)
    s.run("codex", json.dumps({"session_id": "dd-cx", "hook_event_name": "SessionStart", "cwd": "/w/repo", "transcript_path": None}))
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("done delay: Codex has no wait by default (nothing could cancel it)",
            rec and rec[0]["plain_json"].get("stop_hook_active") is True, str([round(r["received"] - t0, 2) for r in rec]))
    # Grok Build keeps the wait (its other events come within moments).
    s.ctl("/_ctl/reset", {})
    t0 = time.time()
    inp, env = grok_input("Stop", reason="end_turn", promptId="dd-g", timestamp="2026-11-02T10:20:00.000Z",
                          lastAssistantMessage="Grok done.", backgroundTasks=[], sessionCrons=[])
    s.run("claude", inp, env)
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("done delay: Grok Build keeps the 3 s wait", rec and rec[0]["received"] - t0 >= 2.7, str([round(r["received"] - t0, 2) for r in rec]))


def t_background_events_and_badges(s):
    """Review findings: a background subagent's own events must not eat the done of a typed turn, a question
    stays `waiting` when a subagent runs a tool, and an interrupted subagent tool is not the main turn's end."""
    st = {"SIMPLETERM": "1"}
    old = dict(SUBAGENT)

    def run(sid, name, **kw):
        return s.run("claude", cc_event(sid, name, **kw), st)[1]

    def stop(sid, tasks, last="Report."):
        return run(sid, "Stop", stop_hook_active=False, last_assistant_message=last, background_tasks=tasks, session_crons=[])

    # H1: the shipped 3 s done_delay; the tool call of the old subagent (same session id, agent_id set) that
    # follows a typed turn's done must not cancel it.
    s.setup([(LINK_A, {})], conf={"done_delay": None})
    run("bev1", "UserPromptSubmit", prompt="review the diff in the background")
    stop("bev1", [old])
    run("bev1", "UserPromptSubmit", prompt="what is the status?")
    t0 = time.time()
    stop("bev1", [old], last="The reviewer is still working.")
    run("bev1", "PostToolUse", tool_name="Read", tool_input={"file_path": "/w/proj/a.dart"}, agent_id="a42a3936ffcdae563")
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.settle("the hooks' background work (done_delay, 3 s)")
    d = ingests(s, "done")
    s.check("typed turn, old task left: a background subagent's tool call does not cancel the done",
            len(d) == 1 and d[0]["received"] - t0 < 8 and "still running in the background" in d[0]["plain_json"].get("msg", ""),
            str([(r["plain_json"].get("msg"), round(r["received"] - t0, 2)) for r in d]))

    # A Stop another Stop hook blocks (the agent goes on) while an old task is left: the main thread's next
    # event cancels the done, the next Stop sends it once (no done before and another after).
    s.setup([(LINK_A, {})], conf={"done_delay": None})
    run("bev4", "UserPromptSubmit", prompt="start")
    stop("bev4", [old])
    run("bev4", "UserPromptSubmit", prompt="status?")
    stop("bev4", [old], last="First.")
    run("bev4", "PostToolUse", tool_name="Bash", tool_input={"command": "npm test"})
    run("bev4", "Stop", stop_hook_active=True, last_assistant_message="Second.", background_tasks=[old], session_crons=[])
    wait_for(lambda: ingests(s, "done"), 20)
    s.settle("the hooks' background work (done_delay, 3 s)")
    d = ingests(s, "done")
    s.check("blocked Stop with an old task left: one done, for the real end",
            len(d) == 1 and d[0]["plain_json"].get("msg", "").startswith("Second."), str([r["plain_json"].get("msg") for r in d]))

    # A run dir that cannot be written (here: a file where the directory belongs; the hook re-chmods a real
    # directory itself): the hook still exits 0 and prints the badge (a failed redirection of the special
    # builtin `:` would end the shell: exit 2 is "block and continue" for Claude Code's Stop).
    s.setup([(LINK_A, {"push": "disabled"})])
    rd = s.home / ".simpleterm" / "run"
    shutil.rmtree(rd, ignore_errors=True)
    rd.write_text("")
    try:
        rc, out, err, el = s.run("claude", cc_event("bev9", "Stop", stop_hook_active=False, last_assistant_message="Done.",
                                                     background_tasks=[], session_crons=[]), st)
    finally:
        rd.unlink()
    s.check("unwritable run dir: Stop exits 0 and prints the badge", rc == 0 and seqs(out) == "\x1b]9;simpleterm:state=done\x07",
            "%s %r %r" % (rc, out, err[-200:]))

    # A turn that ends with a question is done, with the question as its text; idle_prompt 60 s later adds none.
    s.setup([(LINK_A, {"push": "disabled"})])
    qd = "Should I deploy to staging now?"
    stop("bev7", [], last=qd)
    wait_for(lambda: ingests(s, "done"), 20)
    run("bev7", "Notification", notification_type="idle_prompt", message="Claude is waiting for your input")
    s.settle("the Notification hook's sends")
    evs = ingests(s)
    s.check("question-ended turn: done carries the question, idle_prompt adds no question",
            [r["body"]["ev"] for r in evs] == ["done"] and evs[0]["plain_json"].get("msg") == qd, str([r["plain_json"].get("msg") for r in evs]))

    # idle_prompt (60 s after a turn) repeats a done that was sent: no question and no badge change. Without a done
    # (the turn ended by an interrupt) it stays the safety net; a new prompt takes the mark back.
    idle = dict(notification_type="idle_prompt", message="Claude is waiting for your input")
    s.setup([(LINK_A, {"push": "disabled"})])
    stop("bev5", [], last="Finished.")
    wait_for(lambda: ingests(s, "done"), 20)
    s.ctl("/_ctl/reset", {})
    out = run("bev5", "Notification", **idle)
    s.settle("the Notification hook's sends")
    s.check("idle_prompt after a done: no question, no badge change", out == "" and not ingests(s), repr(out) + str(ingests(s))[:200])
    run("bev5", "UserPromptSubmit", prompt="next")
    run("bev5", "PostToolUseFailure", tool_name="Bash", tool_input={"command": "ls"}, is_interrupt=True, error="interrupted")
    run("bev5", "Notification", **idle)
    s.settle("the Notification hook's sends")
    # (Its question goes to the SSH tunnel only: t_relay_cost.)
    s.check("idle_prompt after an interrupt (no done): no relay push", not ingests(s, "question"), str(ingests(s))[:200])

    # nit 1: the turn paused on a question; a subagent's tool call keeps the badge `waiting`.
    s.setup([(LINK_A, {"push": "disabled"})])
    q = "The reviewer is still running. Should I also fix the lint warnings meanwhile?"
    out = stop("bev2", [old], last=q)
    out2 = run("bev2", "PostToolUse", tool_name="Read", tool_input={"file_path": "/w/a"}, agent_id="a42a3936ffcdae563")
    s.check("question while waiting: a subagent's tool call keeps the badge waiting",
            seqs(out) == "\x1b]9;simpleterm:state=waiting " + q + "\x07" and seqs(out2) == "\x1b]9;simpleterm:state=waiting " + q + "\x07",
            repr(out) + repr(out2))
    out3 = stop("bev3", [old], last="The reviewer is still running.")
    out4 = run("bev3", "PostToolUse", tool_name="Read", tool_input={"file_path": "/w/a"}, agent_id="a42a3936ffcdae563")
    s.check("no question: a subagent's tool call keeps the badge background",
            seqs(out4).startswith("\x1b]9;simpleterm:state=background subagent: Review the diff"), repr(out4))
    # nit 4: Esc on a tool of a background subagent (agent_id) is not the end of the main turn; Esc on the main one is.
    out5 = run("bev3", "PostToolUseFailure", tool_name="Bash", tool_input={"command": "ls"}, is_interrupt=True,
               error="interrupted", agent_id="a42a3936ffcdae563")
    s.check("interrupted subagent tool: the wait goes on (background, not idle)",
            seqs(out5).startswith("\x1b]9;simpleterm:state=background subagent: Review the diff"), repr(out5))
    out6 = run("bev3", "PostToolUseFailure", tool_name="Bash", tool_input={"command": "ls"}, is_interrupt=True, error="interrupted")
    s.check("interrupted main tool: idle", seqs(out6) == "\x1b]9;simpleterm:state=idle\x07", repr(out6))


def t_small_audit_fixes(s):
    """AskUserQuestion once, agent_needs_input, Esc during a tool call."""
    # (The question's PermissionRequest waits on the relay for its answer: a second.)
    s.setup([(LINK_A, {})], conf={"claude_wait": 1})
    st = {"SIMPLETERM": "1"}
    q = {"questions": [{"question": "Which database should I use?", "header": "DB", "options": [{"label": "Postgres"}], "multiSelect": False}]}
    s.run("claude", cc_event("au1", "PreToolUse", tool_name="AskUserQuestion", tool_input=q), st)
    s.run("claude", cc_event("au1", "PermissionRequest", tool_name="AskUserQuestion", tool_input=q), st)
    s.settle("the hooks' background work (the PreToolUse report's ask_delay)")
    qs = ingests(s, "question")
    s.check("AskUserQuestion: one alert for PreToolUse + PermissionRequest", len(qs) == 1 and qs[0]["plain_json"].get("msg") == "Which database should I use?",
            str(ingests(s))[:300])
    q2 = {"questions": [{"question": "And which cache?", "header": "Cache", "options": [{"label": "Redis"}], "multiSelect": False}]}
    s.run("claude", cc_event("au1", "PermissionRequest", tool_name="AskUserQuestion", tool_input=q2), st)
    s.run("claude", cc_event("au1", "PreToolUse", tool_name="AskUserQuestion", tool_input=q2), st)
    s.run("claude", cc_event("au2", "PreToolUse", tool_name="AskUserQuestion", tool_input=q), st)
    wait_for(lambda: len(ingests(s, "question")) >= 3, 20)
    s.settle("the hooks' background work (the PreToolUse reports' ask_delay)")
    s.check("AskUserQuestion: another question or another session is another alert", len(ingests(s, "question")) == 3,
            str([r["plain_json"].get("msg") for r in ingests(s)]))
    # The wait (1 s, from the hook's start) over before the send left, as on a machine slow to start the hook: the hook
    # took the question, so the PreToolUse report leaves it, and it is told all the same, once and with nothing to decide.
    q3 = {"questions": [{"question": "And which queue?", "header": "Queue", "options": [{"label": "NATS"}], "multiSelect": False}]}
    p = s.popen(list(s.argv) + ["claude"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=s.env(st), cwd=str(s.tmp))
    time.sleep(2.1)
    p.communicate(cc_event("au1", "PermissionRequest", tool_name="AskUserQuestion", tool_input=q3).encode(), timeout=60)
    s.run("claude", cc_event("au1", "PreToolUse", tool_name="AskUserQuestion", tool_input=q3), st)
    s.settle("the hooks' background work (the late question)")
    late = [r for r in ingests(s, "question") if r["plain_json"].get("msg") == "And which queue?"]
    # (A send that left after all, before the end took it, has the same rid: the relay pushes once.)
    s.check("AskUserQuestion: the wait over before the question left -> told all the same, as one request",
            late and len(set(r["body"]["rid"] for r in late)) == 1 and [r for r in late if "wait" not in r["body"]], str([r["body"] for r in late])[:300])
    _, out, _, _ = s.run("claude", cc_event("au1", "PreToolUse", tool_name="AskUserQuestion", tool_input=q), st)
    s.check("AskUserQuestion: the badge still says waiting for the repeat", seqs(out) == "\x1b]9;simpleterm:state=waiting\x07", repr(out))

    # Claude Code: agent_needs_input is another background session's: the alert, but this tab's badge stays.
    s.ctl("/_ctl/reset", {})
    _, out, _, _ = s.run("claude", cc_event("an1", "Notification", notification_type="agent_needs_input",
                                            message="Background session 'deploy' needs input"), st)
    rec = wait_for(lambda: ingests(s, "question"), 20)
    s.check("agent_needs_input: the alert is sent", rec and rec[0]["plain_json"].get("msg") == "Background session 'deploy' needs input", str(ingests(s))[:200])
    s.check("agent_needs_input: this tab's state does not change", out == "", out)

    # Esc during a tool call (PostToolUseFailure is_interrupt): the turn is over, the badge is not running.
    _, out, _, _ = s.run("claude", cc_event("ei1", "PostToolUseFailure", tool_name="Bash", tool_input={"command": "sleep 100"},
                                            error="Interrupted", is_interrupt=True), st)
    s.check("interrupt: idle, not running", seqs(out) == "\x1b]9;simpleterm:state=idle\x07", repr(out))
    _, out, _, _ = s.run("claude", cc_event("ei1", "PostToolUseFailure", tool_name="Bash", tool_input={"command": "false"},
                                            error="Exit code 1", is_interrupt=False), st)
    s.check("tool failure without interrupt: still running", seqs(out) == "\x1b]9;simpleterm:state=running\x07", repr(out))
    # The interrupt ends a background pause the way a new turn does.
    tr = cc_transcript(s)
    s.run("claude", cc_event("ei2", "Stop", stop_hook_active=False, last_assistant_message="Waiting.", background_tasks=[SUBAGENT],
                             session_crons=[], transcript_path=str(tr)), st)
    _, out, _, _ = s.run("claude", cc_event("ei2", "PostToolUseFailure", tool_name="Bash", tool_input={"command": "sleep 100"},
                                            error="Interrupted", is_interrupt=True), st)
    s.check("interrupt: ends the pause with bg_clear", seqs(out) == "\x1b]9;simpleterm:state=idle\x07\x1b]9;simpleterm:state=bg_clear\x07", repr(out))

    # claude_wait=0, no wait for a device: the request is told all the same, as one request.
    s.settle("the background work of the hooks above")
    s.setup([(LINK_A, {})], conf={"claude_wait": 0})
    for what, msg, inp in (("a permission", "approve Bash: npm test", perm_input(session="wz1")),
                           ("a question", "Which database should I use?", cc_event("wz2", "PermissionRequest", tool_name="AskUserQuestion", tool_input=q))):
        _, out, _, _ = s.run("claude", inp, st)
        s.settle("the hook's background work")
        told = [r["body"] for r in ingests(s) if r["plain_json"].get("msg") == msg]
        s.check("claude_wait=0: %s is told, as one request, the answer left to the terminal" % what,
                len(set(b["rid"] for b in told)) == 1 and [b for b in told if "wait" not in b] and "decision" not in out, str(told)[:300] + repr(out)[:100])


AGENT_PY = (
    "import subprocess, sys\n"
    "p = subprocess.Popen(sys.argv[2:], stdin=subprocess.PIPE)\n"
    "p.stdin.write(sys.argv[1].encode()); p.stdin.close()\n"
    "print(p.pid, flush=True)\n"
    "p.wait()\n"
)
# The same, but it starts the hook only once a line comes on its stdin: the test first writes what
# the agent records before it runs a hook (Claude Code's session file, sessions/<pid>.json).
AGENT_GATED_PY = "import sys\nsys.stdin.readline()\n" + AGENT_PY


def t_agent_gone(s):
    """The agent process exits while the hook waits: stop polling, print nothing."""
    s.setup([(LINK_A, {})], conf={"claude_wait": 60})
    cmd = [sys.executable, "-I", "-c", AGENT_PY, perm_input(session="gone")] + list(s.argv) + ["claude"]
    agent = s.popen(cmd, stdout=subprocess.PIPE, env=s.env(), cwd=str(s.tmp))
    hook_pid = int(agent.stdout.readline())
    wait_for(lambda: s.records("/v1/decision"), 15)
    agent.kill()
    agent.wait(5)
    def gone():
        return not pid_alive(hook_pid)
    s.check("agent gone: hook exits", wait_for(gone, 20), "pid %d" % hook_pid)
    s.check("agent gone: logged", wait_for(lambda: "permission agent-gone" in s.log_text(), 3), s.log_text())
    n = len(s.records("/v1/decision"))
    s.settle("the hook's polls")
    s.check("agent gone: polling stopped", len(s.records("/v1/decision")) == n, "%d -> %d" % (n, len(s.records("/v1/decision"))))


def t_run_limit(s):
    """An agent is held for seconds at most by a run that waits for nobody, whatever is broken around it: standard input
    left open, half an event, a tunnel that takes a request and says nothing (a device asleep)."""
    s.setup([(LINK_A, {})])

    def held(agent, event, *args):
        t = time.monotonic()
        p = s.popen(list(s.argv) + [agent] + list(args), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                    env=s.env(), cwd=str(s.tmp))
        p.stdin.write(event.encode())
        p.stdin.flush()
        rc = p.wait(60)
        p.stdin.close()
        out, err = p.stdout.read().decode(), p.stderr.read().decode()
        p.stdout.close()
        p.stderr.close()
        return rc, out, err, time.monotonic() - t

    stop = json.dumps({"session_id": "rl", "hook_event_name": "Stop", "cwd": "/x", "last_assistant_message": "ok"})
    rc, _, err, el = held("claude", stop)
    s.check("open input, a whole event: the hook ends", rc == 0 and not err and el < 5, "%d %s %.1f s" % (rc, err, el))
    s.check("open input, a whole event: told", wait_for(lambda: s.records("/v1/ingest"), 10))
    call = json.dumps({"conversationId": "rl", "toolCall": {"name": "run_command", "args": {"CommandLine": "ls"}}})
    rc, out, err, el = held("agy", call[:-5], "PreToolUse")
    s.check("open input, half an event: Antigravity gets its answer", rc == 0 and json.loads(out or "{}") == {"decision": "allow"},
            "%d %r %s" % (rc, out, err))
    s.check("open input, half an event: held 5 s", 4 < el < 15, "%.1f s" % el)

    quiet = socket.socket()
    quiet.bind(("127.0.0.1", 0))
    quiet.listen(16)
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": "http://127.0.0.1:%d" % quiet.getsockname()[1]})])
        end = json.dumps({"session_id": "rl2", "hook_event_name": "SessionEnd", "cwd": "/x", "reason": "exit"})
        rc, _, err, el = s.run("claude", end)
        s.check("a silent tunnel holds an agent's exit 2 s", rc == 0 and not err and 1.5 < el < 4.5, "%d %s %.1f s" % (rc, err, el))
    finally:
        quiet.close()


def t_events(s):
    s.setup([(LINK_A, {})])
    cases = [
        ("claude", {"session_id": "e", "hook_event_name": "StopFailure", "error": "rate_limit",
                    "last_assistant_message": "API Error: Rate limit reached"}, "error"),
        ("claude", {"session_id": "e", "hook_event_name": "StopFailure", "error": "authentication_failed"}, "auth"),
        ("claude", {"session_id": "e", "hook_event_name": "PreToolUse", "tool_name": "AskUserQuestion",
                    "tool_input": {"questions": [{"question": "Which DB?", "options": []}]}}, "question"),
        ("codex", {"session_id": "e", "turn_id": "t", "hook_event_name": "Stop", "cwd": "/r", "model": "m",
                   "permission_mode": "default", "stop_hook_active": False, "transcript_path": None,
                   "last_assistant_message": "Done."}, "done"),
    ]
    for agent, inp, ev in cases:
        s.ctl("/_ctl/reset", {})
        rc, out, err, el = s.run(agent, json.dumps(inp))
        rec = wait_for(lambda: s.records("/v1/ingest"), 20)
        got = rec[0]["body"]["ev"] if rec else None
        s.check("events: %s %s -> %s" % (agent, inp["hook_event_name"], ev), got == ev, "%s %s" % (got, err))
        if ev == "question" and rec:
            s.check("events: question text", rec[0]["plain_json"].get("msg") == "Which DB?", str(rec[0].get("plain_json")))
    # A last message in JSON is one like any other (Codex runs no hook for the threads that name a session).
    s.ctl("/_ctl/reset", {})
    s.run("codex", json.dumps({"session_id": "e", "hook_event_name": "Stop", "last_assistant_message": '{"title":"Fix tests"}'}))
    s.check("events: a last message in JSON -> done", wait_for(lambda: ingests(s, "done"), 20), str(s.records("/v1/ingest"))[:200])


def t_hostile_input(s):
    s.setup([(LINK_A, {"push": "disabled"})])
    marker = s.tmp / "PWNED"
    cmd = ('한글 테스트 😀 \'quoted\' \\back\\slash \x1b]0;evil\x07 echo "$(touch %s)" `touch %s` %s'
           % (marker, marker, "x" * 400))
    rc, out, err, el = s.run("claude", perm_input(command=cmd, cwd="/home/u/프로젝트/"))
    s.check("hostile: nothing executed", not marker.exists())
    rec = s.records("/v1/ingest")
    p = rec[0].get("plain_json") if rec else None
    s.check("hostile: plaintext is valid JSON", isinstance(p, dict), str(rec)[:300])
    if isinstance(p, dict):
        msg = p.get("msg", "")
        s.check("hostile: msg <= 200 chars", len(msg) <= 200, str(len(msg)))
        s.check("hostile: control chars removed", not any(ord(c) < 32 or 127 <= ord(c) < 160 for c in msg), repr(msg[:120]))
        s.check("hostile: text kept", "$(touch" in msg and "한글 테스트 😀" in msg and '"' in msg and "\\back" in msg, repr(msg[:160]))
        s.check("hostile: cwd base", p.get("cwd") == "프로젝트", p.get("cwd"))
    s.check("hostile: body within relay limit", rec and rec[0]["size"] <= 4096, str(rec[0]["size"] if rec else None))
    # Very large input (a Write of 1 MiB) is cut at the input limit and still handled.
    big = json.dumps({"session_id": "b", "cwd": "/x", "hook_event_name": "PermissionRequest", "tool_name": "Write",
                      "tool_input": {"file_path": "/x/big.txt", "content": "A" * (1 << 20)}})
    s.ctl("/_ctl/reset", {})
    rc, out, err, el = s.run("claude", big)
    rec = s.records("/v1/ingest")
    s.check("large input: handled quickly", el < 5, "%.2fs" % el)
    s.check("large input: msg from file_path", rec and rec[0].get("plain_json", {}).get("msg") == "approve Write: /x/big.txt",
            str(rec[0].get("plain_json") if rec else None))
    s.ctl("/_ctl/reset", {})
    rc, out, err, el = s.run("claude", "not json at all {{{")
    s.check("garbage input: exit 0, silent", rc == 0 and out == "" and not s.records("/v1/ingest"), out + err)


def t_log(s):
    s.setup([(LINK_A, {"push": "disabled"})])
    logp = s.home / ".simpleterm" / "agent-hook.log"
    logp.write_text("".join("old line %d\n" % i for i in range(300)))
    s.run("claude", perm_input(command="secret-command --token abc"))
    text = s.log_text()
    s.check("log: capped at 200 lines", len(text.splitlines()) <= 200, str(len(text.splitlines())))
    s.check("log: newest kept", "ingest ev=permission" in text)
    s.check("log: no message bodies", "secret-command" not in text and "dev-box" not in text, text[-300:])
    if not IS_WIN:  # the PowerShell hook targets Windows, where profile ACLs apply
        st = s.home / ".simpleterm"
        mode = st.stat().st_mode & 0o777
        s.check("files: ~/.simpleterm is 700", mode == 0o700, oct(mode))


# --- usage fixtures (keys and numbers only; no real conversation) -------------

def claude_line(model="claude-opus-5-5", inp=10, cc=0, cr=5000, e5=100, e1=200, side=False, decoy=True):
    text = 'decoy \\"usage\\":{\\"input_tokens\\":999999} \\"type\\":\\"assistant\\"' if decoy else "x"
    return json.dumps({
        "parentUuid": "p", "isSidechain": side,
        "message": {"model": model, "id": "m", "type": "message", "role": "assistant",
                    "content": [{"type": "text", "text": json.loads('"%s"' % text)}],
                    "usage": {"input_tokens": inp, "cache_creation_input_tokens": cc, "cache_read_input_tokens": cr,
                              "cache_creation": {"ephemeral_5m_input_tokens": e5, "ephemeral_1h_input_tokens": e1},
                              "output_tokens": 50, "iterations": [{"input_tokens": 77}]}},
        "requestId": "r", "type": "assistant", "uuid": "a", "timestamp": "t", "sessionId": "s",
    }, separators=(",", ":"))


def claude_user_line(size=40):
    return json.dumps({"parentUuid": "p", "isSidechain": False, "type": "user",
                       "message": {"role": "user", "content": "u" * size}, "uuid": "u"}, separators=(",", ":"))


COMPACT_LINE = json.dumps({"parentUuid": None, "isSidechain": False, "type": "system", "subtype": "compact_boundary",
                           "content": "Conversation compacted", "compactMetadata": {"trigger": "auto", "preTokens": 180000,
                                                                                     "postTokens": 42000}}, separators=(",", ":"))


def codex_token_line(total=15159, window=258400, rl=True, reached=None, ts="2026-11-03T01:02:03.456Z"):
    rate = None
    if rl:
        rate = {"limit_id": "codex", "limit_name": None,
                "primary": {"used_percent": 4.0, "window_minutes": 300, "resets_at": 1795746291},
                "secondary": {"used_percent": 12.5, "window_minutes": 10080, "resets_at": 1796000000},
                "credits": None, "plan_type": "plus", "rate_limit_reached_type": reached}
    info = None if total is None else {"total_token_usage": {"total_tokens": 99999},
                                       "last_token_usage": {"input_tokens": total - 159, "cached_input_tokens": 0,
                                                            "output_tokens": 159, "total_tokens": total},
                                       "model_context_window": window}
    return json.dumps({"timestamp": ts, "ordinal": 1, "type": "event_msg",
                       "payload": {"type": "token_count", "info": info, "rate_limits": rate}}, separators=(",", ":"))


def write(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)
    return path


def replace_q(tmp, path):
    """os.replace, again for 2 seconds on Windows while a hook has the file open to read it."""
    until = time.time() + 2
    while True:
        try:
            return os.replace(tmp, path)
        except PermissionError:
            if os.name != "nt" or time.time() > until:
                raise
            time.sleep(0.02)


def unlink_q(path):
    """Path.unlink(missing_ok=True) of Python 3.8+."""
    try:
        path.unlink()
    except FileNotFoundError:
        pass


def held(r):
    """An alert of a session that a sub-agent's window holds up (SimpleTerm if/session-alerts-hook#sub): a question
    with nothing of a request in it."""
    p = r.get("plain_json") or {}
    return r["body"]["ev"] == "question" and not (p.get("req") or p.get("sub") or p.get("msg"))


def ingests(s, ev=None, ctl=None):
    recs = [r for r in (ctl("/_ctl/records")["records"] if ctl else s.records()) if r["path"] == "/v1/ingest"]
    return [r for r in recs if ev is None or (r.get("body") or {}).get("ev") == ev]


def seqs(out):
    j = decision_json(out) or {}
    return j.get("terminalSequence", "")


USAGE_OSC_CLAUDE = "\x1b]9;simpleterm:usage v=1 agent=claude-code ctx=5310 win=1000000 src=transcript est=1\x07"


def t_usage_claude(s):
    """Context from the transcript: OSC 9 on the terminal, `usage` to the tunnel (#342)."""
    s.setup([(LINK_A, {"push": "disabled", "kind": "tunnel"})])
    tr = write(s.tmp / "claude" / "t1.jsonl", "\n".join([
        claude_user_line(), claude_line(inp=1, cr=1, model="claude-opus-5-5"), claude_line(),
        claude_line(model="claude-opus-5-5", inp=3, side=True), claude_line(model="<synthetic>", inp=0, cr=0, e5=0, e1=0),
        claude_user_line()]) + "\n")
    stop = {"session_id": "u-claude", "transcript_path": str(tr), "cwd": "/w/app", "hook_event_name": "Stop",
            "last_assistant_message": "Done."}
    rc, out, err, el = s.run("claude", json.dumps(stop), {"SIMPLETERM": "1"})
    s.check("usage claude: done + usage sequences in one terminalSequence",
            seqs(out) == "\x1b]9;simpleterm:state=done\x07" + USAGE_OSC_CLAUDE, repr(out))
    rec = wait_for(lambda: ingests(s, "usage"), 20)
    p = rec[0].get("plain_json", {}) if rec else {}
    s.check("usage claude: usage event to the tunnel",
            p.get("ctx") == {"used": 5310, "win": 1000000, "src": "transcript", "est": True} and p.get("lims") == []
            and p.get("app") == "claude-code" and p.get("cwd") == "app" and "msg" not in p, str(p))
    s.check("usage claude: plaintext field order", rec and rec[0]["plain"].startswith(
        '{"v":1,"rid":"%s","ev":"usage","app":"claude-code","host":"dev-box","cwd":"app","ctx":{' % p.get("rid")),
        rec[0]["plain"] if rec else "")
    # The done and the usage go out from separate background sends (on Windows separate processes).
    wait_for(lambda: len(ingests(s)) >= 2, 20)
    s.check("usage claude: own rid", rec and len({r["body"]["rid"] for r in ingests(s)}) == 2, str(ingests(s))[:300])
    # Unchanged: nothing more (no sequence, no event).
    s.ctl("/_ctl/reset", {})
    rc, out, err, el = s.run("claude", json.dumps(stop), {"SIMPLETERM": "1"})
    s.settle("the Stop hook's sends")
    s.check("usage claude: unchanged usage is not repeated",
            seqs(out) == "\x1b]9;simpleterm:state=done\x07" and not ingests(s, "usage"), repr(out))
    # A compaction after the last response: its postTokens.
    with open(tr, "a", newline="") as f:
        f.write(COMPACT_LINE + "\n")
    s.ctl("/_ctl/reset", {})
    rc, out, err, el = s.run("claude", json.dumps(dict(stop, hook_event_name="PostCompact", trigger="auto")), {"SIMPLETERM": "1"})
    s.check("usage claude: PostCompact uses postTokens",
            seqs(out) == "\x1b]9;simpleterm:usage v=1 agent=claude-code ctx=42000 win=1000000 src=transcript est=1\x07", repr(out))
    # SessionStart (resume) and PostModelSwitch report context_tokens themselves.
    rc, out, err, el = s.run("claude", json.dumps({"session_id": "u-claude", "hook_event_name": "PostModelSwitch",
                                                   "transcript_path": str(tr), "to_model": "claude-sonnet-4-6",
                                                   "context_tokens": 51000, "source": "command"}), {"SIMPLETERM": "1"})
    s.check("usage claude: PostModelSwitch context_tokens + new model window",
            seqs(out) == "\x1b]9;simpleterm:usage v=1 agent=claude-code ctx=51000 win=200000 src=hook est=1\x07", repr(out))
    rc, out, err, el = s.run("claude", json.dumps({"session_id": "u-claude", "hook_event_name": "PostModelSwitch",
                                                   "to_model": "claude-sonnet-4-6", "context_tokens": 52000}),
                             {"SIMPLETERM": "1", "CLAUDE_CODE_MAX_CONTEXT_TOKENS": "1000000"})
    s.check("usage claude: CLAUDE_CODE_MAX_CONTEXT_TOKENS is exact",
            seqs(out) == "\x1b]9;simpleterm:usage v=1 agent=claude-code ctx=52000 win=1000000 src=hook\x07", repr(out))
    rc, out, err, el = s.run("claude", json.dumps({"session_id": "u-claude", "hook_event_name": "SessionStart", "source": "resume",
                                                   "model": "claude-opus-4-6[1m]", "context_tokens": 54000}), {"SIMPLETERM": "1"})
    s.check("usage claude: a [1m] model is 1M, exact",
            seqs(out) == "\x1b]9;simpleterm:usage v=1 agent=claude-code ctx=54000 win=1000000 src=hook\x07", repr(out))
    rc, out, err, el = s.run("claude", json.dumps({"session_id": "u-claude", "hook_event_name": "PostModelSwitch",
                                                   "to_model": "claude-opus-5-5", "context_tokens": 53000}),
                             {"SIMPLETERM": "1", "CLAUDE_CODE_DISABLE_1M_CONTEXT": "1"})
    s.check("usage claude: CLAUDE_CODE_DISABLE_1M_CONTEXT=1 is 200K",
            "ctx=53000 win=200000 src=hook\x07" in seqs(out), repr(out))
    # Rate limit reached (StopFailure rate_limit). A session of its own: the cases above set
    # environment variables per hook, which one real session does not.
    s.ctl("/_ctl/reset", {})
    rc, out, err, el = s.run("claude", json.dumps({"session_id": "u-claude-rl", "transcript_path": str(tr), "hook_event_name": "StopFailure",
                                                   "error": "rate_limit", "last_assistant_message": "API Error"}), {"SIMPLETERM": "1"})
    s.check("usage claude: StopFailure rate_limit -> lim=reached",
            seqs(out) == "\x1b]9;simpleterm:state=error\x07"
                          "\x1b]9;simpleterm:usage v=1 agent=claude-code ctx=42000 win=1000000"
                          " src=transcript est=1 lim=reached\x07", repr(out))
    # Earlier cases' background sends may still land here: pick the event by content.
    rec = wait_for(lambda: [r for r in ingests(s, "usage") if {"id": "reached"} in (r.get("plain_json") or {}).get("lims", [])], 20)
    s.check("usage claude: reached in the event", rec and rec[0]["plain_json"].get("lims") == [{"id": "reached"}]
            and rec[0]["plain_json"]["ctx"].get("used") == 42000, str(ingests(s, "usage"))[:300])
    # No SimpleTerm session: no sequence, the link still gets it.
    s.ctl("/_ctl/reset", {})
    rc, out, err, el = s.run("claude", json.dumps({"session_id": "u-c2", "transcript_path": str(tr), "hook_event_name": "Stop",
                                                   "last_assistant_message": "ok"}))
    s.check("usage claude: no output without SIMPLETERM", out == "", out)
    s.check("usage claude: the tunnel gets it without SIMPLETERM", wait_for(lambda: ingests(s, "usage"), 20))
    # usage=0 turns it off.
    s.setup([(LINK_A, {"push": "disabled", "kind": "tunnel"})], conf={"usage": 0})
    rc, out, err, el = s.run("claude", json.dumps(dict(stop, session_id="u-off")), {"SIMPLETERM": "1"})
    s.settle("the Stop hook's sends")
    # (An earlier session's background send can still land here: this session's are counted.)
    s.check("usage claude: usage=0 sends nothing", seqs(out) == "\x1b]9;simpleterm:state=done\x07"
            and not [r for r in ingests(s, "usage") if (r.get("plain_json") or {}).get("sid") in ("u-off", None)],
            out + str([(r.get("plain_json") or {}).get("sid") for r in ingests(s, "usage")]))


def t_usage_window(s):
    """A session keeps the window it showed; a guess below the context in use becomes 1M (#342)."""
    s.setup([(LINK_A, {"push": "disabled", "kind": "tunnel"})])
    big = write(s.tmp / "claude" / "w46.jsonl", claude_line(model="claude-sonnet-4-6", inp=10, cr=300000, e5=0, e1=0) + "\n")
    small = write(s.tmp / "claude" / "w46s.jsonl", claude_line(model="claude-sonnet-4-6", inp=10, cr=100000, e5=0, e1=0) + "\n")
    compacted = write(s.tmp / "claude" / "w46c.jsonl", big.read_text() + COMPACT_LINE + "\n")

    def osc(sid, event, path=None, env=None, **kw):
        j = dict({"session_id": sid, "hook_event_name": event}, **kw)
        if path:
            j["transcript_path"] = str(path)
        rc, out, err, el = s.run("claude", json.dumps(j), dict({"SIMPLETERM": "1"}, **(env or {})))
        q = seqs(out)
        return q[q.find("simpleterm:usage"):].rstrip("\x07")

    U = "simpleterm:usage v=1 agent=claude-code "
    # A [1m] session: SessionStart names the model, the transcript does not.
    got = osc("w1", "SessionStart", source="resume", model="claude-sonnet-4-6[1m]", context_tokens=54000)
    s.check("usage window: SessionStart [1m] is 1M, exact", got == U + "ctx=54000 win=1000000 src=hook", got)
    got = osc("w1", "Stop", big, last_assistant_message="ok")
    s.check("usage window: the same session keeps 1M past 200K", got == U + "ctx=300010 win=1000000 src=transcript", got)
    got = osc("w1", "PostCompact", compacted)
    s.check("usage window: and below 200K again (no flip to 200K)", got == U + "ctx=42000 win=1000000 src=transcript", got)
    # No SessionStart seen: a guess of 200K under 300K of context is wrong.
    got = osc("w2", "Stop", big, last_assistant_message="ok")
    s.check("usage window: a guess below the context becomes 1M", got == U + "ctx=300010 win=1000000 src=transcript est=1", got)
    got = osc("w2", "PostCompact", compacted)
    s.check("usage window: the corrected guess stays", got == U + "ctx=42000 win=1000000 src=transcript est=1", got)
    # A model switch starts over.
    got = osc("w1", "PostModelSwitch", to_model="claude-sonnet-4-6", context_tokens=51000)
    s.check("usage window: PostModelSwitch drops what the session knew", got == U + "ctx=51000 win=200000 src=hook est=1", got)
    got = osc("w1", "Stop", small, last_assistant_message="ok")
    s.check("usage window: no old 1M after the switch", got == U + "ctx=100010 win=200000 src=transcript est=1", got)
    # CLAUDE_CODE_MAX_CONTEXT_TOKENS with a leading zero is still a JSON number.
    s.ctl("/_ctl/reset", {})
    got = osc("w4", "PostModelSwitch", env={"CLAUDE_CODE_MAX_CONTEXT_TOKENS": "0200000"}, to_model="claude-opus-5-5", context_tokens=52000)
    # w4's own: a background send of a run before may land after the reset.
    rec = wait_for(lambda: [r for r in ingests(s, "usage") if (r.get("plain_json") or {}).get("sid") == "w4"], 20)
    p = rec[0].get("plain_json") if rec else None
    s.check("usage window: a leading zero in CLAUDE_CODE_MAX_CONTEXT_TOKENS is dropped",
            got == U + "ctx=52000 win=200000 src=hook" and isinstance(p, dict) and p["ctx"].get("win") == 200000,
            "%s %s" % (got, rec[0].get("plain") if rec else None))


def t_usage_claude_big(s):
    """Only the transcript's end is read; the record can be up to 2 MiB from the end."""
    s.setup([], conf={})
    near = write(s.tmp / "claude" / "near.jsonl", claude_user_line(3 << 20) + "\n" + claude_line(inp=7) + "\n" + claude_user_line() + "\n")
    far = write(s.tmp / "claude" / "far.jsonl", claude_line(inp=8) + "\n" + claude_user_line(1 << 20) + "\n")
    gone = write(s.tmp / "claude" / "gone.jsonl", claude_line(inp=9) + "\n" + claude_user_line(3 << 20) + "\n")
    for name, path, want in (("near", near, "ctx=5307 "), ("1 MiB back", far, "ctx=5308 "), ("beyond 2 MiB", gone, None)):
        rc, out, err, el = s.run("claude", json.dumps({"session_id": "big-" + name.split()[0], "transcript_path": str(path),
                                                       "hook_event_name": "PostCompact"}), {"SIMPLETERM": "1"})
        if want:
            s.check("usage big: %s" % name, want in seqs(out), repr(out)[:200])
        else:
            s.check("usage big: %s gives nothing" % name, out == "", repr(out)[:200])
        s.check("usage big: %s quick" % name, el < 3, "%.2fs" % el)


def big_tool_line(kib, model="claude-opus-5-5", side=False, inp=10, decoy=False):
    """An assistant line of about `kib` KiB: a tool input dense with escapes (an Edit of code),
    in message.content and again in wireToolInputs, as Claude Code 2.1.312 writes it."""
    unit = 'x = "a\\\\b";\n'
    tool = {"file_path": "/w/a.py", "old_string": "x", "new_string": ""}
    if decoy:  # a tool input with a "usage" key of its own, before and after the real one
        tool["usage"] = {"input_tokens": 999999, "output_tokens": 1}

    def line(text):
        t = dict(tool, new_string=text)
        return json.dumps({
            "parentUuid": "p", "isSidechain": side,
            "message": {"model": model, "id": "m", "type": "message", "role": "assistant",
                        "content": [{"type": "tool_use", "id": "t1", "name": "Edit", "input": t}],
                        "stop_reason": "tool_use", "stop_sequence": None,
                        "usage": {"input_tokens": inp, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 5000,
                                  "cache_creation": {"ephemeral_5m_input_tokens": 100, "ephemeral_1h_input_tokens": 200},
                                  "output_tokens": 50, "iterations": [{"input_tokens": 77, "output_tokens": 1}]}},
            "wireToolInputs": {"t1": t}, "requestId": "r", "type": "assistant", "uuid": "a", "timestamp": "t",
        }, separators=(",", ":"))
    per = 2 * (len(json.dumps(unit)) - 2)
    return line(unit * max(0, (kib * 1024 - len(line(""))) // per + 1))


def t_usage_claude_huge(s):
    """A very long transcript line (a large Edit) is read in linear time, with the same result (#342)."""
    s.setup([], conf={})

    def ctx_of(name, lines):
        tr = write(s.tmp / "claude" / ("huge-%s.jsonl" % name), "\n".join([claude_user_line()] + lines) + "\n")
        rc, out, err, el = s.run("claude", json.dumps({"session_id": "huge-" + name, "transcript_path": str(tr),
                                                       "hook_event_name": "PostCompact"}), {"SIMPLETERM": "1"})
        q = seqs(out)
        return q[q.find("ctx="):q.find(" src=")], el

    got, el = ctx_of("1m", [big_tool_line(1024)])
    s.check("usage huge: a 1 MiB line is read quickly", got == "ctx=5310 win=1000000" and el < 5, "%r %.2fs" % (got, el))
    got, el = ctx_of("side", [big_tool_line(100, inp=20), big_tool_line(100, inp=3, side=True),
                              big_tool_line(100, model="<synthetic>", inp=0)])
    s.check("usage huge: sidechain and synthetic lines are skipped", got == "ctx=5320 win=1000000", got)
    got, el = ctx_of("decoy", [big_tool_line(100, decoy=True)])
    s.check("usage huge: a tool input's own \"usage\" key is not the response's", got == "ctx=5310 win=1000000", got)
    got, el = ctx_of("compact", [big_tool_line(100), COMPACT_LINE])
    s.check("usage huge: a compaction after it gives postTokens", got == "ctx=42000 win=1000000", got)


def t_usage_relay_policy(s):
    """Usage goes to tunnel links only (the relay does not push it); PostToolUse looks every 20 s."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {"push": "disabled"}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
        tr = write(s.tmp / "claude" / "pol.jsonl", claude_line() + "\n")
        base = {"session_id": "pol", "transcript_path": str(tr), "cwd": "/w/x"}
        s.run("claude", json.dumps(dict(base, hook_event_name="PostToolUse", tool_name="Bash", tool_input={"command": "ls"})))
        s.check("usage policy: mid-turn update reaches the tunnel", wait_for(lambda: ingests(s, "usage", tctl), 20))
        with open(tr, "a", newline="") as f:
            f.write(claude_line(inp=20) + "\n")
        s.run("claude", json.dumps(dict(base, hook_event_name="PostToolUse", tool_name="Bash", tool_input={"command": "ls"})))
        s.settle("the PostToolUse hook's sends")
        s.check("usage policy: PostToolUse at most every 20 s", len(ingests(s, "usage", tctl)) == 1, str(len(ingests(s, "usage", tctl))))
        s.run("claude", json.dumps(dict(base, hook_event_name="Stop", last_assistant_message="ok")))
        s.check("usage policy: turn end reaches the tunnel (changed)", wait_for(lambda: len(ingests(s, "usage", tctl)) == 2, 20))
        got = (ingests(s, "usage", tctl)[-1].get("plain_json") or {}).get("ctx", {}) if ingests(s, "usage", tctl) else {}
        s.check("usage policy: the turn's last value", got.get("used") == 5320, str(got))
        s.check("usage policy: the relay gets done", wait_for(lambda: ingests(s, "done"), 20))
        s.settle("the Stop hook's sends")
        s.check("usage policy: the relay gets no usage at all", not ingests(s, "usage"), str(ingests(s, "usage"))[:200])
    finally:
        tun.terminate()
        tun.wait(5)


def relink(s, link, url):
    """Points an existing link file at another address (the app reconnected on a new port)."""
    f = s.home / ".simpleterm" / "links" / (link["id"] + ".conf")
    f.write_text("".join("relay=%s\n" % url if l.startswith("relay=") else l for l in f.read_text().splitlines(True)))


def t_usage_delivery(s):
    """A usage report counts as sent only once SimpleTerm got it: unchanged values go again until then."""
    probe = __import__("socket").socket()
    probe.bind(("127.0.0.1", 0))
    closed = probe.getsockname()[1]
    probe.close()
    ro = write(s.tmp / "codex" / "rollout-dl.jsonl", codex_token_line(total=15159) + "\n")
    stop = json.dumps({"session_id": "dl", "turn_id": "t", "transcript_path": str(ro), "cwd": "/w/repo", "hook_event_name": "Stop",
                       "last_assistant_message": "Done."})
    s.setup([(LINK_T, {"kind": "tunnel", "relay_url": "http://127.0.0.1:%d" % closed})])
    s.run("codex", stop)
    wait_for(lambda: "ingest ev=usage" in s.log_text(), 10)
    tun, tctl = s.spawn_mock()
    try:
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
        relink(s, LINK_T, tctl.url)
        s.run("codex", stop)
        s.check("usage delivery: unchanged usage goes again once the tunnel is back",
                wait_for(lambda: ingests(s, "usage", tctl), 20), s.log_text()[-300:])
        s.settle("the send that got there")  # (it counts as sent once the answer is in, not when the mock has it)
        n = len(ingests(s, "usage", tctl))
        s.run("codex", stop)
        s.settle("the Stop hook's sends")
        s.check("usage delivery: and not again after it got there", len(ingests(s, "usage", tctl)) == n,
                str(len(ingests(s, "usage", tctl))))
    finally:
        tun.terminate()
        tun.wait(5)
    # Claude Code outside SimpleTerm with only a relay link: nothing shows it, so a later
    # SimpleTerm session still gets the same value on its terminal.
    s.setup([(LINK_A, {"push": "disabled"})])
    tr = write(s.tmp / "claude" / "dl.jsonl", claude_line() + "\n")
    stop = json.dumps({"session_id": "dl-c", "transcript_path": str(tr), "hook_event_name": "Stop", "last_assistant_message": "ok"})
    s.run("claude", stop)
    rc, out, err, el = s.run("claude", stop, {"SIMPLETERM": "1"})
    s.check("usage delivery: shown on the terminal although unchanged since a run outside SimpleTerm",
            USAGE_OSC_CLAUDE in seqs(out), repr(out))


def t_usage_codex(s):
    s.setup([(LINK_A, {"push": "disabled", "kind": "tunnel"})])
    ro = write(s.tmp / "codex" / "rollout.jsonl", "\n".join([
        codex_token_line(total=9000), codex_token_line(total=15159), codex_token_line(total=None, rl=False)]) + "\n")
    inp = {"session_id": "cx", "turn_id": "t", "transcript_path": str(ro), "cwd": "/w/repo", "hook_event_name": "Stop",
           "model": "gpt-5.5", "permission_mode": "default", "stop_hook_active": False, "last_assistant_message": "Done."}
    rc, out, err, el = s.run("codex", json.dumps(inp), {"SIMPLETERM": "1"})
    s.check("usage codex: nothing on stdout (schema)", out == "", out)
    rec = wait_for(lambda: ingests(s, "usage"), 20)
    p = rec[0].get("plain_json", {}) if rec else {}
    s.check("usage codex: rollout context, window, baseline",
            p.get("ctx") == {"used": 15159, "win": 258400, "baseline": 12000, "src": "rollout"} and p.get("app") == "codex", str(p))
    # SimpleTerm if/usage-report#v2-fields: the rollout is a file source; at is the token_count record's time.
    s.check("usage codex: limits and plan", p.get("lims") == [
        {"id": "codex.primary", "pct": 4.0, "win_min": 300, "resets_at": 1795746291, "src": "file", "at": 1793667723},
        {"id": "codex.secondary", "pct": 12.5, "win_min": 10080, "resets_at": 1796000000, "src": "file", "at": 1793667723}]
            and p.get("plan") == "plus", str(p))
    s.check("usage codex: done still sent", wait_for(lambda: ingests(s, "done"), 20))
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {"push": "disabled"}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
        write(ro, codex_token_line(total=16000, reached="primary") + "\n")
        s.run("codex", json.dumps(dict(inp, hook_event_name="SessionStart", source="resume")))
        rec = wait_for(lambda: ingests(s, "usage", tctl), 20)
        p = rec[0].get("plain_json", {}) if rec else {}
        s.check("usage codex: SessionStart to the tunnel, reached",
                p.get("ctx", {}).get("used") == 16000 and {"id": "reached"} in p.get("lims", []), str(p))
        s.check("usage codex: SessionStart not to the relay", not ingests(s, "usage"))
    finally:
        tun.terminate()
        tun.wait(5)
    s.ctl("/_ctl/reset", {})
    s.run("codex", json.dumps(dict(inp, transcript_path=None, session_id="cx2")))
    wait_for(lambda: ingests(s, "done"), 20)
    s.settle("the Stop hook's sends")
    s.check("usage codex: null transcript_path -> no usage", not ingests(s, "usage") and ingests(s, "done"))


CODEX_HOOKS = ROOT / "plugins" / "codex" / "simpleterm" / "hooks" / "hooks.json"


# The fields of an agent session: a script's event (notify, ask, the doctor's test) carries none (SimpleTerm if/event-v2#script).
AGENT_FIELDS = ("sid", "tid", "sub", "turn", "st", "alerts", "alerts_skipped", "av", "avs", "mdl", "eff", "pm", "cfg", "bg")


def same_dir(got, want):
    """Whether the plaintext's dir names folder want (its real path: macOS's /var is /private/var)."""
    return isinstance(got, str) and os.path.normcase(os.path.realpath(got)) == os.path.normcase(os.path.realpath(str(want)))


def notify_pty(s, args, extra=None):
    """Runs `simpleterm notify` (the program under its other name) on a terminal; returns (exit code, terminal output)."""
    env = s.env(extra)
    pid, fd = pty.fork()
    if pid > 0:
        # (Its own session: reaped with the case.)
        track(pid, s)
    if pid == 0:
        try:
            os.chdir(str(s.tmp))
            os.execve(str(BIN), ["simpleterm"] + list(args), env)
        finally:
            os._exit(127)
    out = b""
    end = time.time() + 15
    while time.time() < end:
        r, _, _ = select.select([fd], [], [], 0.2)
        if r:
            try:
                chunk = os.read(fd, 4096)
            except OSError:
                break
            if not chunk:
                break
            out += chunk
        else:
            done, status = os.waitpid(pid, os.WNOHANG)
            if done:
                break
    try:
        _, status = os.waitpid(pid, 0)
    except ChildProcessError:
        status = 0
    os.close(fd)
    return os.waitstatus_to_exitcode(status), out


def t_notify_no_tty(s):
    """`simpleterm notify` with SIMPLETERM=1 and no controlling terminal still sends its event ."""
    s.setup([(LINK_A, {"push": "disabled"})])
    p = s.proc_run([str(BIN), "notify", "no tty title", "body"], capture_output=True,
                       env=s.env({"SIMPLETERM": "1"}), cwd=str(s.tmp), timeout=30, start_new_session=True, stdin=subprocess.DEVNULL)
    rec = wait_for(lambda: ingests(s, "notify"), 20)
    s.check("notify without a terminal: exit 0 and the event is sent", p.returncode == 0 and rec and rec[0]["plain_json"].get("title") == "no tty title",
            "%s %s %s" % (p.returncode, p.stderr[-200:], str(ingests(s))[:200]))


def t_notify(s):
    """`simpleterm notify`: OSC 777 on a SimpleTerm terminal, `notify` to every link."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {"push": "disabled"}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
        rc, tty = notify_pty(s, ["notify", "Build done", "exit 0; 한글 \x1b]0;x\x07"], {"SIMPLETERM": "1"})
        s.check("notify: exit 0", rc == 0, str(rc))
        s.check("notify: OSC 777 on the terminal, control characters removed, `;` as `,`",
                b"\x1b]777;notify;Build done;exit 0, \xed\x95\x9c\xea\xb8\x80 ]0,x\x07" in tty, repr(tty))
        rec = wait_for(lambda: ingests(s, "notify"), 20)
        p = rec[0].get("plain_json", {}) if rec else {}
        s.check("notify: relay event", p.get("app") == "script" and p.get("title") == "Build done"
                and p.get("msg") == "exit 0, 한글 ]0,x" and p.get("host") == "dev-box", str(p))
        # wire.Build makes it as every event (SimpleTerm if/event-v2#script): the v1 fields in their order, then the v2
        # fields, ts last. The relay gets no field only a tunnel reads (dir, msock, tab, tms).
        s.check("notify: plaintext order (the v1 fields as they were, then fmt and pv, ts last)", rec and rec[0]["plain"] ==
                '{"v":1,"rid":"%s","ev":"notify","app":"script","host":"dev-box","cwd":"%s","title":"Build done","msg":"exit 0, 한글 ]0,x",'
                '"fmt":2,"pv":"%s","ts":%s}' % (p.get("rid"), s.tmp.name, engine_version(), p.get("ts")), rec[0]["plain"] if rec else "")
        trec = wait_for(lambda: ingests(s, "notify", tctl), 20)
        tp = (trec[0].get("plain_json") or {}) if trec else {}
        s.check("notify: tunnel event, with where it ran (dir, tab and tms after the v1 fields, ts last)",
                list(tp) == ["v", "rid", "ev", "app", "host", "cwd", "title", "msg", "fmt", "pv", "dir", "tab", "tms", "ts"]
                and same_dir(tp.get("dir"), s.tmp) and tp.get("tab") == {"st": "c", "why": "refused"} and tp.get("msg") == p.get("msg"),
                str(tp)[:500])
        # Run in a tmux or a herdr pane: the relay carries mux, pane and msess, the tunnel msock and its tab too; never a field of an
        # agent session.
        for name, env, want_r, want_t in (
                ("tmux", {"TMUX": "/tmp/tmux-1000/default,4242,0", "TMUX_PANE": "%7"}, {"mux": "tmux", "pane": "%7"},
                 {"mux": "tmux", "pane": "%7", "msock": "/tmp/tmux-1000/default", "tab": {"st": "c", "why": "mux"}}),
                ("herdr", {"HERDR_ENV": "1", "HERDR_PANE_ID": "w3:p152", "HERDR_SESSION": "main"}, {"mux": "herdr", "pane": "w3:p152", "msess": "main"},
                 {"mux": "herdr", "pane": "w3:p152", "msess": "main", "tab": {"st": "c", "why": "mux"}})):
            rc, tty = notify_pty(s, ["notify", "in " + name, "where"], env)
            mine = lambda recs: [r.get("plain_json") or {} for r in recs if (r.get("plain_json") or {}).get("title") == "in " + name]
            pr = (wait_for(lambda: mine(ingests(s, "notify")), 20) or [{}])[0]
            pt = (wait_for(lambda: mine(ingests(s, "notify", tctl)), 20) or [{}])[0]
            place = ("mux", "pane", "msess", "msock", "tab")
            s.check("notify in %s: the relay names the pane, the tunnel the pane, its socket and the tab" % name,
                    {k: pr[k] for k in place if k in pr} == want_r and not [k for k in ("dir", "tms") if k in pr]
                    and {k: pt[k] for k in place if k in pt} == want_t and same_dir(pt.get("dir"), s.tmp) and isinstance(pt.get("tms"), int)
                    and not [k for k in AGENT_FIELDS if k in pr or k in pt], str((pr, pt))[:700])
        s.ctl("/_ctl/reset", {})
        # The terminal and the event get the same text (the app tells two copies of one
        # notification from two notifications by it): whitespace runs, line breaks included,
        # become one space; other control characters (C0, DEL, C1: U+009C is ST, U+009B CSI)
        # and invalid UTF-8 go; `;` (OSC 777's field separator) becomes `,`; leading and
        # trailing spaces go; title 64 and body 200 characters (256 and 800 bytes).
        for n, (title, body, want_t, want_b) in enumerate((
                ("Tests\nfinished", "line one\nline  two\r\n\tlast  ", "Tests finished", "line one line two last"),
                ("  pad  ", " a \x01 b ", "pad", "a b"),
                ("T" * 70, "x" * 250, "T" * 64, "x" * 200),
                ('"' * 100, "\\" * 300, '"' * 64, "\\" * 200),
                ("한" * 70, "😀" * 201, "한" * 64, "😀" * 200),
                ("C1", "a\u009cb\u009b2Jc\u0085d\u2028e\u2029f", "C1", "ab2Jc d e f"),
                (b"bad", b"ok \xff\xc3( \xe2\x82 end", "bad", "ok ( end"),
                ("a;b", "c;d; e", "a,b", "c,d, e"))):
            s.ctl("/_ctl/reset", {})
            rc, tty = notify_pty(s, ["notify", title, body], {"SIMPLETERM": "1"})
            i = tty.find(b"\x1b]777;notify;")
            osc = tty[i + 13:tty.find(b"\x07", i)] if i >= 0 else b""
            screen = osc.split(b";", 1) + [b""]
            rec = wait_for(lambda: ingests(s, "notify"), 20)
            ev = rec[0].get("plain_json") or {} if rec else {}
            got = (screen[0].decode("utf-8", "replace"), screen[1].decode("utf-8", "replace"), ev.get("title"), ev.get("msg"))
            s.check("notify: case %d, the same normalized text on the terminal and in the event" % n,
                    got == (want_t, want_b, want_t, want_b), repr(got)[:300])
        s.ctl("/_ctl/reset", {})
        rc, tty = notify_pty(s, ["notify", "   ", "\n\t "], {"SIMPLETERM": "1"})
        s.settle("simpleterm notify's background work")
        s.check("notify: only whitespace sends nothing", rc == 0 and b"\x1b]777" not in tty and not ingests(s, "notify"),
                repr(tty))
        s.ctl("/_ctl/reset", {})
        rc, tty = notify_pty(s, ["notify", "Only title"])
        s.check("notify: no sequence outside SimpleTerm", b"\x1b]777" not in tty, repr(tty))
        s.check("notify: still sent to links", wait_for(lambda: ingests(s, "notify"), 20))
        rc, tty = notify_pty(s, ["notify"])
        s.check("notify: usage error without a title", rc == 2 and b"usage: simpleterm notify" in tty, repr(tty))
        rc, tty = notify_pty(s, ["bogus"])
        s.check("notify: unknown command", rc == 2, str(rc))
        shutil.rmtree(s.home / ".simpleterm" / "links")
        rc, tty = notify_pty(s, ["notify", "x"])
        s.check("notify: nothing to send says so", rc == 0 and b"nothing sent" in tty, repr(tty))
    finally:
        tun.terminate()
        tun.wait(5)


def agy_input(tool="run_command", args=None, extra=None):
    j = {"conversationId": "conv-1", "workspacePaths": ["/w/agyproj"], "transcriptPath": "/x/transcript.jsonl",
         "artifactDirectoryPath": "/x/art", "modelName": "gemini-3-pro", "stepIdx": 3,
         "toolCall": {"name": tool, "args": args if args is not None else
                      {"CommandLine": "npm test", "Cwd": "/w/agyproj", "WaitMsBeforeAsync": 5000}}}
    j.update(extra or {})
    return json.dumps(j)


def agy_stop(**kw):
    j = {"conversationId": "conv-1", "workspacePaths": ["/w/agyproj"], "transcriptPath": "/x/t.jsonl", "modelName": "m",
         "executionNum": 2, "terminationReason": "NO_TOOL_CALL", "fullyIdle": True}
    j.update(kw)
    return json.dumps({k: v for k, v in j.items() if v is not None})


COPILOT_HOOKS = ROOT / "plugins" / "copilot" / "simpleterm.json"


TTY_PY = (
    # Makes the pty slave argv[1] this session's controlling terminal (the hook's /dev/tty), then runs argv[2:].
    "import fcntl, os, sys, termios\n"
    "fd = os.open(sys.argv[1], os.O_RDWR)\n"
    "try:\n"
    "    fcntl.ioctl(fd, termios.TIOCSCTTY, 0)\n"
    "except OSError:\n"
    "    pass\n"
    "os.close(fd)\n"
    "os.execv(sys.argv[2], sys.argv[2:])\n"
)


def on_tty(s, agent, stdin, extra, args=(), hold=None):
    """Runs the hook with a pty as its controlling terminal, as Copilot CLI runs its hooks (in the shell's
    session). Returns (stdout, bytes the hook wrote to the terminal). With `hold`,
    the input is held back until hold(read, process) returns: read() gives the terminal's bytes so far.
    The master is read the whole time the hook lives, and the slave stays open here: a session leader whose terminal
    has unread output does not finish exiting on macOS (it stays `?Es`, measured), and a pty whose slave is closed
    loses what is written to it."""
    master, slave = os.openpty()
    got = bytearray()
    lock = threading.Lock()
    stop = threading.Event()

    def drain(wait):
        while select.select([master], [], [], wait)[0]:
            try:
                b = os.read(master, 4096)
            except OSError:
                return
            if not b:
                return
            with lock:
                got.extend(b)

    def pump():
        while not stop.is_set():
            drain(0.05)
            time.sleep(0.02)

    def read():
        with lock:
            return bytes(got)
    th = threading.Thread(target=pump, daemon=True)
    th.start()
    try:
        cmd = [sys.executable, "-I", "-c", TTY_PY, os.ttyname(slave)] + list(s.argv) + [agent] + list(args)
        p = s.popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=s.env(extra), cwd=str(s.tmp))
        if hold:
            hold(read, p)
        try:
            out, _ = p.communicate(stdin.encode(), timeout=60)
        except subprocess.TimeoutExpired:
            p.kill()
            try:
                p.communicate(timeout=10)
            except subprocess.TimeoutExpired:
                pass
            s.check("on a terminal: %s %s ends within 60 s" % (agent, " ".join(args)), False, "env %s; tty %r" % (extra, read()))
            return "", read()
        stop.set()
        th.join(2)
        drain(0.2)
        return out.decode("utf-8", "replace"), read()
    finally:
        stop.set()
        th.join(2)
        os.close(slave)
        os.close(master)


def t_copilot_session_end(s):
    """Copilot CLI writes no OSC 7501 `clear` when it ends (1.0.109); on sessionEnd the hook writes exactly
    ESC ] 7501 ; state=clear BEL to /dev/tty, once and before anything else (the record, the relay send), only with
    SIMPLETERM=1, TMUX, STY and HERDR_ENV all empty and a terminal; else nothing and no log line (SimpleTerm
    if/hook-events#session-end, #vectors). No other agent's end writes it."""
    clear = bytes.fromhex("1b5d373530313b73746174653d636c65617207")
    tun, tctl = s.spawn_mock()
    try:
        session_end_cases(s, tctl, clear)
    finally:
        tun.terminate()
        tun.wait(5)


def session_end_cases(s, tctl, clear):
    s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
    tctl("/_ctl/reset", {})
    tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
    base = {"sessionId": "cse-1", "timestamp": 1793635914148, "cwd": "/w/proj", "reason": "user_exit"}
    env = {"SIMPLETERM": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.109"}
    s.run("copilot", json.dumps(dict(base, source="new", initialPrompt="")), env, args=("sessionStart",))
    s.settle("the sessionStart hook's background work")
    ended = lambda: list((s.home / ".simpleterm" / "sessions").glob("*/*.ended"))
    states = lambda: [r["plain_json"].get("st") for r in ingests(s, "state", ctl=tctl)]
    sent0 = len(ingests(s, ctl=tctl))
    seen = {}

    def first(read, p):
        # The clear is on the terminal while the hook still waits for its input: nothing else came first.
        seen["tty"] = wait_for(read, 10)
        seen["running"] = p.poll() is None
        seen["ended"] = ended()
        seen["sent"] = len(ingests(s, ctl=tctl)) - sent0
    out, tty = on_tty(s, "copilot", json.dumps(base), env, ("sessionEnd",), hold=first)
    s.check("session end: the bytes, once", tty == clear, repr(tty))
    s.check("session end: before anything else (the input not read yet, no record, no send)",
            seen.get("tty") == clear and seen.get("running") and seen.get("ended") == [] and seen.get("sent") == 0, str(seen))
    st = wait_for(lambda: "ended" in states() and states(), 10)
    s.check("session end: then the record and the tunnel send", ended() != [] and "ended" in (st or []), "%s %s" % (ended(), st))
    s.check("session end: nothing on stdout", out == "", out)
    s.settle("the sessionEnd hook's background work")

    log0 = s.log_text()
    for label, extra in (("SIMPLETERM unset", {"SIMPLETERM": ""}), ("TMUX set", {"TMUX": "/tmp/tmux-1/default,1,0"}),
                         ("STY set", {"STY": "123.pts-1.host"}), ("HERDR_ENV=1", {"HERDR_ENV": "1"})):
        out, tty = on_tty(s, "copilot", json.dumps(dict(base, sessionId="cse-" + label[:4])), dict(env, **extra), ("sessionEnd",))
        s.check("session end: %s -> nothing on the terminal" % label, tty == b"", repr(tty))
    _, out, _, _ = s.run("copilot", json.dumps(dict(base, sessionId="cse-notty")), env, args=("sessionEnd",))
    s.settle("the sessionEnd hooks' background work")
    new = s.log_text()[len(log0):]
    s.check("session end: no terminal -> nothing, no log line about it (the sends log as always)",
            out == "" and not re.search(r"tty|7501|clear", new), new[-300:])
    # Other events and other agents' ends write nothing, nor does a Claude Code hook in Copilot (COPILOT_CLI=1).
    _, tty = on_tty(s, "copilot", json.dumps(dict(base, stopReason="end_turn")), env, ("agentStop",))
    s.check("session end: Copilot agentStop -> nothing on the terminal", tty == b"", repr(tty))
    for agent, ev in (("claude", {"session_id": "cse-cc", "hook_event_name": "SessionEnd", "reason": "other"}),
                      ("codex", {"session_id": "cse-cx", "hook_event_name": "SessionEnd"}),
                      ("grok", {"sessionId": "cse-gk", "hook_event_name": "SessionEnd", "reason": "shutdown"})):
        _, tty = on_tty(s, agent, json.dumps(ev), env)
        s.check("session end: %s SessionEnd -> nothing on the terminal" % agent, tty == b"", repr(tty))
    _, tty = on_tty(s, "claude", json.dumps({"sessionId": "cse-cf", "hook_event_name": "SessionEnd", "reason": "user_exit"}),
                    dict(env, COPILOT_CLI="1"))
    s.check("session end: a Claude Code hook that Copilot runs does nothing (Copilot has its own)", tty == b"", repr(tty))
    s.settle("the hooks' background work")


def t_copilot(s):
    """GitHub Copilot CLI 1.0.105 (measured with a local model stub): errors Copilot retries are
    not alerts, the error that ends a session is; a subagent's own agentStop is not the session's
    done; a turn started by a background report is the task's."""
    if IS_WIN:
        return
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "disabled"})])
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="suppressed", unknown_error="unknown")}})
        env = {"COPILOT_CLI": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.105"}
        base = {"sessionId": "cop-1", "timestamp": 1793635914148, "cwd": "/w/proj"}
        err = dict(base, errorContext="model_call", recoverable=True, error={"message": "Failed native model HTTP request", "name": "Error"})
        for _ in range(3):
            s.run("copilot", json.dumps(err), env, args=("errorOccurred",))
        s.run("copilot", json.dumps(dict(base, errorContext="tool_execution", recoverable=False, error={"message": "exit 1", "name": "Error"})), env, args=("errorOccurred",))
        s.settle("the errorOccurred hooks' background work")
        s.check("copilot: retried and tool errors are no alerts", not ingests(s) and not ingests(s, ctl=tctl), str(ingests(s, ctl=tctl))[:200])
        s.run("copilot", json.dumps(dict(base, reason="error")), env, args=("sessionEnd",))
        e = wait_for(lambda: ingests(s, "error", ctl=tctl), 10)
        s.check("copilot: sessionEnd reason error -> one error with the last try's message",
                len(ingests(s, "error", ctl=tctl)) == 1 and e[0]["plain_json"].get("msg") == "Error: Failed native model HTTP request", str(e)[:300])
        st = [r["plain_json"].get("st") for r in ingests(s, "state", ctl=tctl)]
        s.check("copilot: and the state ended, under another rid", "ended" in st
                and len({r["body"]["rid"] for r in ingests(s, ctl=tctl)}) == len(ingests(s, ctl=tctl)), str(st))
        tctl("/_ctl/reset", {})
        s.ctl("/_ctl/reset", {})
        s.run("copilot", json.dumps(dict(base, stopReason="end_turn", agentId="ag-1", agentType="explore", parentAgentId="")), env, args=("agentStop",))
        st = wait_for(lambda: ingests(s, "state", ctl=tctl), 10)
        s.check("copilot: a subagent's agentStop -> sub_stop, no done", st and st[0]["plain_json"].get("st") == "sub_stop"
                and st[0]["plain_json"].get("sub") == {"id": "ag-1", "type": "explore"} and not ingests(s, "done", ctl=tctl), str(st)[:300])
        s.run("copilot", json.dumps(dict(base, prompt="<system_notification>Shell command \"bg sleep\" has completed.</system_notification>")), env, args=("userPromptSubmitted",))
        turn = (s.home / ".simpleterm" / "run" / "cop-1.turn").read_text().split("\n")[0]
        s.check("copilot: a system notification's turn is the task's", turn == "task", turn)
    finally:
        tun.terminate()
        tun.wait(5)


def t_copilot_schedules(s):
    """Copilot CLI /every, /loop and /after (experimental; measured on 1.0.109 with a local model stub,
    SimpleTerm if/hook-events-turn#turn-end): a scheduled prompt starts with `[Scheduled prompt #<id>]`;
    events.jsonl holds session.schedule_created and session.schedule_cancelled. A scheduled turn with a
    schedule left is a pause (state scheduled); with none left its done goes to the tunnels only."""
    if IS_WIN:
        return
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {})])
        al_all(s, ("copilot-cli", "cops-1"))
        env = {"COPILOT_CLI": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.109"}
        base = {"sessionId": "cops-1", "timestamp": 1794366354204, "cwd": "/w/proj"}
        tx = s.tmp / "cops" / "events.jsonl"
        lines = []

        def ev(t, data, agent=None):
            # A subagent's own events carry its agentId after data (measured on 1.0.105 and 1.0.109).
            rec = dict({"type": t, "data": data}, **({"agentId": agent} if agent else {}))
            rec.update({"id": "7033787d-cd09-404e-b99d-a3725d448438", "timestamp": "2026-11-11T03:12:01.230Z"})
            lines.append(json.dumps(rec, separators=(",", ":")))
            write(tx, "\n".join(lines) + "\n")

        def reset():
            s.ctl("/_ctl/reset", {})
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})

        def run_turn(sched_id, reply):
            prompt = "[Scheduled prompt #%d]\ncheck status" % sched_id
            s.run("copilot", json.dumps(dict(base, prompt=prompt)), env, args=("userPromptSubmitted",))
            ev("user.message", {"content": prompt, "source": "schedule-%d" % sched_id})
            ev("assistant.message", {"content": reply})
            s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
                  env, args=("agentStop",))

        def tunnel(kind):
            return [r for r in ingests(s, ctl=tctl) if (r.get("body") or {}).get("ev") == kind]

        reset()
        ev("session.schedule_created", {"id": 1, "intervalMs": 20000, "prompt": "check status", "recurring": True, "origin": "user"})
        run_turn(1, "Still deploying.")
        turn = (s.home / ".simpleterm" / "run" / "cops-1.turn").read_text().split("\n")[0]
        s.check("copilot schedule: a scheduled prompt's turn is the schedule's", turn == "schedule", turn)
        st = wait_for(lambda: [r for r in tunnel("state") if (r.get("plain_json") or {}).get("st") == "scheduled"], 10)
        s.settle("the agentStop hook's background work")
        s.check("copilot schedule: with the schedule left, state scheduled and no done",
                st and not tunnel("done") and not ingests(s, "done"), str(ingests(s, ctl=tctl))[:300])
        s.check("copilot schedule: the schedule is in turn.crons",
                (st[0]["plain_json"].get("turn") or {}).get("crons") == [{"sched": "every 20s", "prompt": "check status"}] if st else False,
                str(st[0]["plain_json"].get("turn") if st else None)[:300])
        # Cancelled in the schedule manager: the next scheduled turn (one more fire raced it) is the last.
        reset()
        ev("session.schedule_cancelled", {"id": 1})
        run_turn(1, "The deploy finished.")
        d = wait_for(lambda: tunnel("done"), 10)
        s.settle("the agentStop hook's background work")
        s.check("copilot schedule: none left -> done by schedule to the tunnel only",
                len(d) == 1 and (d[0]["plain_json"].get("turn") or {}).get("by") == "schedule" and not ingests(s, "done"),
                str(d)[:300] + str(ingests(s))[:200])
        # A one-shot /after is gone once its prompt came.
        reset()
        ev("session.schedule_created", {"id": 2, "at": 1794366400000, "prompt": "say hello", "recurring": False, "origin": "user"})
        run_turn(2, "Hello.")
        d = wait_for(lambda: tunnel("done"), 10)
        s.check("copilot schedule: a one-shot that fired leaves no schedule -> done to the tunnel",
                len(d) == 1 and (d[0]["plain_json"].get("turn") or {}).get("by") == "schedule", str(d)[:300])
        # A prompt you typed in the same session is yours.
        reset()
        s.run("copilot", json.dumps(dict(base, prompt="[not a schedule] hi")), env, args=("userPromptSubmitted",))
        turn = (s.home / ".simpleterm" / "run" / "cops-1.turn").read_text().split("\n")[0]
        s.check("copilot schedule: a typed prompt is the user's", turn == "user", turn)
        # A prompt you typed that starts like a scheduled one: the hook input is the same, but events.jsonl has no
        # source for it (measured on 1.0.109), so its end is yours: a plain done, to the relay too.
        reset()
        ev("session.schedule_created", {"id": 3, "intervalMs": 60000, "prompt": "check status", "recurring": True, "origin": "user"})
        typed = "[Scheduled prompt #1] hello there"
        s.run("copilot", json.dumps(dict(base, prompt=typed)), env, args=("userPromptSubmitted",))
        ev("user.message", {"content": typed})
        ev("assistant.message", {"content": "Hi."})
        s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
              env, args=("agentStop",))
        r = wait_for(lambda: ingests(s, "done"), 20)
        s.check("copilot schedule: a typed prompt that starts like a scheduled one ends as yours (done, by user)",
                len(r) == 1 and (r[0]["plain_json"].get("turn") or {}).get("by") == "user", str(ingests(s))[:300])

        # The report of a shell or subagent a scheduled run started rests with the schedule (SimpleTerm
        # if/hook-events-background#background); a typed prompt's work still ends in done. Shapes measured on
        # 1.0.105 and 1.0.109: the report turn's prompt is the notification's content, and no
        # user.message is written for that turn; events.jsonl has the turn start hook's hook.end, then the
        # system.notification.
        def opens():
            ev("hook.end", {"hookInvocationId": "6c1f74d3-8d68-4dd0-924f-901e1815a31f", "hookType": "userPromptSubmitted",
                              "success": True})

        def runs_on(shell, command, desc, detach=False, over=False):
            """A call of bash whose command runs on when the call returns, or is over by then (shapes measured on 1.0.129)."""
            args = dict({"command": command, "description": desc, "mode": "async"}, **({"detach": True} if detach else {}))
            ev("tool.execution_start", {"toolCallId": "call_" + shell, "toolName": "bash", "arguments": args, "turnId": "0", "model": "stub-model"})
            ev("tool.execution_complete", dict({"toolCallId": "call_" + shell, "turnId": "0", "success": True, "result": {
                "content": "<shellId: %s completed with exit code 0>" % shell if over else "<command started in background with shellId: %s>" % shell,
                "structuredContent": {"shellId": shell}}}, **({"shellExecution": {"exitCode": 0}} if over else {})))

        def shell_report(prompt, src, shell):
            s.run("copilot", json.dumps(dict(base, prompt=prompt)), env, args=("userPromptSubmitted",))
            ev("user.message", dict({"content": prompt}, **({"source": src} if src else {})))
            runs_on("over" + shell, "ls", "List", over=True)
            runs_on(shell, "npm test", "run the checks")
            ev("assistant.message", {"content": "Started the checks."})
            s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
                  env, args=("agentStop",))
            note = "<system_notification>\nShell command \"run the checks\" (shellId: %s) has completed successfully.\n</system_notification>" % shell
            opens()
            ev("system.notification", {"content": note, "kind": {"type": "shell_completed", "shellId": shell, "exitCode": 0,
                                                                "description": "run the checks"}})
            s.run("copilot", json.dumps(dict(base, prompt=note)), env, args=("userPromptSubmitted",))
            ev("assistant.message", {"content": "All checks passed."})
            s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
                  env, args=("agentStop",))

        def det_report(prompt, src, shell):
            # A detached shell (detach:true): no work to wait for, yet its end wakes the agent (measured on 1.0.109).
            s.run("copilot", json.dumps(dict(base, prompt=prompt)), env, args=("userPromptSubmitted",))
            ev("user.message", dict({"content": prompt}, **({"source": src} if src else {})))
            runs_on(shell, "sleep 4; echo DETDONE", "det sleep", detach=True)
            ev("assistant.message", {"content": "Started it."})
            s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
                  env, args=("agentStop",))
            note = "<system_notification>\nDetached shell \"det sleep\" (shellId: %s) has completed.\n</system_notification>" % shell
            opens()
            ev("system.notification", {"content": note, "kind": {"type": "shell_detached_completed", "shellId": shell}})
            s.run("copilot", json.dumps(dict(base, prompt=note)), env, args=("userPromptSubmitted",))
            ev("assistant.message", {"content": "It finished."})
            s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
                  env, args=("agentStop",))

        def agent_report(prompt, src, call, agent):
            s.run("copilot", json.dumps(dict(base, prompt=prompt)), env, args=("userPromptSubmitted",))
            ev("user.message", dict({"content": prompt}, **({"source": src} if src else {})))
            ev("subagent.started", {"toolCallId": call, "agentName": "explore", "agentDisplayName": "sub1",
                                    "agentDescription": "review", "agentType": "explore", "executionMode": "background"}, agent)
            ev("assistant.message", {"content": "A reviewer runs."})
            # The subagent's own prompt may be written before the main agentStop (1.0.105): it is not the main prompt.
            ev("user.message", {"content": "review the diff", "source": "agent-cops-1"}, agent)
            s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
                  env, args=("agentStop",))
            ev("subagent.completed", {"toolCallId": call, "agentName": "explore", "agentDisplayName": "sub1"}, agent)
            note = "<system_notification>\nAgent \"sub1\" (explore) has finished processing and is now idle.\n</system_notification>"
            opens()
            ev("system.notification", {"content": note, "kind": {"type": "agent_idle", "agentId": agent, "agentType": "explore",
                                                                "displayName": "sub1", "description": "review"}})
            s.run("copilot", json.dumps(dict(base, prompt=note)), env, args=("userPromptSubmitted",))
            ev("assistant.message", {"content": "The review is in."})
            s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
                  env, args=("agentStop",))

        reset()
        shell_report("[Scheduled prompt #3]\ncheck status", "schedule-3", "sbg1")
        s.settle("the hooks' background work (a done's wait, if one started)")
        s.check("copilot schedule: the report of a scheduled run's shell -> no done",
                not tunnel("done") and not ingests(s, "done"), str(ingests(s, ctl=tctl))[:300] + str(ingests(s))[:200])
        # A typed prompt's turn that ends while its command runs waits for it; the report is the done.
        reset()
        s.run("copilot", json.dumps(dict(base, prompt="run them")), env, args=("userPromptSubmitted",))
        ev("user.message", {"content": "run them"})
        runs_on("ubg0", "npm test", "run the checks")
        ev("assistant.message", {"content": "Started the checks."})
        s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))), env, args=("agentStop",))
        s.settle("the Stop hook's background work")
        bg = [(b.get("kind"), b.get("id"), b.get("desc")) for r in ingests(s, "state", ctl=tctl) for b in (r["plain_json"].get("turn") or {}).get("bg", [])]
        s.check("copilot: a command that runs on is waited for", bg == [("shell", "ubg0", "run the checks")] and not ingests(s, "done"),
                str(bg) + str(ingests(s))[:300])
        ev("system.notification", {"content": "x", "kind": {"type": "shell_completed", "shellId": "ubg0", "exitCode": 0, "description": "run the checks"}})
        reset()
        shell_report("run the checks", None, "ubg1")
        s.check("copilot schedule: the report of a typed prompt's shell with the schedule set -> done",
                wait_for(lambda: ingests(s, "done"), 20), str(ingests(s))[:300])
        reset()
        agent_report("[Scheduled prompt #3]\ncheck status", "schedule-3", "call_7_1", "5b0c2a1e-0000-4000-8000-00000000a001")
        s.settle("the hooks' background work (a done's wait, if one started)")
        s.check("copilot schedule: the report of a scheduled run's background subagent -> no done",
                not tunnel("done") and not ingests(s, "done"), str(ingests(s, ctl=tctl))[:300] + str(ingests(s))[:200])
        reset()
        agent_report("review the diff in the background", None, "call_8_1", "5b0c2a1e-0000-4000-8000-00000000a002")
        s.check("copilot schedule: the report of a typed prompt's background subagent with the schedule set -> done",
                wait_for(lambda: ingests(s, "done"), 20), str(ingests(s))[:300])
        reset()
        det_report("[Scheduled prompt #3]\ncheck status", "schedule-3", "det7")
        s.settle("the hooks' background work (a done's wait, if one started)")
        s.check("copilot schedule: the report of a scheduled run's detached shell -> no done",
                not tunnel("done") and not ingests(s, "done"), str(ingests(s, ctl=tctl))[:300] + str(ingests(s))[:200])
        reset()
        det_report("start the detached job", None, "det8")
        # The typed turn ends in done at once (a detached shell is no work left); its report is a task's done.
        r = wait_for(lambda: [x for x in ingests(s, "done") if (x["plain_json"].get("turn") or {}).get("by") == "task"], 20)
        s.check("copilot schedule: the report of a typed prompt's detached shell with the schedule set -> done", r,
                str([(x["plain_json"].get("turn") or {}).get("by") for x in ingests(s, "done")]))
        # Work that ends inside the scheduled run: its notification comes with no turn start hook (measured on 1.0.109)
        # and opens no turn, so the detached shell that run started is still the schedule's.
        reset()
        p = "[Scheduled prompt #3]\ncheck status"
        s.run("copilot", json.dumps(dict(base, prompt=p)), env, args=("userPromptSubmitted",))
        opens()
        ev("user.message", {"content": p, "source": "schedule-3"})
        runs_on("det9", "sleep 9; echo DET", "det long", detach=True)
        runs_on("sbg9", "sleep 2; echo BG", "bg quick")
        ev("system.notification", {"content": "<system_notification>\nShell command \"bg quick\" (shellId: sbg9) has completed "
                                              "successfully.\n</system_notification>",
                                   "kind": {"type": "shell_completed", "shellId": "sbg9", "exitCode": 0, "description": "bg quick"}})
        ev("assistant.message", {"content": "Checked."})
        s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
              env, args=("agentStop",))
        note = "<system_notification>\nDetached shell \"det long\" (shellId: det9) has completed.\n</system_notification>"
        opens()
        ev("system.notification", {"content": note, "kind": {"type": "shell_detached_completed", "shellId": "det9"}})
        s.run("copilot", json.dumps(dict(base, prompt=note)), env, args=("userPromptSubmitted",))
        ev("assistant.message", {"content": "It finished."})
        s.run("copilot", json.dumps(dict(base, stopReason="end_turn", stop_hook_active=False, transcriptPath=str(tx))),
              env, args=("agentStop",))
        s.settle("the hooks' background work (a done's wait, if one started)")
        s.check("copilot schedule: a notification inside the scheduled run opens no turn; its detached shell's report -> no done",
                not tunnel("done") and not ingests(s, "done"), str(ingests(s, ctl=tctl))[:300] + str(ingests(s))[:200])
    finally:
        tun.terminate()
        tun.wait(5)


def t_agy(s):
    """Antigravity: PreToolUse always answers with a decision (what agy does with `{}` or no
    answer is not documented); device waits are opt-in."""
    s.setup([(LINK_A, {"decision": "allow", "after": 1})])
    rc, out, err, el = s.run("agy", agy_input(), args=("PreToolUse",))
    s.check("agy: no wait by default -> allow (policy decides)", out.strip() == '{"decision":"allow"}', out + err)
    s.check("agy: no wait by default -> nothing sent", not ingests(s) and el < 3, "%.2fs" % el)
    for verdict, want in (("allow", '{"decision":"auto_approve"}'), ("deny", '{"decision":"deny","reason":"Denied from SimpleTerm"}')):
        s.setup([(LINK_A, {"decision": verdict, "after": 1})], conf={"agy_wait": 30})
        rc, out, err, el = s.run("agy", agy_input(), args=("PreToolUse",))
        s.check("agy: device %s -> %s" % (verdict, want), out.strip() == want, out + err)
        rec = ingests(s, "permission")
        p = rec[0].get("plain_json", {}) if rec else {}
        s.check("agy: %s request" % verdict, p.get("app") == "antigravity" and p.get("msg") == "approve run_command: npm test"
                and p.get("cwd") == "agyproj" and rec[0].get("nh_ok") is True, str(p))
    s.setup([(LINK_A, {})], conf={"agy_wait": 3})
    rc, out, err, el = s.run("agy", agy_input(), args=("PreToolUse",))
    s.check("agy: no answer in agy_wait -> allow", out.strip() == '{"decision":"allow"}' and 1.5 < el < 30, "%s %.2fs" % (out, el))
    s.setup([(LINK_A, {})])
    q = agy_input("ask_question", {"questions": [{"question": "Which port?", "options": ["80", "8080"], "is_multi_select": False}]})
    rc, out, err, el = s.run("agy", q, args=("PreToolUse",))
    rec = wait_for(lambda: ingests(s, "question"), 20)
    s.check("agy: ask_question -> question alert, allow", out.strip() == '{"decision":"allow"}' and rec
            and rec[0]["plain_json"].get("msg") == "Which port?", out + str(rec)[:200])
    s.ctl("/_ctl/reset", {})
    rc, out, err, el = s.run("agy", agy_stop(fullyIdle=False), args=("Stop",))
    s.settle("the agy Stop hook's background work")
    # Only the end of the ask_question alert kept before (SimpleTerm if/relay-wait-ends#agents: Stop ends agy's waits).
    s.check("agy: Stop not fully idle -> nothing but the kept alert's end", out.strip() == "{}" and ingests(s)
            and all((r.get("body") or {}).get("ev") == "resolved" for r in ingests(s)), out + str([(r.get("body") or {}).get("ev") for r in ingests(s)]))
    rc, out, err, el = s.run("agy", agy_stop(), args=("Stop",))
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("agy: Stop fully idle -> done, {}", out.strip() == "{}" and rec and rec[0]["plain_json"].get("app") == "antigravity", out)
    # PreInvocation: {} as Stop (agy 1.5.16 and 1.5.5 went on with it, measured); nothing to the relay (state is the tunnels').
    s.ctl("/_ctl/reset", {})
    for n in (0, 1):
        rc, out, err, el = s.run("agy", json.dumps({"conversationId": "conv-1", "workspacePaths": ["/w/agyproj"], "invocationNum": n}),
                                 args=("PreInvocation",))
        s.check("agy: PreInvocation (invocationNum %d) -> {}, exit 0" % n, rc == 0 and out.strip() == "{}", out + err)
    s.settle("the agy PreInvocation hooks' background work")
    s.check("agy: PreInvocation -> nothing to the relay", not ingests(s), str(ingests(s))[:200])
    s.ctl("/_ctl/reset", {})
    s.run("agy", agy_stop(error="quota exceeded", terminationReason="ERROR"), args=("Stop",))
    rec = wait_for(lambda: ingests(s), 20)
    s.check("agy: Stop with error -> error, its kind not known by words", rec and rec[0]["body"]["ev"] == "error"
            and rec[0]["plain_json"].get("msg") == "quota exceeded"
            and rec[0]["plain_json"]["turn"].get("err") == {"kind": "unknown"}, str(rec)[:200])
    shutil.rmtree(s.home / ".simpleterm" / "links")
    rc, out, err, el = s.run("agy", agy_input(), args=("PreToolUse",))
    s.check("agy: nothing set up still answers allow", out.strip() == '{"decision":"allow"}' and rc == 0, out)
    rc, out, err, el = s.run("agy", "garbage {{", args=("PreToolUse",), extra={"SIMPLETERM": "1"})
    s.check("agy: garbage input still answers allow", out.strip() == '{"decision":"allow"}', out)


AGY_FIX = HERE / "fixtures" / "agy-schedule"


def t_agy_schedule(s):
    """Antigravity CLI /schedule (SimpleTerm if/hook-events-scheduled#scheduled-end, if/hook-events-turn#turn-end):
    no hook says who opened a turn, so the plugin reads it from the record at Stop. The records are
    the transcript_full.jsonl of each Stop as agy 1.5.5 wrote it (measured with a model stub, 2026-11-16): a person's turn
    is done though a schedule is set, a turn a schedule woke rests while a schedule is left and its last one is a done
    with by schedule to the tunnels only, a command's report is done (by task) unless a scheduled turn started the
    command."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])

        def reset():
            s.ctl("/_ctl/reset", {})
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})

        def stop(case, k, idle):
            return s.run("agy", agy_stop(conversationId="agy-sched-%d" % case, fullyIdle=idle, executionNum=0,
                                         transcriptPath=str(AGY_FIX / ("case%d-stop%d.jsonl" % (case, k))), error=""),
                         args=("Stop",))

        def tunnel(ev):
            return [r for r in ingests(s, ctl=tctl) if (r.get("body") or {}).get("ev") == ev]

        def by(recs):
            return [((r.get("plain_json") or {}).get("turn") or {}).get("by") for r in recs]

        def state(st):
            return [r for r in tunnel("state") if (r.get("plain_json") or {}).get("st") == st]

        # cron `* * * * *`, MaxIterations 2: the person's turn, run 1 (fullyIdle false), run 2 (the last, true).
        reset()
        stop(1, 1, False)
        s.check("agy schedule: the person's turn that set a cron -> done (by user)",
                by(wait_for(lambda: ingests(s, "done"), 20)) == ["user"], str(ingests(s))[:300])
        reset()
        stop(1, 2, False)
        st = wait_for(lambda: state("scheduled"), 10)
        s.settle("the agy Stop hook's background work")
        s.check("agy schedule: a cron run with a run left -> state scheduled, no done",
                st and by(st) == ["schedule"] and not tunnel("done") and not ingests(s, "done"), str(ingests(s, ctl=tctl))[:300])
        reset()
        stop(1, 3, True)
        d = wait_for(lambda: tunnel("done"), 10)
        s.settle("the agy Stop hook's background work")
        s.check("agy schedule: the last cron run -> done by schedule to the tunnel only",
                by(d) == ["schedule"] and not ingests(s, "done"), str(d)[:300] + str(ingests(s))[:300])
        # A one-shot timer: the person's turn, the timer's turn.
        reset()
        stop(2, 1, False)
        s.check("agy schedule: the person's turn that set a timer -> done", wait_for(lambda: ingests(s, "done"), 20))
        reset()
        stop(2, 2, True)
        d = wait_for(lambda: tunnel("done"), 10)
        s.settle("the agy Stop hook's background work")
        s.check("agy schedule: the timer's turn -> done by schedule to the tunnel only",
                by(d) == ["schedule"] and not ingests(s, "done"), str(d)[:300] + str(ingests(s))[:300])
        # A background command of a person's turn: a pause, then its report turn is done (by task).
        reset()
        stop(3, 1, False)
        s.settle("the agy Stop hook's background work")
        s.check("agy schedule: a person's turn leaving a command -> no done yet", not ingests(s, "done") and not tunnel("done"),
                str(ingests(s))[:300])
        reset()
        stop(3, 2, True)
        s.check("agy schedule: the command's report turn -> done (by task)",
                by(wait_for(lambda: ingests(s, "done"), 20)) == ["task"], str(ingests(s))[:300])
        # The timer's turn starts a command: its report is the schedule's, the last turn (quiet).
        reset()
        stop(4, 1, False)
        wait_for(lambda: ingests(s, "done"), 20)
        reset()
        stop(4, 2, False)
        s.settle("the agy Stop hook's background work")
        s.check("agy schedule: the timer's turn leaving a command -> no done", not ingests(s, "done") and not tunnel("done"),
                str(ingests(s))[:300])
        reset()
        stop(4, 3, True)
        d = wait_for(lambda: tunnel("done"), 10)
        s.settle("the agy Stop hook's background work")
        s.check("agy schedule: the report of a command a scheduled turn started -> done by schedule to the tunnel only",
                by(d) == ["schedule"] and not ingests(s, "done"), str(d)[:300] + str(ingests(s))[:300])
        # A timer that fires inside the person's turn stays in that turn: done (by user).
        reset()
        stop(5, 1, True)
        s.check("agy schedule: a timer message inside a person's turn -> done (by user)",
                by(wait_for(lambda: ingests(s, "done"), 20)) == ["user"], str(ingests(s))[:300])
        # A cron killed in its first run's turn (manage_task kill): that run is the last.
        reset()
        stop(6, 1, False)
        wait_for(lambda: ingests(s, "done"), 20)
        reset()
        stop(6, 2, True)
        d = wait_for(lambda: tunnel("done"), 10)
        s.settle("the agy Stop hook's background work")
        s.check("agy schedule: the run that killed its cron -> done by schedule to the tunnel only",
                by(d) == ["schedule"] and not ingests(s, "done"), str(d)[:300] + str(ingests(s))[:300])
    finally:
        tun.terminate()
        tun.wait(5)


AGY_HOOKS = ROOT / "plugins" / "antigravity" / "hooks.json"


def grok_input(event, **kw):
    snake = {"Notification": "notification", "Stop": "stop", "StopFailure": "stop_failure", "StopCancelled": "stop_cancelled",
             "UserPromptSubmit": "user_prompt_submit", "SessionStart": "session_start"}[event]
    j = {"hookEventName": snake, "sessionId": "gk-1", "cwd": "/w/grokproj", "workspaceRoot": "/w/grokproj",
         "timestamp": kw.pop("timestamp", "2026-10-29T10:00:00.000Z"), "hook_event_name": event, "session_id": "gk-1"}
    j.update(kw)
    return json.dumps(j), {"GROK_HOOK_EVENT": snake, "SIMPLETERM": "1"}


def t_grok(s):
    """Grok Build runs the Claude Code hooks (`claude`) with GROK_HOOK_EVENT set."""
    s.setup([(LINK_A, {"push": "disabled"})])
    inp, env = grok_input("Stop", reason="end_turn", promptId="p1", stopHookActive=False, lastAssistantMessage="Grok done.")
    rc, out, err, el = s.run("claude", inp, env)
    rec = wait_for(lambda: ingests(s, "done"), 20)
    p = rec[0].get("plain_json", {}) if rec else {}
    s.check("grok: claude mode switches to grok-build", p.get("app") == "grok-build" and p.get("msg") == "Grok done."
            and p.get("cwd") == "grokproj", str(p))
    s.check("grok: no terminal output (Grok has no terminalSequence)", out == "", out)
    s.ctl("/_ctl/reset", {})
    rc, out, err, el = s.run("claude", inp, env)
    s.settle("the second copy's background work")
    s.check("grok: the same event twice (two copies of the hook) -> one alert", not ingests(s), str(ingests(s))[:200])
    s.check("grok: duplicate logged", "duplicate Stop" in s.log_text(), s.log_text()[-300:])
    inp2, _ = grok_input("Stop", reason="end_turn", promptId="p2", timestamp="2026-10-29T10:05:00.000Z", lastAssistantMessage="Grok done.")
    s.run("claude", inp2, env)
    s.check("grok: a later turn with the same text is sent", wait_for(lambda: ingests(s, "done"), 20))
    s.ctl("/_ctl/reset", {})
    for reason in ("channel_closed", "shutdown"):
        inp3, _ = grok_input("Stop", reason=reason, timestamp="2026-10-29T10:09:%02d.000Z" % len(reason), lastAssistantMessage="x")
        s.run("claude", inp3, env)
    s.settle("the session-end Stop hooks' background work")
    s.check("grok: session-end Stop is not a turn end", not ingests(s), str(ingests(s))[:200])
    note, nenv = grok_input("Notification", notificationType="permission_prompt", message="Tool permission requested", level="info")
    s.run("claude", note, dict(nenv, GROK_HOOK_EVENT="notification"))
    rec = wait_for(lambda: ingests(s, "question"), 20)
    s.check("grok: permission_prompt -> question (alert only)", rec and rec[0]["plain_json"].get("msg") == "Tool permission requested"
            and not s.records("/v1/decision"), str(rec)[:200])
    s.ctl("/_ctl/reset", {})
    note2, _ = grok_input("Notification", notificationType="task_complete", message="Background task completed: t1",
                          timestamp="2026-10-29T10:10:00.000Z")
    s.run("claude", note2, dict(nenv, GROK_HOOK_EVENT="notification"))
    s.settle("the Notification hook's background work")
    s.check("grok: other notifications ignored", not ingests(s))
    fail, fenv = grok_input("StopFailure", error="rate_limit", errorDetails="429", lastAssistantMessage="Rate limited",
                            timestamp="2026-10-29T10:11:00.000Z")
    s.run("claude", fail, dict(fenv, GROK_HOOK_EVENT="stop_failure"))
    # The permission prompt's alert above was kept: the StopFailure also ends it (if/relay-wait-ends#agents).
    rec = wait_for(lambda: ingests(s, "error"), 20)
    s.check("grok: StopFailure -> error", rec and rec[0]["body"]["ev"] == "error"
            and rec[0]["plain_json"].get("msg") == "Rate limited"
            and rec[0]["plain_json"]["turn"].get("err") == {"kind": "limit", "http": 429}, str(rec)[:200])
    # Ctrl+C or a rejected permission ends a Grok turn with StopCancelled instead of Stop (measured on 1.0.77, reason
    # user_interrupt or permission_rejected): the turn is over, as at Claude Code's Esc,
    # so the report that comes next starts a turn of its own.
    def gmark():
        return (s.home / ".simpleterm" / "run" / "gk-1.turn").read_text().split("\n")

    for i, (reason, extra) in enumerate((("user_interrupt", {"cancelTrigger": "ctrl_c"}), ("permission_rejected", {}))):
        ups, uenv = grok_input("UserPromptSubmit", promptId="p9%d" % i, prompt="Run the long check",
                               timestamp="2026-10-29T10:12:0%d.000Z" % i)
        s.run("claude", ups, uenv)
        m1 = gmark()
        cancel, cenv = grok_input("StopCancelled", promptId="p9%d" % i, reason=reason, cancelledBy="user",
                                  timestamp="2026-10-29T10:12:1%d.000Z" % i, **extra)
        s.run("claude", cancel, cenv)
        m2 = gmark()
        rep, renv = grok_input("UserPromptSubmit", promptId="task-completed-gbash9%d" % i, prompt="npm test finished",
                               timestamp="2026-10-29T10:12:2%d.000Z" % i)
        s.run("claude", rep, renv)
        s.check("grok: StopCancelled (%s) closes the turn; the next report is a turn of its own" % reason,
                m1[3:4] == ["open"] and m2[3:4] in ([], [""]) and gmark()[0] == "task", repr((m1, m2, gmark())))
    # A report while a Grok turn is open joins that turn: Grok's report ids
    # (task-completed-, subagent-completed-) are never the running turn's id, so they are not compared with it.
    ups, uenv = grok_input("UserPromptSubmit", promptId="p95", prompt="Run the long check", timestamp="2026-10-29T10:13:00.000Z")
    s.run("claude", ups, uenv)
    rep, renv = grok_input("UserPromptSubmit", promptId="task-completed-gbash95", prompt="npm test finished",
                           timestamp="2026-10-29T10:13:20.000Z")
    s.run("claude", rep, renv)
    s.check("grok: a report while a turn is open joins it (the mark keeps who started it and its promptId)",
            gmark()[0] == "user" and gmark()[3:5] == ["open", "p95"], repr(gmark()))
    # ... and a scheduled run keeps its schedule (line 3) when a command it started reports inside it.
    stop, stenv = grok_input("Stop", reason="end_turn", promptId="p95", lastAssistantMessage="Checked.",
                             backgroundTasks=[], sessionCrons=[], timestamp="2026-10-29T10:13:25.000Z")
    s.run("claude", stop, stenv)
    srun, senv = grok_input("UserPromptSubmit", promptId="subagent-completed-gsch96",
                            prompt="<system-reminder>\nscheduler_delete(\"cron96\")\n</system-reminder>",
                            timestamp="2026-10-29T10:13:30.000Z")
    s.run("claude", srun, senv)
    rep, renv = grok_input("UserPromptSubmit", promptId="task-completed-gbash96", prompt="npm test finished",
                           timestamp="2026-10-29T10:13:40.000Z")
    s.run("claude", rep, renv)
    s.check("grok: a report inside a scheduled run keeps that run's mark and schedule",
            gmark()[0] == "task" and gmark()[2:5] == ["cron96", "open", "subagent-completed-gsch96"], repr(gmark()))
    # The promptId still tells a cancelled turn's StopCancelled that comes after the next turn started (docs of
    # 1.0.77): it leaves the running turn open (turn_other, AhMunGa/simple-term#685).
    ups, uenv = grok_input("UserPromptSubmit", promptId="p97", prompt="Run it again", timestamp="2026-10-29T10:14:00.000Z")
    s.run("claude", ups, uenv)
    cancel, cenv = grok_input("StopCancelled", promptId="p95", reason="user_interrupt", cancelledBy="user",
                              cancelTrigger="ctrl_c", timestamp="2026-10-29T10:14:01.000Z")
    s.run("claude", cancel, cenv)
    s.check("grok: a late StopCancelled of the turn before leaves the running turn open",
            gmark()[3:5] == ["open", "p97"], repr(gmark()))
    s.settle("the StopCancelled hook's background work")
    s.ctl("/_ctl/reset", {})
    only_camel = json.dumps({"hookEventName": "stop", "sessionId": "gk-2", "cwd": "/w/g", "timestamp": "t9", "reason": "end_turn",
                             "lastAssistantMessage": "camel only"})
    s.run("grok", only_camel)
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("grok: grok mode, camelCase-only input", rec and rec[0]["plain_json"].get("msg") == "camel only", str(rec)[:200])

    # Grok 1.0.70 (measured with a local model stub): the Stop after starting a
    # background shell lists it in backgroundTasks; its completion starts a turn
    # (promptId task-completed-<id>); that turn's Stop has backgroundTasks [].
    s.settle("the camelCase Stop hook's background work")
    s.ctl("/_ctl/reset", {})
    task = {"id": "48d7f629-d7ca-4ac8-94ac-419eb88970a7", "type": "shell", "status": "running",
            "command": "sleep 20; echo bgdone > bgdone.txt"}
    bg, benv = grok_input("Stop", reason="end_turn", promptId="b1", timestamp="2026-10-29T10:20:00.000Z",
                          lastAssistantMessage="Started the job in the background.", backgroundTasks=[task], sessionCrons=[])
    s.run("claude", bg, benv)
    idle, ienv = grok_input("Notification", notificationType="idle_prompt", message="Waiting for input",
                            timestamp="2026-10-29T10:21:00.000Z")
    s.run("claude", idle, dict(ienv, GROK_HOOK_EVENT="notification"))
    s.settle("the hooks' background work")
    s.check("grok background: no done and no idle question while the shell runs", not ingests(s), str(ingests(s))[:200])
    wake, wenv = grok_input("UserPromptSubmit", promptId="task-completed-" + task["id"], timestamp="2026-10-29T10:22:00.000Z")
    s.run("claude", wake, dict(wenv, GROK_HOOK_EVENT="user_prompt_submit"))
    end, eenv = grok_input("Stop", reason="end_turn", promptId="task-completed-" + task["id"], timestamp="2026-10-29T10:22:01.000Z",
                           lastAssistantMessage="The background job finished.", backgroundTasks=[], sessionCrons=[])
    s.run("claude", end, eenv)
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("grok background: done after the turn it reported back in", rec and rec[0]["plain_json"].get("msg")
            == "The background job finished.", str(ingests(s))[:200])
    # idle_prompt after that done repeats it: no question.
    s.ctl("/_ctl/reset", {})
    idle2, ienv2 = grok_input("Notification", notificationType="idle_prompt", message="Waiting for input",
                              timestamp="2026-10-29T10:23:00.000Z")
    s.run("claude", idle2, dict(ienv2, GROK_HOOK_EVENT="notification"))
    s.settle("the Notification hook's background work")
    s.check("grok: idle_prompt after a done repeats it (no question)", not ingests(s, "question"), str(ingests(s))[:200])


def t_opencode_sh(s):
    """OpenCode's bridge runs `opencode` with Claude-shaped JSON and maps the answer to once/reject."""
    for verdict in ("allow", "deny"):
        s.setup([(LINK_A, {"decision": verdict, "after": 1})])
        rc, out, err, el = s.run("opencode", perm_input(tool="bash", command="rm -rf dist", cwd="/w/ocproj", session="oc-1"),
                                 {"SIMPLETERM": "1"})
        s.check("opencode sh: %s" % verdict, out.strip() == '{"decision":"%s"}' % verdict, out + err)
        rec = ingests(s, "permission")
        s.check("opencode sh: %s request" % verdict, rec and rec[0]["plain_json"].get("app") == "opencode"
                and rec[0]["plain_json"].get("msg") == "approve bash: rm -rf dist", str(rec)[:200])
    # A failed turn ends the pause of the Stop before it: an error alone.
    s.setup([(LINK_A, {"push": "disabled"})])
    s.run("opencode", json.dumps({"hook_event_name": "Stop", "session_id": "oc-2", "cwd": "/w/ocproj", "last_assistant_message": "t",
                                  "background_tasks": [{"id": "sh_1", "type": "shell", "command": "node worker.js"}]}))
    s.run("opencode", json.dumps({"hook_event_name": "StopFailure", "session_id": "oc-2", "cwd": "/w/ocproj",
                                  "error": "APIError", "last_assistant_message": "boom"}))
    s.settle("the error's send")
    evs = [r["body"]["ev"] for r in ingests(s)]
    s.check("opencode sh: a failed turn ends the pause (error, no later done)", evs == ["error"], str(evs))
    s.setup([(LINK_A, {"push": "disabled"})])
    s.run("opencode", json.dumps({"hook_event_name": "StopFailure", "session_id": "oc-1", "cwd": "/w/ocproj",
                                  "error": "provider.auth", "error_status": "401", "error_code": "invalid_api_key",
                                  "last_assistant_message": "Incorrect API key provided"}))
    rec = wait_for(lambda: ingests(s), 20)
    s.check("opencode sh: provider.auth -> auth", rec and rec[0]["body"]["ev"] == "auth"
            and rec[0]["plain_json"]["turn"].get("err") == {"kind": "auth", "http": 401}, str(rec)[:200])
    # A loop that fails the same way again tells the phone once: no person started that turn.
    s.setup([(LINK_A, {"push": "disabled"})], conf={"relay_cooldown": 0})
    def loop(source, err):
        s.run("claude", json.dumps({"session_id": "cc-loop", "cwd": "/w/repo", "hook_event_name": "UserPromptSubmit",
                                    "source": source, "prompt": "check"}))
        s.run("claude", json.dumps({"session_id": "cc-loop", "cwd": "/w/repo", "hook_event_name": "StopFailure", "error": err,
                                    "last_assistant_message": "API Error"}))
        s.settle("the loop's error")
        return [(r["plain_json"]["turn"].get("err") or {}).get("kind") for r in ingests(s, "error")]
    s.check("an error is told once in a loop", loop("user", "overloaded_error") == ["service"]
            and loop("loop_wakeup", "overloaded_error") == ["service"], str(ingests(s))[:300])
    s.check("another error of the loop is told", loop("loop_wakeup", "billing_error") == ["service", "billing"], str(ingests(s))[:300])
    s.check("the same error of a turn a person started is told", loop("user", "billing_error") == ["service", "billing", "billing"],
            str(ingests(s))[:300])
    # A usage limit that names its end, as a field (OpenCode) and in the text (Antigravity).
    at = int(time.time()) + 7200
    s.setup([(LINK_A, {"push": "disabled"})])
    s.run("opencode", json.dumps({"hook_event_name": "StopFailure", "session_id": "oc-1", "cwd": "/w/ocproj",
                                  "error": "provider.quota", "error_status": "429", "error_code": "usage_limit_reached",
                                  "error_reset": str(at), "last_assistant_message": "The usage limit has been reached"}))
    rec = wait_for(lambda: ingests(s), 20)
    s.check("opencode sh: a usage limit -> error with its end", rec and rec[0]["body"]["ev"] == "error"
            and rec[0]["plain_json"]["turn"].get("err") == {"kind": "limit", "http": 429, "reset": at}, str(rec)[:300])


def cop_line(kind, **data):
    """One line of Copilot CLI's own session record (events.jsonl), in its compact shape (1.0.114)."""
    return json.dumps({"type": kind, "data": data, "id": "ev-" + kind, "timestamp": "2026-11-24T08:17:08.940Z", "parentId": None},
                      separators=(",", ":"))


def cop_record(home, sid):
    """<COPILOT_HOME>/session-state/<sid>/events.jsonl with the turn's user.message."""
    p = Path(home) / "session-state" / sid / "events.jsonl"
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(cop_line("user.message", content="go", messageId="m-" + sid, turnId="0") + "\n")
    return p


def add_lines(path, *lines):
    with open(path, "a", newline="") as f:
        f.write("".join(line + "\n" for line in lines))


def cx_line(tid, kind="task_complete", info=None, message=None):
    """A line of a Codex rollout (0.172.0): the turn's task_complete, with an error when it failed."""
    p = {"type": kind, "root_turn_id": tid, "turn_id": tid}
    if kind == "task_complete":
        p["last_agent_message"] = "Done." if info is None else None
        if info is not None:
            p["error"] = {"message": message or "failed", "codex_error_info": info}
    return json.dumps({"timestamp": "2026-11-24T07:03:37.734Z", "ordinal": 9, "type": "event_msg", "payload": p}, separators=(",", ":"))


def t_auth_end(s):
    """A turn that failed is one event of every agent that tells it: `auth` for a refused sign-in, else `error`
    (turn.end error, turn.err its kind, no req); an error that a retry fixed is nothing (SimpleTerm
    if/error-kinds). Copilot CLI and Codex tell it only in their own record as the turn ends: the hook watches it
    from the turn's first failure."""
    # Which event a failure sends, not the level: the suite runs its relays at all (s.env).
    s.setup([(LINK_A, {"push": "disabled"})])

    def evs():
        return [r["body"]["ev"] for r in ingests(s) if r["body"]["ev"] in ("auth", "error", "done")]

    def one(label, kind, msg):
        ev = "auth" if kind == "auth" else "error"
        rec = wait_for(lambda: ingests(s, ev), 10)
        s.settle(label)
        p = rec[0]["plain_json"] if rec else {}
        turn = p.get("turn") or {}
        s.check(label, evs() == [ev] and turn.get("end") == "error" and (turn.get("err") or {}).get("kind") == kind
                and "req" not in p and str(p.get("msg", "")).startswith(msg), "%s %s" % (evs(), str(p)[:300]))

    def one_auth(label, msg):
        one(label, "auth", msg)

    def nothing(label, want=()):
        s.settle(label)
        s.check(label, evs() == list(want), str(evs()))

    def reset():
        s.ctl("/_ctl/reset", {})

    run_dir = s.home / ".simpleterm" / "run"

    def ended(label, sid, want, msg=""):
        """one_auth or nothing for a watch whose turn's end may already be in the record when the hook starts. A watch
        that missed it (the hook before this was fixed: it read from the record's size then, on for 120 s) is stopped
        before the check."""
        if want:
            wait_for(lambda: ingests(s, "auth"), 5)
        else:
            time.sleep(1.5)
        unlink_q(run_dir / (sid + ".aw"))
        if want:
            one_auth(label, msg)
        else:
            nothing(label)

    # --- Codex (both hooks): PostModelRequest, once per try; the rollout's task_complete tells the turn's end ---
    tid = "01a20c5e-02d5-7e21-8bf6-9d2ee505345a"
    ro = s.tmp / "codex-auth" / "rollout.jsonl"

    def cx_req(sid, status="failed", n=1, path=None):
        return json.dumps({"kind": "sampling", "request_id": "req-%d" % n, "attempt_number": n, "session_id": sid, "thread_id": sid,
                           "turn_id": tid, "cwd": "/w/repo", "transcript_path": str(path or ro), "model": "gpt-5.5",
                           "hook_event_name": "PostModelRequest", "status": status,
                           "error": "unexpected status 401 Unauthorized: Incorrect API key provided" if status == "failed" else None,
                           "token_usage": None, "response_id": None})

    cx401 = "unexpected status 401 Unauthorized: Incorrect API key provided: sk-stub***xxxx., url: http://127.0.0.1:52360/v1/responses"
    for i, (label, end, want) in enumerate((
            ("HTTP 401 -> one auth", cx_line(tid, info={"http_connection_failed": {"http_status_code": 401}}, message=cx401), "auth"),
            ("unauthorized (a refused token refresh) -> one auth",
             cx_line(tid, info="unauthorized", message="Your access token could not be refreshed because your refresh token has expired."), "auth"),
            ("a retry fixed it (no error) -> nothing", cx_line(tid), None),
            ("HTTP 403 -> one auth", cx_line(tid, info={"http_connection_failed": {"http_status_code": 403}}, message="unexpected status 403 Forbidden"), "auth"),
            ("another error (500) -> one error", cx_line(tid, info="internal_server_error", message="high demand"), "service"),
            ("a usage limit -> one error", cx_line(tid, info="usage_limit_exceeded", message="You've hit your usage limit."), "limit"),
            ("a word the hook does not know -> one error", cx_line(tid, info="other", message="boom"), "unknown"),
            ("the service's whole answer -> its own message", cx_line(tid, info="other", message=json.dumps(
                {"error": {"message": "Invalid value: 'x'", "type": "invalid_request_error", "param": None, "code": "invalid_value"}})), "config"),
            ("the turn aborted -> nothing", cx_line(tid, kind="turn_aborted"), None))):
        reset()
        write(ro, cx_line(tid, kind="task_started") + "\n")
        sid = "cx-auth-%d" % i
        t0 = time.time()
        for n in (1, 2):
            rc, out, err, el = s.run("codex", cx_req(sid, n=n), args=("PostModelRequest",))
        time.sleep(1.2)
        s.check("codex auth: %s: nothing while it retries, the hook returns at once" % label,
                not evs() and rc == 0 and out == "" and time.time() - t0 < 30, "%s %r" % (evs(), out))
        add_lines(ro, end)
        if want:
            one("codex auth: " + label, want, {1: "Your access", 3: "unexpected status 403", 4: "high demand", 5: "You've hit", 6: "boom", 7: "Invalid value: 'x'"}.get(
                i, "unexpected status 401"))
        else:
            nothing("codex auth: " + label)
    # `codex exec`: SessionEnd right after the failed turn; the watch reads on.
    reset()
    write(ro, cx_line(tid, kind="task_started") + "\n")
    s.run("codex", cx_req("cx-auth-exec"), args=("PostModelRequest",))
    s.run("codex", json.dumps({"session_id": "cx-auth-exec", "hook_event_name": "SessionEnd", "cwd": "/w/repo"}))
    add_lines(ro, cx_line(tid, info={"http_connection_failed": {"http_status_code": 401}}, message=cx401))
    one_auth("codex auth: the session ends right after the failed turn (codex exec) -> one auth", "unexpected status 401")
    # No retry (a refused token refresh, or request retries set to 0): the turn's task_complete can be in the rollout before
    # its one failed request's hook reads it. The watch reads this turn's lines from the rollout's last MiB; the turn
    # before's end is not this turn's.
    reset()
    write(ro, cx_line(tid, kind="task_started") + "\n"
          + cx_line(tid, info="unauthorized", message="Your access token could not be refreshed because your refresh token has expired.") + "\n")
    s.run("codex", cx_req("cx-auth-b1"), args=("PostModelRequest",))
    ended("codex auth: one try, the turn's end written before the hook -> one auth", "cx-auth-b1", "auth", "Your access")
    reset()
    t0 = "01a20c5e-0000-7000-8000-0000000000b0"
    write(ro, cx_line(t0, kind="task_started") + "\n" + cx_line(t0, info={"http_connection_failed": {"http_status_code": 401}}, message=cx401)
          + "\n" + cx_line(tid, kind="task_started") + "\n")
    s.run("codex", cx_req("cx-auth-b2"), args=("PostModelRequest",))
    ended("codex auth: the turn before's refused sign-in is not this turn's", "cx-auth-b2", None)
    # Any other request ends the hook at once: nothing watched, nothing written.
    reset()
    run_dir = s.home / ".simpleterm" / "run"
    rc, out, err, el = s.run("codex", cx_req("cx-auth-ok", status="completed"), args=("PostModelRequest",))
    s.check("codex auth: a completed request -> the hook ends at once, no watch", rc == 0 and out == ""
            and not list(run_dir.glob("cx-auth-ok*")), str(list(run_dir.glob("cx-auth-ok*"))))
    rc, out, err, el = s.run("codex", cx_req("cx-auth-gone", path=s.tmp / "no-such-rollout.jsonl"), args=("PostModelRequest",))
    nothing("codex auth: no rollout -> nothing, no watch left")

    # --- Claude Code (both hooks): an account or billing problem is no sign-in ---
    for e in ("account_on_hold", "verification_required", "billing_error"):
        reset()
        s.run("claude", json.dumps({"session_id": "cc-auth", "cwd": "/w/repo", "hook_event_name": "StopFailure", "error": e,
                                    "last_assistant_message": "x"}))
        wait_for(lambda: evs(), 10)
        nothing("claude: %s -> error, no auth" % e, ["error"])
    if IS_WIN:
        return

    # --- the Codex hooks register PostModelRequest, quiet as the others ---
    hooks = json.loads(CODEX_HOOKS.read_text())["hooks"]
    pm = (hooks.get("PostModelRequest") or [{}])[0].get("hooks") or [{}]
    s.check("codex hooks: PostModelRequest registered like Stop (sh and Windows)",
            pm[0].get("command") == hooks["Stop"][0]["hooks"][0]["command"] and pm[0].get("commandWindows") == hooks["Stop"][0]["hooks"][0]["commandWindows"],
            str(pm))

    # --- Copilot CLI: errorOccurred for every try; its events.jsonl gets session.error when the turn failed ---
    env = {"COPILOT_CLI": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.114"}

    def cop_err(sid, text="unauthorized: token expired", code="unauthorized"):
        return json.dumps({"sessionId": sid, "timestamp": 1795508226000, "cwd": "/w/proj", "errorContext": "model_call", "recoverable": True,
                           "error": {"message": json.dumps({"message": text, "code": code}), "name": "Error"}})

    def sign_in(sid, status=401):
        return cop_line("session.error", errorType="authorization", message="Authorization error. Your credentials may be expired or invalid.",
                        statusCode=status, remediation="sign_in", originatingMessageId="m-" + sid)

    turn_end = cop_line("assistant.turn_end", turnId="0")
    rate = lambda sid: cop_line("session.error", errorType="rate_limit", message="Failed to get response from the AI model; retried 5 times",
                                statusCode=429, providerErrorCode="rate_limit_exceeded", originatingMessageId="m-" + sid)
    chome = s.tmp / "copilot-home"
    for label, sid, cenv, lines, want in (
            ("a refused sign-in (401) -> one auth", "cop-a1", {}, lambda sid: [turn_end, sign_in(sid)], "auth"),
            ("a refused sign-in (403 with sign_in) under COPILOT_HOME -> one auth", "cop-a2", {"COPILOT_HOME": str(chome)},
             lambda sid: [turn_end, sign_in(sid, 403)], "auth"),
            ("a retry fixed it (assistant.message) -> nothing", "cop-a3", {},
             lambda sid: [cop_line("assistant.message", messageId="am-1", originatingMessageId="m-" + sid, content="OK", toolRequests=[]), turn_end], None),
            ("another error (429) -> one error", "cop-a4", {}, lambda sid: [turn_end, rate(sid)], "limit"),
            ("a sign-in refused in the next turn is not this turn's", "cop-a5", {},
             lambda sid: [cop_line("user.message", content="again", messageId="m-2-" + sid), sign_in("2-" + sid)], None)):
        reset()
        rec_file = cop_record(cenv.get("COPILOT_HOME") or s.home / ".copilot", sid)
        for _ in range(3):
            rc, out, err, el = s.run("copilot", cop_err(sid), dict(env, **cenv), args=("errorOccurred",))
        time.sleep(1.2)
        s.check("copilot auth: %s: nothing while it retries" % label, not evs(), str(evs()))
        add_lines(rec_file, *lines(sid))
        if want:
            one("copilot auth: " + label, want, "Authorization error" if want == "auth" else "Failed to get response")
        else:
            nothing("copilot auth: " + label)
    reset()
    s.run("copilot", cop_err("cop-none"), env, args=("errorOccurred",))
    nothing("copilot auth: no record -> nothing, no watch left")
    # One watch a turn: the next turn (userPromptSubmitted) watches again.
    reset()
    rec_file = cop_record(s.home / ".copilot", "cop-a6")
    s.run("copilot", cop_err("cop-a6"), env, args=("errorOccurred",))
    add_lines(rec_file, cop_line("assistant.message", messageId="am-1", originatingMessageId="m-cop-a6", content="OK", toolRequests=[]), turn_end)
    s.settle("copilot's first watch")
    s.run("copilot", json.dumps({"sessionId": "cop-a6", "timestamp": 1795508227000, "cwd": "/w/proj", "prompt": "again"}), env,
          args=("userPromptSubmitted",))
    add_lines(rec_file, cop_line("user.message", content="again", messageId="m-2-cop-a6"))
    s.run("copilot", cop_err("cop-a6"), env, args=("errorOccurred",))
    add_lines(rec_file, turn_end, sign_in("2-cop-a6"))
    one_auth("copilot auth: the next turn's refused sign-in -> one auth", "Authorization error")
    # A 403 is tried once: the turn's session.error comes right after its one errorOccurred (1.0.114: 1-5 ms after the
    # hook ends), and before it when Copilot does not wait for the hook. The watch reads from the turn's last user.message
    # (the record's last MiB); a session.error is the turn's when its originatingMessageId is that message's id, or by
    # position (the first after it) in a record without the ids.
    reply = lambda sid: cop_line("assistant.message", messageId="am-0", originatingMessageId="m-" + sid, content="",
                                 toolRequests=[{"toolCallId": "c1", "name": "bash"}])
    no_ids = cop_line("session.error", errorType="authorization", message="Authorization error. Your credentials may be expired or invalid.",
                      statusCode=403, remediation="sign_in")
    for label, sid, head, before, after, want in (
            ("one try (403), its session.error written before the hook -> one auth", "cop-b1", None,
             lambda sid: [reply(sid), turn_end, sign_in(sid, 403)], (), "auth"),
            ("one try (403), its session.error written 50 ms after the hook starts -> one auth", "cop-b2", None,
             lambda sid: [reply(sid)], lambda sid: [turn_end, sign_in(sid, 403)], "auth"),
            ("a record without the ids: the first session.error after the turn's user.message -> one auth", "cop-b3",
             [cop_line("user.message", content="go", turnId="0")], lambda sid: [turn_end, no_ids], (), "auth"),
            ("the turn before's refused sign-in is not this turn's", "cop-b4",
             lambda sid: [cop_line("user.message", content="go", messageId="m-0-" + sid), turn_end, sign_in("0-" + sid),
                          cop_line("user.message", content="again", messageId="m-" + sid)], lambda sid: [], (), None),
            ("another message's refused sign-in (its originatingMessageId), written after the hook, is not this turn's", "cop-b5",
             None, lambda sid: [], (), None)):
        reset()
        rec_file = cop_record(s.home / ".copilot", sid)
        if head:
            write(rec_file, "".join(x + "\n" for x in (head(sid) if callable(head) else head)))
        add_lines(rec_file, *before(sid))
        p = s.start("copilot", cop_err(sid), env, args=("errorOccurred",))
        if after:
            time.sleep(0.05)
            add_lines(rec_file, *after(sid))
        s.finish(p, 30)
        if sid == "cop-b5":
            add_lines(rec_file, sign_in("x-" + sid))
        ended("copilot auth: " + label, sid, want, "Authorization error")
    # -p: sessionEnd reason error, the record's session.error written just after the hook starts (1.0.114: 0.07 s).
    for label, sid, line, want in (("a refused sign-in -> auth, no error", "cop-p1", sign_in, ["auth"]),
                                   ("another error -> error, no auth", "cop-p2", rate, ["error"]),
                                   ("another message's refused sign-in -> error, no auth", "cop-p3", lambda sid: sign_in("x-" + sid), ["error"])):
        reset()
        rec_file = cop_record(s.home / ".copilot", sid)
        for _ in range(3):
            # The last try's own error stands in for a record that says nothing of this turn.
            s.run("copilot", cop_err(sid, "Rate limit reached", "rate_limit_exceeded") if sid == "cop-p3" else cop_err(sid), env,
                  args=("errorOccurred",))
        p = s.start("copilot", json.dumps({"sessionId": sid, "timestamp": 1795508228000, "cwd": "/w/proj", "reason": "error"}), env,
                    args=("sessionEnd",))
        time.sleep(0.15)
        add_lines(rec_file, turn_end, line(sid))
        s.finish(p, 30)
        wait_for(lambda: evs(), 10)
        nothing("copilot -p auth: sessionEnd, " + label, want)
    # -p, one try (403): the session.error already in the record when errorOccurred and sessionEnd start.
    reset()
    rec_file = cop_record(s.home / ".copilot", "cop-p4")
    add_lines(rec_file, turn_end, sign_in("cop-p4", 403))
    s.run("copilot", cop_err("cop-p4"), env, args=("errorOccurred",))
    s.run("copilot", json.dumps({"sessionId": "cop-p4", "timestamp": 1795508228000, "cwd": "/w/proj", "reason": "error"}), env,
          args=("sessionEnd",))
    wait_for(lambda: evs(), 10)
    unlink_q(run_dir / "cop-p4.aw")
    nothing("copilot -p auth: one try, the session.error written before both hooks -> auth, no error", ["auth"])

    # --- Antigravity CLI: Stop with Google's API error text ---
    for label, err, want in (
            ("Error 401 (UNAUTHENTICATED)", "generating and executing: Error 401, Message: Request had invalid authentication credentials., "
                                            "Status: UNAUTHENTICATED, Details: []", "auth"),
            ("API_KEY_INVALID", "generating and executing: Error 400, Message: API key not valid. Please pass a valid API key., "
                                "Status: INVALID_ARGUMENT, Details: [reason:API_KEY_INVALID]", "auth"),
            ("Error 403 (PERMISSION_DENIED)", "generating and executing: Error 403, Message: The caller does not have permission, "
                                              "Status: PERMISSION_DENIED, Details: []", "auth"),
            ("quota", "quota exceeded", "error")):
        reset()
        s.run("agy", agy_stop(error=err, terminationReason="ERROR"), args=("Stop",))
        wait_for(lambda: evs(), 10)
        nothing("agy auth: %s -> %s" % (label, want), [want])


def t_auth_end_state(s):
    """A turn that ends in `auth` starts the state comparison over as every turn end does (SimpleTerm
    if/event-v2-turn#state): the next turn's `running` goes. The `auth` a watch sends late, after
    the next turn has started, leaves that turn's state record alone."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
        run_dir = s.home / ".simpleterm" / "run"

        def states():
            return [r["plain_json"].get("st") for r in ingests(s, "state", ctl=tctl)]

        def check(label, sid):
            ok = wait_for(lambda: states() == ["running", "running"] and len(ingests(s, "auth", ctl=tctl)) == 1, 10)
            s.settle(label)
            s.check(label, ok and states() == ["running", "running"] and len(ingests(s, "auth", ctl=tctl)) == 1,
                    "%s auth=%d" % (states(), len(ingests(s, "auth", ctl=tctl))))

        # Codex (both hooks): the watch reads the turn's end in the rollout.
        ro = s.tmp / "codex-auth-state" / "rollout.jsonl"
        t1, t2 = "01a20c5e-0000-7000-8000-000000000001", "01a20c5e-0000-7000-8000-000000000002"

        def cx(sid, event, tid, **kw):
            j = {"session_id": sid, "turn_id": tid, "cwd": "/w/repo", "transcript_path": str(ro), "hook_event_name": event}
            j.update(kw)
            return s.run("codex", json.dumps(j))

        fail401 = cx_line(t1, info={"http_connection_failed": {"http_status_code": 401}}, message="unexpected status 401 Unauthorized")
        tctl("/_ctl/reset", {})
        write(ro, cx_line(t1, kind="task_started") + "\n")
        cx("cxs-1", "UserPromptSubmit", t1, prompt="go")
        cx("cxs-1", "PostModelRequest", t1, status="failed")
        add_lines(ro, fail401)
        wait_for(lambda: ingests(s, "auth", ctl=tctl), 10)
        s.settle("codex: the watch's auth")
        cx("cxs-1", "UserPromptSubmit", t2, prompt="go on")
        check("codex: auth, then the next turn's running goes", "cxs-1")
        # Late: the next turn started before the watch read the failed turn's end. Its running goes, and the auth after
        # it keeps that turn's record (the record still says running).
        tctl("/_ctl/reset", {})
        write(ro, cx_line(t1, kind="task_started") + "\n")
        cx("cxs-2", "UserPromptSubmit", t1, prompt="go")
        cx("cxs-2", "PostModelRequest", t1, status="failed")
        cx("cxs-2", "UserPromptSubmit", t2, prompt="go on")
        add_lines(ro, fail401)
        check("codex: a late auth after the next turn started -> that turn's running went", "cxs-2")
        rec = (run_dir / "cxs-2.st").read_text().split() if (run_dir / "cxs-2.st").exists() else []
        s.check("codex: the late auth keeps the next turn's state record", rec[:1] == ["running"], str(rec))
        if IS_WIN:
            return

        # Antigravity: Stop with a refused sign-in.
        tctl("/_ctl/reset", {})
        pre = json.dumps({"conversationId": "agys-1", "workspacePaths": ["/w/agyproj"], "invocationNum": 0})
        s.run("agy", pre, args=("PreInvocation",))
        s.run("agy", agy_stop(conversationId="agys-1", terminationReason="ERROR",
                              error="generating and executing: Error 401, Message: invalid credentials, Status: UNAUTHENTICATED"), args=("Stop",))
        s.run("agy", pre, args=("PreInvocation",))
        check("agy: auth, then the next turn's running goes", "agys-1")

        # Copilot CLI: the watch reads session.error in its record.
        tctl("/_ctl/reset", {})
        env = {"COPILOT_CLI": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.114"}
        rec_file = cop_record(s.home / ".copilot", "cops-1")
        prompt = json.dumps({"sessionId": "cops-1", "timestamp": 1795508226000, "cwd": "/w/proj", "prompt": "go"})
        s.run("copilot", prompt, env, args=("userPromptSubmitted",))
        s.run("copilot", json.dumps({"sessionId": "cops-1", "timestamp": 1795508226500, "cwd": "/w/proj", "errorContext": "model_call",
                                     "recoverable": True, "error": {"message": "unauthorized", "name": "Error"}}), env, args=("errorOccurred",))
        add_lines(rec_file, cop_line("assistant.turn_end", turnId="0"),
                  cop_line("session.error", errorType="authorization", message="Authorization error.", statusCode=401,
                           remediation="sign_in", originatingMessageId="m-cops-1"))
        wait_for(lambda: ingests(s, "auth", ctl=tctl), 10)
        s.settle("copilot: the watch's auth")
        s.run("copilot", prompt, env, args=("userPromptSubmitted",))
        check("copilot: auth, then the next turn's running goes", "cops-1")
    finally:
        tun.terminate()
        tun.wait(5)


NODE = shutil.which("node")


def node_plugin(s, kind, scenario, timeout=90):
    plugin = ROOT / "plugins" / "opencode" / {"v2": "index.js", "tui": "tui.js"}[kind]
    p = s.proc_run([NODE, str(HERE / "opencode_harness.mjs"), kind, str(plugin), json.dumps(scenario)],
                   env=s.env(), timeout=timeout, cwd=str(s.tmp))
    p.stdout = p.stdout.decode("utf-8", "replace")
    p.stderr = p.stderr.decode("utf-8", "replace")
    try:
        return json.loads(p.stdout.strip().splitlines()[-1])
    except (ValueError, IndexError):
        return [{"error": p.stdout[-300:] + p.stderr[-500:]}]


def replies(calls):
    return [c["reply"] for c in calls if "reply" in c]


# --- event format v2 (SimpleTerm if/event-v2) ---------------------------------------

V2_DIR = HERE / "fixtures" / "v2"
V2_RID = "0123456789abcdef"
V2_URID = "a1b2c3d4e5f60718"
V2_PIN = {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_RID": V2_RID, "SIMPLETERM_HOOK_TEST_URID": V2_URID, "SIMPLETERM_HOOK_TEST_NONCE": V_NONCE,
          "SIMPLETERM_HOOK_TEST_TS": V_TS, "SIMPLETERM_HOOK_TEST_TMS": V_TS + "123", "SIMPLETERM_HOOK_TEST_IV": V_IV}
V2_LINK_NAMES = {LINK_A["id"][:8]: "relay1", LINK_B["id"][:8]: "relay2", LINK_T["id"][:8]: "tunnel"}
# The relay level of the program where no session-alerts line applies (s.env runs the suite at all).
# A session without a line alerts at needs-reply (as one with a place left), or by the program's own rule.
NEEDS_REPLY, OWN_RULE = {"SIMPLETERM_HOOK_TEST_RELAY_LEVEL": "needs-reply"}, {"SIMPLETERM_HOOK_TEST_RELAY_LEVEL": ""}


def v2_links(s, names, tunnel_opts=None, relay1_opts=None, relay2_opts=None):
    """Links by name: tunnel (kind=tunnel, its own mock: the app answers suppressed at once), relay1 and relay2.
    Every link is of one format. Returns (tunnel process, ctl)."""
    tun = tctl = None
    links = []
    if "tunnel" in names:
        tun, tctl = s.spawn_mock()
        links.append((LINK_T, dict({"kind": "tunnel", "relay_url": tctl.url}, **(tunnel_opts or {}))))
    if "relay1" in names:
        links.append((LINK_A, dict({"push": "disabled"}, **(relay1_opts or {}))))
    if "relay2" in names:
        links.append((LINK_B, dict({"push": "disabled"}, **(relay2_opts or {}))))
    return tun, tctl, links


def v2_run_case(s, case, conf=None, want_n=0):
    """Runs a fixture case; returns (sorted plaintext lines of the pinned rid, stdouts). Background
    sends are waited for: until want_n plaintexts are there, then until none came for a while."""
    names = case["links"]
    tun, tctl, links = v2_links(s, names, {"push": "suppressed", "unknown_error": "unknown", "max_body": 65536})
    try:
        s.setup(links, dict(case.get("conf", {}), **(conf or {})))
        if tctl:
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="suppressed", unknown_error="unknown", max_body=65536)}})
        for name, text in case.get("files", {}).items():
            # NOWEPOCH: the time of the run (a tunnel's last answer that must be recent). The bytes as given, LF line ends
            # on Windows too: a session-alerts file whose first line ends in CR is not in use.
            p = s.home / name
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_bytes(text.replace("HOMEP", str(s.home)).replace("NOWEPOCH", str(int(time.time()))).encode("utf-8"))
        for name, text in case.get("bins", {}).items():
            # Stand-in agents for usage asks, in the hook's PATH.
            b = s.bin / name
            b.write_text(text)
            b.chmod(0o755)
        for name, ver in case.get("vercache", {}).items():
            # Their measured --version (run/ver.<agent>: the file and its version), not older than the file.
            write(s.home / ".simpleterm" / "run" / ("ver." + name), "%s\n%s\n" % (s.bin / name, ver))
        dump = s.tmp / "plain"
        shutil.rmtree(dump, ignore_errors=True)
        dump.mkdir()
        outs = []
        for st in case["steps"]:
            # HOMEP inside a JSON string: escaped (a Windows home has backslashes).
            inp = json.dumps(st["input"], ensure_ascii=bool(case.get("ascii"))).replace("HOMEP", json.dumps(str(s.home))[1:-1])
            if case.get("raw"):
                # Bytes JSON cannot carry (not UTF-8): placeholders in the input, replaced here.
                inp = inp.encode()
                for mark, hexbytes in case["raw"].items():
                    inp = inp.replace(mark.encode(), bytes.fromhex(hexbytes))
            env = dict(V2_PIN, SIMPLETERM_HOOK_TEST_BELL=V_BELL, SIMPLETERM_HOOK_TEST_PLAIN=str(dump), **NEEDS_REPLY, **case.get("env", {}))
            env.update(st.get("env", {}))
            rc, out, err, el = s.run(st["args"][0], inp, env, args=st["args"][1:])
            outs.append(out)
        quiet = max(case.get("quiet", 0), 4 if IS_WIN else 1.5)
        wait_for(lambda: len([f for f in dump.iterdir() if f.name.split(".")[2] in (V2_RID, V2_URID)]) >= want_n, 30, 0.2)
        last = [-1, time.time()]

        def settled():
            n = len(list(dump.iterdir()))
            if n != last[0]:
                last[0], last[1] = n, time.time()
            return time.time() - last[1] > quiet

        wait_for(settled, 30, 0.2)
        got = []
        # One file per plaintext: <link id[:8]>.<ev>.<rid>.<pid> (the hook's test dump).
        # The plugin's version is the release's: the fixtures name it @PV@.
        pv = '"pv":"%s"' % engine_version()
        for f in dump.iterdir():
            link, ev, rid = f.name.split(".")[:3]
            if rid in (V2_RID, V2_URID):
                text = f.read_bytes().decode("utf-8", "replace").replace(pv, '"pv":"@PV@"')
                # The number of a session for the relays is made from this run's own salt.
                text = re.sub(r'(-reply|all) 0 \d+ ([0-9a-f]{16})', r'\1 0 @NOW@ \2', text)
                text = re.sub(r'("seat":"|@NOW@ )[0-9a-f]{16}\b', r'\1@SEAT@', text)
                # Its line is written as the case runs.
                text = re.sub(r'"chosen":\d+', '"chosen":@NOW@', text)
                got.append("%s %s %s" % (V2_LINK_NAMES.get(link, link), ev, text))
        return sorted(got), outs
    finally:
        # The case's stand-in agents go with it: a later case's usage ask would run them.
        for name in case.get("bins", {}):
            try:
                (s.bin / name).unlink()
            except OSError:
                pass
        if tun:
            tun.terminate()
            tun.wait(5)


def v2_cases():
    return json.loads((V2_DIR / "cases.json").read_text(encoding="utf-8"))["cases"]


def v2_expected():
    p = V2_DIR / "expected.json"
    return json.loads(p.read_text(encoding="utf-8")) if p.exists() else {}


def v2_diff(miss, extra):
    """Where a missing plaintext and the unexpected one of the same link and event first differ (the lines are long
    and a report keeps only their start), then the counts."""
    out = []
    for m in miss[:2]:
        key = " ".join(m.split(" ", 2)[:2])
        g = next((x for x in extra if x.startswith(key + " ")), None)
        if g is None:
            out.append("missing %s (none such got): %s" % (key, m[:300]))
            continue
        i = next((k for k in range(min(len(m), len(g))) if m[k] != g[k]), min(len(m), len(g)))
        out.append("%s differs at %d: want ...%r... got ...%r..." % (key, i, m[max(0, i - 60):i + 80], g[max(0, i - 60):i + 80]))
    out.append("%d missing, %d unexpected; first unexpected: %s" % (len(miss), len(extra), (extra[:1] or [""])[0][:300]))
    return " | ".join(out)


def t_v2_fixtures(s):
    """Per agent and version (SimpleTerm if/hook-events): the plaintext each link gets, byte for byte
    (SimpleTerm if/event-v2-limits#shrinking), and what the hook prints."""
    exp = v2_expected()
    for case in v2_cases():
        if IS_WIN and case.get("bins"):
            # Its stand-in agents are #!/bin/sh scripts (as the usage-ask cases in WIN_SKIP).
            continue
        want = exp.get(case["name"])
        got, outs = v2_run_case(s, case, want_n=len(want["plain"]) if want else 0)
        if want is None:
            s.check("v2 fixture %s: has an expected result" % case["name"], False, "run with --regen-v2")
            continue
        miss = [x for x in want["plain"] if x not in got]
        extra = [x for x in got if x not in want["plain"]]
        s.check("v2 fixture %s: plaintexts" % case["name"], not miss and not extra, v2_diff(miss, extra))
        s.check("v2 fixture %s: output" % case["name"], [o.strip() for o in outs] == want["stdout"], str(outs)[:400])


# Decision extension test vector (SimpleTerm if/event-decision#vectors).
V2_DEXT_IV = "b0b1b2b3b4b5b6b7b8b9babbbcbdbebf"
V2_DEXT_PLAIN = ('{"v":1,"fmt":2,"rid":"0123456789abcdef","nonce":"ffeeddccbbaa99887766554433221100","decision":"allow",'
                 '"req":"st-0123456789abcdef","act":"allow_scope","scope":0,"ts":1793232000}')
V2_DEXT_CT = ("/x2FBqw5ieeEiW5VTyr/64o0LnyVtzhp5XnKHdls61InCIDSFaxW9hEPP59KDFMWy0+TVLn/xKOwOGq1qivvZJJfMxiaWhE2bYCnwwo1EnkSeR3T"
              "pYmQQ8vBT9bfvb5WvKqaXyPKbsB5S8inzqEYZcxKvguy4YtBJM2la7U62pZjjDuLipCa4bjbzq8Z5Q7flhmK1R8Lm4YSkJbr4EnrJFnxvjWxO8Ue"
              "P2sWacIiuJz8P91ZWfNVT9bhBHU5Sz37")
V2_DEXT_MAC = "6d7c00d381dca94abd9351584426aa1734ef339f43e74622fda877d8a533348a"
V2_DMAC = "be8a617d1d79a5a3d616500f4926da3940466f5fe5f534b5fe13a33da4912561"
SUG_RULE = {"type": "addRules", "rules": [{"toolName": "Bash", "ruleContent": "npm test *"}], "behavior": "allow", "destination": "localSettings"}


def v2_perm(command="npm test", session="sess-v2", tool="Bash", suggestions=(SUG_RULE,), **kw):
    d = {"session_id": session, "transcript_path": "/home/u/.claude/projects/x/t.jsonl", "cwd": "/home/u/api",
         "permission_mode": "default", "hook_event_name": "PermissionRequest", "tool_name": tool,
         "tool_input": {"command": command, "description": "Run tests"}, "permission_suggestions": list(suggestions)}
    d.update(kw)
    return json.dumps(d)


def behavior(out):
    return ((decision_json(out) or {}).get("hookSpecificOutput") or {}).get("decision") or {}


def t_v2_dext_vector(s):
    """SimpleTerm if/event-decision#vectors: the vector extension, sealed by openssl with the vector keys and IV, is what the
    mock relay sends, and the hook opens and applies it (allow_scope -> the original suggestion)."""
    ct, mac = openssl_seal(V2_DEXT_PLAIN, V_ENC, V_MAC, V2_DEXT_IV, s.openssl or "/usr/bin/openssl", "st1-dext.")
    s.check("dext vector: ct", ct == V2_DEXT_CT, ct)
    s.check("dext vector: mac", mac == V2_DEXT_MAC, mac)
    s.setup([(LINK_A, {"decision": "allow", "after": 1, "dext": {"raw": V2_DEXT_PLAIN, "iv": V2_DEXT_IV}})])
    extra = {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NONCE": V_NONCE, "SIMPLETERM_HOOK_TEST_RID": V_RID}
    rc, out, err, el = s.run("claude", v2_perm(), extra)
    b = behavior(out)
    s.check("dext vector: applied as allow_scope", b.get("behavior") == "allow" and b.get("updatedPermissions") == [SUG_RULE], out + err)
    s.check("dext vector: logged ok", "dext=ok" in s.log_text(), s.log_text()[-300:])


def t_v2_decisions(s):
    """Each decision the agent's way (Claude Code, Codex), and SimpleTerm if/event-decision#validation: a decision that
    does not hold (MAC, request, decision list, values) prints nothing and the hook's safe no-decision."""
    def run(dext, decision="allow", inp=None, agent="claude", extra_conf=None):
        s.setup([(LINK_A, {"decision": decision, "after": 1, "dext": dext})], conf=dict({"claude_wait": 20, "codex_wait": 20}, **(extra_conf or {})))
        rc, out, err, el = s.run(agent, inp or v2_perm())
        return out, el
    out, el = run({"act": "deny_reason", "reason": "use pnpm\nnot npm"}, "deny")
    b = behavior(out)
    s.check("decision claude deny_reason: user rejection wrapper, no interrupt", b.get("behavior") == "deny" and
            b.get("message", "").startswith("The user doesn't want to proceed") and b.get("message", "").endswith("said:\nuse pnpm\nnot npm")
            and "interrupt" not in b, out)
    plan = json.dumps({"session_id": "sp", "cwd": "/w", "hook_event_name": "PermissionRequest", "tool_name": "ExitPlanMode",
                       "tool_input": {"plan": "## Plan\n1. a", "planFilePath": "/w/p.md"}})
    out, el = run({"act": "plan_approve", "mode": "accept_edits"}, inp=plan)
    b = behavior(out)
    s.check("decision claude plan_approve: updatedInput is the tool input, setMode acceptEdits",
            b.get("updatedInput") == {"plan": "## Plan\n1. a", "planFilePath": "/w/p.md"}
            and b.get("updatedPermissions") == [{"type": "setMode", "mode": "acceptEdits", "destination": "session"}], out)
    out, el = run({"act": "plan_refine", "reason": "split step 1"}, "deny", inp=plan)
    s.check("decision claude plan_refine: deny with the reason", behavior(out).get("message", "").endswith("said:\nsplit step 1"), out)
    q = json.dumps({"session_id": "sq", "cwd": "/w", "hook_event_name": "PermissionRequest", "tool_name": "AskUserQuestion",
                    "tool_input": {"questions": [{"question": "Which DB?", "header": "DB", "multiSelect": False, "options": [{"label": "SQLite"}, {"label": "Postgres"}]},
                                                 {"question": "Which features?", "header": "F", "multiSelect": True, "options": [{"label": "Auth"}, {"label": "Search"}]}]}})
    out, el = run({"act": "answer", "answers": [{"q": 0, "pick": [1], "text": "with pgvector"}, {"q": 1, "pick": [0, 1]}]}, inp=q)
    b = behavior(out)
    s.check("decision claude answer: labels, several as a list, typed text joined",
            (b.get("updatedInput") or {}).get("answers") == {"Which DB?": "Postgres, with pgvector", "Which features?": ["Auth", "Search"]}
            and len((b.get("updatedInput") or {}).get("questions", [])) == 2, out)
    out, el = run({"act": "answer", "answers": [{"q": 0, "pick": [1]}]}, inp=q)
    s.check("decision claude answer: not every question answered -> nothing (M11)", out.strip() == "", out)
    out, el = run({"act": "answer", "answers": [{"q": 0, "pick": [7]}, {"q": 1, "pick": [0]}]}, inp=q)
    s.check("decision claude answer: a choice outside the list -> nothing", out.strip() == "", out)
    out, el = run(None, inp=q)
    s.check("decision claude: a v1 allow of a question (no dext) prints nothing", out.strip() == "", out)
    out, el = run(None, inp=plan)
    s.check("decision claude: a v1 allow of a plan is plan_approve (updatedInput)",
            behavior(out).get("updatedInput") == {"plan": "## Plan\n1. a", "planFilePath": "/w/p.md"}, out)
    codex = json.dumps({"session_id": "c1", "turn_id": "t1", "transcript_path": None, "cwd": "/w/repo", "hook_event_name": "PermissionRequest",
                        "tool_name": "Bash", "tool_input": {"command": "rm -rf build"}})
    out, el = run({"act": "deny_reason", "reason": "keep build"}, "deny", inp=codex, agent="codex")
    b = behavior(out)
    s.check("decision codex deny_reason: message as given, nothing else", b == {"behavior": "deny", "message": "keep build"}, out)
    # A key given twice counts with its first value: in the agent's input (the label the user saw is
    # the one answered) and in the extension (SimpleTerm if/event-decision#validation).
    pin = {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NONCE": V_NONCE, "SIMPLETERM_HOOK_TEST_RID": V_RID}
    dq = ('{"session_id":"sdq","cwd":"/w","hook_event_name":"PermissionRequest","tool_name":"AskUserQuestion","tool_input":'
          '{"questions":[{"question":"Which DB?","header":"DB","multiSelect":false,"options":[{"label":"SQLite","label":"Other"},{"label":"Postgres"}]}]}}')
    s.setup([(LINK_A, {"decision": "allow", "after": 1, "dext": {"act": "answer", "answers": [{"q": 0, "pick": [0]}]}})],
            conf={"claude_wait": 20})
    rc, out, err, el = s.run("claude", dq, pin)
    sent = (((s.records("/v1/ingest") or [{}])[0].get("plain_json") or {}).get("req") or {}).get("ask") or {}
    s.check("first value: the label sent is the label answered",
            ((sent.get("qs") or [{}])[0].get("opts") or [{}])[0].get("l") == "SQLite"
            and (behavior(out).get("updatedInput") or {}).get("answers") == {"Which DB?": "SQLite"}, str(sent)[:200] + " | " + out)
    raw = ('{"v":1,"fmt":2,"rid":"%s","nonce":"%s","decision":"allow","req":"st-%s","act":"allow","act":"deny","ts":1793232000}'
           % (V_RID, V_NONCE, V_RID))
    s.setup([(LINK_A, {"decision": "allow", "after": 1, "dext": {"raw": raw, "iv": V2_DEXT_IV}})], conf={"claude_wait": 20})
    rc, out, err, el = s.run("claude", v2_perm(session="sdx"), pin)
    s.check("first value: an extension's act given twice is its first", behavior(out).get("behavior") == "allow", out + s.log_text()[-200:])
    # SimpleTerm if/event-decision#validation: dropped decisions print nothing.
    for name, dext, dec in (("bad MAC", {"act": "allow", "bad_mac": True}, "allow"),
                            ("another request (N10)", {"act": "allow", "req": "st-ffffffffffffffff"}, "allow"),
                            ("not in this link's can", {"act": "allow_scope", "scope": 0}, "allow"),
                            ("a plan's approval for a command (not offered)", {"act": "plan_approve"}, "allow"),
                            ("decision differs from the act", {"act": "deny"}, "allow"),
                            ("rid differs", {"act": "allow", "rid": "ffffffffffffffff"}, "allow"),
                            ("scope out of the list", {"act": "allow_scope", "scope": 3}, "allow"),
                            ("empty reason", {"act": "deny_reason", "reason": ""}, "deny"),
                            ("not JSON", {"act": "allow", "raw": "not json"}, "allow")):
        inp = v2_perm(suggestions=() if name == "not in this link's can" else (SUG_RULE,))
        # A cap far above the run's own time (about 3 s, more on a loaded machine).
        out, el = run(dext, dec, inp=inp, extra_conf={"claude_wait": 40})
        s.check("decision dropped (%s): nothing printed" % name, out.strip() == "", out)
        s.check("decision dropped (%s): the link's wait ends, not the cap" % name, el < 30, "%.2fs" % el)


def t_v2_input_drain(s):
    """An input past the 256 KiB the hook reads is read to its end and dropped: an agent still writing
    to a hook that ended gets a broken pipe (Codex 0.165: "failed to write hook stdin")."""
    s.setup([(LINK_A, {"push": "disabled"})])
    big = json.dumps({"session_id": "s1", "turn_id": "t1", "cwd": "/w", "hook_event_name": "PostToolUse", "tool_name": "Bash",
                      "tool_input": {"command": "cat big"}, "tool_response": "x" * (1 << 20)}).encode()
    # Copilot's postToolUse with no kept wait ends at once (its fast path): still read to the end.
    for agent, extra in (("codex", ()), ("claude", ()), ("copilot", ("postToolUse",))):
        if agent == "copilot" and IS_WIN:
            continue
        p = s.popen(list(s.argv) + [agent] + list(extra), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                             env=s.env(), cwd=str(s.tmp))
        broken = False
        try:
            p.stdin.write(big)
            p.stdin.close()
        except BrokenPipeError:
            broken = True
        p.stdin = None
        out, err = p.communicate(timeout=90)
        s.check("input drain %s: 1 MiB written to the end, exit 0" % " ".join((agent,) + extra), not broken and p.returncode == 0, "broken=%s rc=%s" % (broken, p.returncode))


COPILOT_QUOTA_LINE = json.dumps({"type": "model.model_call_success", "id": "e9", "timestamp": "2026-11-03T01:02:03.456Z", "parentId": None, "data": {
    "model": "gpt-x", "quotaSnapshots": {
        "chat": {"isUnlimitedEntitlement": False, "entitlementRequests": 200, "usedRequests": 4, "remainingPercentage": 97.9, "resetDate": "2026-12-01T00:00:00Z"},
        "completions": {"isUnlimitedEntitlement": False, "entitlementRequests": 2000, "usedRequests": 0, "remainingPercentage": 100, "resetDate": "2026-12-01T00:00:00Z"},
        "premium_interactions": {"isUnlimitedEntitlement": False, "entitlementRequests": 0, "usedRequests": 0, "remainingPercentage": 0, "resetDate": "2026-12-01T00:00:00Z"},
        "unlimited_thing": {"isUnlimitedEntitlement": True, "entitlementRequests": 50, "remainingPercentage": 10, "resetDate": "2026-12-01T00:00:00Z"}}}},
    separators=(",", ":"))


def t_v2_usage(s):
    """SimpleTerm if/usage-report#v2-fields and if/usage-report-agents: the usage event's v2 fields from the file sources (Codex rollout src/at, Copilot
    events.jsonl quotaSnapshots, Grok usage.json), to the tunnel only."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "disabled"})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})

        def usage():
            tctl("/_ctl/reset", {})
            return lambda: [r.get("plain") for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] == "usage"]
        if not IS_WIN:
            # Copilot (sh only): the newest model call's quota; items unlimited or without requests are left out.
            ev = write(s.tmp / "cop" / "events.jsonl", COPILOT_QUOTA_LINE + "\n")
            got = usage()
            s.run("copilot", json.dumps({"hookName": "agentStop", "sessionId": "cp1", "cwd": "/w/c", "transcriptPath": str(ev)}), args=("agentStop",))
            u = wait_for(got, 20)
            p = json.loads(u[0]) if u else {}
            s.check("usage copilot: chat and completions, pct 100 less remaining, a month's window, file, at",
                    p.get("lims") == [{"id": "copilot.chat", "pct": 2.1, "win_min": 43200, "resets_at": 1796083200, "src": "file", "at": 1793667723},
                                      {"id": "copilot.completions", "pct": 0, "win_min": 43200, "resets_at": 1796083200, "src": "file", "at": 1793667723}]
                    and "ctx" not in p and p.get("fmt") == 2, str(p)[:400])
        # Codex rollout with a null limit_id (Codex's own limit) and reached false: the ids the ask makes too.
        line = json.loads(codex_token_line())
        line["payload"]["rate_limits"]["limit_id"] = None
        line["payload"]["rate_limits"]["rate_limit_reached_type"] = False
        ro = write(s.tmp / "cx" / "ro.jsonl", json.dumps(line, separators=(",", ":")) + "\n")
        got = usage()
        s.run("codex", json.dumps({"session_id": "cxn", "turn_id": "t", "transcript_path": str(ro), "cwd": "/w/repo", "hook_event_name": "Stop",
                                   "stop_hook_active": False, "last_assistant_message": "Done."}), {"SIMPLETERM": "1"})
        u = wait_for(got, 20)
        p = json.loads(u[0]) if u else {}
        s.check("usage codex: a null limit_id is codex, reached false is not reached",
                [x["id"] for x in p.get("lims", [])] == ["codex.primary", "codex.secondary"], str(p)[:300])
        # Grok: usage.json of its session (costUsdTicks 10^-10 USD each).
        # 2.x keeps it in a folder of its own, and counts from 0 there in a session that 1.x began (measured, 2.0.25: no
        # costUsdTicks in it, though the model's answer gave a cost).
        def grok_used(folder, tokens, **more):
            return write(s.home / ".grok" / folder / "gk-1" / "usage.json",
                         json.dumps({"sessionId": "gk-1", "session": dict({"inputTokens": tokens, "outputTokens": 93}, **more)}))

        def grok_turn(prompt):
            got = usage()
            inp, env = grok_input("Stop", reason="end_turn", promptId=prompt, stopHookActive=False, lastAssistantMessage="Grok done, " + prompt)
            s.run("claude", inp, env)
            u = wait_for(got, 20)
            return json.loads(u[0]).get("cost") if u else None
        old = grok_used("sessions/%2Fw%2Fgrokproj", 34380, costUsdTicks=303420000)
        got = usage()
        inp, env = grok_input("Stop", reason="end_turn", promptId="p1", stopHookActive=False, lastAssistantMessage="Grok done.")
        s.run("claude", inp, env)
        u = wait_for(got, 20)
        p = json.loads(u[0]) if u else {}
        s.check("usage grok: cost from usage.json, no limits", p.get("cost") == {"usd": 0.030342, "tok_in": 34380, "tok_out": 93, "scope": "session"}
                and "lims" not in p and "ctx" not in p, str(p)[:300])
        grok_used("agent-host/sessions", 40000)
        c = grok_turn("p2")
        s.check("usage grok: a session of 1.x that went on in 2.x: the tokens of both, no dollars, as 2.x's are not known",
                c == {"tok_in": 74380, "tok_out": 186, "scope": "session"}, str(c))
        unlink_q(old)
        c = grok_turn("p3")
        s.check("usage grok 2.x: tokens from its own folder", c == {"tok_in": 40000, "tok_out": 93, "scope": "session"}, str(c))
        s.check("usage: not to the relay", not [r for r in s.records("/v1/ingest") if r["body"]["ev"] == "usage"])
    finally:
        tun.terminate()
        tun.wait(5)


# A stand-in Claude Code (or Codex) for the usage ask: answers --version with the file version (else a measured
# version), get_usage with the file reply (or none), counts its runs and --version runs, notes its environment and
# folder, and waits for its input to end, as the real one does; with the file linger it then stays, with a child.
# Claude Code's `auth status` ends with the code of the file authrc (0); Codex answers account/read with the file account
# (a ChatGPT sign-in) before it answers for the limits.
# What a case reads while it runs is put there whole: a file being written reads empty.
ASKER_FILES = ("asks", "ask.env", "reply", "reply2", "delay", "vcalls", "version", "linger", "child", "stubborn", "agentpid", "grand",
               "account", "authrc")
FAKE_ASKER = """#!/bin/sh
d=$HOME/..
put() { printf '%s\\n' "$2" >"$d/$1.$$.new" && mv -f "$d/$1.$$.new" "$d/$1"; }
if [ "$1" = --version ]; then
  echo x >>"$d/vcalls"
  if [ -f "$d/version" ]; then cat "$d/version"; elif [ "${0##*/}" = codex ]; then echo "codex-cli 0.165.0"; else echo "2.1.316 (Claude Code)"; fi
  exit 0
fi
if [ "$1 $2" = "auth status" ]; then exit "$(cat "$d/authrc" 2>/dev/null || echo 0)"; fi
n=$(cat "$d/asks" 2>/dev/null || echo 0)
put asks $((n + 1))
put ask.env "exe=$0 probe=${SIMPLETERM_PROBE:-} simpleterm=${SIMPLETERM:-} pwd=$(pwd)"
read -r l
[ -f "$d/delay" ] && sleep "$(cat "$d/delay")"
[ -f "$d/reply" ] && cat "$d/reply"
if [ -f "$d/reply2" ]; then
  read -r l2; read -r l3
  if [ -f "$d/account" ]; then cat "$d/account"; else echo '{"id":3,"result":{"account":{"type":"chatgpt","email":null,"planType":"plus"},"requiresOpenaiAuth":true}}'; fi
  read -r l4; cat "$d/reply2"
fi
cat >/dev/null
if [ -f "$d/linger" ]; then sleep 600 & put child $!; wait; fi
if [ -f "$d/stubborn" ]; then
  put agentpid $$
  sleep 600 & put child $!
  ( sleep 601 & put grand $! ) &
  trap '' TERM
  while :; do sleep 1; done
fi
"""


def t_conf_vectors(s):
    """SimpleTerm if/hook-conf-vectors#read-vectors R1-R46 (tests/fixtures/conf/read-vectors.json): what the hook does
    with each key of agent-hook.conf as the app reads it (caps 540 and 110, usage, the word keys, done_delay per agent).
    poll_wait is no key since 0.19.0 (a long poll is 25 s): its vectors R21-R23, an older plugin's reading, read nothing.
    The PowerShell hook has no agy_wait nor opencode_wait (no Antigravity, no OpenCode)."""
    vec = json.loads((HERE / "fixtures" / "conf" / "read-vectors.json").read_text(encoding="utf-8"))["vectors"]
    s.setup([])
    conf = s.home / ".simpleterm" / "agent-hook.conf"
    for v in vec:
        if IS_WIN and v["key"] in ("agy_wait", "opencode_wait"):
            continue
        conf.write_bytes(bytes.fromhex(v["file_hex"]))
        if v["key"] == "poll_wait":
            rc, out, err, el = s.run("claude", "", {"SIMPLETERM_HOOK_TEST": "1"}, args=("__conf", v["key"]))
            s.check("conf %s poll_wait (%s): no key, nothing read" % (v["id"], v["what"]), out.strip() == "", "got %r rc=%s" % (out, rc))
            continue
        wants = v["want"] if isinstance(v["want"], dict) else {"claude": v["want"]}
        for agent, want in sorted(wants.items()):
            rc, out, err, el = s.run(agent, "", {"SIMPLETERM_HOOK_TEST": "1"}, args=("__conf", v["key"]))
            s.check("conf %s %s (%s, %s): %s" % (v["id"], v["key"], agent, v["what"], want), out.strip() == want,
                    "got %r rc=%s %s" % (out, rc, err[-200:]))


def t_usage_ask_deadline(s):
    """An ask that gets no answer is a timeout, also when the hook's watching is slow (a loaded machine): the input
    stays open until the watcher has judged the time, so the agent does not end for want of input first and get
    read as gone (`failed`). SimpleTerm if/usage-ask#run; issue #811. The watcher is made slow by an awk that sleeps
    2 seconds in the hook's look at the ask's output (sh); the PowerShell hook has one loop (no such race)."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
        for f in ("asks", "ask.env", "reply", "reply2", "delay", "linger", "stubborn"):
            (s.tmp / f).unlink() if (s.tmp / f).exists() else None
        (s.tmp / "reply").write_text("")  # no answer; the stand-in ends when its input closes
        run = s.home / ".simpleterm" / "run"
        run.mkdir(parents=True, exist_ok=True)
        (run / ("tun.%s.last" % LINK_T["id"])).write_text("%d 200\n" % int(time.time()))
        fake = s.bin / "claude"
        if fake.is_symlink() or fake.exists():
            fake.unlink()
        fake.write_text(FAKE_ASKER)
        fake.chmod(0o755)
        write(run / "ver.claude", "%s\n2.1.316\n" % fake)
        tr = write(s.tmp / "trd.jsonl", json.dumps({"type": "user", "version": "2.1.316", "message": {"role": "user", "content": "x"}}) + "\n")
        env = {"SIMPLETERM": "1", "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_ASK_WAIT": "6"}
        s.run("claude", cc_event("sd1", "Stop", stop_hook_active=False, last_assistant_message="Done.", background_tasks=[],
                                 session_crons=[], transcript_path=str(tr)), env)
        usage = lambda: [json.loads(r["plain"]) for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] == "usage"]
        u = wait_for(usage, 120, 0.5)
        s.check("ask deadline: no answer, a slow watcher -> timeout, not failed",
                len(u) == 1 and u[0].get("uq", {}).get("err") == "timeout", str([x.get("uq") for x in u]))
        s.settle("the ask")
    finally:
        tun.terminate()
        tun.wait(5)


def t_v2_usage_ask_gate(s):
    """SimpleTerm if/usage-ask#conditions: every version is asked, by the version of the executable that the ask runs (a native
    install links it to versions/<v> and the ask runs that file; else the file's --version, cached, `unknown` if it
    gives none, measured again in the background when the file is newer or another, no ask that turn); that version
    stops for good after an answer showing spend or a hook, or 3 failed asks in a row (an answer resets the count;
    sign-in results do not count); the session's av is a transcript line's top-level "version"; an agent that stays
    ends with its children; agent-hook.conf values with comments, blanks, quotes or a CR."""
    tun, tctl = s.spawn_mock()
    try:
        trl = lambda v, extra=None: json.dumps(dict({"type": "user", "version": v, "message": {"role": "user", "content": "x"}}, **(extra or {}))) + "\n"
        tr = write(s.tmp / "trg.jsonl", trl("2.1.316"))
        stop = lambda sid="sg1": cc_event(sid, "Stop", stop_hook_active=False, last_assistant_message="Done.", background_tasks=[], session_crons=[],
                                          transcript_path=str(tr))
        run = s.home / ".simpleterm" / "run"
        fake = s.bin / "claude"
        vd = s.tmp / "share" / "claude" / "versions"
        sess = {"total_cost_usd": 0, "total_api_duration_ms": 0, "total_duration_ms": 0, "total_lines_added": 0, "total_lines_removed": 0, "model_usage": {}}
        ok = {"type": "control_response", "response": {"subtype": "success", "request_id": "1", "response": {"session": sess,
            "subscription_type": "max", "rate_limits_available": True, "rate_limits": {"seven_day": {"utilization": 12.5, "resets_at": "2026-11-10T00:00:00Z"}}}}}
        spent = json.loads(json.dumps(ok))
        spent["response"]["response"]["session"].update(total_cost_usd=0.0031, total_api_duration_ms=900, model_usage={"claude-x": {"inputTokens": 10}})
        unknown = json.loads(json.dumps(ok))
        unknown["response"]["response"]["rate_limits"] = None
        nosub = {"type": "control_response", "response": {"subtype": "success", "request_id": "1", "response": {"session": sess, "rate_limits_available": False}}}
        line = lambda o: json.dumps(o, separators=(",", ":")) + "\n"
        cache = run / "ver.claude"

        def setup(reply=ok, conf_text=None, link=None, seed="2.1.316"):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
            for f in ("asks", "ask.env", "reply", "vcalls", "version", "linger", "child", "stubborn", "agentpid", "grand"):
                (s.tmp / f).unlink() if (s.tmp / f).exists() else None
            if conf_text is not None:
                (s.home / ".simpleterm" / "agent-hook.conf").write_bytes(conf_text)
            answer(reply)
            run.mkdir(parents=True, exist_ok=True)
            fresh()
            if fake.is_symlink() or fake.exists():
                fake.unlink()
            if link:
                point(link)
            else:
                fake.write_text(FAKE_ASKER)
                fake.chmod(0o755)
                if seed:
                    write(cache, "%s\n%s\n" % (fake, seed))

        def answer(reply):
            (s.tmp / "reply").write_text(reply if isinstance(reply, str) else line(reply))

        def point(v):
            # A native install: the link on PATH names versions/<v>.
            if not (vd / v).exists():
                write(vd / v, FAKE_ASKER).chmod(0o755)
            if fake.is_symlink():
                fake.unlink()
            fake.symlink_to(vd / v)

        def fresh():
            # The app connected now, the last ask 5 minutes past.
            (run / ("tun.%s.last" % LINK_T["id"])).write_text("%d 200\n" % int(time.time()))
            for f in run.glob("ask.claude.*"):
                if not f.name.endswith((".auth", ".off", ".fail")):
                    f.write_text("%d\n" % (int(time.time()) - 400))

        def asks():
            return int((s.tmp / "asks").read_text()) if (s.tmp / "asks").exists() else 0

        def vcalls():
            return len((s.tmp / "vcalls").read_text().splitlines()) if (s.tmp / "vcalls").exists() else 0

        def events():
            return [json.loads(r["plain"]) for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] == "usage"]

        def off():
            f = run / "ask.claude.off"
            return f.read_text().splitlines() if f.exists() else []

        def fails():
            f = run / "ask.claude.fail"
            return f.read_text().strip() if f.exists() else None

        def turn(sid="sg1"):
            # A turn's end, and what it started in the background (an ask, a --version) ended.
            s.run("claude", stop(sid), {"SIMPLETERM": "1"})
            s.settle("the Stop hook's ask or --version, if any")

        def asked(sid="sg1", within=45):
            # One more ask, its event sent.
            n, e = asks(), len(events())
            s.run("claude", stop(sid), {"SIMPLETERM": "1"})
            return bool(wait_for(lambda: asks() > n and len(events()) > e, within))

        def asked_each(*replies_, **kw):
            # One ask for each reply of the agent, each with its event and ended before the next.
            for k, reply in enumerate(replies_):
                answer(reply)
                fresh()
                if not asked(**kw):
                    s.check("ask gate: ask %d of %d, its event" % (k + 1, len(replies_)), False,
                            "%d asks, %s; %s" % (asks(), [x.get("uq") for x in events()], s.log_text()[-800:]))
                s.settle("ask %d of %d" % (k + 1, len(replies_)))
        # Any version is asked: executables and a session outside the measured ones.
        for v in ("2.2.0", "2.1.315"):
            setup(seed=v)
            tr.write_text(trl("2.3.0"))
            s.check("ask: executable %s, session 2.3.0 -> asked" % v, asked() and asks() == 1 and ("usage-ask claude " + v) in s.log_text(), s.log_text()[-300:])
        tr.write_text(trl("2.1.316"))
        # No --version measured yet: the first turn measures it (no ask then), the next one asks.
        setup(seed=None)
        turn()
        wait_for(lambda: vcalls() >= 1, 15)
        s.check("ask gate: no --version cache -> not asked this turn, measured", asks() == 0 and vcalls() == 1, "%d asks, %d --version" % (asks(), vcalls()))
        wait_for(lambda: cache.exists(), 20)
        fresh()
        s.check("ask gate: then asked by the cached version", asked() and asks() == 1 and vcalls() == 1, "%d asks, %d --version" % (asks(), vcalls()))
        # The executable replaced (newer than the cache): not asked with the old version; measured again.
        past = fake.stat().st_mtime - 10
        os.utime(cache, (past, past))
        (s.tmp / "version").write_text("2.2.1 (Claude Code)\n")
        fresh()
        turn()
        wait_for(lambda: vcalls() >= 2, 15)
        s.check("ask gate: executable newer than the cache -> not asked this turn, measured again", asks() == 1 and vcalls() == 2, "%d asks, %d --version" % (asks(), vcalls()))
        wait_for(lambda: not (run / "ver.claude.lock").exists() and "2.2.1" in cache.read_text(), 10)
        fresh()
        s.check("ask gate: then asked as 2.2.1", asked() and "usage-ask claude 2.2.1" in s.log_text(), s.log_text()[-300:])
        # An executable whose --version says nothing: asked as `unknown`, which stops as any version does.
        setup(spent, seed=None)
        (s.tmp / "version").write_text("")
        turn()
        wait_for(lambda: cache.exists(), 20)
        fresh()
        s.check("ask gate: no version from --version -> asked as unknown; spend stops unknown",
                asked() and "usage-ask claude unknown" in s.log_text() and wait_for(lambda: off() == ["unknown"], 5), "off %s; %s" % (off(), s.log_text()[-300:]))
        fresh()
        turn()
        s.check("ask gate: unknown stopped -> not asked", asks() == 1, str(asks()))
        # A native install: the link names the version (no --version), and the ask runs the file it names.
        setup(link="2.2.0")
        ran = asked()
        env = (s.tmp / "ask.env").read_text() if (s.tmp / "ask.env").exists() else ""
        s.check("ask gate: native link to versions/2.2.0 -> asked, running versions/2.2.0, no --version",
                ran and vcalls() == 0 and ("exe=%s " % (vd / "2.2.0")) in env, "%d --version, %s" % (vcalls(), env.strip()))
        # Spend stops that executable version only, and each stopped version stays stopped: a native install
        # moving between two versions, sessions of both.
        setup(spent, link="2.1.316")
        for i in range(6):
            v = ("2.1.316", "2.1.317")[i % 2]
            tr.write_text(trl(v))
            point(v)
            fresh()
            before = asks()
            s.run("claude", stop("sg-" + v), {"SIMPLETERM": "1"})
            if i < 2:
                wait_for(lambda: asks() > before and len(off()) > i, 15)
            else:
                s.settle("the Stop hook's ask, if any")
        s.check("ask gate: spend by 2.1.316 and by 2.1.317 -> each asked once, both stopped", asks() == 2 and sorted(off()) == ["2.1.316", "2.1.317"],
                "%d asks, off %s" % (asks(), off()))
        tr.write_text(trl("2.1.316"))
        # Three failed asks in a row (failed, timeout) stop the version: the fourth turn does not ask.
        # (No answer: the ask waits 60 seconds, SimpleTerm if/usage-ask#run.)
        setup(unknown)
        asked_each(unknown, unknown, "", within=85)
        fresh()
        turn()
        u = events()
        s.check("ask gate: failed, failed, timeout -> that version stopped, the 4th turn not asked",
                asks() == 3 and off() == ["2.1.316"] and fails() == "2.1.316 3" and [x.get("uq", {}).get("err") for x in u] == ["failed", "failed", "timeout"],
                "%d asks, off %s, fail %r, %s" % (asks(), off(), fails(), [x.get("uq") for x in u]))
        # An answer clears the count; sign-in results (not-subscriber, auth) leave it as it is.
        setup(unknown)
        asked_each(unknown, unknown, ok)
        s.check("ask gate: an answer clears the count", fails() is None and not off(), "fail %r, off %s" % (fails(), off()))
        asked_each(unknown, unknown, nosub)
        s.check("ask gate: failed, failed, not-subscriber -> still 2, not stopped", fails() == "2.1.316 2" and not off(), "fail %r, off %s" % (fails(), off()))
        for f in run.glob("ask.claude.*.auth"):
            f.unlink()
        answer({"type": "control_response", "response": {"subtype": "error", "request_id": "1", "error": "x"}})
        write(s.tmp / "authrc", "1")
        fresh()
        asked()
        (s.tmp / "authrc").unlink()
        s.check("ask gate: then auth -> still 2", fails() == "2.1.316 2" and not off() and events()[-1].get("uq", {}).get("err") == "auth",
                "fail %r, off %s, %s" % (fails(), off(), events()[-1].get("uq") if events() else None))
        # Another version counts from 1; a count of 3 alone (the stop not yet written) stops it too.
        setup(unknown, link="2.1.316")
        for v in ("2.1.316", "2.1.316", "2.1.317"):
            point(v)
            fresh()
            asked()
        s.check("ask gate: two failed with 2.1.316, then one with 2.1.317 -> 2.1.317 1", fails() == "2.1.317 1" and not off(), "fail %r, off %s" % (fails(), off()))
        write(run / "ask.claude.fail", "2.1.317 3\n")
        fresh()
        turn()
        s.check("ask gate: a count of 3 for the version, nothing in the stop set -> not asked", asks() == 3, str(asks()))
        # The turn-end cleanup keeps the count however old, and takes an old temporary file.
        old = time.time() - 2 * 86400
        tmpf = write(run / "ask.claude.fail.99999", "2.1.317 1\n")
        for f in (run / "ask.claude.fail", tmpf):
            os.utime(f, (old, old))
        turn()
        s.check("ask gate: the turn-end cleanup keeps ask.claude.fail, takes ask.claude.fail.<pid>",
                (run / "ask.claude.fail").exists() and not tmpf.exists(), "%s %s" % ((run / "ask.claude.fail").exists(), tmpf.exists()))
        # The session's av: a line's top-level "version", not one inside a tool result.
        setup()
        tr.write_text(trl("2.2.5", {"toolUseResult": {"structuredContent": {"name": "some-pkg", "version": "2.1.316"}}}) + json.dumps({"type": "summary", "summary": "x"}) + "\n")
        asked()
        u = events()
        s.check("ask: av is the line's top-level version (2.2.5), not a tool result's", u and u[0].get("av") == "2.2.5", str(u)[:300])
        tr.write_text(trl("2.1.316"))
        # A hook ran in the ask (--include-hook-events): as with spend.
        for sub in ("hook_started", "hook_response"):
            hook = line({"type": "system", "subtype": sub, "hook_id": "h1", "hook_name": "SessionStart:startup", "hook_event": "SessionStart"})
            setup(hook + line(ok))
            asked()
            u = events()
            s.check("ask gate: a %s event in the ask -> uq failed, no windows, version stopped" % sub,
                    u and u[0].get("uq", {}).get("err") == "failed" and "lims" not in u[0] and off() == ["2.1.316"], "%s off %s" % (str(u)[:200], off()))
        fresh()
        answer(ok)
        turn()
        s.check("ask gate: after a hook event, that version is not asked again", asks() == 1, str(asks()))
        # The agent stays after its answer, with a child of its own: both end.
        setup()
        (s.tmp / "linger").write_text("1")
        asked()
        child = wait_for(lambda: (s.tmp / "child").read_text().strip() if (s.tmp / "child").exists() else "", 10)

        def alive(pid):
            return pid_alive(pid)
        gone = wait_for(lambda: child and not alive(child), 15)
        s.check("ask gate: an agent that stays, and its child, end after the answer", bool(child) and bool(gone), "child %s alive %s" % (child, child and alive(child)))
        if child and alive(child):
            os.kill(int(child), 9)

        def pid_of(name):
            f = s.tmp / name
            return f.read_text().strip() if f.exists() else ""

        def stubborn(env_extra=None):
            # An agent that ignores TERM after its answer, with a child and a grandchild that left its tree.
            setup()
            (s.tmp / "stubborn").write_text("1")
            n = len(events())
            s.run("claude", stop(), dict({"SIMPLETERM": "1"}, **(env_extra or {})))
            wait_for(lambda: len(events()) > n, 25)
            wait_for(lambda: pid_of("agentpid") and pid_of("child") and pid_of("grand"), 10)
            agent, kid, grand = pid_of("agentpid"), pid_of("child"), pid_of("grand")
            wait_for(lambda: not alive(agent) and not alive(kid) and not alive(grand), 15)
            state = (alive(agent), alive(kid), alive(grand))
            for pid in (agent, kid, grand):
                if pid and alive(pid):
                    os.kill(int(pid), 9)
            return bool(agent and kid and grand), state
        if not IS_WIN:
            # Its own process group: all of it ends, TERM ignored or not.
            seen, state = stubborn()
            s.check("ask gate: in its own process group, an agent that ignores TERM, its child and a grandchild out of its tree all end",
                    seen and state == (False, False, False), "pids seen %s, alive (agent, child, grandchild) %s" % (seen, state))
        else:
            # The process tree (Kill(true)): an agent that ignores TERM and its child end.
            seen, state = stubborn()
            s.check("ask gate: an agent that ignores TERM and its child end (process tree)", seen and state[:2] == (False, False),
                    "pids seen %s, alive (agent, child, grandchild) %s" % (seen, state))
        # Sessions of one agent and settings folder end a turn at once: one ask (the 5-minute slot is claimed at
        # once), in every round.
        n, rounds = 20, 5
        counts = []
        for rnd in range(rounds):
            setup()
            ps = [s.start("claude", stop("race%d" % i), {"SIMPLETERM": "1"}) for i in range(n)]
            for pr in ps:
                s.finish(pr, 60)
            wait_for(lambda: asks() >= 1, 25)
            s.settle("the Stop hooks' asks, if more than one started")
            counts.append(asks())
        s.check("ask gate: %d sessions end a turn at once -> one ask, each of %d rounds" % (n, rounds), counts == [1] * rounds, str(counts))
        # agent-hook.conf as people write it: comments, blanks, CRLF, quotes; the key's first line decides.
        for name, text in (("comment", b"usage_ask=off      # off: never ask an agent for its limits\n"), ("blanks around =", b"usage_ask = off\n"),
                           ("CRLF", b"usage_ask=off\r\n"), ("trailing blank", b"usage_ask=off \n"), ("double quotes", b'usage_ask="off"\n'),
                           ("single quotes, tabs", b"  usage_ask\t=\t'OFF'  # x\r\n")):
            setup(conf_text=b"done_delay=0\n" + text)
            turn()
            s.check("ask conf: usage_ask=off with %s -> not asked" % name, asks() == 0, str(asks()))
        setup(conf_text=b"done_delay=0\nusage = 0   # no context or limits\r\n")
        turn()
        s.check("ask conf: usage = 0 with a comment and CRLF -> not asked, no usage", asks() == 0 and not events(), "%d asks, %d events" % (asks(), len(events())))
        setup(conf_text=b"done_delay=0\nusage_ask=yes please   # ask\nusage_ask=off\n")
        s.check("ask conf: the key's first line decides (\"yes please\", then off) -> asked", asked(), "%d asks; log %s" % (asks(), s.log_text()[-300:]))
    finally:
        tun.terminate()
        tun.wait(5)


def t_v2_usage_ask(s):
    """SimpleTerm if/usage-ask#conditions: the usage ask — only while the app is connected (a tunnel's last event an HTTP 200 within 10
    minutes), after a turn, every 5 minutes at most, SIMPLETERM_PROBE=1 and ~/.simpleterm/probe, the answer to the
    tunnel as src ask with uq, no ask again after a failed sign-in until the credentials change, usage_ask=off, any
    session version, Codex on by default."""
    tun, tctl = s.spawn_mock()
    try:
        tr = write(s.tmp / "tr.jsonl", json.dumps({"type": "user", "version": "2.1.316", "message": {"role": "user", "content": "x"}}) + "\n")
        stop = cc_event("sk1", "Stop", stop_hook_active=False, last_assistant_message="Done.", background_tasks=[], session_crons=[], transcript_path=str(tr))
        run = s.home / ".simpleterm" / "run"
        fake = s.bin / "claude"
        # The session of every measured ask: no model spend (SimpleTerm if/usage-ask#conditions gate).
        sess = {"total_cost_usd": 0, "total_api_duration_ms": 0, "total_duration_ms": 0, "total_lines_added": 0, "total_lines_removed": 0, "model_usage": {}}
        ok = {"type": "control_response", "response": {"subtype": "success", "request_id": "1", "response": {"session": sess,
            "subscription_type": "max", "rate_limits_available": True, "rate_limits": {
                "five_hour": None, "seven_day": {"utilization": 12.5, "resets_at": "2026-11-10T00:00:00.000Z"},
                "model_scoped": [{"display_name": "Opus 5", "utilization": 40, "resets_at": "2026-11-10T00:00:00Z"}]}}}}

        def setup(reply=None, live=True, code=200, age=0, conf=None):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "disabled"})], conf=conf)
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
            for f in ("asks", "ask.env", "reply", "vcalls", "version", "linger", "child"):
                (s.tmp / f).unlink() if (s.tmp / f).exists() else None
            for f in run.glob("ask.*"):
                f.unlink()
            if reply is not None:
                (s.tmp / "reply").write_text(json.dumps(reply, separators=(",", ":")) + "\n")
            run.mkdir(parents=True, exist_ok=True)
            last = run / ("tun.%s.last" % LINK_T["id"])
            if live:
                last.write_text("%d %d\n" % (int(time.time()) - age, code))
            elif last.exists():
                last.unlink()
            fake.write_text(FAKE_ASKER)
            fake.chmod(0o755)
            vercache("claude", "2.1.316")

        def vercache(name, ver):
            # The executable's measured --version (run/ver.<agent>), as an earlier turn leaves it.
            write(run / ("ver." + name), "%s\n%s\n" % (s.bin / name, ver))

        def asks():
            return int((s.tmp / "asks").read_text()) if (s.tmp / "asks").exists() else 0

        def ask_events():
            return [json.loads(r["plain"]) for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] == "usage"]
        setup(ok)
        s.run("claude", stop, {"SIMPLETERM": "1"})
        u = wait_for(ask_events, 25)
        p = u[0] if u else {}
        s.check("ask claude: src ask with its time, the model window, plan, uq ok",
                [(x["id"], x.get("src"), x.get("at") == p.get("ts")) for x in p.get("lims", [])] == [("seven_day", "ask", True), ("seven_day.Opus-5", "ask", True)]
                and p.get("plan") == "max" and p.get("uq") == {"src": "ask", "at": p.get("ts"), "ok": True}, str(p)[:500])
        s.check("ask: not to the relay", not [r for r in s.records("/v1/ingest") if r["body"]["ev"] == "usage"])
        env = (s.tmp / "ask.env").read_text() if (s.tmp / "ask.env").exists() else ""
        probe = s.home / ".simpleterm" / "probe"
        s.check("ask: SIMPLETERM_PROBE=1, not a SimpleTerm session, in ~/.simpleterm/probe (700)",
                "probe=1 simpleterm= " in env and env.strip().endswith("/.simpleterm/probe")
                and (IS_WIN or oct(probe.stat().st_mode & 0o777) == "0o700"), env)
        # Five minutes at most per agent and settings folder.
        s.run("claude", stop, {"SIMPLETERM": "1"})
        s.settle("the Stop hook's ask, if any")
        s.check("ask: not again within 5 minutes", asks() == 1, str(asks()))
        # The hook run by an ask does nothing.
        rc, out, err, el = s.run("claude", stop, {"SIMPLETERM": "1", "SIMPLETERM_PROBE": "1"})
        s.check("ask: a hook with SIMPLETERM_PROBE=1 does nothing", rc == 0 and out == "" and "probe" not in s.log_text()[-200:], out)
        # Only while the app is connected.
        for name, kw in (("no tunnel event", {"live": False}), ("the last one 11 minutes ago", {"age": 660}), ("the last one failed", {"code": 0})):
            setup(ok, **kw)
            s.run("claude", stop, {"SIMPLETERM": "1"})
            s.settle("the Stop hook's ask, if any")
            s.check("ask: not asked, app not connected (%s)" % name, asks() == 0, str(asks()))
        # The off switch in any case.
        for v in ("off", "OFF", "No", "FALSE", "0"):
            setup(ok, conf={"usage_ask": v})
            s.run("claude", stop, {"SIMPLETERM": "1"})
            s.settle("the Stop hook's ask, if any")
            s.check("ask: usage_ask=%s" % v, asks() == 0, str(asks()))
        # Any session version is asked.
        for v in ("2.2.0", "1.0.0"):
            tr.write_text(json.dumps({"type": "user", "version": v, "message": {"role": "user", "content": "x"}}) + "\n")
            setup(ok)
            s.run("claude", stop, {"SIMPLETERM": "1"})
            wait_for(lambda: asks() >= 1 and ask_events(), 25)
            s.check("ask: session version %s is asked" % v, asks() == 1 and len(ask_events()) == 1, "%d asks, %d events" % (asks(), len(ask_events())))
        tr.write_text(json.dumps({"type": "user", "version": "2.1.316", "message": {"role": "user", "content": "x"}}) + "\n")
        # No subscriber limits (API key): uq not-subscriber, no windows.
        setup({"type": "control_response", "response": {"subtype": "success", "request_id": "1", "response": {"session": sess, "rate_limits_available": False}}})
        s.run("claude", stop, {"SIMPLETERM": "1"})
        u = wait_for(ask_events, 25)
        p = u[0] if u else {}
        s.check("ask: rate_limits_available false -> uq not-subscriber, no lims",
                p.get("uq", {}).get("err") == "not-subscriber" and p["uq"].get("ok") is False and "lims" not in p, str(p)[:300])
        # Reported once: not asked again (5 minutes past) until the credentials change.
        for f in [f for f in run.glob("ask.claude.*") if not f.name.endswith((".auth", ".off"))]:
            f.write_text("%d\n" % (int(time.time()) - 400))
        s.run("claude", stop, {"SIMPLETERM": "1"})
        s.settle("the Stop hook's ask, if any")
        s.check("ask: after not-subscriber, not again until the credentials change", asks() == 1 and len(ask_events()) == 1,
                "%d asks, %d events" % (asks(), len(ask_events())))
        # An answer showing model spend: uq failed, and that version is not asked again.
        spent = json.loads(json.dumps(ok))
        spent["response"]["response"]["session"]["total_cost_usd"] = 0.0012
        setup(spent)
        s.run("claude", stop, {"SIMPLETERM": "1"})
        u = wait_for(ask_events, 25)
        s.check("ask: an answer with model spend -> uq failed, no windows", u and u[0].get("uq", {}).get("err") == "failed" and "lims" not in u[0], str(u)[:300])
        for f in [f for f in run.glob("ask.claude.*") if not f.name.endswith((".auth", ".off"))]:
            f.write_text("%d\n" % (int(time.time()) - 400))
        (s.tmp / "reply").write_text(json.dumps(ok, separators=(",", ":")) + "\n")
        s.run("claude", stop, {"SIMPLETERM": "1"})
        s.settle("the Stop hook's ask, if any")
        s.check("ask: after model spend, this version is not asked again", asks() == 1, str(asks()))
        (run / "ask.claude.off").unlink() if (run / "ask.claude.off").exists() else None
        # A failed sign-in: no ask again until the credentials file changes. `claude auth status` says it, not the words.
        setup({"type": "control_response", "response": {"subtype": "error", "request_id": "1", "error": "x"}})
        write(s.tmp / "authrc", "1")
        s.run("claude", stop, {"SIMPLETERM": "1"})
        u = wait_for(ask_events, 25)
        s.check("ask: a failed sign-in -> uq auth", u and u[0].get("uq", {}).get("err") == "auth", str(u)[:300])
        (s.tmp / "authrc").unlink()
        af = [f for f in run.glob("ask.claude.*") if not f.name.endswith(".auth")]
        for f in af:
            f.write_text("%d\n" % (int(time.time()) - 400))
        s.run("claude", stop, {"SIMPLETERM": "1"})
        s.settle("the Stop hook's ask, if any")
        s.check("ask: after a failed sign-in, not again (5 minutes past)", asks() == 1, str(asks()))
        cred = s.home / ".claude" / ".credentials.json"
        write(cred, "{}")
        future = time.time() + 5
        os.utime(cred, (future, future))
        for f in af:
            f.write_text("%d\n" % (int(time.time()) - 400))
        (s.tmp / "reply").write_text(json.dumps(ok, separators=(",", ":")) + "\n")
        s.run("claude", stop, {"SIMPLETERM": "1"})
        wait_for(lambda: asks() >= 2, 15)
        s.check("ask: asked again once the credentials changed", asks() == 2, str(asks()))
        wait_for(lambda: len(ask_events()) >= 2, 25)
        # Codex app-server: initialize, initialized, account/rateLimits/read; every limit id, as the rollout makes them.
        ro = write(s.tmp / "codex" / "ro.jsonl", json.dumps({"type": "session_meta", "payload": {"cli_version": "0.165.0"}}) + "\n")
        cfake = s.bin / "codex"
        cfake.write_text(FAKE_ASKER)
        cfake.chmod(0o755)
        cseed = lambda: vercache("codex", "0.165.0")
        snap = lambda lid, p1: {"limitId": lid, "primary": {"usedPercent": p1, "windowDurationMins": 300, "resetsAt": 1795746291},
                                "secondary": {"usedPercent": 3, "windowDurationMins": 10080, "resetsAt": 1796000000}, "planType": "plus",
                                "rateLimitReachedType": None}
        reply2 = json.dumps({"id": 2, "result": {"rateLimits": snap("codex", 4), "rateLimitsByLimitId": {
            "codex": snap("codex", 4), "codex_bengalfox": snap("codex_bengalfox", 17)}}}, separators=(",", ":")) + "\n"
        cstop = json.dumps({"session_id": "cx9", "turn_id": "t", "transcript_path": str(ro), "cwd": "/w/repo", "hook_event_name": "Stop",
                            "model": "gpt-5.5", "stop_hook_active": False, "last_assistant_message": "Done."})
        # A ChatGPT sign-in whose token the hook can see, 2 hours left (a Codex ask runs only then or for an
        # API key login: SimpleTerm if/usage-ask-refresh#fields).
        xp = base64.urlsafe_b64encode(json.dumps({"exp": int(time.time()) + 7200}).encode()).decode().rstrip("=")
        write(s.home / ".codex" / "auth.json", json.dumps({"OPENAI_API_KEY": None, "tokens": {"access_token": "eyJhbGciOiJub25lIn0.%s.c2ln" % xp}}))
        # On by default; usage_ask=off turns it off.
        for v in ("off", "No", "OFF   # not Codex", '"false"', "0"):
            setup({"id": 1, "result": {"userAgent": "x"}}, conf={"usage_ask": v})
            cseed()
            (s.tmp / "reply2").write_text(reply2)
            s.run("codex", cstop, {"SIMPLETERM": "1"})
            s.settle("the Stop hook's ask, if any")
            s.check("ask codex: usage_ask=%s -> not asked" % v, asks() == 0, str(asks()))
        setup({"id": 1, "result": {"userAgent": "x"}})
        cseed()
        (s.tmp / "reply2").write_text(reply2)
        s.run("codex", cstop, {"SIMPLETERM": "1"})
        u = wait_for(lambda: [x for x in ask_events() if x.get("app") == "codex"], 25)
        p = u[0] if u else {}
        s.check("ask codex: each limit id's primary and secondary, src ask, plan",
                [(x["id"], x["pct"], x.get("src")) for x in p.get("lims", [])] == [
                    ("codex.primary", 4, "ask"), ("codex.secondary", 3, "ask"), ("codex_bengalfox.primary", 17, "ask"), ("codex_bengalfox.secondary", 3, "ask")]
                and p.get("plan") == "plus" and p.get("uq", {}).get("ok") is True, str(p)[:500])
        (s.tmp / "reply2").unlink()
        # A long turn heals what an ask would mend at its other hooks too (SimpleTerm if/usage-ask#conditions,
        # AhMunGa/simple-term#1541): with no entry a prompt asks, once per 5 minutes; a session the login keychain is
        # shut to asks nothing; a live window leaves it alone.
        cache = run / "usage-cache"
        prompt = cc_event("sk1", "UserPromptSubmit", prompt="go on", transcript_path=str(tr))
        kc = {"SIMPLETERM": "1", "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_KEYCHAIN": "open"}

        def asked_events():
            return [x for x in ask_events() if x.get("app") == "claude-code" and "uq" in x]
        setup(ok)
        shutil.rmtree(cache, ignore_errors=True)
        s.run("claude", prompt, kc)
        u = wait_for(asked_events, 25)
        s.check("heal: a prompt with no usage entry asks, its answer to the tunnel",
                asks() == 1 and u and u[0]["uq"].get("ok") is True and "usage-ask claude 2.1.316" in s.log_text(), str(asks()) + str(ask_events())[:300])
        s.run("claude", prompt, kc)
        s.settle("the prompt hook's ask, if any")
        s.check("heal: not again within 5 minutes", asks() == 1, str(asks()))
        setup(ok)
        s.run("claude", prompt, dict(kc, SIMPLETERM_HOOK_TEST_KEYCHAIN="locked"))
        s.settle("the prompt hook's ask, if any")
        s.check("heal: a session the keychain is shut to asks nothing", asks() == 0, str(asks()))
        # An entry with a live window: the slot gone, still nothing to heal.
        setup(ok)
        s.run("claude", prompt, kc)
        wait_for(asked_events, 25)
        s.settle("the prompt hook's ask")
        for f in run.glob("ask.claude.*"):
            f.unlink()
        for f in cache.glob("claude.*.json"):
            j = json.loads(f.read_text())
            for x in j["lims"]:
                x["resets_at"] = int(time.time()) + 3600
            f.write_text(json.dumps(j) + "\n")
        s.run("claude", prompt, kc)
        s.settle("the prompt hook's ask, if any")
        s.check("heal: a live window, nothing to heal", asks() == 1 and list(cache.glob("claude.*.json")), str(asks()))
    finally:
        (s.home / ".codex" / "auth.json").unlink() if (s.home / ".codex" / "auth.json").exists() else None
        tun.terminate()
        tun.wait(5)


def t_v2_usage_ask_refresh(s):
    """SimpleTerm if/usage-ask-refresh#skip, #fields, #no-cut, if/usage-ask#run: no ask in a turn where the agent is
    about to refresh its sign-in token (Claude Code: claudeAiOauth.expiresAt less than 10 minutes away or past; Codex: the
    exp of the JWT tokens.access_token so, or last_refresh more than 7 days ago), and then nothing is counted and the
    5-minute slot is not taken. Claude Code: a credentials file that is not there, cannot be read or is broken, or a
    value not there or not of its form, asks. Codex asks only for an API key login (tokens null) or a read exp with no
    refresh due; anything else skips the same way (sign-in state unknown). The answer is awaited 60 seconds (0.5.1:
    20). A Codex error answer, which ends with "id":2}, is read (auth, not-subscriber), not taken for a timeout."""
    tun, tctl = s.spawn_mock()
    run = s.home / ".simpleterm" / "run"
    ccred = s.home / ".claude" / ".credentials.json"
    xcred = s.home / ".codex" / "auth.json"
    try:
        line = lambda o: json.dumps(o, separators=(",", ":")) + "\n"
        tr = write(s.tmp / "trr.jsonl", json.dumps({"type": "user", "version": "2.1.316", "message": {"role": "user", "content": "x"}}) + "\n")
        stop = cc_event("sr1", "Stop", stop_hook_active=False, last_assistant_message="Done.", background_tasks=[], session_crons=[], transcript_path=str(tr))
        ro = write(s.tmp / "codex" / "ror.jsonl", json.dumps({"type": "session_meta", "payload": {"cli_version": "0.165.0"}}) + "\n")
        cstop = json.dumps({"session_id": "cxr", "turn_id": "t", "transcript_path": str(ro), "cwd": "/w/repo", "hook_event_name": "Stop",
                            "model": "gpt-5.5", "stop_hook_active": False, "last_assistant_message": "Done."})
        sess = {"total_cost_usd": 0, "total_api_duration_ms": 0, "total_duration_ms": 0, "total_lines_added": 0, "total_lines_removed": 0, "model_usage": {}}
        ok = {"type": "control_response", "response": {"subtype": "success", "request_id": "1", "response": {"session": sess,
            "subscription_type": "max", "rate_limits_available": True, "rate_limits": {"seven_day": {"utilization": 12.5, "resets_at": "2026-11-10T00:00:00Z"}}}}}
        snap = {"limitId": "codex", "primary": {"usedPercent": 4, "windowDurationMins": 300, "resetsAt": 1795746291},
                "secondary": {"usedPercent": 3, "windowDurationMins": 10080, "resetsAt": 1796000000}, "planType": "plus", "rateLimitReachedType": None}
        cok = {"id": 2, "result": {"rateLimits": snap, "rateLimitsByLimitId": {"codex": snap}}}

        def setup(agent, reply2=None, delay=None):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
            for f in ("asks", "ask.env", "reply", "reply2", "delay", "vcalls", "version"):
                (s.tmp / f).unlink() if (s.tmp / f).exists() else None
            for c in (ccred, xcred):
                if c.exists():
                    c.chmod(0o600)
                    c.unlink()
            if agent == "claude":
                (s.tmp / "reply").write_text(line(ok))
            else:
                (s.tmp / "reply").write_text(line({"id": 1, "result": {"userAgent": "x"}}))
                (s.tmp / "reply2").write_text(line(reply2 or cok))
            if delay:
                (s.tmp / "delay").write_text(str(delay))
            run.mkdir(parents=True, exist_ok=True)
            # The app connected now; no ask before.
            (run / ("tun.%s.last" % LINK_T["id"])).write_text("%d 200\n" % int(time.time()))
            fake = s.bin / agent
            fake.write_text(FAKE_ASKER)
            fake.chmod(0o755)
            write(run / ("ver." + agent), "%s\n%s\n" % (fake, "2.1.316" if agent == "claude" else "0.165.0"))

        def asks():
            return int((s.tmp / "asks").read_text()) if (s.tmp / "asks").exists() else 0

        def events(agent):
            # (The event's app: claude-code, codex.)
            app = "claude-code" if agent == "claude" else agent
            return [p for p in (json.loads(r["plain"]) for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] == "usage")
                    if p.get("app") == app]

        def turn(agent):
            s.run(agent, stop if agent == "claude" else cstop, {"SIMPLETERM": "1"})

        def asked(agent, within=25):
            # The turn asked, and its usage event came.
            turn(agent)
            return bool(wait_for(lambda: asks() >= 1 and events(agent), within))

        def not_asked(agent):
            turn(agent)
            s.settle("the Stop hook's ask, if any")
            return asks() == 0

        def jwt(payload):
            b = lambda o: base64.urlsafe_b64encode(json.dumps(o, separators=(",", ":")).encode()).decode().rstrip("=")
            return b({"alg": "RS256", "typ": "JWT"}) + "." + (payload if isinstance(payload, str) else b(payload)) + ".c2ln"

        def iso(t):
            return time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(t)) + ".123456789Z"

        now = int(time.time())
        # A file mode 0 is read all the same by root: those cases are left out then (no geteuid on Windows).
        root = hasattr(os, "geteuid") and os.geteuid() == 0
        claude_cred = lambda ms: json.dumps({"claudeAiOauth": {"accessToken": "sk-ant-oat01-x", "refreshToken": "sk-ant-ort01-x", "expiresAt": ms,
                                                               "scopes": ["user:inference"], "subscriptionType": "max"}})
        # --- Claude Code: claudeAiOauth.expiresAt.
        for name, text in (("expires in 5 minutes", claude_cred((now + 300) * 1000)), ("expires in 9 minutes", claude_cred((now + 540) * 1000)),
                           ("expired an hour ago", claude_cred((now - 3600) * 1000))):
            setup("claude")
            write(ccred, text)
            s.check("ask refresh: claude, token %s -> not asked" % name, not_asked("claude"), "%d asks" % asks())
            left = sorted(f.name for f in run.glob("ask.claude.*"))
            s.check("ask refresh: claude, token %s -> nothing counted, no 5-minute slot, logged" % name,
                    not left and "usage-ask claude skipped: sign-in refresh due" in s.log_text(), "%s; %s" % (left, s.log_text()[-200:]))
        # The slot was not taken: once the token is fresh, the next turn asks at once.
        write(ccred, claude_cred((now + 7200) * 1000))
        s.check("ask refresh: claude, then the token refreshed (2 hours left) -> asked at once", asked("claude"), "%d asks; %s" % (asks(), s.log_text()[-200:]))
        for name, text in (("expires in 2 hours", claude_cred((now + 7200) * 1000)), ("no file", None), ("not JSON", "not json\n"),
                           ("cut short", claude_cred((now + 300) * 1000)[:40]), ("no expiresAt", "{}"),
                           ("expiresAt a string", json.dumps({"claudeAiOauth": {"expiresAt": str((now + 300) * 1000)}})),
                           ("expiresAt null", json.dumps({"claudeAiOauth": {"expiresAt": None}})), ("unreadable", claude_cred((now + 300) * 1000))):
            if name == "unreadable" and root:
                continue
            setup("claude")
            if text is not None:
                write(ccred, text)
                if name == "unreadable":
                    ccred.chmod(0)
            s.check("ask refresh: claude, credentials %s -> asked" % name, asked("claude"), "%d asks; %s" % (asks(), s.log_text()[-200:]))
        # --- Codex: the access token JWT's exp, last_refresh.
        auth = lambda tok, lr: json.dumps({"OPENAI_API_KEY": None, "tokens": {"id_token": jwt({"exp": now + 7200}), "access_token": tok,
                                                                              "refresh_token": "rt-x", "account_id": "acc"}, "last_refresh": lr}, indent=2)
        acct = {"https://api.openai.com/auth": {"chatgpt_account_id": "acc", "chatgpt_plan_type": "plus"}}
        fresh = auth(jwt(dict(acct, exp=now + 7200)), iso(now - 86400))
        skips = [("exp in 5 minutes", auth(jwt(dict(acct, exp=now + 300)), iso(now - 86400)), "refresh due"),
                 ("exp a minute past", auth(jwt(dict(acct, exp=now - 60)), iso(now - 86400)), "refresh due"),
                 ("no JWT, last_refresh 8 days ago", auth("not-a-jwt", iso(now - 8 * 86400)), "refresh due"),
                 # The token's state not seen (#fields): skipped too, logged apart.
                 ("no JWT, no last_refresh", json.dumps({"tokens": {"access_token": "not-a-jwt"}}), "state unknown"),
                 ("tokens without access_token", json.dumps({"OPENAI_API_KEY": None, "tokens": {"refresh_token": "rt-x"}}), "state unknown"),
                 ("no file", None, "state unknown"), ("not JSON", "not json\n", "state unknown"), ("cut short", fresh[:60], "state unknown"),
                 ("larger than 64 KiB", json.dumps(dict(json.loads(fresh), pad="x" * 70000)), "state unknown"),
                 ("unreadable", fresh, "state unknown")]
        for name, text, why in skips:
            if name == "unreadable" and root:
                continue
            setup("codex")
            if text is not None:
                write(xcred, text)
                if name == "unreadable":
                    xcred.chmod(0)
            s.check("ask refresh: codex, %s -> not asked" % name, not_asked("codex"), "%d asks" % asks())
            left = sorted(f.name for f in run.glob("ask.codex.*"))
            s.check("ask refresh: codex, %s -> nothing counted, no 5-minute slot, logged (%s)" % (name, why),
                    not left and ("usage-ask codex skipped: sign-in " + why) in s.log_text(), "%s; %s" % (left, s.log_text()[-200:]))
        # The slot was not taken: once the hook sees a fresh token, the next turn asks at once.
        xcred.chmod(0o600)
        write(xcred, fresh)
        s.check("ask refresh: codex, then a token it can see (2 hours left) -> asked at once", asked("codex"), "%d asks; %s" % (asks(), s.log_text()[-200:]))
        for name, text in (("exp in 2 hours, last_refresh a day ago", fresh),
                           ("exp in 2 hours, last_refresh 8 days ago", auth(jwt(dict(acct, exp=now + 7200)), iso(now - 8 * 86400))),
                           ("no JWT, last_refresh a day ago", auth("not-a-jwt", iso(now - 86400))),
                           ("a JWT payload not base64url, last_refresh a day ago", auth(jwt("e30%%%"), iso(now - 86400))),
                           ("a JWT payload not JSON, last_refresh a day ago", auth(jwt("AAAA"), iso(now - 86400))),
                           ("exp in 2 hours (a padded payload), last_refresh with an offset", auth(jwt(dict(acct, exp=now + 7200, x="ab")), iso(now - 86400)[:19] + "+09:00")),
                           ("exp in 2 hours, no last_refresh", json.dumps({"tokens": {"access_token": jwt(dict(acct, exp=now + 7200))}})),
                           ("an API key", json.dumps({"OPENAI_API_KEY": "sk-x", "tokens": None, "last_refresh": None})),
                           ("an API key, no tokens", json.dumps({"OPENAI_API_KEY": "sk-x"}))):
            setup("codex")
            write(xcred, text)
            s.check("ask refresh: codex, %s -> asked" % name, asked("codex"), "%d asks; %s" % (asks(), s.log_text()[-200:]))
        # --- The answer wait (60 seconds): an answer after 50 seconds is read (0.5.1 waited 20).
        setup("claude", delay=50)
        turn("claude")
        u = wait_for(lambda: events("claude"), 80)
        s.check("ask wait: claude answers after 50 seconds -> read (uq ok, its window)",
                u and u[0].get("uq", {}).get("ok") is True and [x["id"] for x in u[0].get("lims", [])] == ["seven_day"], str(u)[:300])
        # --- A Codex error answer ends with "id":2}: read as such, not a timeout.
        # What it means says the account that account/read named, not the error's words.
        for account, err in ((None, "auth"), ({"type": "apiKey"}, "not-subscriber"), ({"type": "amazonBedrock"}, "not-subscriber"),
                             ({"type": "chatgpt", "email": None, "planType": "plus"}, "failed")):
            setup("codex", reply2={"error": {"code": -32600, "message": "authentication required: 401"}, "id": 2})
            write(s.tmp / "account", line({"id": 3, "result": {"account": account, "requiresOpenaiAuth": True}}))
            write(xcred, fresh)
            t0 = time.time()
            turn("codex")
            u = wait_for(lambda: events("codex"), 30)
            took = time.time() - t0
            (s.tmp / "account").unlink()
            s.check("ask codex: an error answer ending with \"id\":2} (%s) -> uq %s at once" % (account, err),
                    u and u[0].get("uq", {}).get("err") == err and took < 15, "%.1f s, %s" % (took, str(u)[:300]))
        # --- The answer is a JSON-RPC response, a line without "method": notifications before it that nest an
        # object with id 2 (ending with , or }) are not the answer (SimpleTerm if/usage-ask#run).
        setup("codex")
        write(xcred, fresh)
        (s.tmp / "reply2").write_text(line({"method": "thread/started", "params": {"thread": {"id": 2, "name": "x"}}})
                                      + line({"method": "item/completed", "params": {"item": {"id": 2}}}) + line(cok))
        turn("codex")
        u = wait_for(lambda: events("codex"), 30)
        s.check("ask codex: notifications nesting {\"id\":2, ...} and {\"id\":2} before the answer -> the answer read (uq ok, its windows)",
                u and u[0].get("uq", {}).get("ok") is True and [x["id"] for x in u[0].get("lims", [])] == ["codex.primary", "codex.secondary"],
                str(u)[:300])
    finally:
        for c in (ccred, xcred):
            if c.exists():
                c.chmod(0o600)
                c.unlink()
        tun.terminate()
        tun.wait(5)


def t_usage_ask_refresh_vectors(s):
    """SimpleTerm if/usage-ask-refresh#vectors (now 1800000000) and #fields: whether the ask is skipped, as the hook's
    test mode `__refresh <file> <now>` prints it. Values not of their form (a fraction, a date-time not RFC 3339, a
    padded JWT payload) and a value past the first 64 KiB are unknown, and a file that is not one whole JSON object
    (the facts parser reads a document cut short as far as it goes) gives no values: Claude Code then asks, Codex
    skips unless it is an API key login (tokens missing or null, OPENAI_API_KEY a non-empty string)."""
    now = "1800000000"
    hdr = "eyJhbGciOiJub25lIn0"
    ok = hdr + ".eyJleHAiOjE4MDAwMDA2MDF9."
    b64 = lambda o: base64.urlsafe_b64encode(json.dumps(o, separators=(",", ":")).encode()).decode()
    codex = lambda tok, lr=None: json.dumps(dict({"tokens": {"access_token": tok}}, **({} if lr is None else {"last_refresh": lr})))
    claude = lambda ms: json.dumps({"claudeAiOauth": {"accessToken": "x", "expiresAt": ms}})
    raw_claude = lambda ms: '{"claudeAiOauth":{"expiresAt":%s}}' % ms
    pad = lambda t, n: t + " " * (n - len(t))
    v2, v9 = codex(ok, "2027-01-15T07:00:00Z"), claude(1800000601000)
    vectors = [
        ("V1", "codex", codex(hdr + ".eyJleHAiOjE4MDAwMDA1OTl9."), "skip"),
        ("V2", "codex", v2, "ask"),
        ("V3", "codex", codex(hdr + ".eyJleHAiOjE3OTk5OTk5OTl9."), "skip"),
        ("V4", "codex", codex(ok, "2027-01-08T07:59:59.999999Z"), "ask"),
        ("V5", "codex", codex(ok, "2027-01-08T16:59:59+09:00"), "ask"),
        ("V6", "codex", codex(ok, "2027-01-08T08:00:01Z"), "ask"),
        ("V7", "codex", codex("abc"), "skip"),
        ("V8", "claude", claude(1800000599000), "skip"),
        ("V9", "claude", v9, "ask"),
        ("V10", "claude", claude(0), "skip"),
        ("V11a missing", "claude", None, "ask"),
        ("V11b not JSON", "claude", "not json", "ask"),
        ("V11c cut off", "claude", v9[:-1], "ask"),
        ("V11d 65537 bytes", "claude", pad(v9, 65537), "ask"),
        ("V12a missing", "codex", None, "skip"),
        ("V12b not JSON", "codex", "not json", "skip"),
        ("V12c cut off", "codex", v2[:-1], "skip"),
        ("V12d 65537 bytes", "codex", pad(v2, 65537), "skip"),
        ("V12e 65536 bytes", "codex", pad(v2, 65536), "ask"),
        ("V13", "codex", '{"OPENAI_API_KEY":"sk-test","tokens":null}', "ask"),
        ("V14", "codex", json.dumps({"tokens": {"id_token": "x", "refresh_token": "y"}}), "skip"),
        ("V15", "codex", '{"OPENAI_API_KEY":"","tokens":null}', "skip"),
        ("V16", "codex", json.dumps({"OPENAI_API_KEY": "sk-test", "tokens": {"id_token": "x", "refresh_token": "y"}}), "skip"),
        ("V17 exp a string", "codex", codex(hdr + "." + b64({"exp": "1800000601"}).rstrip("=") + "."), "skip"),
        ("V17 exp not an integer", "codex", codex(hdr + "." + b64({"exp": 1800000601.5}).rstrip("=") + "."), "skip"),
        ("V18", "codex", codex(ok), "ask"),
        ("V19", "codex", codex("abc", "2027-01-08T07:59:59.999999Z"), "skip"),
        ("V20", "codex", codex("abc", "2027-01-08T16:59:59+09:00"), "skip"),
        ("V21", "codex", codex("abc", "2027-01-08T08:00:01Z"), "ask"),
        # Past the spec's vectors: the same bounds the other way, the API key cases, values not of their form.
        ("cut off, a past expiresAt", "claude", "{\"claudeAiOauth\": {\"expiresAt\": 1800000599000", "ask"),
        ("larger than 64 KiB, a past expiresAt", "claude", json.dumps({"pad": "x" * 70000, "claudeAiOauth": {"expiresAt": 1800000599000}}), "ask"),
        ("65536 bytes, a past expiresAt", "claude", pad(claude(1800000599000), 65536), "skip"),
        ("cut after an inner }", "claude", raw_claude("1800000599000")[:-1], "ask"),
        ("text after the object", "claude", raw_claude("1800000599000") + " x", "ask"),
        # Not one whole object: text after it, a second object, a bracket closing the other kind (the values would
        # skip Claude Code and ask Codex if the file were taken whole).
        ("text right after the object", "claude", raw_claude("1800000599000") + "x", "ask"),
        ("text right after the object", "codex", '{"OPENAI_API_KEY":"sk-test","tokens":null}x', "skip"),
        ("two objects", "claude", raw_claude("1800000599000") + '{"a":1}', "ask"),
        ("two objects", "codex", '{"OPENAI_API_KEY":"sk-test","tokens":null}{"a":1}', "skip"),
        ("[ closed by }", "claude", '{"claudeAiOauth":{"expiresAt":1800000599000},"a":[1}]', "ask"),
        ("[ closed by }", "codex", '{"OPENAI_API_KEY":"sk-test","tokens":null,"a":[1}]', "skip"),
        ("{ closed by ]", "claude", raw_claude("1800000599000")[:-1] + "]", "ask"),
        ("{ closed by ]", "codex", v2[:-1] + "]", "skip"),
        ("nested brackets", "codex", '{"a":[{"b":[1,2]},{"c":{}}],"OPENAI_API_KEY":"sk-test","tokens":null}', "ask"),
        ("braces in a string", "claude", '{"a":"}{\\"","claudeAiOauth":{"expiresAt":1800000599000}}\n', "skip"),
        ("within 64 KiB", "codex", json.dumps({"pad": "x" * 60000, "tokens": {"access_token": ok}}), "ask"),
        # The API key login: tokens missing or null at the top level, the key a non-empty string; last_refresh is not read.
        ("an API key, no tokens", "codex", '{"OPENAI_API_KEY":"sk-test"}', "ask"),
        ("an API key, tokens null with spaces", "codex", '{ "OPENAI_API_KEY" : "sk-test" , "tokens" :  null }', "ask"),
        ("an API key, last_refresh 8 days", "codex", '{"OPENAI_API_KEY":"sk-test","tokens":null,"last_refresh":"2027-01-07T08:00:00Z"}', "ask"),
        ("an API key, tokens in another object", "codex", '{"x":{"tokens":{"access_token":"abc"}},"OPENAI_API_KEY":"sk-test"}', "ask"),
        ("an API key, \"tokens\": in a string", "codex", '{"a":"\\"tokens\\":{","OPENAI_API_KEY":"sk-test","tokens":null}', "ask"),
        ("an API key not a string", "codex", '{"OPENAI_API_KEY":5,"tokens":null}', "skip"),
        ("no API key, tokens null", "codex", '{"OPENAI_API_KEY":null,"tokens":null}', "skip"),
        ("an API key, tokens an empty object", "codex", '{"OPENAI_API_KEY":"sk-test","tokens":{}}', "skip"),
        ("an API key, tokens nullx", "codex", '{"OPENAI_API_KEY":"sk-test","tokens":nullx}', "skip"),
        ("an API key, tokens with exp due", "codex", json.dumps({"OPENAI_API_KEY": "sk-test", "tokens": {"access_token": hdr + ".eyJleHAiOjE4MDAwMDA1OTl9."}}), "skip"),
        ("an API key, tokens with exp fine", "codex", json.dumps({"OPENAI_API_KEY": "sk-test", "tokens": {"access_token": ok}}), "ask"),
        # Not of its form (#fields): unknown. Codex: an exp in 10 minutes and 1 second not read and no last_refresh,
        # so skipped (V17 too); without an exp a last_refresh of another form is unknown too.
        ("a padded payload", "codex", codex(hdr + "." + b64({"exp": 1800000601, "a": 12}) + "."), "skip"),
        ("last_refresh with a space", "codex", codex("abc", "2027-01-14 07:59:59Z"), "skip"),
        ("last_refresh with z", "codex", codex("abc", "2027-01-14T07:59:59z"), "skip"),
        ("last_refresh +0900", "codex", codex("abc", "2027-01-14T16:59:59+0900"), "skip"),
        ("last_refresh without a zone", "codex", codex("abc", "2027-01-14T07:59:59"), "skip"),
        ("last_refresh 8 days, no JWT", "codex", codex("abc", "2027-01-07T08:00:00Z"), "skip"),
        ("expiresAt with a fraction", "claude", raw_claude("1800000599000.5"), "ask"),
        ("expiresAt a string", "claude", claude("1800000599000"), "ask"),
        ("expiresAt within 64 KiB", "claude", json.dumps({"pad": "x" * 60000, "claudeAiOauth": {"expiresAt": 1800000599000}}), "skip"),
    ]
    for i, (name, agent, text, want) in enumerate(vectors):
        f = s.tmp / ("cred-%d.json" % i)
        if text is None:
            f.unlink() if f.exists() else None
        else:
            f.write_text(text)
        rc, out, err, _ = s.run(agent, "", {"SIMPLETERM_HOOK_TEST": "1"}, args=("__refresh", str(f), now))
        s.check("refresh vectors: %s %s -> %s" % (name, agent, want), out.strip() == want, "%r %r" % (out, err[-200:]))


def t_v2_param_keys(s):
    """The hook adds its own parameters to the input's facts as @.<name> (the request kind, the
    window, ...): a top-level input key that starts with @ must not stand in for one of them."""
    fixed = {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NONCE": V_NONCE, "SIMPLETERM_HOOK_TEST_RID": V_RID,
             "SIMPLETERM_HOOK_TEST_TS": "1793232000", "SIMPLETERM_HOOK_TEST_TMS": "1793232000123", "SIMPLETERM_HOOK_TEST_BELL": V_BELL}
    plains = []
    for extra_keys in ({}, {"@": {"rkind": "claude_notif", "win": "web", "pv": "9.9.9"}, "@x": "y"}):
        s.setup([(LINK_A, {"push": "disabled"})], conf={"claude_wait": 5})
        inp = json.loads(v2_perm(session="sess-at"))
        inp.update(extra_keys)
        s.run("claude", json.dumps(inp), fixed)
        recs = s.records("/v1/ingest")
        # (Each run has a home of its own, so another number.)
        plains.append(re.sub(r'"seat":"[0-9a-f]{16}"', '"seat":"@SEAT@"', recs[0]["plain"]) if recs else None)
    s.check("param keys: an input key @ changes nothing in the request", plains[0] and plains[0] == plains[1],
            "%s | %s" % (str(plains[0])[:300], str(plains[1])[:300]))


def t_v2_n10(s):
    """SimpleTerm if/event-decision#validation: a request the user did not see. OpenCode's reject also settles the session's other
    open requests: applied only if every one open now was seen; a v1 deny never while others are open;
    a request answered in the terminal first is not decided again."""
    oc = json.dumps({"hook_event_name": "PermissionRequest", "session_id": "ses_n", "cwd": "/w", "tool_name": "bash",
                     "tool_input": {"command": "echo a"}, "oc": "2", "request_id": "per_1", "save": ["echo *"], "others": ["per_2"]})
    pend = lambda ids: (s.home / ".simpleterm" / "run").mkdir(parents=True, exist_ok=True) or \
        (s.home / ".simpleterm" / "run" / "oc.ses_n.pending").write_text("".join(i + "\n" for i in ids))
    for name, dext, dec, open_ids, want in (
            ("seen covers every open request", {"act": "deny", "seen": ["per_1", "per_2"]}, "deny", ["per_1", "per_2"], {"decision": "deny"}),
            ("a request opened since", {"act": "deny", "seen": ["per_1", "per_2"]}, "deny", ["per_1", "per_2", "per_3"], None),
            ("seen without this request", {"act": "deny", "seen": ["per_2"]}, "deny", ["per_1", "per_2"], None),
            ("v1 deny with another open", None, "deny", ["per_1", "per_2"], None),
            ("v1 deny, nothing else open", None, "deny", ["per_1"], {"decision": "deny"}),
            ("allow_scope seen", {"act": "allow_scope", "scope": 0, "seen": ["per_1", "per_2"]}, "allow", ["per_1", "per_2"], {"decision": "allow", "scope": "always"})):
        s.setup([(LINK_A, {"decision": dec, "after": 1, "dext": dext})], conf={"opencode_wait": 20})
        pend(open_ids)
        rc, out, err, el = s.run("opencode", oc)
        s.check("N10 opencode (%s)" % name, (decision_json(out) or None) == want, out + s.log_text()[-200:])
    # Sent while it was the only open request (no others, so the bridge gave none), and another opened
    # before the decision: always and reject would settle that one too, so the
    # decision is judged by the requests open now, not by what the request carried (SimpleTerm if/event-decision#validation, check 5).
    for ocv in ("2",):
        alone = json.loads(oc)
        alone.pop("others")
        alone = json.dumps(alone)
        for name, dext, dec, open_ids, want in (
                ("dext deny, seen only this one", {"act": "deny", "seen": ["per_1"]}, "deny", ["per_1", "per_3"], None),
                ("dext deny, no seen", {"act": "deny"}, "deny", ["per_1", "per_3"], None),
                ("v1 deny (a quick action)", None, "deny", ["per_1", "per_3"], None),
                ("dext allow_scope, seen only this one", {"act": "allow_scope", "scope": 0, "seen": ["per_1"]}, "allow", ["per_1", "per_3"], None),
                ("dext deny, seen both", {"act": "deny", "seen": ["per_1", "per_3"]}, "deny", ["per_1", "per_3"], {"decision": "deny"}),
                ("v1 allow (once, settles nothing else)", None, "allow", ["per_1", "per_3"], {"decision": "allow"}),
                ("v1 deny, nothing else open", None, "deny", ["per_1"], {"decision": "deny"})):
            s.setup([(LINK_A, {"decision": dec, "after": 1, "dext": dext})], conf={"opencode_wait": 20})
            pend(open_ids)
            rc, out, err, el = s.run("opencode", alone)
            s.check("N10 opencode %s alone when sent (%s)" % (ocv, name), (decision_json(out) or None) == want, out + s.log_text()[-200:])
            if name == "dext deny, no seen":
                req = ((s.records("/v1/ingest") or [{}])[0].get("plain_json") or {}).get("req") or {}
                s.check("N10 opencode %s alone when sent: affects and others [] all the same" % ocv,
                        req.get("affects") == ["allow_scope", "deny", "deny_reason"] and req.get("others") == [], str(req)[:300])
    # A link takes no extension beyond what it was offered: no plan_approve for a tool's permission.
    s.setup([(LINK_A, {"decision": "allow", "after": 1, "dext": {"act": "plan_approve", "mode": "default"}})], conf={"claude_wait": 8})
    rc, out, err, el = s.run("claude", v2_perm(session="sess-v1"))
    s.check("N10 an act the request did not offer -> nothing", out.strip() == "", out)
    # (The agent moved on just before the decision is printed: internal/hook TestLoopTerminalFirst.)
    # Answered in the terminal first (a prompt or the tool ran): the late decision is not applied.
    # (The decision comes 8 s after the request: the prompt is well before it, also on a loaded machine.)
    s.setup([(LINK_A, {"decision": "allow", "after": 8, "dext": {"act": "allow"}})], conf={"claude_wait": 12})
    p = s.start("claude", v2_perm(session="sess-n10"))
    # Its first poll: it waits now (what it found at its start is behind it).
    wait_for(lambda: s.records("/v1/decision"), 15)
    s.run("claude", json.dumps({"session_id": "sess-n10", "cwd": "/home/u/api", "hook_event_name": "UserPromptSubmit", "prompt": "go on"}))
    rc, out, err, el = s.finish(p, 60)
    s.check("N10 answered at the terminal first: nothing printed", out.strip() == "", out)


def t_v2_link_results(s):
    """SimpleTerm if/event-decision#link-result link results: a dropped decision ends only that link's wait; a tunnel hears it at
    once (resolved, scope link) and gets the request again under a new rid, 3 times at most. SimpleTerm
    if/ssh-tunnel-wait#resolved: the request-level result names the last rid each tunnel got."""
    tun, tctl = s.spawn_mock()
    try:
        def setup(tunnel_opts, relay_opts, conf=None):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, relay_opts)],
                    conf=dict({"claude_wait": 40}, **(conf or {})))
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown", max_body=65536, **tunnel_opts)}})

        def tun_ingests(ev=None):
            return [r for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and (ev is None or r["body"]["ev"] == ev)]

        bad = {"decision": "allow", "after": 0.5, "dext": {"act": "allow", "bad_mac": True}}
        # A bad decision, then a good one on the request sent again.
        setup({"decisions": [bad, {"decision": "allow", "after": 0.5, "dext": {"act": "allow"}}]}, {"push": "disabled"})
        rc, out, err, el = s.run("claude", v2_perm(session="lr1"))
        s.check("link result: the request sent again is decided", behavior(out).get("behavior") == "allow", out + s.log_text()[-300:])
        reqs = wait_for(lambda: len(tun_ingests("resolved")) >= 2 and tun_ingests("permission"), 10)
        perms = tun_ingests("permission")
        ids = {(r.get("plain_json") or {}).get("req", {}).get("id") for r in perms}
        rids = [r["body"]["rid"] for r in perms]
        s.check("link result: same req.id, new rid", len(perms) == 2 and len(ids) == 1 and len(set(rids)) == 2, str(rids) + str(ids))
        res = [(r.get("plain_json") or {}).get("res") for r in tun_ingests("resolved")]
        link = [r for r in res if r and r.get("scope") == "link"]
        req = [r for r in res if r and r.get("scope") == "req"]
        s.check("link result: link-level resolved (bad) for the first rid", link and link[0]["out"] == "bad" and link[0]["rrid"] == rids[0], str(res))
        s.check("link result: request-level resolved (applied) names the last rid", req and req[0]["out"] == "applied"
                and req[0]["rrid"] == rids[1] and req[0].get("act") == "allow", str(res))
        # The tunnel keeps failing: 3 resends at most, and the relay's wait goes on to its decision.
        # (The relay decides late enough for all three resends, also on a loaded machine.)
        setup({"decisions": [dict(bad) for _ in range(6)]}, {"decision": "deny", "after": 25})
        rc, out, err, el = s.run("claude", v2_perm(session="lr2"))
        s.check("link results: the relay's decision still applies", behavior(out).get("behavior") == "deny", out + s.log_text()[-300:])
        wait_for(lambda: len(tun_ingests("resolved")) >= 5, 10)
        perms = tun_ingests("permission")
        res = [(r.get("plain_json") or {}).get("res") for r in tun_ingests("resolved")]
        s.check("link results: 1 + 3 sends to the tunnel", len(perms) == 4, str(len(perms)))
        s.check("link results: 4 link-level results", len([r for r in res if r and r["scope"] == "link"]) == 4, str(res))
        last = [r for r in res if r and r["scope"] == "req"]
        s.check("link results: request-level out=other names the tunnel's last rid",
                last and last[0]["out"] == "other" and last[0]["rrid"] == perms[-1]["body"]["rid"], str(last))
    finally:
        tun.terminate()
        tun.wait(5)


def t_relay_wait_ends(s):
    """SimpleTerm if/relay-wait-ends#decidable and #vectors: a decidable request's request-level end goes to every tunnel
    that took it and, for every out but window, to every relay link it went to (applied on the deciding link, other on
    the rest), the relay body naming in plain rrid the rid that request carried there (if/relay-resolved#fields)."""
    tun, tctl = s.spawn_mock()
    try:
        def setup(tunnel_opts=None, relay_opts=None, conf=None, tunnel=True):
            links = [(LINK_A, dict({}, **(relay_opts or {})))]
            if tunnel:
                links.insert(0, (LINK_T, {"kind": "tunnel", "relay_url": tctl.url}))
            s.setup(links, conf=dict({"claude_wait": 40, "codex_wait": 40}, **(conf or {})))
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown", max_body=65536,
                                                                **(tunnel_opts or {"push": "suppressed"}))}})

        def res(r):
            return ((r.get("plain_json") or {}).get("res")) or {}

        def ends(what):
            """(tunnel resolved records, relay resolved records) once the hook's background sends ended."""
            s.settle("the hook's sends (%s)" % what)
            return ingests(s, "resolved", tctl), ingests(s, "resolved")

        def check(what, want_tunnel, want_relay, req_ev="permission"):
            t_end, r_end = ends(what)
            t_req, r_req = ingests(s, req_ev, tctl), ingests(s, req_ev)
            t_rid = t_req[-1]["body"]["rid"] if t_req else None
            r_rid = r_req[-1]["body"]["rid"] if r_req else None
            s.check("wait ends %s: tunnel gets resolved %s" % (what, want_tunnel),
                    len(t_end) == 1 and res(t_end[0]).get("scope") == "req" and res(t_end[0]).get("out") == want_tunnel
                    and res(t_end[0]).get("rrid") == t_rid and "rrid" not in t_end[0]["body"] and "applied" not in t_end[0]["body"],
                    str([(res(r), r["body"].get("rrid")) for r in t_end])[:400])
            if want_relay:
                s.check("wait ends %s: relay gets resolved %s naming its rid in plain rrid" % (what, want_relay),
                        len(r_end) == 1 and r_rid and r_end[0]["body"].get("rrid") == r_rid and res(r_end[0]).get("scope") == "req"
                        and res(r_end[0]).get("out") == want_relay and res(r_end[0]).get("rrid") == r_rid
                        and r_end[0]["body"].get("applied", None) is (True if want_relay == "applied" else None)
                        and r_end[0]["received"] >= max(r["received"] for r in t_end),
                        str([(res(r), r["body"].get("rrid"), r_rid) for r in r_end])[:400])
            else:
                s.check("wait ends %s: relay gets no resolved" % what, not r_end, str([res(r) for r in r_end])[:400])

        # Claude Code permission: the tunnel's decision applies -> tunnel applied, relay other.
        setup({"decisions": [{"decision": "allow", "after": 0.5, "dext": {"act": "allow"}}]})
        rc, out, err, el = s.run("claude", v2_perm(session="we1"))
        s.check("wait ends claude: the tunnel's decision applies", behavior(out).get("behavior") == "allow", out + s.log_text()[-300:])
        check("claude tunnel applied", "applied", "other")
        # The relay's decision applies -> tunnel other, relay applied with its act.
        setup(None, {"decision": "allow", "after": 1})
        rc, out, err, el = s.run("claude", v2_perm(session="we2"))
        s.check("wait ends claude: the relay's decision applies", behavior(out).get("behavior") == "allow", out + s.log_text()[-300:])
        check("claude relay applied", "other", "applied")
        # Two relay links: the deciding one hears applied, the other one other.
        s.setup([(LINK_A, {"decision": "allow", "after": 1}), (LINK_B, {})], conf={"claude_wait": 40})
        rc, out, err, el = s.run("claude", v2_perm(session="we2b"))
        s.settle("the hook's sends (two relays)")
        by = {r["link"]: r for r in ingests(s, "resolved")}
        rid2 = {r["link"]: r["body"]["rid"] for r in ingests(s, "permission")}
        a, b = by.get(LINK_A["id"]), by.get(LINK_B["id"])
        s.check("wait ends two relays: deciding link applied (act), the other link other, each naming its rid",
                behavior(out).get("behavior") == "allow" and len(ingests(s, "resolved")) == 2 and a and b
                and res(a).get("out") == "applied" and a["body"].get("rrid") == rid2.get(LINK_A["id"])
                and a["body"].get("applied") is True and "applied" not in b["body"]
                and res(b).get("out") == "other" and b["body"].get("rrid") == rid2.get(LINK_B["id"]),
                str([(r["link"][:8], res(r), r["body"].get("rrid")) for r in ingests(s, "resolved")])[:400])
        # Nobody decides within the limit -> window: tunnels only.
        setup(None, {"push": "disabled"}, conf={"claude_wait": 3})
        rc, out, err, el = s.run("claude", v2_perm(session="we3"))
        check("claude window", "window", None)
        # Claude Code's ExitPlanMode and question go the same way (the tunnel decides: relay other).
        plan = json.dumps({"session_id": "we4", "cwd": "/w", "hook_event_name": "PermissionRequest", "tool_name": "ExitPlanMode",
                           "tool_input": {"plan": "## Plan\n1. a", "planFilePath": "/w/p.md"}})
        setup({"decisions": [{"decision": "allow", "after": 0.5, "dext": {"act": "plan_approve", "mode": "default"}}]})
        rc, out, err, el = s.run("claude", plan)
        check("claude ExitPlanMode", "applied", "other")
        q = json.dumps({"session_id": "we5", "cwd": "/w", "hook_event_name": "PermissionRequest", "tool_name": "AskUserQuestion",
                        "tool_input": {"questions": [{"question": "Which DB?", "header": "DB", "multiSelect": False,
                                                      "options": [{"label": "SQLite"}, {"label": "Postgres"}]}]}})
        setup({"decisions": [{"decision": "allow", "after": 0.5, "dext": {"act": "answer", "answers": [{"q": 0, "pick": [1]}]}}]})
        rc, out, err, el = s.run("claude", q)
        check("claude question", "applied", "other", "question")
        # Codex permission (hidden): the tunnel took it, the relay got the alert without buttons under the same rid; the
        # tunnel's decision ends it there too (other).
        setup({"decisions": [{"decision": "allow", "after": 2, "dext": {"act": "allow"}}]}, {"push": "sent"})
        rc, out, err, el = s.run("codex", v2_perm(session="we6"))
        s.settle("the alert to the relay")
        t_req, r_q = ingests(s, "permission", tctl), ingests(s, "question")
        t_end, r_end = ends("codex hidden")
        s.check("wait ends codex hidden: tunnel applied, the relay's alert gets other naming its rid",
                len(t_end) == 1 and res(t_end[0]).get("out") == "applied" and len(r_end) == 1 and r_q
                and r_end[0]["body"].get("rrid") == r_q[0]["body"]["rid"] == t_req[0]["body"]["rid"] and res(r_end[0]).get("out") == "other"
                and "applied" not in r_end[0]["body"],
                str([res(r) for r in t_end + r_end])[:400] + str([r["body"]["rid"] for r in r_q]))
        if IS_WIN:
            return
        # A signal ends the wait (Claude Code: gone; OpenCode: terminal, its bridge answered in the terminal).
        for agent, inp, want in (("claude", v2_perm(session="we7"), "gone"),
                                 ("opencode", perm_input(tool="bash", command="rm -rf dist", cwd="/w/ocproj", session="we8"), "terminal")):
            setup(None, {"push": "sent"})
            p = s.start(agent, inp, {"SIMPLETERM": "1"} if agent == "opencode" else None)
            wait_for(lambda: ingests(s, "permission"), 15)
            time.sleep(1.5)
            p.send_signal(signal.SIGTERM)
            s.finish(p)
            check("%s signal" % agent, want, want)
        # Codex hidden, a signal: the relay's alert hears gone under the rid it got.
        setup({"push": "sent"}, {"push": "sent"})
        p = s.start("codex", v2_perm(session="we9"))
        wait_for(lambda: ingests(s, "question"), 15)
        time.sleep(1.5)
        p.send_signal(signal.SIGTERM)
        s.finish(p)
        t_end, r_end = ends("codex hidden signal")
        r_q = ingests(s, "question")
        s.check("wait ends codex hidden signal: tunnel and the relay's alert get gone naming its rid",
                len(t_end) == 1 and res(t_end[0]).get("out") == "gone" and len(r_end) == 1 and r_q
                and r_end[0]["body"].get("rrid") == r_q[0]["body"]["rid"] and res(r_end[0]).get("out") == "gone"
                and "applied" not in r_end[0]["body"],
                str([res(r) for r in t_end + r_end])[:400])
        # An end while a relay's ingest has not answered yet (the relay holds a pushed request about 4 s before it
        # answers): every relay link the request went to still hears it. Shared (Claude Code, with a tunnel),
        # relay-only (OpenCode bridge, Codex without a tunnel, Antigravity).
        for agent, inp, want, conf, tunnel, args in (
                ("claude", v2_perm(session="wi1"), "gone", None, True, ()),
                ("opencode", perm_input(tool="bash", command="rm -rf dist", cwd="/w/ocproj", session="wi2"), "terminal", None, False, ()),
                ("codex", v2_perm(session="wi3"), "gone", None, False, ()),
                ("agy", agy_input(), "gone", {"agy_wait": 30}, False, ("PreToolUse",))):
            setup(None, {"push": "sent", "ingest_delay": 6}, conf=conf, tunnel=tunnel)
            p = s.start(agent, inp, {"SIMPLETERM": "1"} if agent == "opencode" else None, args=args)
            time.sleep(2.5)
            p.send_signal(signal.SIGTERM)
            s.finish(p)
            s.settle("the hook's sends (%s, unanswered ingest)" % agent)
            r_req, r_end = ingests(s, "permission"), ingests(s, "resolved")
            s.check("wait ends %s: a signal before the relay answered still ends it there (%s, its rid)" % (agent, want),
                    len(r_end) == 1 and r_req and r_end[0]["body"].get("rrid") == r_req[0]["body"]["rid"] and res(r_end[0]).get("out") == want,
                    str([(res(r), r["body"].get("rrid")) for r in r_end])[:300] + str([r["body"]["rid"] for r in r_req]))
        # A relay that gave no HTTP answer in time (000) still hears the end; one that refused (4xx) does not.
        s.setup([(LINK_A, {"push": "sent", "ingest_delay": 23}), (LINK_B, {"push": "sent"})], conf={"claude_wait": 60})
        p = s.start("claude", v2_perm(session="wi5"))
        wait_for(lambda: "link=a1a1a1a1 http=000" in s.log_text() or "http=000" in s.log_text(), 30)
        time.sleep(0.5)
        p.send_signal(signal.SIGTERM)
        s.finish(p)
        s.settle("the hook's sends (000)")
        # The mock records an ingest after its delay, past the hook's time limit.
        wait_for(lambda: [r for r in ingests(s, "resolved") if r["link"] == LINK_A["id"]], 15)
        by = {}
        for r in ingests(s, "resolved"):
            by.setdefault(r["link"], []).append(r)
        rid_a = [r["body"]["rid"] for r in ingests(s, "permission") if r["link"] == LINK_A["id"]]
        s.check("wait ends: a relay whose ingest timed out (000) still gets the end naming its rid",
                "http=000" in s.log_text() and len(by.get(LINK_A["id"], [])) == 1 and rid_a
                and by[LINK_A["id"]][0]["body"].get("rrid") == rid_a[0] and len(by.get(LINK_B["id"], [])) == 1,
                s.log_text()[-400:] + str({k[:8]: [res(r) for r in v] for k, v in by.items()}))
        # Relay ends go out in parallel: a relay that takes the connection and never answers delays no other
        # relay's end (two relays, the first hangs past the hook's time limit).
        def two_relays(first):
            s.setup([(LINK_A, dict({"push": "sent"}, **first)), (LINK_B, {"relay_url": tctl.url})], conf={"claude_wait": 60})
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_B["id"]: dict(LINK_B, push="sent")}})
        two_relays({"ingest_delay": 23, "end_delay": 12})
        p = s.start("claude", v2_perm(session="wi7"))
        wait_for(lambda: ingests(s, "permission", tctl), 30)
        time.sleep(0.5)
        t_sig = time.time()
        p.send_signal(signal.SIGTERM)
        s.finish(p)
        wait_for(lambda: ingests(s, "resolved", tctl), 15)
        b_end = ingests(s, "resolved", tctl)
        s.check("wait ends: a hanging relay delays no other relay's end (the second's within ~1 s of the signal)",
                len(b_end) == 1 and b_end[0]["received"] - t_sig < 2.5, str([round(r["received"] - t_sig, 2) for r in b_end]))
        wait_for(lambda: [r for r in ingests(s, "resolved") if r["link"] == LINK_A["id"]], 40)
        s.settle("the hanging relay's end")
        two_relays({"refuse": {"permission": 400}})
        p = s.start("claude", v2_perm(session="wi6"))
        wait_for(lambda: s.records("/v1/ingest") and ingests(s, "permission", tctl), 15)
        time.sleep(1.5)
        p.send_signal(signal.SIGTERM)
        s.finish(p)
        s.settle("the hook's sends (4xx)")
        a_res = [r for r in s.records("/v1/ingest") if r["link"] == LINK_A["id"] and (r.get("body") or {}).get("ev") == "resolved"]
        b_res = ingests(s, "resolved", tctl)
        s.check("wait ends: a relay that refused the request (400) gets no end, the other relay does",
                not a_res and len(b_res) == 1 and res(b_res[0]).get("out") == "gone", str(len(a_res)) + str([res(r) for r in b_res]))
        # Antigravity's tool approval (relays only, agy_wait > 0): a signal -> gone to the relay.
        setup(None, {"push": "sent"}, conf={"agy_wait": 30}, tunnel=False)
        p = s.start("agy", agy_input(), args=("PreToolUse",))
        wait_for(lambda: ingests(s, "permission"), 15)
        time.sleep(1.5)
        p.send_signal(signal.SIGTERM)
        s.finish(p)
        s.settle("the hook's sends (agy signal)")
        r_req, r_end = ingests(s, "permission"), ingests(s, "resolved")
        s.check("wait ends agy signal: relay gets resolved gone naming its rid",
                len(r_end) == 1 and r_req and r_end[0]["body"].get("rrid") == r_req[0]["body"]["rid"] and res(r_end[0]).get("out") == "gone",
                str([(res(r), r["body"].get("rrid")) for r in r_end])[:400])
        # Antigravity, nobody decides within agy_wait -> window: nothing to the relay.
        setup(None, {"push": "sent"}, conf={"agy_wait": 3}, tunnel=False)
        rc, out, err, el = s.run("agy", agy_input(), args=("PreToolUse",))
        s.settle("the hook's sends (agy window)")
        s.check("wait ends agy window: relay gets no resolved", ingests(s, "permission") and not ingests(s, "resolved"),
                str([res(r) for r in ingests(s, "resolved")])[:300])
    finally:
        tun.terminate()
        tun.wait(5)


def t_wait_ends_alert(s):
    """SimpleTerm if/relay-wait-ends#alert-only, #window and #vectors: an alert-only wait (an input alert to relays without nh)
    and a request handed back to the agent window are kept per agent and raw session id (and agent_id), before the alert
    goes out; the session's first ending hook sends resolved terminal to each link with that link's rid, the tunnels too
    (gone at the session end; AhMunGa/simple-term#1541), notifications, tool starts, view events and other sessions' or
    sub-agents' hooks end nothing, a kept wait older than an hour is dropped. Inputs follow the measured hooks."""
    def res(r):
        return ((r.get("plain_json") or {}).get("res")) or {}

    def ends(ctl=None):
        return ingests(s, "resolved", ctl)

    def alert_rids(ev="question"):
        return [r["body"]["rid"] for r in ingests(s, ev)]

    def run(agent, inp, env=None, args=()):
        # Codex writes its hook input without spaces (its PreToolUse and PostToolUse are cut by that shape).
        rc, out, err, el = s.run(agent, json.dumps(inp, separators=(",", ":")) if agent == "codex" else json.dumps(inp), env, args=args)
        return out

    def settle(what):
        s.settle("the hook's sends (%s)" % what)

    def end_ok(what, rid, out="terminal", n=1, req=None):
        e = [r for r in ends() if r["body"].get("rrid") == rid]
        s.check("wait end %s: resolved %s for the alert's rid" % (what, out),
                len(e) == n and all(res(r).get("out") == out and res(r).get("scope") == "req" and res(r).get("rrid") == rid
                                    and res(r).get("req") and (req is None or res(r).get("req") == req) for r in e),
                str([(r["link"][:8], res(r), r["body"].get("rrid")) for r in ends()])[:500] + " want " + str(rid)
                + " | hook log: " + " / ".join(l for l in s.log_text().splitlines() if "wait-end" in l or "resolved" in l or "failed" in l or "child" in l)[-1200:])

    def none_yet(what):
        s.check("wait end %s: nothing" % what, not ends(), str([res(r) for r in ends()])[:300])

    cl_sid = "2c057ed0-5d2f-46e7-a616-84f3f940ae53"
    cl = {"session_id": cl_sid, "transcript_path": "/home/u/.claude/projects/p/%s.jsonl" % cl_sid, "cwd": "/w/proj",
          "prompt_id": "862427df-9fc7-4d9a-b313-184ab0d1603a"}
    elicit = dict(cl, hook_event_name="Notification", message="Claude Code needs your input", notification_type="elicitation_dialog")
    url = dict(elicit, notification_type="elicitation_url_dialog")
    post = dict(cl, permission_mode="default", hook_event_name="PostToolUse", tool_name="mcp__probe__probe_form", tool_input={},
                tool_response=[{"type": "text", "text": "ok"}], tool_use_id="toolu_probe_0")
    stop = dict(cl, permission_mode="default", hook_event_name="Stop", stop_hook_active=False, last_assistant_message="stub reply",
                background_tasks=[], session_crons=[])
    relay = (LINK_A, {"push": "sent"})

    # Claude Code MCP form: a notification and tool starts of the same session, a hook of another session, a sub-agent's
    # hooks and its end (main session id with agent_id) end nothing; the tool end does.
    s.setup([relay])
    run("claude", elicit)
    settle("elicitation")
    rid = alert_rids()
    run("claude", dict(cl, hook_event_name="Notification", message="Claude needs your permission", notification_type="permission_prompt"))
    run("claude", dict(cl, hook_event_name="PreToolUse", tool_name="Bash", tool_input={"command": "ls"}, tool_use_id="toolu_x"))
    run("claude", dict(post, session_id="other-session"))
    run("claude", dict(post, agent_id="a1b2c3", agent_type="general-purpose"))
    run("claude", dict(cl, hook_event_name="SubagentStop", agent_id="a1b2c3", agent_type="general-purpose", stop_hook_active=False))
    run("claude", dict(stop, session_id="sub-own-session", hook_event_name="SessionEnd", reason="other"))
    # A form opened by a notification names no call: no tool end ends it (if/relay-wait-ends#agents).
    run("claude", post)
    settle("hooks that end nothing")
    none_yet("claude: notification, tool start, other session, sub-agent's hooks, a tool end of a form with no call id")
    run("claude", stop)
    settle("Stop")
    q = ingests(s, "question")
    end_ok("claude elicitation_dialog -> Stop", rid[0] if rid else None, req=(q[0].get("plain_json") or {}).get("req", {}).get("id") if q else None)
    run("claude", stop)
    settle("a second ending hook")
    s.check("wait end: forgotten after its end (a later Stop sends nothing more)", len(ends()) == 1, str(len(ends())))

    # Two relay links and a tunnel: Stop ends it on each link with that link's rid, the tunnel too: the app closes its
    # card at once, with no state event to wait for (AhMunGa/simple-term#1541).
    tun, tctl = s.spawn_mock()

    def with_tunnel(links, conf=None):
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})] + links, conf=conf)
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="suppressed", unknown_error="unknown", max_body=65536)}})

    def tunnel_ends(what, ev, outs):
        """The tunnel's request-level ends, in order: outs, each naming the rid, req, app and sid of the request it got."""
        got, t_end = ingests(s, ev, tctl), ingests(s, "resolved", tctl)
        p = (got[0].get("plain_json") or {}) if got else {}
        s.check("wait end %s: the tunnel gets %s naming its request" % (what, " then ".join(outs)),
                len(got) == 1 and [res(r).get("out") for r in t_end] == outs
                and all(res(r).get("scope") == "req" and res(r).get("rrid") == got[0]["body"]["rid"] and "rrid" not in r["body"]
                        and res(r).get("req") == (p.get("req") or {}).get("id")
                        and (r.get("plain_json") or {}).get("app") == p.get("app") and (r.get("plain_json") or {}).get("sid") == p.get("sid")
                        for r in t_end),
                str([(res(r), (r.get("plain_json") or {}).get("sid")) for r in t_end])[:500] + " want rid " + str([r["body"]["rid"] for r in got])
                + " sid " + str(p.get("sid")))

    try:
        with_tunnel([relay, (LINK_B, {"push": "sent"})])
        run("claude", url)
        settle("url form")
        run("claude", stop)
        settle("Stop")
        by = {r["link"]: r for r in ends()}
        qs = {r["link"]: r["body"]["rid"] for r in ingests(s, "question")}
        s.check("wait end two relays and a tunnel -> Stop: terminal on each relay link with its rid",
                set(by) == {LINK_A["id"], LINK_B["id"]} and all(by[k]["body"].get("rrid") == qs.get(k) and res(by[k]).get("out") == "terminal" for k in by),
                str([(k[:8], res(v), v["body"].get("rrid")) for k, v in by.items()]))
        tunnel_ends("two relays and a tunnel -> Stop", "question", ["terminal"])
        # Antigravity's ask_question answered in the terminal: its next model call (a later PreInvocation) is the only
        # hook that tells it, and it sends the app no state.
        amain = {"conversationId": "c0ffee00-1111-4222-8333-444455556666", "cwd": "/w/agyproj", "workspacePaths": ["/w/agyproj"], "modelName": "m"}
        with_tunnel([relay])
        run("agy", dict(amain, hookEventName="PreToolUse", stepIdx=1, toolCall={"args": {"questions": [{"options": ["A", "B"], "question": "Which?"}]},
                                                                               "id": "5bd2d4e0", "name": "ask_question"}), args=("PreToolUse",))
        settle("agy ask_question")
        rid = alert_rids()
        run("agy", dict(amain, hookEventName="PreInvocation", initialNumSteps=2, invocationNum=1, lastUserInput=""), args=("PreInvocation",))
        settle("agy's next model call")
        end_ok("agy ask_question -> its next model call", rid[0] if rid else None)
        tunnel_ends("agy ask_question -> its next model call", "question", ["terminal"])
        # A request handed back to the window: the tunnel heard window, and hears terminal at the waiting call's end.
        with_tunnel([(LINK_A, {})], conf={"claude_wait": 2})
        eti = {"file_path": "/w/proj/a.py", "old_string": "x = 1", "new_string": "x = 2", "replace_all": False}
        run("claude", dict(cl, hook_event_name="PermissionRequest", permission_mode="default", tool_name="Edit", tool_input=eti))
        settle("claude Edit past its limit")
        run("claude", dict(post, tool_name="Edit", tool_input=eti, tool_use_id="toolu_e", tool_response={"filePath": "/w/proj/a.py"}))
        settle("PostToolUse")
        tunnel_ends("claude permission past its limit -> its PostToolUse", "permission", ["window", "terminal"])
    finally:
        tun.terminate()
        tun.wait(5)

    # Two alerts, then the next prompt: terminal for each. Then a session end: gone.
    s.setup([relay])
    run("claude", elicit)
    run("claude", url)
    settle("two alerts")
    rids = alert_rids()
    run("claude", dict(cl, hook_event_name="UserPromptSubmit", prompt="next", permission_mode="default"))
    settle("UserPromptSubmit")
    s.check("wait end two alerts -> UserPromptSubmit: terminal for each",
            len(rids) == 2 and sorted(r["body"].get("rrid") for r in ends()) == sorted(rids) and all(res(r).get("out") == "terminal" for r in ends()),
            str([(res(r), r["body"].get("rrid")) for r in ends()]) + str(rids))
    s.setup([relay])
    run("claude", elicit)
    settle("elicitation")
    rid = alert_rids()
    run("claude", dict(cl, hook_event_name="SessionEnd", reason="other"))
    settle("SessionEnd")
    end_ok("claude -> SessionEnd", rid[0] if rid else None, "gone")

    # Keep before send: the ending hook right after the alert's hook, its send still in flight: it has its end, or it was
    # taken back before it left.
    s.setup([relay])
    run("claude", elicit)
    run("claude", stop)
    settle("alert and end")
    rid = alert_rids()
    s.check("wait end: Stop right after the alert: no phone keeps it", len(rid) <= 1 and [r["body"].get("rrid") for r in ends()] == rid, str(rid) + str([res(r) for r in ends()]))
    # A device that has its alerts off got none, and hears of no end.
    s.setup([(LINK_A, {"push": "disabled"})])
    run("claude", elicit)
    settle("an alert no phone shows")
    run("claude", stop)
    settle("its end")
    s.check("wait end: a link that never showed it hears nothing", len(alert_rids()) == 1 and not ends(), str([res(r) for r in ends()]))

    # Older than a day, when nobody can be told any more: dropped unsent.
    s.setup([relay])
    run("claude", elicit)
    settle("elicitation")
    old = time.time() - 25 * 3600
    for f in (s.home / ".simpleterm" / "run").glob("aw.*"):
        os.utime(f, (old, old))
    run("claude", stop)
    settle("Stop")
    none_yet("a kept wait older than a day")
    s.check("wait end: the old wait is gone", not list((s.home / ".simpleterm" / "run").glob("aw.*")),
            str(list((s.home / ".simpleterm" / "run").glob("aw.*"))))

    # A request handed back to the window: a timeout of Codex and of Claude Code. The window's own
    # notification ends nothing; the tool end does.
    # Codex 0.172.0 as measured (par-accept): PermissionRequest {command, description}, a
    # parallel read's PostToolUse first, then the waiting call's PostToolUse {command}.
    s.setup([relay], conf={"codex_wait": 2})
    cx = {"session_id": "01a230d6-cdaf-7033-b4dd-9a5cb5008d74", "turn_id": "01a230d6-d5ab-7713-928d-b77b5078ca02",
          "transcript_path": "/w/codex-home/sessions/2026/12/01/rollout-01a230d6.jsonl", "cwd": "/w/proj", "model": "stub-model",
          "permission_mode": "default"}
    touch = "touch /private/tmp/we-p-codex/codex-0.172.0/tab/par-accept/proj/WINDOW_RAN"
    run("codex", dict(cx, hook_event_name="PermissionRequest", tool_name="Bash", tool_input={"command": touch, "description": "Write the probe marker file"}))
    settle("codex permission")
    rid = alert_rids("permission")
    none_yet("codex window: at its end")
    run("codex", dict(cx, hook_event_name="PostToolUse", tool_name="Bash", tool_input={"command": "cat README.md"},
                      tool_response="sandbox-exec: sandbox_apply: Operation not permitted\n", tool_use_id="call_par_1"))
    settle("codex parallel PostToolUse")
    none_yet("codex window: another call's PostToolUse")
    run("codex", dict(cx, hook_event_name="PostToolUse", tool_name="Bash", tool_input={"command": touch}, tool_response="", tool_use_id="call_par_0"))
    settle("codex PostToolUse")
    end_ok("codex hidden request handed to the window -> PostToolUse of the same tool and input", rid[0] if rid else None)
    # Claude Code 2.1.333's question as measured (ask-accept): PermissionRequest {questions}, PostToolUse
    # {questions, answers, annotations}; a request past its limit goes to the window.
    s.setup([(LINK_A, {})], conf={"claude_wait": 2})
    qs = [{"question": "Which colour should the probe use?", "header": "Colour", "multiSelect": False,
           "options": [{"label": "Red", "description": "The red one"}, {"label": "Blue", "description": "The blue one"},
                       {"label": "Green", "description": "The green one"}]}]
    run("claude", dict(cl, hook_event_name="PermissionRequest", permission_mode="default", effort={"level": "medium"},
                       tool_name="AskUserQuestion", tool_input={"questions": qs}))
    settle("claude question")
    rid = alert_rids("question")
    run("claude", dict(cl, hook_event_name="Notification", message="Claude needs your permission", notification_type="permission_prompt"))
    run("claude", dict(post, tool_name="Read", tool_input={"file_path": "/w/proj/README.md"}, tool_response={"type": "text"}, tool_use_id="toolu_par_1"))
    run("claude", dict(post, tool_name="AskUserQuestion", tool_input={"questions": [dict(qs[0], header="Other")]}, tool_use_id="toolu_par_2"))
    settle("permission_prompt and other calls")
    none_yet("claude timeout window: its permission_prompt, a parallel Read, the same tool with another input")
    run("claude", dict(post, tool_name="AskUserQuestion", tool_input={"questions": qs, "answers": {qs[0]["question"]: "Red"}, "annotations": {}},
                       tool_response={"questions": qs, "answers": {qs[0]["question"]: "Red"}}, tool_use_id="toolu_probe_0"))
    settle("PostToolUse")
    end_ok("claude question past its limit -> PostToolUse of the same tool and input", rid[0] if rid else None)

    # A sub-agent's request (agent_id) is told only once its window stands (if/event-v2-turn#sub, t_v2_window): with no
    # window nothing is kept for it, so neither its own tool end nor its SubagentStop has anything to end.
    s.setup([relay], conf={"claude_wait": 20})
    run("claude", dict(cl, hook_event_name="PermissionRequest", permission_mode="default", tool_name="Bash", agent_id="sub-7",
                       agent_type="general-purpose", tool_input={"command": "npm test", "description": "Run tests"}, permission_suggestions=[]))
    settle("sub-agent permission")
    s.check("wait end: a sub-agent's request with no window is not sent", not ingests(s), str(ingests(s))[:300])
    sub_post = dict(post, tool_name="Bash", tool_input={"command": "npm test"}, tool_response={"stdout": "ok"})
    run("claude", dict(sub_post, agent_id="sub-7", agent_type="general-purpose"))
    run("claude", dict(cl, hook_event_name="SubagentStop", agent_id="sub-7", agent_type="general-purpose", stop_hook_active=False))
    settle("sub-agent's PostToolUse and SubagentStop")
    none_yet("sub-agent's request: its own PostToolUse and SubagentStop")

    # Long tool inputs (PR #29 review B1, B2). Codex cuts its tool hooks' input to 4096 chars unless the session
    # has a kept wait: a handed-back apply_patch with a 10 KB command ends at its PostToolUse.
    s.setup([relay], conf={"codex_wait": 2})
    patch = "*** Begin Patch\n*** Add File: big.txt\n" + "".join("+line %05d of the long patch\n" % i for i in range(400)) + "*** End Patch\n"
    run("codex", dict(cx, hook_event_name="PermissionRequest", tool_name="apply_patch", tool_input={"command": patch}))
    settle("codex apply_patch")
    rid = alert_rids("permission")
    run("codex", dict(cx, hook_event_name="PostToolUse", tool_name="apply_patch", tool_input={"command": patch},
                      tool_response="Success.", tool_use_id="call_patch"))
    settle("codex PostToolUse")
    end_ok("codex handed-back apply_patch with a %d-char command -> its PostToolUse" % len(patch), rid[0] if rid else None)
    # Another call that shares a field and differs only past the first 4096 chars ends nothing.
    s.setup([relay], conf={"codex_wait": 2})
    run("codex", dict(cx, hook_event_name="PermissionRequest", tool_name="mcp__db__query", tool_input={"table": "users", "sql": "a" * 5000}))
    settle("codex long query")
    rid = alert_rids("permission")
    run("codex", dict(cx, hook_event_name="PostToolUse", tool_name="mcp__db__query", tool_input={"table": "users", "sql": "b" * 5000},
                      tool_response="ok", tool_use_id="call_other"))
    settle("codex other call")
    none_yet("codex handed-back query: another call with a long different value")
    run("codex", dict(cx, hook_event_name="Stop", stop_hook_active=False, last_assistant_message="stub reply"))
    settle("codex Stop")
    end_ok("codex handed-back query -> Stop", rid[0] if rid else None)
    # A tool argument named session_id (round 2, L1): the session is the first session_id, so the input is read
    # whole; another call with a different long value ends nothing, the waiting call's end does.
    s.setup([relay], conf={"codex_wait": 2})
    bti = {"session_id": "browser-7", "selector": "#q", "text": "a" * 5000}
    run("codex", dict(cx, hook_event_name="PermissionRequest", tool_name="mcp__browser__type", tool_input=bti))
    settle("codex browser type")
    rid = alert_rids("permission")
    run("codex", dict(cx, hook_event_name="PostToolUse", tool_name="mcp__browser__type", tool_input=dict(bti, text="b" * 5000),
                      tool_response="ok", tool_use_id="call_b"))
    settle("codex other call")
    none_yet("codex handed-back tool with its own session_id: another call with a long different value")
    run("codex", dict(cx, hook_event_name="PostToolUse", tool_name="mcp__browser__type", tool_input=bti, tool_response="ok", tool_use_id="call_a"))
    settle("codex PostToolUse")
    end_ok("codex handed-back tool with its own session_id -> its PostToolUse", rid[0] if rid else None)
    # A whole tool input followed by a 300 000-char tool_response (round 2, L2): the input past the hook's limit is
    # cut after the tool input, which still tells the call.
    s.setup([(LINK_A, {})], conf={"claude_wait": 2})
    eti = {"file_path": "/w/proj/a.py", "old_string": "x = 1", "new_string": "x = 2", "replace_all": False}
    run("claude", dict(cl, hook_event_name="PermissionRequest", permission_mode="default", tool_name="Edit", tool_input=eti))
    settle("claude Edit")
    rid = alert_rids("permission")
    run("claude", dict(post, tool_name="Edit", tool_input=eti, tool_use_id="toolu_e",
                       tool_response={"filePath": "/w/proj/a.py", "oldString": "x = 1", "newString": "x = 2", "originalFile": "y" * 300000}))
    settle("PostToolUse")
    end_ok("claude handed-back Edit -> its PostToolUse with a 300 000-char tool_response", rid[0] if rid else None)

    # A 70 000-char Write handed back on two relay links: a well-formed record of the call (no cut), the links in the
    # relays' own, and its PostToolUse ends it on both.
    big = (LINK_A, {"push": "sent", "max_body": 1 << 20})
    s.setup([big, (LINK_B, {"push": "sent", "max_body": 1 << 20})], conf={"claude_wait": 2})
    wtin = {"file_path": "/w/proj/big.txt", "content": "w" * 70000}
    run("claude", dict(cl, hook_event_name="PermissionRequest", permission_mode="default", tool_name="Write", tool_input=wtin))
    settle("claude Write")
    qs2 = {r["link"]: r["body"]["rid"] for r in ingests(s, "permission")}
    recs = list((s.home / ".simpleterm" / "run").glob("aw.*"))
    rl = recs[0].read_text().split("\n") if len(recs) == 1 else []
    owed = [json.loads(f.read_text()) for f in (s.home / ".simpleterm" / "run").glob("rl.*") if f.suffix != ".lock"]
    s.check("wait end: a 70 000-char Write's records are well-formed (one fixed-size line per field; both relay links)",
            len(rl) >= 4 and rl[1] == "t Write" and [x.split(" ")[0] for x in rl[2:] if x] == ["f", "f"]
            and all(len(x) < 300 for x in rl) and [sorted(x["id"] for x in o["to"]) for o in owed if o["rid"] in qs2.values()] == [sorted(qs2)],
            str([x[:80] for x in rl]) + str(len(recs)) + str(owed)[:600])
    run("claude", dict(post, tool_name="Write", tool_input=wtin, tool_response={"type": "create", "filePath": "/w/proj/big.txt"}, tool_use_id="toolu_w"))
    settle("PostToolUse")
    by = {r["link"]: r for r in ends()}
    s.check("wait end: a 70 000-char Write -> its PostToolUse ends it on both links",
            set(by) == set(qs2) == {LINK_A["id"], LINK_B["id"]} and all(by[k]["body"].get("rrid") == qs2[k] for k in by),
            str({k[:8]: v["body"].get("rrid") for k, v in by.items()}) + str(qs2))

    if IS_WIN:
        return
    # Grok permission_prompt -> StopCancelled (deny); a PreToolUse ends nothing.
    s.setup([relay])
    g = {"sessionId": "01a2308a-1ee7-7bf1-a82d-ce9fadd561c7", "cwd": "/w/grokproj", "workspaceRoot": "/w/grokproj",
         "permissionMode": "default", "session_id": "01a2308a-1ee7-7bf1-a82d-ce9fadd561c7", "permission_mode": "default"}
    genv = {"SIMPLETERM": "1"}
    run("claude", dict(g, hookEventName="notification", hook_event_name="Notification", notificationType="permission_prompt",
                       message="Permission needed", level="info", timestamp="2026-12-01T07:38:16.27Z"), dict(genv, GROK_HOOK_EVENT="notification"))
    settle("grok permission_prompt")
    rid = alert_rids()
    run("claude", dict(g, hookEventName="pre_tool_use", hook_event_name="PreToolUse", toolName="run_terminal_command", toolUseId="call_1",
                       toolInput={"command": "ls"}, timestamp="2026-12-01T07:38:17.0Z"), dict(genv, GROK_HOOK_EVENT="pre_tool_use"))
    settle("grok PreToolUse")
    none_yet("grok: PreToolUse")
    run("claude", dict(g, hookEventName="stop_cancelled", hook_event_name="StopCancelled", timestamp="2026-12-01T07:39:00.0Z"),
        dict(genv, GROK_HOOK_EVENT="stop_cancelled"))
    settle("grok StopCancelled")
    end_ok("grok permission_prompt -> StopCancelled", rid[0] if rid else None)
    # Grok's prompt for the call that began just before it, with no other open -> that call's end; with another open -> the turn's.
    def gcall(name, call, **kw):
        ev = {"PreToolUse": "pre_tool_use", "PostToolUse": "post_tool_use", "PostToolUseFailure": "post_tool_use_failure"}[name]
        run("claude", dict(g, hookEventName=ev, hook_event_name=name, toolName="run_terminal_command", toolUseId=call,
                           toolInput={"command": "ls " + call}, timestamp="2026-12-01T07:39:%02d.0Z" % next(gsec), **kw), dict(genv, GROK_HOOK_EVENT=ev))

    def gasks():
        f = s.home / ".simpleterm" / "run" / (g["sessionId"] + ".grokpre")
        os.utime(f, (time.time() + 30,) * 2)  # (just now, however slow this computer is)
        run("claude", dict(g, hookEventName="notification", hook_event_name="Notification", notificationType="permission_prompt",
                           message="Permission needed", level="info", timestamp="2026-12-01T07:39:%02d.0Z" % next(gsec)), dict(genv, GROK_HOOK_EVENT="notification"))
        settle("grok permission_prompt of a call")
        return alert_rids()

    gsec = iter(range(1, 60))
    for end in ("PostToolUse", "PostToolUseFailure"):
        s.setup([relay])
        gcall("PreToolUse", "call_a" + end)
        gcall("PostToolUse", "call_a" + end)
        gcall("PreToolUse", "call_b" + end)
        rid = gasks()
        gcall(end, "call_b" + end)
        settle("grok " + end)
        end_ok("grok permission_prompt -> %s of its call" % end, rid[0] if rid else None)
    s.setup([relay])
    gcall("PreToolUse", "call_c")
    gcall("PreToolUse", "call_d")
    rid = gasks()
    gcall("PostToolUse", "call_d")
    settle("grok PostToolUse of one of two")
    none_yet("grok permission_prompt with two calls open: one's end")
    run("claude", dict(g, hookEventName="stop", hook_event_name="Stop", reason="end_turn", promptId="p7", lastAssistantMessage="Done.",
                       timestamp="2026-12-01T07:39:58.0Z"), dict(genv, GROK_HOOK_EVENT="stop"))
    settle("grok Stop")
    end_ok("grok permission_prompt with two calls open -> Stop", rid[0] if rid else None)
    # Grok ask (elicitation_dialog): its PreToolUse ask_user_question names the call.
    s.setup([relay])
    run("claude", dict(g, hookEventName="pre_tool_use", hook_event_name="PreToolUse", toolName="ask_user_question", toolUseId="call_ask",
                       toolInput={"questions": [{"question": "Which colour?"}]}, timestamp="2026-12-01T07:40:00.0Z"), dict(genv, GROK_HOOK_EVENT="pre_tool_use"))
    run("claude", dict(g, hookEventName="notification", hook_event_name="Notification", notificationType="elicitation_dialog",
                       message="Grok has a question", level="info", timestamp="2026-12-01T07:40:00.2Z"), dict(genv, GROK_HOOK_EVENT="notification"))
    settle("grok ask")
    rid = alert_rids()
    gpost = dict(g, hookEventName="post_tool_use", hook_event_name="PostToolUse", toolName="read_file", toolUseId="call_read",
                 toolInput={"path": "README.md"}, timestamp="2026-12-01T07:40:00.3Z")
    run("claude", gpost, dict(genv, GROK_HOOK_EVENT="post_tool_use"))
    settle("grok another call's PostToolUse")
    none_yet("grok ask: another call's PostToolUse")
    run("claude", dict(gpost, toolName="ask_user_question", toolUseId="call_ask", timestamp="2026-12-01T07:40:09.0Z"), dict(genv, GROK_HOOK_EVENT="post_tool_use"))
    settle("grok PostToolUse")
    end_ok("grok ask -> PostToolUse of its call", rid[0] if rid else None)

    # Copilot: permission_prompt -> postToolUse; exit_plan_mode -> postToolUse; postToolUse with nothing kept sends nothing.
    cp = {"sessionId": "1a7aa553-7a77-415c-9968-409d9a3d5bef", "cwd": "/w/proj"}
    cenv = {"SIMPLETERM": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.117"}
    cpost = dict(cp, timestamp=1796113043728, toolCallId="call_probe_0", toolName="bash", toolArgs={"command": "touch x"},
                 toolResult={"resultType": "success", "textResultForLlm": "done"})
    s.setup([relay])
    run("copilot", cpost, cenv, args=("postToolUse",))
    settle("copilot postToolUse alone")
    s.check("copilot postToolUse with no kept wait: nothing sent", not ingests(s), str(ingests(s))[:200])
    run("copilot", dict(cp, timestamp=1796112948386, message="Run command: touch x", title="Permission needed",
                        hook_event_name="Notification", notification_type="permission_prompt"), cenv, args=("notification",))
    settle("copilot permission_prompt")
    rid = alert_rids()
    run("copilot", cpost, cenv, args=("postToolUse",))
    settle("copilot postToolUse")
    none_yet("copilot permission_prompt (no call id): postToolUse")
    run("copilot", dict(cp, timestamp=1796112970000, stopReason="end_turn"), cenv, args=("agentStop",))
    settle("copilot agentStop")
    end_ok("copilot permission_prompt -> agentStop", rid[0] if rid else None)
    # ask_user: its preToolUse names the call, its notification (elicitation_dialog) sends the alert.
    s.setup([relay])
    run("copilot", dict(cp, timestamp=1796112950000, toolCallId="call_ask", toolName="ask_user",
                        toolArgs={"question": "Which colour?", "choices": ["Red", "Blue"]}), cenv, args=("preToolUse",))
    run("copilot", dict(cp, timestamp=1796112950100, message="Copilot has a question", title="Question",
                        hook_event_name="Notification", notification_type="elicitation_dialog"), cenv, args=("notification",))
    settle("copilot ask_user")
    rid = alert_rids()
    run("copilot", cpost, cenv, args=("postToolUse",))
    settle("copilot another call's postToolUse")
    none_yet("copilot ask_user: another call's postToolUse")
    run("copilot", dict(cpost, toolName="ask_user", toolCallId="call_ask"), cenv, args=("postToolUse",))
    settle("copilot postToolUse")
    end_ok("copilot ask_user -> postToolUse of its call", rid[0] if rid else None)
    s.setup([relay])
    run("copilot", dict(cp, timestamp=1796112950000, toolCallId="call_plan", toolName="exit_plan_mode", toolArgs={"summary": "the plan"}), cenv, args=("preToolUse",))
    settle("copilot exit_plan_mode")
    rid = alert_rids()
    run("copilot", dict(cp, timestamp=1796112960000, agentId="ag-1", agentName="explore"), cenv, args=("subagentStop",))
    settle("copilot subagentStop")
    none_yet("copilot: subagentStop (main sessionId with agentId)")
    run("copilot", dict(cpost, toolName="exit_plan_mode", toolCallId="call_plan"), cenv, args=("postToolUse",))
    settle("copilot postToolUse")
    end_ok("copilot exit_plan_mode -> postToolUse", rid[0] if rid else None)

    # Sub-agents under their own session id (if/event-v2-turn#sub). Antigravity (own conversationId, record starting with
    # sender=<parent>): it has no question of its own [measured 1.6.3], so an ask_question is not sent, and nothing is
    # left to end at its next model call and its Stop.
    AP, AS = "f41d4660-7c54-484e-8d2b-51aa2eac1f33", "3013f634-dd4f-45cc-9e16-998a5b47e2b4"
    atx = s.tmp / "asub2" / AS / "transcript_full.jsonl"
    atx.parent.mkdir(parents=True, exist_ok=True)
    atx.write_text(json.dumps({"step_index": 0, "source": "SYSTEM", "type": "SYSTEM_MESSAGE", "status": "DONE", "content":
                               "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-24T14:54:13Z sender=%s priority=MESSAGE_PRIORITY_HIGH content=SUBTASK\n"
                               "</SYSTEM_MESSAGE>" % AP}, separators=(",", ":")) + "\n")
    asub = {"conversationId": AS, "cwd": "/w/agyproj", "workspacePaths": ["/w/agyproj"], "transcriptPath": str(atx), "modelName": "m"}
    for agy_end, agy_args in ((dict(asub, hookEventName="PreInvocation", initialNumSteps=2, invocationNum=1, lastUserInput=""), ("PreInvocation",)),
                              (dict(asub, hookEventName="Stop", executionNum=0, terminationReason="NO_TOOL_CALL", fullyIdle=True,
                                    lastUserInput="", continuationActive=False, error=""), ("Stop",))):
        s.setup([relay])
        out = run("agy", dict(asub, hookEventName="PreToolUse", stepIdx=1, toolCall={"args": {"questions": [{"options": ["A", "B"], "question": "Which?"}]},
                                                                                      "id": "5bd2d4e0", "name": "ask_question"}), args=("PreToolUse",))
        settle("agy sub-agent ask_question")
        s.check("wait end agy sub-agent under its own id: ask_question is not sent, the call left to its own policy (%s)" % agy_args[0],
                not ingests(s) and out.strip() == '{"decision":"allow"}', "%r %s" % (out, str(ingests(s))[:300]))
        run("agy", agy_end, args=agy_args)
        settle("agy sub-agent " + agy_args[0])
        none_yet("agy sub-agent under its own id: its " + agy_args[0])
    # Grok: a permission prompt under a sub-agent's own id (before 1.0.104) whose session is not known is not sent.
    GS = "01a2308a-5555-7bf1-a82d-ce9fadd561c7"
    gsub = {"sessionId": GS, "session_id": GS, "cwd": "/w/grokproj", "workspaceRoot": "/w/grokproj", "subagentType": "general-purpose",
            "agentType": "general-purpose"}
    for gnote in (gsub, dict(gsub, subagentId=GS)):
        s.setup([relay])
        run("claude", dict(gnote, hookEventName="notification", hook_event_name="Notification", notificationType="permission_prompt",
                           message="Permission needed", level="info", timestamp="2026-12-01T08:01:00.0Z"), dict(genv, GROK_HOOK_EVENT="notification"))
        settle("grok sub-agent permission_prompt")
        s.check("wait end grok sub-agent of an unknown session: permission_prompt%s is not sent" % (" with subagentId" if "subagentId" in gnote else ""),
                not ingests(s), str(ingests(s))[:300])
        run("claude", dict(gsub, subagentId=GS, hookEventName="subagent_stop", hook_event_name="SubagentStop", timestamp="2026-12-01T08:01:09.0Z"),
            dict(genv, GROK_HOOK_EVENT="subagent_stop"))
        settle("grok sub-agent SubagentStop")
        none_yet("grok sub-agent under its own id: its SubagentStop")
    # Grok 1.0.104: the sub-agent's call comes under its own id, its prompt under the session's, naming no call: its record
    # says whose it is, and the request has the command and the sub-agent's name. The session's own call after it is its own
    # again. (A tunnel: no relay link gets a sub-agent's request.)
    s.setup([(relay[0], dict(relay[1], kind="tunnel"))])

    def grecord(sid, *kinds):
        f = s.tmp / "grokrec" / sid / "events.jsonl"
        f.parent.mkdir(parents=True, exist_ok=True)
        (f.parent / "updates.jsonl").touch()
        with f.open("a") as o:
            for k in kinds:
                o.write(json.dumps({"ts": "2026-12-01T08:01:%06.3fZ" % (time.time() % 60), "type": k}, separators=(",", ":")) + "\n")
        return str(f.parent / "updates.jsonl")
    GP = "01a2308a-7777-7bf1-a82d-ce9fadd561c7"
    gtop = {"sessionId": GP, "session_id": GP, "cwd": "/w/grokproj", "workspaceRoot": "/w/grokproj", "transcriptPath": grecord(GP, "turn_started")}
    run("claude", dict(gtop, hookEventName="subagent_start", hook_event_name="SubagentStart", subagentId=GS, subagentType="general-purpose",
                       description="Install\nthe deps", timestamp="2026-12-01T08:01:00.0Z"), dict(genv, GROK_HOOK_EVENT="subagent_start"))
    for who, cmd, stamp in ((gsub, "npm install left-pad", "2026-12-01T08:01:01.0Z"), (gtop, "make", "2026-12-01T08:01:05.0Z")):
        run("claude", dict(who, hookEventName="pre_tool_use", hook_event_name="PreToolUse", toolName="run_terminal_command", toolUseId="call_1",
                           toolInput={"command": cmd}, timestamp=stamp), dict(genv, GROK_HOOK_EVENT="pre_tool_use"))
        grecord(who["sessionId"], "permission_requested")
        run("claude", dict(gtop, hookEventName="notification", hook_event_name="Notification", notificationType="permission_prompt",
                           message="Tool permission requested", level="info", timestamp=stamp), dict(genv, GROK_HOOK_EVENT="notification"))
        grecord(who["sessionId"], "permission_resolved")
    settle("grok permission_prompts")
    asked = [r.get("plain_json") or {} for r in ingests(s, "question") if not held(r)]
    s.check("grok: a sub-agent's prompt is its session's, with the command and who asks; the session's own has no sub",
            [(a.get("sid"), ((a.get("req") or {}).get("ask") or {}).get("cmd"), (a.get("sub") or {}).get("id"), (a.get("sub") or {}).get("name"))
             for a in asked] == [(GP, "npm install left-pad", GS, "Install the deps"), (GP, "make", None, None)], str(asked)[:600])
    # Copilot: a sub-agent's permission prompt came under its own sessionId without agentId before 1.0.118. Its start
    # (subagentStart under the parent, with agentId) names it: it goes as its session's; its agentStop forgets it.
    CS = "2b8bb664-8b88-426d-a079-519b4e6c0cf0"
    cnote = dict(cp, sessionId=CS, message="Run command: touch x", title="Permission needed", hook_event_name="Notification",
                 notification_type="permission_prompt")
    s.setup([(relay[0], dict(relay[1], kind="tunnel"))])
    run("copilot", dict(cp, timestamp=1796112940000, agentId=CS, agentName="explore"), cenv, args=("subagentStart",))
    run("copilot", dict(cnote, timestamp=1796112948386), cenv, args=("notification",))
    wait_for(lambda: len(ingests(s, "question")) >= 2, 10)  # (a process goes on with it until its end)
    asked = [r.get("plain_json") or {} for r in ingests(s, "question") if not held(r)]
    s.check("copilot sub-agent under its own id: its permission_prompt is its session's",
            [(a.get("sid"), (a.get("sub") or {}).get("id")) for a in asked] == [(cp["sessionId"], CS)], str(asked)[:300])
    run("copilot", dict(cp, sessionId=CS, agentId=CS, parentAgentId=cp["sessionId"], agentName="explore", timestamp=1796112970000,
                        stopReason="end_turn"), cenv, args=("agentStop",))
    settle("copilot sub-agent agentStop")
    s.check("wait end copilot sub-agent under its own id: its agentStop: the tunnel hears of the end",
            (asked[0].get("rid") if asked else None, "terminal") in [(res(r).get("rrid"), res(r).get("out")) for r in ends()] and len(ends()) == 2,
            str([res(r) for r in ends()])[:300])
    run("copilot", dict(cnote, timestamp=1796112980000), cenv, args=("notification",))
    settle("copilot permission_prompt once the id is no sub-agent's")
    s.check("wait end copilot: an id that is no sub-agent's any more asks as a session", bool(ingests(s)), s.log_text()[-300:])

    # Grok: a cancel report that comes after the next prompt (PR #29 review L1) ends nothing of the new turn.
    s.setup([relay])
    gp = dict(g, sessionId="01a2308a-6666-7bf1-a82d-ce9fadd561c7", session_id="01a2308a-6666-7bf1-a82d-ce9fadd561c7")
    run("claude", dict(gp, hookEventName="user_prompt_submit", hook_event_name="UserPromptSubmit", prompt="p2", promptId="p2",
                       timestamp="2026-12-01T08:10:00.0Z"), dict(genv, GROK_HOOK_EVENT="user_prompt_submit"))
    run("claude", dict(gp, hookEventName="notification", hook_event_name="Notification", notificationType="permission_prompt",
                       message="Permission needed", level="info", promptId="p2", timestamp="2026-12-01T08:10:01.0Z"), dict(genv, GROK_HOOK_EVENT="notification"))
    settle("grok p2 permission_prompt")
    rid = alert_rids()
    run("claude", dict(gp, hookEventName="stop_cancelled", hook_event_name="StopCancelled", promptId="p1", reason="user_interrupt",
                       timestamp="2026-12-01T08:10:02.0Z"), dict(genv, GROK_HOOK_EVENT="stop_cancelled"))
    settle("grok late StopCancelled")
    none_yet("grok: a late StopCancelled of the turn before")
    run("claude", dict(gp, hookEventName="stop_cancelled", hook_event_name="StopCancelled", promptId="p2", reason="permission_rejected",
                       timestamp="2026-12-01T08:10:05.0Z"), dict(genv, GROK_HOOK_EVENT="stop_cancelled"))
    settle("grok StopCancelled")
    end_ok("grok: StopCancelled of its own turn", rid[0] if rid else None)

    # Grok ask with a parallel call in the same response (end-to-end F1): the ask's call id is kept per tool, so the
    # later PreToolUse of the other call cannot replace it.
    s.setup([relay])
    gf = dict(g, sessionId="01a2308a-7777-7bf1-a82d-ce9fadd561c7", session_id="01a2308a-7777-7bf1-a82d-ce9fadd561c7")
    run("claude", dict(gf, hookEventName="pre_tool_use", hook_event_name="PreToolUse", toolName="ask_user_question", toolUseId="call_par_0",
                       toolInput={"questions": [{"question": "Which colour?"}]}, timestamp="2026-12-01T08:20:00.000Z"), dict(genv, GROK_HOOK_EVENT="pre_tool_use"))
    run("claude", dict(gf, hookEventName="pre_tool_use", hook_event_name="PreToolUse", toolName="read_file", toolUseId="call_par_1",
                       toolInput={"path": "README.md"}, timestamp="2026-12-01T08:20:00.004Z"), dict(genv, GROK_HOOK_EVENT="pre_tool_use"))
    run("claude", dict(gf, hookEventName="notification", hook_event_name="Notification", notificationType="elicitation_dialog",
                       message="Grok has a question", level="info", timestamp="2026-12-01T08:20:00.010Z"), dict(genv, GROK_HOOK_EVENT="notification"))
    run("claude", dict(gf, hookEventName="post_tool_use", hook_event_name="PostToolUse", toolName="read_file", toolUseId="call_par_1",
                       toolInput={"path": "README.md"}, timestamp="2026-12-01T08:20:00.020Z"), dict(genv, GROK_HOOK_EVENT="post_tool_use"))
    settle("grok parallel calls")
    rid = alert_rids()
    none_yet("grok ask with a parallel call: the other call's PostToolUse")
    run("claude", dict(gf, hookEventName="post_tool_use", hook_event_name="PostToolUse", toolName="ask_user_question", toolUseId="call_par_0",
                       toolInput={"questions": [{"question": "Which colour?"}]}, timestamp="2026-12-01T08:20:09.000Z"), dict(genv, GROK_HOOK_EVENT="post_tool_use"))
    settle("grok ask PostToolUse")
    end_ok("grok ask with a parallel call -> the ask's PostToolUse", rid[0] if rid else None)

    # Copilot has hooks of its own from us: a Claude Code hook that it runs (COPILOT_CLI=1) does nothing.
    s.setup([relay])
    cps = "3c9cc775-9c99-4e3f-b1b0-62af5f7d1d01"
    ccl = {"COPILOT_CLI": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.117", "SIMPLETERM": "1"}
    logged = s.log_text()
    for ev in ({"hook_event_name": "UserPromptSubmit", "prompt": "go"},
               {"hook_event_name": "PostToolUse", "tool_name": "bash", "tool_input": {"command": "ls"}, "tool_response": "ok"}):
        run("claude", dict(ev, session_id=cps, cwd="/w/proj"), ccl)
    s.check("a Claude Code hook that Copilot runs does nothing", s.log_text() == logged
            and not list((s.home / ".simpleterm" / "sessions").glob("*/%s*" % cps)), s.log_text()[len(logged):][-300:])

    # Antigravity ask_question -> the next model call (invocationNum 1).
    s.setup([relay])
    ag = {"conversationId": "6f213f5c-189d-4e86-997e-54e672f6ab49", "cwd": "/w/agyproj", "workspacePaths": ["/w/agyproj"],
          "lastUserInput": "please do the step", "modelName": "m"}
    run("agy", dict(ag, hookEventName="PreToolUse", stepIdx=2, toolCall={"args": {"questions": [{"options": ["Red", "Blue"], "question": "Which colour?"}]},
                                                                         "id": "5bd2d4df", "name": "ask_question"}), args=("PreToolUse",))
    settle("agy ask_question")
    rid = alert_rids()
    run("agy", dict(ag, hookEventName="PreInvocation", initialNumSteps=3, invocationNum=1), args=("PreInvocation",))
    settle("agy PreInvocation")
    end_ok("agy ask_question -> PreInvocation (invocationNum 1)", rid[0] if rid else None)

    # OpenCode 2.x form: the plugin's view event ends nothing; the form's answer event (FormEnd) does.
    s.setup([relay])
    oc = {"session_id": "ses_dcf4d4793ffe2KMjoNW5tiO6z2", "cwd": "/w/ocproj", "oc": "2"}
    oenv = {"SIMPLETERM": "1"}
    run("opencode", dict(oc, hook_event_name="Form", request_id="frm_230b2b9560011Ow2SQSQoOJ449", message="Which colour?",
                         form={"fields": [{"key": "q0", "title": "Colour", "description": "Which colour?", "type": "string"}]}), oenv)
    settle("opencode form")
    rid = alert_rids()
    run("opencode", dict(oc, hook_event_name="View", view_state="running"), oenv)
    settle("opencode view")
    run("opencode", dict(oc, hook_event_name="FormEnd", request_id="frm_other"), oenv)
    settle("opencode view, another form's end")
    none_yet("opencode: View, another form's FormEnd")
    run("opencode", dict(oc, hook_event_name="FormEnd", request_id="frm_230b2b9560011Ow2SQSQoOJ449"), oenv)
    settle("opencode FormEnd")
    end_ok("opencode form -> FormEnd", rid[0] if rid else None)
    # A permission handed back to the terminal (past its limit): the plugin's permission.replied of that request.
    s.setup([(LINK_A, {})], conf={"opencode_wait": 2})
    run("opencode", dict(json.loads(perm_input(tool="bash", command="rm -rf dist", cwd="/w/ocproj", session="ses_oc_perm")),
                         request_id="per_1a2b", oc="2"), oenv)
    settle("opencode permission")
    rid = alert_rids("permission")
    run("opencode", {"hook_event_name": "ReqEnd", "session_id": "ses_oc_perm", "cwd": "/w/ocproj", "oc": "2", "request_id": "per_other"}, oenv)
    settle("another request's end")
    none_yet("opencode handed-back permission: another request's permission.replied")
    run("opencode", {"hook_event_name": "ReqEnd", "session_id": "ses_oc_perm", "cwd": "/w/ocproj", "oc": "2", "request_id": "per_1a2b"}, oenv)
    settle("opencode ReqEnd")
    end_ok("opencode handed-back permission -> permission.replied of it", rid[0] if rid else None)
    # The same through the 2.x plugin: its permission.replied of that request.
    s.setup([(LINK_A, {})], conf={"opencode_wait": 2})
    run("opencode", dict(json.loads(perm_input(tool="bash", command="rm -rf dist", cwd="/w/ocproj", session="ses_oc_perm")),
                         request_id="per_3c4d", oc="2"), oenv)
    settle("opencode permission")
    rid = alert_rids("permission")
    d = str(s.tmp)
    node_plugin(s, "v2", {"directory": d, "steps": [{"event": {"id": "evt_71", "type": "permission.replied", "location": {"directory": d},
                                                              "data": {"sessionID": "ses_oc_perm", "requestID": "per_3c4d", "reply": "once"}}}],
                          "wait": 3000})
    wait_for(lambda: ends(), 15)
    settle("the plugin's hook (permission.replied)")
    end_ok("opencode 2.x plugin: permission.replied of a handed-back request", rid[0] if rid else None)
    # Through the plugin: form.created, then form.cancelled (Esc) of that session.
    s.setup([relay])
    d = str(s.tmp)
    form = {"id": "evt_51", "type": "form.created", "location": {"directory": d},
            "data": {"form": {"id": "frm_9", "sessionID": "ses_9", "title": "Pick a colour",
                              "fields": [{"type": "string", "key": "q0", "title": "Colour"}]}}}
    cancel = {"id": "evt_52", "type": "form.cancelled", "location": {"directory": d}, "data": {"id": "frm_9", "sessionID": "ses_9"}}
    calls = node_plugin(s, "v2", {"directory": d, "steps": [{"event": form}, {"sleep": 1500}, {"event": cancel}], "wait": 3000})
    wait_for(lambda: ends(), 15)
    settle("the plugin's hooks (form.cancelled)")
    rid = alert_rids()
    s.check("opencode 2.x plugin: subscribes form.replied and form.cancelled",
            calls and {"form.replied", "form.cancelled"} <= set(calls[1].get("subscribed") or []), str(calls)[:300])
    end_ok("opencode 2.x plugin: form.cancelled", rid[0] if rid else None)


PW_FAKE = r"""#!/bin/sh
# A stand-in tmux or herdr for the plan watch: each read prints the next screen of screens/<n> (then
# screens/last); FAIL exits 1, EMPTY prints nothing, HANG never answers and,
# like a tmux server, another process keeps its stdout open. Every read's arguments go to args.
d=${0%/*}
case " $* " in *" capture-pane "* | *" pane read "* | *" list-panes "*) ;; *) exit 1 ;; esac
printf '%s\n' "$*" >>"$d/args"
n=$(cat "$d/n" 2>/dev/null)
n=$((${n:-0} + 1))
printf '%s\n' "$n" >"$d/n"
f=$d/screens/$n
[ -f "$f" ] || f=$d/screens/last
case $(cat "$f") in FAIL) exit 1 ;; EMPTY) exit 0 ;; HANG) sleep 6 & exec sleep 30 ;; esac
cat "$f"
"""

PW_DIALOG = ("  Worked for <1s • 7:05 PM\n\n\n  Implement this plan?\n\n\n› 1. Yes, implement this plan\n"
             "  2. Yes, clear context and implement\n  3. No, stay in Plan mode\n\n  enter select · esc back\n")
PW_IDLE = ("• Proposed Plan\n\n  1. Write the probe marker file.\n\n› Ask Codex to do anything\n\n"
           "  stub-model medium · /w/proj\n  Plan mode (⇧tab to cycle)\n")
# The marker's rules one by one (SimpleTerm if/ext-codex-plan-screen#marker): each screen lacks one of them.
PW_NEAR = [
    PW_DIALOG.replace("Implement this plan?", "Implement this plan? now"),
    PW_DIALOG.replace("1. Yes, implement this plan", "1. Yes, proceed (y)"),
    PW_DIALOG.replace("3. No, stay in Plan mode", "3. No, and tell Codex"),
    PW_DIALOG + "  status line of a multiplexer\n",
]


AGY_WINDOW = ("● Bash(npm test)\n\n╭──────────────────────────────────────╮\n│ Command                              │\n│   npm test                           │\n"
              "│ Do you want to run it?               │\n│ › 1. Yes                             │\n│   2. No                              │\n"
              "╰──────────────────────────────────────╯\n esc to cancel                    ⚑ 1 needs you\n")
# A sub-agent's: a strip above the input, in the session's own pane (1.6.3).
AGY_STRIP = ("● Bash(npm test)\n\n  Running…\n\n ┃ self: Codebase Researcher needs approval for\n ┃ Bash\n ┃ ──────────────\n ┃\n ┃ %s\n ┃\n ┃ ctrl+k approve · alt+j manage\n"
             "> \n ? for shortcuts                    ⚑ 1 needs you\n")
AGY_WORK = "● Bash(npm test)\n\n  Running…\n\n> \n esc to cancel\n"


def t_agy_window(s):
    """SimpleTerm if/hook-events#agy-window: agy's PreToolUse runs before it is known whether agy asks. In a tmux,
    herdr or Zellij pane the hook looks at its own pane from the call on: a window is one question a phone can only show, ended
    when it closed; a call agy allows by itself, or a window quoted above the input, is nothing."""
    chain = {100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 80, "comm": "agy", "args": "agy"},
             80: {"ppid": 70, "comm": "-zsh"}, 70: {"ppid": 1, "comm": "tmux", "args": "tmux new -s w"}}
    tm_env = {"TMUX": str(s.tmp / "tmux-sock") + ",4242,0", "TMUX_PANE": "%5"}

    def call(name, screens, last, sid, args=None, tool="run_command", first="2", idx=3, every="0.2", root=None):
        top, root = root or sid, s.tmp / "aw" / name
        if not root.exists():
            tab_bin(root, procs=chain)
            write(root / "tmux", PW_FAKE).chmod(0o755)
            for k, scr in enumerate(screens, 1):
                write(root / "screens" / str(k), scr)
            write(root / "screens" / "last", last)
        env = dict(tm_env, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID="100",
                   SIMPLETERM_HOOK_TEST_PW_EVERY=every, SIMPLETERM_HOOK_TEST_PW_FIRST=first)
        return s.run("agy", agy_input(tool, args, {"conversationId": sid, "rootConversationId": top, "stepIdx": idx}), env, args=("PreToolUse",))

    def setup():
        s.setup([(LINK_A, {"push": "sent"})])

    def ends():
        return [((r.get("plain_json") or {}).get("res") or {}).get("out") for r in ingests(s, "resolved")]

    setup()
    rc, out, err, el = call("open", [AGY_WORK, AGY_WINDOW, AGY_WINDOW], AGY_WORK, "aw-1")
    s.check("agy window: the hook answers at once, agy decides", out.strip() == '{"decision":"allow"}' and el < 3, "%s %.2fs" % (out, el))
    rec = wait_for(lambda: ingests(s, "question"), 20)
    wait_for(ends, 20)
    s.settle("the look at agy's window")
    p = rec[0].get("plain_json") or {} if rec else {}
    req = p.get("req") or {}
    s.check("agy window: one question that names the command, answered in the terminal alone",
            len(ingests(s, "question")) == 1 and req.get("win") == "shell" and (req.get("ask") or {}).get("cmd") == "npm test"
            and req.get("wait") == "none" and "nonce" not in p and p.get("pane") == "%5", str(p)[:400])
    s.check("agy window: its end once it closed", ends() == ["terminal"], str(ends()))
    s.check("agy window: the screen never reaches the log", "npm test" not in s.log_text(), s.log_text()[-300:])

    setup()
    call("allowed", [], AGY_WORK, "aw-2")
    s.settle("the look at a call agy allowed")
    s.check("agy window: a call agy allows by itself is nothing", not ingests(s), str(ingests(s))[:200])

    setup()
    call("quoted", [], AGY_WINDOW + "\n  That is the window.\n\n> \n  ? for shortcuts\n", "aw-3")
    s.settle("the look at a quoted window")
    s.check("agy window: one quoted in the conversation is nothing", not ingests(s), str(ingests(s))[:200])

    setup()
    call("next", [AGY_WORK] * 5, AGY_WINDOW, "aw-4", first="30")
    s.run("agy", json.dumps({"conversationId": "aw-4", "workspacePaths": ["/w/agyproj"], "invocationNum": 1}), args=("PreInvocation",))
    s.settle("the look after the next model call")
    s.check("agy window: the next model call ends the look", not ingests(s, "question"), str(ingests(s))[:200])

    # Two calls of one answer run one after the other: the first was allowed, the window is the second's.
    def cmds():
        return [((r.get("plain_json") or {}).get("req") or {}).get("ask", {}).get("cmd") for r in ingests(s, "question")]

    setup()
    call("two", [AGY_WINDOW] * 6, AGY_WORK, "aw-5", {"CommandLine": "ls"}, idx=4, every="1")
    call("two", [], AGY_WORK, "aw-5", {"CommandLine": "npm test"}, idx=5, every="1")
    s.settle("the looks of two calls")
    s.check("agy window: of two calls the last one's is told", cmds() == ["npm test"], str(cmds()))

    # Both ask: the second's hook ends the first's question, though a window is open all the time.
    setup()
    call("both", [], AGY_WINDOW, "aw-6", {"CommandLine": "rm -rf dist"}, idx=4)
    wait_for(lambda: len(cmds()) == 1, 20)
    call("both", [], AGY_WINDOW, "aw-6", {"CommandLine": "npm test"}, idx=5)
    wait_for(lambda: len(cmds()) == 2, 20)
    s.check("agy window: the next call ends the question before it", cmds() == ["rm -rf dist", "npm test"] and ends() == ["terminal"],
            "%s %s" % (cmds(), ends()))
    s.run("agy", json.dumps({"conversationId": "aw-6", "workspacePaths": ["/w/agyproj"], "invocationNum": 1}), args=("PreInvocation",))
    s.settle("the look at the second call's window")
    s.check("agy window: the next model call ends the last one", ends() == ["terminal", "terminal"], str(ends()))

    # A sub-agent's call (1.6.3 names its session): told as its session's, and the session's own turn end, which comes
    # while the window stands, does not take the look away. A sub-agent raises no alert: the app's tunnel alone gets it.
    s.setup([(LINK_A, {"push": "sent", "kind": "tunnel"})])
    call("helper", [AGY_WORK] * 3 + [AGY_STRIP % "npm\n┃ test"] * 6, AGY_WORK, "aw-8-sub", root="aw-8")
    s.run("agy", json.dumps({"conversationId": "aw-8", "rootConversationId": "aw-8", "workspacePaths": ["/w/agyproj"], "fullyIdle": False,
                             "terminationReason": "NO_TOOL_CALL", "error": ""}), args=("Stop",))
    wait_for(ends, 30)
    s.settle("the look at a sub-agent's window")
    asked = [r.get("plain_json") or {} for r in ingests(s, "question") if not held(r)]
    s.check("agy window: a sub-agent's is its session's, with who asks, and has its end",
            [(a.get("sid"), (a.get("sub") or {}).get("id"), a["req"]["ask"].get("cmd")) for a in asked] == [("aw-8", "aw-8-sub", "npm test")]
            and ends() == ["terminal"] * 2, "%s %s" % (str(asked)[:400], ends()))

    # Zellij prints where the user has scrolled to, but keeps what agy says of itself (OSC 7501).
    def panes(state, msg="Approve RunCommand: npm test"):
        said = [{"id": "sub", "app": "antigravity", "state": "Blocked"}, {"id": None, "app": "antigravity", "state": state, "kind": "Permission", "msg": msg}]
        return json.dumps([{"id": 5, "is_plugin": True, "program_status": []}, {"id": 4, "is_plugin": False, "program_status": said[1:]},
                           {"id": 5, "is_plugin": False, "program_status": said}])

    setup()
    root = s.tmp / "aw" / "zellij"
    tab_bin(root, procs=merged(chain, {70: {"ppid": 1, "comm": "zellij", "args": "zellij --server /tmp/z/w"}}))
    write(root / "zellij", PW_FAKE).chmod(0o755)
    for k, scr in enumerate([panes("Working"), panes("Blocked"), panes("Blocked")], 1):
        write(root / "screens" / str(k), scr)
    write(root / "screens" / "last", panes("Working"))
    s.run("agy", agy_input("run_command", None, {"conversationId": "aw-8", "stepIdx": 3}),
          {"ZELLIJ": "0", "ZELLIJ_PANE_ID": "5", "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_IDBIN": str(root), "SIMPLETERM_HOOK_TEST_IDPPID": "100",
           "SIMPLETERM_HOOK_TEST_PW_EVERY": "0.2", "SIMPLETERM_HOOK_TEST_PW_FIRST": "2"}, args=("PreToolUse",))
    wait_for(ends, 20)
    s.settle("the look at agy's window in Zellij")
    p = (ingests(s, "question") or [{}])[0].get("plain_json") or {}
    s.check("agy window: in Zellij by what agy told it", p.get("mux") == "zellij" and p.get("pane") == "terminal_5" and ends() == ["terminal"],
            "%s %s" % (str(p)[:300], ends()))
    # A sub-agent's window is none of the session's own call there either (1.6.3: "Approve subagent action").
    for top, sid, want in (("aw-9", "aw-9", []), ("aw-9", "aw-9-sub", ["aw-9-sub"])):
        s.setup([(LINK_A, {"push": "sent", "kind": "tunnel"})])
        write(root / "screens" / "last", panes("Blocked", "Approve subagent action"))
        for k in (1, 2, 3):
            write(root / "screens" / str(k), panes("Blocked", "Approve subagent action"))
        s.run("agy", agy_input("run_command", None, {"conversationId": sid, "rootConversationId": top, "stepIdx": 3}),
              {"ZELLIJ": "0", "ZELLIJ_PANE_ID": "5", "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_IDBIN": str(root), "SIMPLETERM_HOOK_TEST_IDPPID": "100",
               "SIMPLETERM_HOOK_TEST_PW_EVERY": "0.2", "SIMPLETERM_HOOK_TEST_PW_FIRST": "2"}, args=("PreToolUse",))
        wait_for(lambda: [r for r in ingests(s, "question") if not held(r)], 6 if want else 3)
        got = [((r.get("plain_json") or {}).get("sub") or {}).get("id") for r in ingests(s, "question") if not held(r)]
        write(root / "screens" / "last", panes("Working"))
        s.run("agy", json.dumps({"conversationId": sid, "rootConversationId": top, "workspacePaths": ["/w/agyproj"], "fullyIdle": True,
                                 "terminationReason": "NO_TOOL_CALL", "error": ""}), args=("Stop",))
        s.settle("the look in Zellij at a sub-agent's window")
        s.check("agy window: in Zellij a sub-agent's is %s" % ("its own" if want else "not the session's call's"), got == want, str(got))

    setup()
    call("closed", [AGY_WINDOW, AGY_WINDOW], "FAIL", "aw-7")
    wait_for(ends, 20)
    s.settle("the look at a pane that closed")
    s.check("agy window: its pane closed with it", len(cmds()) == 1 and ends() == ["gone"], "%s %s" % (cmds(), ends()))


def t_plan_watch(s):
    """SimpleTerm if/relay-resolved#sender: the end of Codex's plan question. A screen watch in the hook's own tmux or herdr
    pane (not Codex's shared server) sends one request-level resolved terminal once the picker was seen and then
    missing in two reads in a row; it ends silently when the picker is never seen, reads fail 3 times in a row or its
    lifetime passes. Any later hook of the session sends terminal (gone at its end) instead. One resolved per question,
    to every link (tunnels first), a relay body with plain rrid; screen text never reaches the log."""
    tun, tctl = s.spawn_mock()
    try:
        tid = "11111111-2222-4333-8444-555555555555"
        rollout = write(s.tmp / "rollout-pw.jsonl", json.dumps({"type": "event_msg", "payload": {
            "type": "item_completed", "turn_id": tid, "item": {"type": "Plan", "id": "p1", "text": "1. Add the test"}}},
            separators=(",", ":")) + "\n")
        sock = str(s.tmp / "tmux-sock")
        # The screen in a tmux pane (its server above it), or in a herdr pane.
        screen_chain = {100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 80, "comm": "codex", "args": "codex --no-daemon -C /w"},
                        80: {"ppid": 70, "comm": "-zsh"}, 70: {"ppid": 1, "comm": "tmux", "args": "tmux new -s w"}}
        herdr_chain = merged(screen_chain, {80: {"ppid": 71, "comm": "-zsh"}, 71: {"ppid": 1, "comm": "herdr", "args": "herdr server"}})
        daemon_chain = {100: {"ppid": 90, "comm": "sh"},
                        90: {"ppid": 1, "comm": "codex", "args": "codex app-server --listen unix:///tmp/x --managed-daemon"}}
        tm_env = {"TMUX": sock + ",4242,0", "TMUX_PANE": "%5"}
        hd_env = {"HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p2", "HERDR_SESSION": "s2"}

        def setup():
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "sent"})])
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="sent", max_body=65536)}})

        def fakes(name, screens, last, chain=screen_chain):
            root = s.tmp / "pw" / name
            tab_bin(root, procs=chain)
            for tool in ("tmux", "herdr"):
                write(root / tool, PW_FAKE).chmod(0o755)
            for k, scr in enumerate(screens, 1):
                write(root / "screens" / str(k), scr)
            write(root / "screens" / "last", last)
            return root

        def env(root, mux, rid, **kw):
            e = dict(mux, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID="100",
                     SIMPLETERM_HOOK_TEST_RID=rid, SIMPLETERM_HOOK_TEST_PW_EVERY="0.1")
            e.update(kw)
            return e

        def hook(sid, name, e, **kw):
            inp = dict({"session_id": sid, "cwd": "/w/repo", "hook_event_name": name, "turn_id": tid}, **kw)
            return s.run("codex", json.dumps(inp), e)

        def plan_stop(sid, e):
            return hook(sid, "Stop", e, last_assistant_message="Plan.", transcript_path=str(rollout))

        def recs(ctl, ev):
            return [x for x in ctl("/_ctl/records")["records"] if x["path"] == "/v1/ingest" and (x.get("body") or {}).get("ev") == ev]

        def resolved(ctl=None):
            return recs(ctl or s.ctl, "resolved")

        def res(r):
            return ((r.get("plain_json") or {}).get("res")) or {}

        def question(ctl=None):
            q = recs(ctl or s.ctl, "question")
            return q[-1] if q else None

        def ends(rid):
            """(tunnel resolved, relay resolved) for question rid."""
            return ([r for r in resolved(tctl) if res(r).get("rrid") == rid], [r for r in resolved() if res(r).get("rrid") == rid])

        def reads(root):
            try:
                return int((root / "n").read_text())
            except (OSError, ValueError):
                return 0

        # --- tmux: seen, one redraw, then gone twice: terminal.
        setup()
        rid = "a0a0a0a0a0a0a0a1"
        root = fakes("tmux", [PW_IDLE, PW_DIALOG, PW_IDLE, PW_DIALOG, PW_IDLE], PW_IDLE)
        plan_stop("pw-tmux", env(root, tm_env, rid))
        s.settle("the plan watch (tmux)")
        # (Each link hears the end on its own; on a loaded machine one can come later.)
        wait_for(lambda: all(ends(rid)), 20)
        q = question()
        t_end, r_end = ends(rid)
        s.check("plan watch tmux: the question went", q and q["body"]["rid"] == rid and (q.get("plain_json") or {}).get("req", {}).get("win") == "plan",
                str(q)[:300])
        s.check("plan watch tmux: one resolved terminal on each link", len(t_end) == 1 and len(r_end) == 1
                and res(t_end[0]).get("out") == "terminal" and res(r_end[0]).get("out") == "terminal", str([res(r) for r in t_end + r_end]))
        if q and r_end and t_end:
            p = t_end[0].get("plain_json") or {}
            s.check("plan watch: res names the question (scope req, req.id, rrid), a new rid of its own",
                    res(t_end[0]) == res(r_end[0]) == {"scope": "req", "req": q["plain_json"]["req"]["id"], "rrid": rid, "out": "terminal"}
                    and t_end[0]["body"]["rid"] != rid and re.fullmatch(r"[0-9a-f]{16}", t_end[0]["body"]["rid"]), str(t_end[0]["body"]) + str(p)[:300])
            s.check("plan watch: resolved carries no req, msg or tms, and the pane fields",
                    not any(k in p for k in ("req", "msg", "tms")) and p.get("mux") == "tmux" and p.get("pane") == "%5"
                    and p.get("ev") == "resolved" and p.get("sid") == "pw-tmux", str(p)[:400])
        args = (root / "args").read_text() if (root / "args").exists() else ""
        s.check("plan watch tmux: reads its own pane on its server, until two misses after the marker",
                args.splitlines()[:1] == ["-u -S %s capture-pane -p -t %%5" % sock] and reads(root) == 6, "%d %r" % (reads(root), args[:200]))
        log = s.log_text()
        s.check("plan watch: log has ids and outcomes, never the screen",
                "plan-watch rid=%s start mux=tmux" % rid in log and "plan-watch rid=%s closed" % rid in log
                and "Implement this plan" not in log and "Proposed Plan" not in log, log[-600:])
        # The session goes on afterwards: nothing more.
        hook("pw-tmux", "UserPromptSubmit", env(root, tm_env, "a0a0a0a0a0a0a0a2"), prompt="go on")
        s.settle("the next hook's sends")
        t_end, r_end = ends(rid)
        s.check("plan watch: the next hook after the watch's end sends no second resolved", len(t_end) == 1 and len(r_end) == 1,
                "%d %d" % (len(t_end), len(r_end)))

        # --- a single miss does not end it; the lifetime does (no send).
        setup()
        rid = "a0a0a0a0a0a0a0b1"
        root = fakes("redraw", [PW_DIALOG, PW_IDLE, PW_DIALOG], PW_DIALOG)
        plan_stop("pw-redraw", env(root, tm_env, rid, SIMPLETERM_HOOK_TEST_PW_LIFE="2"))
        s.settle("the plan watch (lifetime)")
        s.check("plan watch: one miss is a redraw; the lifetime ends the watch without a send",
                ends(rid) == ([], []) and "plan-watch rid=%s limit" % rid in s.log_text(), s.log_text()[-400:])
        # The question is still open: the session's end sends gone.
        hook("pw-redraw", "SessionEnd", env(root, tm_env, "a0a0a0a0a0a0a0b2"), reason="other")
        s.settle("the session end's sends")
        t_end, r_end = ends(rid)
        s.check("plan watch: the session's end sends gone", len(t_end) == 1 and len(r_end) == 1 and res(r_end[0]).get("out") == "gone",
                str([res(r) for r in t_end + r_end]))

        # --- each screen that lacks one rule of the marker is not the picker: never seen, no send.
        setup()
        rid = "a0a0a0a0a0a0a0c1"
        root = fakes("near", PW_NEAR + [PW_IDLE], PW_IDLE)
        plan_stop("pw-near", env(root, tm_env, rid, SIMPLETERM_HOOK_TEST_PW_FIRST="1"))
        s.settle("the plan watch (never seen)")
        s.check("plan watch: a screen missing any one rule never counts; not seen within the limit, no send",
                ends(rid) == ([], []) and "plan-watch rid=%s not seen" % rid in s.log_text(), s.log_text()[-400:])
        hook("pw-near", "UserPromptSubmit", env(root, tm_env, "a0a0a0a0a0a0a0c2"), prompt="go on")
        s.settle("the next hook's sends")
        t_end, r_end = ends(rid)
        s.check("plan watch: then the next hook sends terminal", len(t_end) == 1 and len(r_end) == 1 and res(r_end[0]).get("out") == "terminal",
                str([res(r) for r in t_end + r_end]))

        # --- reads that fail 3 times in a row end it silently (an empty read is a failure too).
        setup()
        rid = "a0a0a0a0a0a0a0d1"
        root = fakes("fail", [PW_DIALOG, "FAIL", "EMPTY", PW_DIALOG, "FAIL", "EMPTY"], "FAIL")
        plan_stop("pw-fail", env(root, tm_env, rid))
        s.settle("the plan watch (read failures)")
        s.check("plan watch: 3 failed reads in a row end it without a send (2 do not)",
                ends(rid) == ([], []) and "plan-watch rid=%s read failed" % rid in s.log_text() and reads(root) == 7,
                "%d %s" % (reads(root), s.log_text()[-300:]))

        # --- a multiplexer that never answers: each read gives up at its watchdog, a failed read.
        setup()
        rid = "a0a0a0a0a0a0a0d2"
        root = fakes("hang", [PW_DIALOG], "HANG")
        t0 = time.time()
        plan_stop("pw-hang", env(root, tm_env, rid, SIMPLETERM_HOOK_TEST_PW_READ="0.5"))
        wait_for(lambda: "plan-watch rid=%s read failed" % rid in s.log_text(), 20)
        s.check("plan watch: a read that does not answer counts as failed; 3 in a row end it without a send",
                ends(rid) == ([], []) and "plan-watch rid=%s read failed" % rid in s.log_text() and reads(root) == 4
                and time.time() - t0 < 15, "%d %.1f %s" % (reads(root), time.time() - t0, s.log_text()[-300:]))

        # --- the tunnel is made again while the picker is open (a new link file): the end goes to the links of now.
        setup()
        rid = "a0a0a0a0a0a0a0d3"
        tun2, tctl2 = s.spawn_mock()
        try:
            lt2 = dict(LINK_T, id="e8" * 16, secret="f9" * 32)
            tctl2("/_ctl/reset", {})
            tctl2("/_ctl/config", {"links": {lt2["id"]: dict(lt2, push="sent", max_body=65536)}})
            root = fakes("swap", [], PW_DIALOG)
            plan_stop("pw-swap", env(root, tm_env, rid))
            wait_for(lambda: reads(root) > 0, 10)
            links = s.home / ".simpleterm" / "links"
            p = links / (lt2["id"] + ".conf")
            p.write_text("\n".join(["v=1", "relay=" + tctl2.url, "link=" + lt2["id"], "secret=" + lt2["secret"], "enc=" + lt2["enc"],
                                    "mac=" + lt2["mac"], "label=" + lt2["label"], "device=Test iPad", "kind=tunnel", ""]))
            p.chmod(0o600)
            (links / (LINK_T["id"] + ".conf")).unlink()
            write(root / "screens" / "last", PW_IDLE)
            wait_for(lambda: "plan-watch rid=%s closed" % rid in s.log_text(), 15)
            s.settle("the plan watch (tunnel made again)")
            t_old, r_end = ends(rid)
            t_new = [r for r in recs(tctl2, "resolved") if res(r).get("rrid") == rid]
            s.check("plan watch: a tunnel made while the picker was open gets the end; the removed one does not",
                    len(t_new) == 1 and len(r_end) == 1 and t_old == [] and res(t_new[0]).get("out") == "terminal",
                    "%d %d %d %s" % (len(t_new), len(r_end), len(t_old), s.log_text()[-300:]))
        finally:
            tun2.terminate()
            tun2.wait(5)

        # --- herdr: its own pane by the CLI.
        setup()
        rid = "a0a0a0a0a0a0a0e1"
        root = fakes("herdr", [PW_DIALOG, PW_IDLE], PW_IDLE, chain=herdr_chain)
        plan_stop("pw-herdr", env(root, hd_env, rid))
        s.settle("the plan watch (herdr)")
        # (Each link hears the end on its own; on a loaded machine one can come later.)
        wait_for(lambda: all(ends(rid)), 20)
        t_end, r_end = ends(rid)
        args = (root / "args").read_text() if (root / "args").exists() else ""
        s.check("plan watch herdr: reads herdr pane read <pane> --source visible --format text, then terminal",
                len(t_end) == 1 and len(r_end) == 1 and args.splitlines()[:1] == ["pane read w1:p2 --source visible --format text"],
                "%r %s" % (args[:200], s.log_text()[-300:]))

        # --- no pane of its own: a plain tab, and Codex's shared server (another screen's variables). Nor in Zellij, whose
        # read of a pane is where the user scrolled to: a picker that is not on it may still be up.
        zellij_chain = merged(screen_chain, {80: {"ppid": 72, "comm": "-zsh"}, 72: {"ppid": 1, "comm": "zellij", "args": "zellij --server /tmp/z/w"}})
        for k, (name, chain, mux) in enumerate((("plain", screen_chain, {}), ("shared", daemon_chain, tm_env),
                                                 ("shared-herdr", daemon_chain, hd_env),
                                                 ("zellij", zellij_chain, {"ZELLIJ": "0", "ZELLIJ_PANE_ID": "4"}))):
            setup()
            rid = "a0a0a0a0a0a0a0f%d" % k
            root = fakes("nowatch-" + name, [PW_DIALOG], PW_IDLE, chain=chain)
            sid = "pw-" + name
            plan_stop(sid, env(root, mux, rid))
            s.settle("the question's sends (%s)" % name)
            s.check("plan watch %s: no watch, no read" % name, "plan-watch rid=%s" % rid not in s.log_text() and reads(root) == 0
                    and ends(rid) == ([], []), s.log_text()[-300:])
            hook(sid, "PreToolUse", env(root, mux, "b0b0b0b0b0b0b0b%d" % k), tool_name="Bash", tool_input={"command": "ls"})
            s.settle("the next hook's sends (%s)" % name)
            t_end, r_end = ends(rid)
            s.check("plan watch %s: the next hook sends terminal" % name, len(t_end) == 1 and len(r_end) == 1
                    and res(r_end[0]).get("out") == "terminal", str([res(r) for r in t_end + r_end]))

        # --- the session goes on while the watch still sees the picker: one resolved, and the watch ends.
        setup()
        rid = "a0a0a0a0a0a0a0a7"
        root = fakes("moved", [], PW_DIALOG)
        plan_stop("pw-moved", env(root, tm_env, rid))
        wait_for(lambda: reads(root) > 0, 10)
        hook("pw-moved", "UserPromptSubmit", env(root, tm_env, "a0a0a0a0a0a0a0a8"), prompt="go on")
        s.settle("the plan watch (session moved on)")
        t_end, r_end = ends(rid)
        s.check("plan watch: the next hook ends it first: one resolved terminal, the watch stops",
                len(t_end) == 1 and len(r_end) == 1 and res(r_end[0]).get("out") == "terminal"
                and "plan-watch rid=%s closed" % rid not in s.log_text(), str([res(r) for r in t_end + r_end]))

        # --- a newer plan question of the session: the older ends (terminal) and its watch gives way.
        setup()
        rid1, rid2 = "a0a0a0a0a0a0a0a9", "a0a0a0a0a0a0a0aa"
        root = fakes("newer", [], PW_DIALOG)
        plan_stop("pw-newer", env(root, tm_env, rid1, SIMPLETERM_HOOK_TEST_PW_LIFE="3"))
        wait_for(lambda: reads(root) > 0, 10)
        plan_stop("pw-newer", env(root, tm_env, rid2, SIMPLETERM_HOOK_TEST_PW_LIFE="3"))
        s.settle("the plan watches (newer question)")
        t1, r1 = ends(rid1)
        t2, r2 = ends(rid2)
        log = s.log_text()
        s.check("plan watch: a newer question ends the older one once; its own watch runs to its limit",
                len(t1) == 1 and len(r1) == 1 and (t2, r2) == ([], []) and "plan-watch rid=%s start" % rid2 in log
                and "plan-watch rid=%s limit" % rid2 in log and "plan-watch rid=%s limit" % rid1 not in log, log[-500:])

        # --- 8 watches per user: a ninth is not started (marks of live watches of other sessions).
        setup()
        rid = "a0a0a0a0a0a0a0ab"
        run_dir = s.home / ".simpleterm" / "run"
        run_dir.mkdir(parents=True, exist_ok=True)
        for k in range(8):
            write(run_dir / ("pw.other-%d" % k), "%d\n" % os.getpid())
        root = fakes("cap", [], PW_DIALOG)
        plan_stop("pw-cap", env(root, tm_env, rid))
        s.settle("the question's sends (cap)")
        s.check("plan watch: over 8 per user it is not started", "plan-watch rid=%s too many" % rid in s.log_text()
                and reads(root) == 0, s.log_text()[-300:])
        for k in range(8):
            (run_dir / ("pw.other-%d" % k)).unlink()

        # --- RHEL, AlmaLinux and Rocky Linux 10's tmux 3.3a-12 to 14 can abort its server on capture-pane: no read there
        # (rpm names the package; tmux -V says only 3.3a). The next hook still ends the question. A fixed build is read.
        for k, (nvr, skipped) in enumerate((("tmux-3.3a-13.el10_0.x86_64", True), ("tmux-3.3a-15.el10.x86_64", False))):
            setup()
            rid = "a0a0a0a0a0a0a0c%d" % k
            root = fakes("el10-%d" % k, [PW_DIALOG], PW_IDLE)
            write(root / "rpm", "#!/bin/sh\necho %s\n" % nvr).chmod(0o755)
            plan_stop("pw-el10-%d" % k, env(root, tm_env, rid, SIMPLETERM_HOOK_TEST_PW_LIFE="2"))
            s.settle("the plan watch (%s)" % nvr)
            log = s.log_text()
            if skipped:
                s.check("plan watch: %s is not read (it can abort the tmux server)" % nvr, reads(root) == 0
                        and "plan-watch rid=%s skipped: %s can abort its server on capture-pane" % (rid, nvr) in log, log[-400:])
                hook("pw-el10-%d" % k, "UserPromptSubmit", env(root, tm_env, "b0b0b0b0b0b0b0c%d" % k), prompt="go on")
                s.settle("the next hook's sends (el10)")
                t_end, r_end = ends(rid)
                s.check("plan watch: %s: the next hook ends the question" % nvr, len(t_end) == 1 and len(r_end) == 1
                        and res(r_end[0]).get("out") == "terminal", str([res(r) for r in t_end + r_end]))
            else:
                s.check("plan watch: %s is read" % nvr, reads(root) > 0 and "plan-watch rid=%s start mux=tmux" % rid in log, log[-400:])
    finally:
        tun.terminate()
        tun.wait(5)


PA_V1 = "8f73d5f2a13369e004d6e7c16e5a244461b1a72a8eef10b7fa531336142334c6"
PA_V2 = "c7fe5803af27e682192e9d97f6158826fe8c0e98466349cb562fe8968d89d01b"
PA_V3 = "17c7eb9ac2e1f7f72b75dbb487fa40f62558398e2c9b543edeeb7c488d3acb6b"


def t_plan_approved(s):
    """SimpleTerm if/relay-resolved#sender rule 3 and #vectors "Plan fingerprint": Codex's answer 2 starts a new session whose
    first prompt reads the approved plan file; that prompt ends, once and on every link, every open plan question of
    the user with the same plan fingerprint and cwd, whatever its session. Another cwd or plan, a path outside the
    Codex home's attachments or with .., and the fallback prompt end nothing; a question ended before is not ended
    again. Nothing of the plan reaches the log."""
    # The vectors, from the JSON-escaped form the rollout holds (with escapes of 4 hex digits and a surrogate pair too).
    for esc, want in (("Step one.\\nStep two.", PA_V1), ("A\\tB \\\"q\\\" \\\\ \\u00e9 \\ud83d\\ude80", PA_V3), ("계획을 세운다.\\n- 테스트한다.\\n", PA_V2),
                      ("\\uacc4\\ud68d\\uc744 \\uc138\\uc6b4\\ub2e4.\\n- \\ud14c\\uc2a4\\ud2b8\\ud55c\\ub2e4.\\n", PA_V2),
                      ("100% \\\"q\\\" \\\\ \\/ \\ud83d\\ude80", hashlib.sha256('100% "q" \\ / \U0001F680'.encode()).hexdigest())):
        rc, out, err, el = s.run("codex", "", {"SIMPLETERM_HOOK_TEST": "1"}, args=("__planfp", esc))
        s.check("plan fingerprint vector %r" % esc[:24], out.strip() == want, out + err)
    tun, tctl = s.spawn_mock()
    try:
        tid = "11111111-2222-4333-8444-555555555555"
        home = s.tmp / "codex-home"
        plan_esc = "1. Add the test \\u2014 caf\\u00e9\\n2. Ship it"
        plan_raw = "1. Add the test \N{EM DASH} caf\N{LATIN SMALL LETTER E WITH ACUTE}\n2. Ship it"

        def rollout(name, esc):
            return write(s.tmp / ("rollout-%s.jsonl" % name), '{"type":"event_msg","payload":{"type":"item_completed","turn_id":"%s",'
                         '"item":{"type":"Plan","id":"p1","text":"%s"}}}\n' % (tid, esc))

        def approved(aid, text=plan_raw, base=None):
            p = (base or home / "attachments" / aid) / "approved-plan.md"
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_bytes(text.encode())
            return str(p)

        def setup():
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "sent"})])
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="sent", max_body=65536)}})

        def env(rid, **kw):
            return dict({"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_RID": rid, "CODEX_HOME": str(home)}, **kw)

        def hook(sid, name, e, cwd="/w/repo", **kw):
            return s.run("codex", json.dumps(dict({"session_id": sid, "cwd": cwd, "hook_event_name": name, "turn_id": tid}, **kw)), e)

        def plan_stop(sid, rid, cwd="/w/repo", esc=plan_esc, e=None):
            return hook(sid, "Stop", e or env(rid), cwd=cwd, last_assistant_message="Plan.", transcript_path=str(rollout(sid, esc)))

        def prompt(sid, text, rid="b1b1b1b1b1b1b1b1", cwd="/w/repo"):
            return hook(sid, "UserPromptSubmit", env(rid), cwd=cwd, prompt=text)

        def read(path):
            return "Read the approved plan at %s and implement it." % path

        def res(r):
            return ((r.get("plain_json") or {}).get("res")) or {}

        def ends(rid):
            got = []
            for ctl in (tctl, s.ctl):
                got.append([r for r in ctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest"
                            and (r.get("body") or {}).get("ev") == "resolved" and res(r).get("rrid") == rid])
            return tuple(got)

        # --- answer 2: the old session's question ends from the new session's prompt.
        setup()
        r_old, r_cwd, r_plan = "c1c1c1c1c1c1c1c1", "c1c1c1c1c1c1c1c2", "c1c1c1c1c1c1c1c3"
        plan_stop("pa-old", r_old)
        plan_stop("pa-cwd", r_cwd, cwd="/w/other")
        plan_stop("pa-plan", r_plan, esc="1. Another plan")
        s.settle("the questions' sends")
        rf = s.home / ".simpleterm" / "run" / ("pq.pa-old." + r_old)
        rec = rf.read_text() if rf.exists() else ""
        s.check("plan approved: the record keeps req.id, the fingerprint, the absolute cwd, sid and app, never the plan",
                rec.split("\n")[1:5] == [hashlib.sha256(plan_raw.encode()).hexdigest(), "/w/repo", "pa-old", "codex"] and "Ship" not in rec,
                repr(rec))
        # The end carries the app from the record, not this hook's.
        if rec:
            rf.write_text(rec.replace("\ncodex\n", "\ncodex-rec\n"))
        path = approved("0199aaaa-bbbb-7ccc-8ddd-eeeeffff0001")
        (home / "approved-plan.md").write_bytes(plan_raw.encode())
        approved("x", base=home / "attachments" / "b")
        # Not the approved plan's file: outside attachments, with .., the fallback prompt.
        for name, text in (("outside", read(approved("x", base=s.tmp / "elsewhere"))),
                           ("dot-dot id", read(str(home / "attachments" / "a" / ".." / "b" / "approved-plan.md"))),
                           ("parent", read(str(home / "attachments" / ".." / "approved-plan.md"))),
                           ("fallback", "Implement the plan.")):
            prompt("pa-new-" + name.replace(" ", "-"), text)
            s.settle("the prompt's sends (%s)" % name)
            s.check("plan approved: %s ends nothing" % name, ends(r_old) == ([], []), str(ends(r_old))[:300])
        prompt("pa-new", read(path))
        s.settle("the approved prompt's sends")
        t_end, r_end = ends(r_old)
        s.check("plan approved: the old session's question ends once on every link, terminal",
                len(t_end) == 1 and len(r_end) == 1 and res(r_end[0]).get("out") == "terminal" and r_end[0]["body"].get("rrid") == r_old,
                str([res(r) for r in t_end + r_end]) + s.log_text()[-300:])
        if t_end:
            p = t_end[0].get("plain_json") or {}
            s.check("plan approved: the end carries the question's own sid and app (not the new session's), no tid",
                    p.get("sid") == "pa-old" and p.get("app") == "codex-rec" and "tid" not in p, str(p)[:300])
        s.check("plan approved: another cwd or another plan stays open", ends(r_cwd) == ([], []) and ends(r_plan) == ([], []),
                str(ends(r_cwd))[:200] + str(ends(r_plan))[:200])
        s.check("plan approved: nothing of the plan or the path in the log", "Ship" not in s.log_text() and "approved-plan" not in s.log_text(),
                s.log_text()[-300:])
        prompt("pa-new2", read(path))
        s.settle("the second approved prompt's sends")
        t_end, r_end = ends(r_old)
        s.check("plan approved: a second such prompt ends nothing more", len(t_end) == 1 and len(r_end) == 1, "%d %d" % (len(t_end), len(r_end)))
        # The other questions still end by their own session.
        hook("pa-cwd", "SessionEnd", env("b2b2b2b2b2b2b2b2"), cwd="/w/other", reason="other")
        s.settle("the session end's sends")
        t_end, r_end = ends(r_cwd)
        s.check("plan approved: the other cwd's question still ends at its session's end", len(t_end) == 1 and len(r_end) == 1
                and res(r_end[0]).get("out") == "gone", str([res(r) for r in t_end + r_end]))

        # --- a symlinked CODEX_HOME: Codex canonicalizes it (find_codex_home, 0.172.0), so the prompt names the physical path.
        setup()
        rid = "c1c1c1c1c1c1c1e1"
        real, link = s.tmp / "codex-real", s.tmp / "codex-link"
        real.mkdir(exist_ok=True)
        if not link.is_symlink():
            link.symlink_to(real)
        plan_stop("pa-link", rid)
        aid = "0199aaaa-bbbb-7ccc-8ddd-eeeeffff0002"
        ph = approved(aid, base=Path(os.path.realpath(str(real))) / "attachments" / aid)
        hook("pa-link-new", "UserPromptSubmit", env("b3b3b3b3b3b3b3b3", CODEX_HOME=str(link)), prompt=read(ph))
        s.settle("the approved prompt's sends (symlinked home)")
        t_end, r_end = ends(rid)
        # (The prompt came right after the question, which may have been taken back before the relay heard of it.)
        s.check("plan approved: a symlinked CODEX_HOME matches by its physical path",
                len(t_end) == 1 and len(r_end) == len([r for r in ingests(s, "question") if r["body"]["rid"] == rid]),
                "%d %d %s" % (len(t_end), len(r_end), s.log_text()[-300:]))

        # --- a question the screen watch ended first is not ended again.
        setup()
        rid = "c1c1c1c1c1c1c1d1"
        root = s.tmp / "pa-watch"
        tab_bin(root, procs={100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 80, "comm": "codex", "args": "codex --no-daemon -C /w"},
                             80: {"ppid": 70, "comm": "-zsh"}, 70: {"ppid": 1, "comm": "tmux", "args": "tmux new -s w"}})
        for tool in ("tmux", "herdr"):
            write(root / tool, PW_FAKE).chmod(0o755)
        write(root / "screens" / "1", PW_DIALOG)
        write(root / "screens" / "last", PW_IDLE)
        plan_stop("pa-watch", rid, e=env(rid, TMUX=str(s.tmp / "sock") + ",1,0", TMUX_PANE="%5", SIMPLETERM_HOOK_TEST_IDBIN=str(root),
                                          SIMPLETERM_HOOK_TEST_IDPPID="100", SIMPLETERM_HOOK_TEST_PW_EVERY="0.1"))
        s.settle("the plan watch")
        prompt("pa-watch-new", read(path))
        s.settle("the approved prompt's sends")
        t_end, r_end = ends(rid)
        s.check("plan approved: after the watch's end, no second resolved", len(t_end) == 1 and len(r_end) == 1
                and "plan-watch rid=%s closed" % rid in s.log_text(), "%d %d %s" % (len(t_end), len(r_end), s.log_text()[-300:]))
    finally:
        tun.terminate()
        tun.wait(5)


def t_v2_link_waits(s):
    """SimpleTerm if/ssh-tunnel-wait#link-wait: waits per link and the order of sending."""
    tun, tctl = s.spawn_mock()
    try:
        def setup(tunnel_opts, relay_opts, conf=None):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, dict(relay_opts))],
                    conf=dict({"claude_wait": 15, "codex_wait": 15}, **(conf or {})))
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown", max_body=65536, **tunnel_opts)}})

        def tun_ingests(ev=None):
            return [r for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and (ev is None or r["body"]["ev"] == ev)]
        codex = json.dumps({"session_id": "cw", "turn_id": "t1", "transcript_path": None, "cwd": "/w/repo", "hook_event_name": "PermissionRequest",
                            "tool_name": "Bash", "tool_input": {"command": "make"}})
        # A tunnel answers sent: the hook waits for it (even for Codex), the relay gets an alert.
        setup({"push": "sent", "decision": "allow", "after": 1}, {"push": "sent"})
        rc, out, err, el = s.run("codex", codex)
        # (The relay's alert goes from the background: it may land after the hook ended.)
        rel = wait_for(lambda: s.records("/v1/ingest"), 15) or []
        s.check("waits: a tunnel's sent is waited for (codex)", behavior(out).get("behavior") == "allow", out + s.log_text()[-300:])
        s.check("waits: hidden: the relay gets a question without nonce, same rid", rel and rel[0]["body"]["ev"] == "question"
                and "wait" not in rel[0]["body"] and not {"nonce", "bell"} & set(rel[0].get("plain_json") or {})
                and rel[0]["body"]["rid"] == tun_ingests("permission")[0]["body"]["rid"]
                and (rel[0].get("plain_json") or {}).get("req", {}).get("wait") == "none", str(rel)[:400])
        s.check("waits: not waited on the relay", not s.records("/v1/decision"), str(s.records("/v1/decision"))[:200])
        # shared: the tunnel's suppressed does not end the relay's wait.
        setup({"push": "suppressed"}, {"decision": "allow", "after": 1})
        rc, out, err, el = s.run("claude", v2_perm(session="sw"))
        s.check("waits: shared: tunnel suppressed, the relay decides", behavior(out).get("behavior") == "allow", out)
        # hidden: no tunnel answer within 5 s -> the relay is decidable, its ingest cut to the time left.
        setup({"ingest_delay": 7}, {"decision": "deny", "after": 1}, conf={"codex_wait": 40})
        rc, out, err, el = s.run("codex", codex)
        rel = s.records("/v1/ingest")
        s.check("waits: hidden: a tunnel that does not answer -> relay decidable", behavior(out).get("behavior") == "deny"
                and rel and rel[0]["body"]["ev"] == "permission" and rel[0]["body"].get("wait"), out + str(rel)[:200])
        # Typically ~7 s (the tunnel's 5 s, then the relay); the bound shows that the decision, not the
        # cap (40 s), ended it (slow under parallel load).
        s.check("waits: hidden: the tunnel's 5 seconds", 5 <= el < 30, "%.2fs" % el)
        setup({"ingest_delay": 7}, {"ingest_delay": 4}, conf={"codex_wait": 6})
        rc, out, err, el = s.run("codex", codex)
        # Counted from the relay's start instead, the relay's ingest (4 s) would fit in the 6 s: the cut ingest shows it,
        # whatever the machine's load.
        s.check("waits: hidden: the cap counts from the hook's start (relay ingest cut to the time left)",
                out.strip() == "" and el < 30 and "http=000" in s.log_text(), "%.2fs %s" % (el, s.log_text()[-300:]))
        # A Claude Code subagent's request (agent_id in the hook input, SimpleTerm if/event-v2-turn#sub): its window opens
        # on the session's screen only after its hook ends [measured 2.1.357]. The hook ends at once and prints nothing,
        # and with no window nothing goes to a tunnel or a relay (t_v2_window has the one with a window).
        sub = v2_perm(session="sub", agent_id="a42a3936ffcdae563", agent_type="general-purpose")

        def tun_of(sid):  # (by session: a tunnel that answers late records after the next case's reset)
            return [r for r in tun_ingests("permission") if (r.get("plain_json") or {}).get("sid") == sid]

        def sent_of(sids):
            return [r for r in tun_ingests() if (r.get("plain_json") or {}).get("sid") in sids]
        setup({"push": "sent"}, {"push": "sent"})
        rc, out, err, el = s.run("claude", sub)
        s.settle("a subagent's request")
        s.check("waits: a Claude Code subagent's request with no window: nothing to a tunnel or a relay, nothing printed",
                out.strip() == "" and el < 5 and not tun_of("sub") and not s.records("/v1/ingest"), "%r %.2fs %s" % (out, el, s.log_text()[-300:]))
        # Codex's (0.177.4 names it) hides like its session's own: the app's answer is the hook's.
        # A sub-agent raises no alert: the relay gets its session's, and neither the request nor its end.
        def relay_got():
            got = [r for r in s.records("/v1/ingest")]
            return [("held" if held(r) else r["body"]["ev"]) for r in got]
        setup({"push": "sent", "decision": "allow", "after": 1}, {"push": "sent"}, conf={"codex_wait": 20})
        rc, out, err, el = s.run("codex", json.dumps(dict(json.loads(codex), session_id="cxsub", agent_id="01a2a183-3025-7490", agent_type="default")))
        got = [(r.get("plain_json") or {}) for r in tun_of("cxsub")]
        s.check("waits: a Codex subagent's request is its session's, with who asks, and waits",
                len(got) == 1 and (got[0].get("sub") or {}).get("id") == "01a2a183-3025-7490" and got[0]["req"]["wait"] == "hidden"
                and "allow" in got[0]["req"]["can"] and behavior(out).get("behavior") == "allow", "%r %s" % (out, str(got)[:400]))
        s.settle("a Codex subagent's request")
        s.check("waits: a Codex subagent's request goes to no relay", relay_got() == ["held", "resolved"], str(relay_got()))
        # OpenCode's subagent asks from a child session of its own: the plugin names its parent (parent_session_id).
        oc_sub = {"session_id": "ses_child1", "cwd": "/w/ocproj", "oc": "2", "parent_session_id": "ses_root1"}
        for name, more in (("PermissionRequest", {"tool_name": "bash", "tool_input": {"command": "make"}, "request_id": "per_c1"}),
                           ("Form", {"request_id": "frm_c1", "message": "Which colour?",
                                     "form": {"fields": [{"key": "colour", "type": "string", "description": "Which colour?"}]}})):
            setup({"push": "sent", "decision": "allow", "after": 1}, {"push": "sent"})
            rc, out, err, el = s.run("opencode", json.dumps(dict(oc_sub, hook_event_name=name, **more)))
            wait_for(lambda: relay_got() and [r for r in sent_of(("ses_child1", "ses_root1")) if (r.get("plain_json") or {}).get("req")], 10)
            got = [(r.get("plain_json") or {}) for r in sent_of(("ses_child1", "ses_root1")) if (r.get("plain_json") or {}).get("req")]
            s.check("waits: an OpenCode subagent's %s (a child session's) is its session's, with who asks" % name,
                    [(p.get("sid"), (p.get("sub") or {}).get("id")) for p in got] == [("ses_root1", "ses_child1")]
                    and relay_got()[:1] == ["held"] and set(relay_got()[1:]) <= {"resolved"},
                    "%r %.2fs %s %s" % (out, el, str(got)[:300], s.log_text()[-300:]))
            s.run("opencode", json.dumps(dict(oc_sub, hook_event_name="FormEnd" if name == "Form" else "ReqEnd", request_id=more["request_id"])))
            s.settle("an OpenCode subagent's " + name)
        # With no tunnel there is nobody to wait for: the hook ends at once and the agent asks in its own window.
        for agent, inp in (("codex", dict(json.loads(codex), session_id="cxsub", agent_id="01a2a183-3025-7490", agent_type="default")),
                           ("opencode", dict(oc_sub, hook_event_name="PermissionRequest", tool_name="bash", tool_input={"command": "make"},
                                             request_id="per_c2"))):
            s.setup([(LINK_A, {"push": "sent", "decision": "allow"})], conf={"codex_wait": 40})
            rc, out, err, el = s.run(agent, json.dumps(inp))
            wait_for(relay_got, 10)
            s.check("waits: a %s subagent's request with no tunnel ends at once and goes to no relay" % agent,
                    out.strip() == "" and el < 20 and relay_got() == ["held"], "%r %.2fs %s" % (out, el, s.log_text()[-300:]))
            s.run(agent, json.dumps(dict(inp, hook_event_name="SubagentStop" if agent == "codex" else "ReqEnd")))
            s.settle("a subagent's request with no tunnel")
        short = {"SIMPLETERM_HOOK_TEST": "1"}
        # The main thread's request (shared) keeps claude_wait: the relay's allow after its 4 s is applied.
        setup({"ingest_delay": 7}, {"ingest_delay": 4, "decision": "allow"})
        rc, out, err, el = s.run("claude", v2_perm(session="main"), short)
        tp = wait_for(lambda: tun_of("main"), 15) or []
        s.check("waits: the main thread's request stays wait shared, under claude_wait",
                behavior(out).get("behavior") == "allow"
                and tp and ((tp[0].get("plain_json") or {}).get("req") or {}).get("wait") == "shared",
                "%r %s %s" % (out, [(r.get("plain_json") or {}).get("req") for r in tp] or str(tp)[:300], s.log_text()[-300:]))
        # A relay that refuses a question (400): for good, not sent again, not waited.
        q = json.dumps({"session_id": "sq", "cwd": "/w", "hook_event_name": "PermissionRequest", "tool_name": "AskUserQuestion",
                        "tool_input": {"questions": [{"question": "Which DB?", "options": [{"label": "A"}]}]}})
        setup({"push": "suppressed"}, {"refuse": {"question": 400}}, conf={"claude_wait": 40})
        rc, out, err, el = s.run("claude", q)
        recs = s.records("/v1/ingest")
        s.check("waits: a 400 is for good: not sent again", len(recs) == 1 and recs[0]["status"] == 400
                and recs[0]["body"].get("wait"), str(recs)[:500])
        s.check("waits: a 400: not waited", out.strip() == "" and el < 30 and not s.records("/v1/decision"), "%.2fs" % el)
    finally:
        tun.terminate()
        tun.wait(5)


def t_v2_window(s):
    """SimpleTerm if/ssh-tunnel-wait#window-closed: a Claude Code permission hook that waits on the app reads Claude Code's
    session file (sessions/<agent pid>.json) once a second, and ends as answered at the terminal once the window it saw
    open is closed. And a tunnel that answers suppressed gets nothing more: the hook ends with no decision, the prompt still
    open (SimpleTerm if/ssh-tunnel-http#push: an app answers sent or suppressed, once)."""
    tun, tctl = s.spawn_mock()
    sessions = s.home / ".claude" / "sessions"
    try:
        def setup(push_seq, decision=None, after=0):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})], conf={"claude_wait": 40})
            tctl("/_ctl/reset", {})
            opts = dict(LINK_T, unknown_error="unknown", max_body=65536, push=push_seq[-1], push_seq=list(push_seq))
            if decision:
                opts.update(decision=decision, after=after)
            tctl("/_ctl/config", {"links": {LINK_T["id"]: opts}})
            shutil.rmtree(sessions, ignore_errors=True)
            sessions.mkdir(parents=True)

        def perms():
            return [r for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] == "permission"]

        def results():
            # Only the results of this step's requests (their req.id): a hook posts its result in the
            # background after it ends (rq_finish), so under load the result of the step before can
            # land after this step's reset. Its window result once read as this step's last one.
            # (A wait on them ends when this step's result comes; 30 s only bounds a machine too loaded
            # for that background post to land at once.)
            recs = tctl("/_ctl/records")["records"]
            reqs = {((r.get("plain_json") or {}).get("req") or {}).get("id") for r in recs
                    if r["path"] == "/v1/ingest" and r["body"]["ev"] in ("permission", "question")}
            res = [((r.get("plain_json") or {}).get("res") or {}) for r in recs
                   if r["path"] == "/v1/ingest" and r["body"]["ev"] == "resolved"]
            return [x for x in res if x.get("req") and x.get("req") in reqs]

        def state(pid, session="win-1", status="waiting", waiting_for="permission prompt", at=1793232000123, raw=False):
            # raw: non-ASCII text as UTF-8, the way Claude Code (JSON.stringify) writes it
            f = sessions / ("%d.json" % pid)
            tmp = sessions / ("%d.json.tmp" % pid)
            tmp.write_text(json.dumps({"pid": pid, "sessionId": session, "cwd": "/home/u/api", "status": status,
                                       "waitingFor": waiting_for, "statusUpdatedAt": at, "updatedAt": at},
                                      ensure_ascii=not raw), encoding="utf-8")
            replace_q(tmp, f)

        def start(session="win-1", env=None, proc=None, file_session=None, perm=None, **st):
            """The stand-in agent (its pid names the session file) and the hook under it. Claude Code
            records the prompt in that file 5 to 45 ms before the hook starts (3 ms after it at the
            latest), and the hook gives a file it cannot read 5 seconds.
            The agent starts the hook only once the file is there, so a loaded test machine cannot
            turn those milliseconds into seconds."""
            cmd = [sys.executable, "-I", "-c", AGENT_GATED_PY, v2_perm(session=session, **(perm or {}))] + list(s.argv) + ["claude"]
            agent = s.popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=s.env(env), cwd=str(s.tmp))
            if proc:  # a /proc of the agent for a hook without ps
                (proc / str(agent.pid)).mkdir(parents=True, exist_ok=True)
                (proc / str(agent.pid) / "comm").write_text("claude\n")
            if st.get("status") != "none":
                state(agent.pid, session=file_session or session, **st)
            agent.stdin.write(b"go\n")
            agent.stdin.close()
            agent.stdin = None
            hook = int(agent.stdout.readline())
            return agent, hook

        def finished(agent, timeout=40):
            try:
                out = agent.communicate(timeout=timeout)[0]
                return True, out.decode(errors="replace")
            except subprocess.TimeoutExpired:
                return False, ""

        # Suppressed: nothing again; the hook ends at once with no decision, the prompt still open.
        setup(["suppressed"])
        t0 = time.time()
        agent, hook = start()
        done, out = finished(agent, 20)
        el = time.time() - t0
        s.settle("the hook's sends")
        s.check("suppressed: not told again, the hook ends with no decision",
                done and out.strip() == "" and len(perms()) == 1 and el < 15, "%r %.1fs n=%d %s" % (out, el, len(perms()), s.log_text()[-300:]))
        # A question (Claude Code 2.1.322 writes input needed for its window): suppressed, it is not told again either.
        ask = {"tool": "AskUserQuestion", "suggestions": (), "tool_input": {"questions": [
            {"question": "Which color?", "header": "Color", "multiSelect": False,
             "options": [{"label": "Red", "description": "Warm"}, {"label": "Green", "description": "Calm"}]}]}}

        def asks():  # a question goes as ev=question, an approval as ev=permission
            return [r for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] in ("permission", "question")]

        setup(["suppressed"])
        agent, hook = start(perm=ask, waiting_for="input needed")
        done, out = finished(agent, 20)
        s.settle("the hook's sends")
        s.check("suppressed: a question is not told again", done and len(asks()) == 1, "%d %s" % (len(asks()), s.log_text()[-300:]))
        # Answered at the terminal while the app shows the request (the tunnel answered sent and the hook
        # waits on it). Claude Code keeps a permission hook until the allowed tool ends [measured], which can
        # be minutes, and until 0.8.0 the hook learnt of the answer only then (PostToolUse). The session file
        # says the prompt closed at once: a hook that saw its window open and its own, and then twice in a
        # row that the session waits on nothing, ends with the result terminal (SimpleTerm
        # if/ssh-tunnel-wait#window-closed, issue AhMunGa/simple-term#895).
        def polls():
            return [r for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/decision"]

        def answered():
            return s.log_text().count("permission answered-at-terminal")

        for name, change in (("the prompt closed (busy)", {"status": "busy", "waiting_for": None, "at": 1793232009000}),
                             ("the prompt closed (idle)", {"status": "idle", "waiting_for": None, "at": 1793232009000})):
            setup(["sent"])
            n0 = answered()
            agent, hook = start()
            s.check("closed: %s: the hook waits on the tunnel" % name, wait_for(lambda: polls(), 20), s.log_text()[-300:])
            # (A set time on purpose: the hook looks once a second, and that it went on waiting is all there
            # is to see. 3.5 s is three looks with the prompt open.)
            time.sleep(3.5)
            s.check("closed: %s: the prompt open: it goes on waiting" % name, agent.poll() is None and answered() == n0)
            t = time.time()
            state(agent.pid, **change)
            done, out = finished(agent, 20)
            el = time.time() - t
            # (At least a second: one look that says closed is not enough, the second comes a second on.)
            s.check("closed: %s: the hook ends with no decision, as answered at the terminal, after two looks" % name,
                    done and out.strip() == "" and 1.0 <= el < 12 and answered() - n0 == 1,
                    "%r %.1fs %s" % (out, el, s.log_text()[-300:]))
            s.check("closed: %s: the request's result says terminal" % name,
                    wait_for(lambda: results(), 30) and results()[-1].get("out") == "terminal", str(results())[:300])
        # Another window in its place (waiting, another statusUpdatedAt): the file does not say whose it
        # is, and a request the user can still answer in the app is not ended on a guess. When the session
        # then waits on nothing, every window of it is closed, this one too.
        setup(["sent"])
        n0 = answered()
        agent, hook = start()
        s.check("closed: another window: the hook waits on the tunnel", wait_for(lambda: polls(), 20), s.log_text()[-300:])
        time.sleep(2.5)  # (two looks with its own window open, as above)
        state(agent.pid, at=1793232011111)
        time.sleep(4.5)  # (four looks at the other window)
        s.check("closed: another window in its place (waiting, another statusUpdatedAt): ends nothing",
                agent.poll() is None and answered() == n0, s.log_text()[-300:])
        state(agent.pid, status="idle", waiting_for=None, at=1793232015000)
        done, out = finished(agent, 20)
        s.check("closed: another window, then the session waits on nothing: answered at the terminal",
                done and out.strip() == "" and answered() - n0 == 1
                and wait_for(lambda: results(), 30) and results()[-1].get("out") == "terminal",
                "%r %s %s" % (out, str(results())[:200], s.log_text()[-300:]))
        # Nothing to tell by — the window never seen open and its own: no session file, another session's
        # file, a window recorded after the hook's start + 2 s. The session file then ends nothing, whatever
        # it says later; the wait goes on as in 0.8.0 (here until the agent is gone).
        run = s.home / ".simpleterm" / "run"
        for name, st in (("no session file", {"status": "none"}), ("another session's file", {"file_session": "other"}),
                         ("a window recorded late", {"late": True})):
            setup(["sent"])
            run.mkdir(parents=True, exist_ok=True)
            for old in run.glob("perm.*"):
                old.unlink()
            n0 = answered()
            if st.pop("late", False):
                st["at"] = int(time.time() + 30) * 1000
            agent, hook = start(**st)
            s.check("closed: %s: the hook waits on the tunnel" % name, wait_for(lambda: polls(), 20), s.log_text()[-300:])
            if st.get("status") != "none":
                state(agent.pid, session=st.get("file_session") or "win-1", status="busy", waiting_for=None, at=1793232009000)
            # (A set time on purpose, as above: four looks at a file that says the prompt is not open.)
            time.sleep(4.5)
            s.check("closed: %s: the session file ends nothing" % name, agent.poll() is None and answered() == n0,
                    s.log_text()[-300:])
            agent.kill()
            finished(agent, 10)
            s.settle("the hook's end")

        # A window shared with other permission hooks ("1 of 2": parallel tool calls of one answer). Claude
        # Code keeps the session file as it is from one item to the next, and the session waits on nothing
        # only once every item is answered [measured 2.1.331]: the hook then ends as answered at the
        # terminal, whether the other hooks were on the window at its first look, joined after it, or joined
        # unseen (between two looks, with the answer). Until then it goes on (SimpleTerm
        # if/ssh-tunnel-wait#window-closed). Until 0.9.0 a shared window ended nothing.
        def mark(pid, at="1793232000123"):  # a live hook of the session that first saw the window at `at`
            (run / ("perm.win-1.%d" % pid)).write_text(at + "\n")

        for name in ("three hooks on the window, two items answered", "a hook that joins later", "a hook that joined unseen"):
            setup(["sent"])
            run.mkdir(parents=True, exist_ok=True)
            for old in run.glob("perm.*"):
                old.unlink()
            n0 = answered()
            other = None
            if name.startswith("three"):
                # Two other hooks: this runner and a process that stays alive.
                other = s.popen([sys.executable, "-I", "-c", "import time; time.sleep(60)"])
                mark(os.getpid())
                mark(other.pid)
            agent, hook = start()
            s.check("closed: %s: the hook waits on the tunnel" % name, wait_for(lambda: polls(), 20), s.log_text()[-300:])
            if name.startswith("three"):
                # (Set times on purpose: three looks at the window open with two other hooks on it, then two
                # more after one of those hooks ended, its tool done: items answered, one still open.)
                time.sleep(3.5)
                went_on = agent.poll() is None and answered() == n0
                (run / ("perm.win-1.%d" % os.getpid())).unlink()
                time.sleep(2.5)
                s.check("closed: %s: the window still open: it goes on" % name,
                        went_on and agent.poll() is None and answered() == n0, s.log_text()[-300:])
            elif name == "a hook that joins later":
                mark(os.getpid())
                time.sleep(2.5)  # (two looks at the shared window)
                s.check("closed: %s: the window still open: it goes on" % name, agent.poll() is None and answered() == n0,
                        s.log_text()[-300:])
            else:
                time.sleep(1.5)  # (a look with the window open and its own)
                mark(os.getpid())
            t = time.time()
            state(agent.pid, status="busy", waiting_for=None, at=1793232009000)
            done, out = finished(agent, 20)
            el = time.time() - t
            s.check("closed: %s: every item answered (the session waits on nothing): answered at the terminal" % name,
                    done and out.strip() == "" and 1.0 <= el < 12 and answered() - n0 == 1
                    and wait_for(lambda: results(), 30) and results()[-1].get("out") == "terminal",
                    "%r %.1fs %s %s" % (out, el, str(results())[-200:], s.log_text()[-300:]))
            if other is not None:
                other.kill()
                other.wait(5)
            for m in run.glob("perm.win-1.*"):
                m.unlink()
            s.settle("the hook's end")

        setup(["sent"])
        agent, hook = start()
        s.check("closed: the next request is sent and waited on", wait_for(lambda: len(perms()) >= 1 and polls(), 30),
                "%d %s" % (len(perms()), s.log_text()[-300:]))
        state(agent.pid, status="busy", waiting_for=None, at=1793232009000)
        finished(agent, 15)
        s.settle("the hook's end")
        # Answered while the request is on its way to a slow link (the relay answers a request it will
        # wait on about 4 seconds later): the hook looked at the window before it sent anything, so it
        # has seen it open, and the answer is told from the session file once the links have answered.
        # (No set time before the answer: the hook's mark holds the window's statusUpdatedAt once the
        # hook has looked.)
        s.setup([(LINK_A, {"ingest_delay": 4}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})],
                conf={"claude_wait": 40})
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown", max_body=65536, push="sent", push_seq=["sent"])}})
        shutil.rmtree(sessions, ignore_errors=True)
        sessions.mkdir(parents=True)
        run.mkdir(parents=True, exist_ok=True)
        for old in run.glob("perm.*"):
            old.unlink()
        n0 = answered()

        def looked():
            try:
                return any(p.read_text().strip() for p in run.glob("perm.win-1.*"))
            except OSError:
                return False

        agent, hook = start()
        t = time.time()
        seen = wait_for(looked, 3.5)
        state(agent.pid, status="busy", waiting_for=None, at=1793232009000)
        early = time.time() - t
        done, out = finished(agent, 25)
        s.check("closed: answered before a slow link took the request: the hook had looked first (%.2f s)" % early,
                bool(seen) and early < 3.5, "%.2f s %s" % (early, s.log_text()[-300:]))
        s.check("closed: answered before a slow link took the request: answered at the terminal",
                done and out.strip() == "" and answered() - n0 == 1
                and wait_for(lambda: results(), 30) and results()[-1].get("out") == "terminal",
                "%r %s %s" % (out, str(results())[:200], s.log_text()[-300:]))
        s.settle("the hook's end")
        # Codex hides its prompt while a hook waits (hidden): a suppressed answer is not told again there either.
        setup(["suppressed"])
        codex = json.dumps({"session_id": "win-1", "turn_id": "t1", "transcript_path": None, "cwd": "/w/repo", "hook_event_name": "PermissionRequest",
                            "tool_name": "Bash", "tool_input": {"command": "make"}})
        rc, out, err, el = s.run("codex", codex)
        s.check("suppressed: a Codex (hidden) request is not told again", len(perms()) == 1 and el < 15, "%d %.1fs" % (len(perms()), el))
            # No ps (some containers): the agent's pid from /proc instead (Linux).
    finally:
        tun.terminate()
        tun.wait(5)


def t_v2_not_sent(s):
    """SimpleTerm if/hook-events#request-source: requests that may never show a prompt are not sent. Copilot permissionRequest: nothing
    and an empty output; Antigravity run_command: only with agy_wait > 0 and when no tunnel answers the
    probe (404 unknown, not shown:false)."""
    if IS_WIN:
        return
    s.setup([(LINK_A, {})])
    rc, out, err, el = s.run("copilot", json.dumps({"hookName": "permissionRequest", "sessionId": "c1", "cwd": "/w", "toolName": "bash",
                                                    "toolInput": {"command": "ls"}, "permissionSuggestions": []}), {"COPILOT_CLI": "1"}, args=("permissionRequest",))
    s.check("not sent: copilot permissionRequest: no event, empty output, exit 0", rc == 0 and out == "" and not s.records(), out + str(s.records())[:200])
    rc, out, err, el = s.run("claude", json.dumps({"hook_event_name": "PermissionRequest", "sessionId": "c1", "toolName": "bash", "toolInput": {"command": "ls"}}),
                             {"COPILOT_CLI": "1"})
    s.check("not sent: the Claude Code plugin under Copilot (COPILOT_CLI=1) does not wait", rc == 0 and out == "" and not s.records() and el < 20, "%r %.2fs" % (out, el))
    agy = json.dumps({"conversationId": "c-1", "workspacePaths": ["/w/a"], "stepIdx": 4, "toolCall": {"name": "run_command", "args": {"CommandLine": "make"}}})
    rc, out, err, el = s.run("agy", agy, args=("PreToolUse",))
    s.check("not sent: agy run_command with agy_wait 0", out.strip() == '{"decision":"allow"}' and not s.records(), out)
    # agy asks before a read only outside the workspace: a read inside it does not wait, even with agy_wait.
    for name, paths, path, sent in (("inside", ["/w/a"], "/w/a/README.md", False), ("in the second folder", ["/w/a", "/w/b/"], "/w/b/src/x.ts", False),
                                    ("outside", ["/w/a"], "/etc/hosts", True), ("a name that only starts the same", ["/w/a"], "/w/ab/x", True),
                                    ("climbing out with ..", ["/w/a"], "/w/a/../../etc/passwd", True)):
        s.setup([(LINK_A, {"push": "disabled"})], conf={"agy_wait": 5})
        rd = json.dumps({"conversationId": "c-1", "workspacePaths": paths, "stepIdx": 3, "toolCall": {"name": "read_file", "args": {"Path": path}}})
        rc, out, err, el = s.run("agy", rd, args=("PreToolUse",))
        got = s.records("/v1/ingest")
        s.check("agy read_file %s: %s" % (name, "asked" if sent else "not asked, no wait"),
                out.strip() == '{"decision":"allow"}' and bool(got) == sent and (sent or el < 15), "%s %.2fs %s" % (out, el, str(got)[:150]))
    probe = __import__("socket").socket()
    probe.bind(("127.0.0.1", 0))
    closed = probe.getsockname()[1]
    probe.close()
    tun, tctl = s.spawn_mock()
    tun2, tctl2 = s.spawn_mock()
    try:
        for name, opts, sent in (("404 unknown", {}, False), ("404 unknown, shown:true", {"shown": True}, False),
                                 ("shown:false", {"shown": False}, True), ("401", {"decision_http": 401, "decision_error": "unauthorized"}, True),
                                 ("503", {"decision_http": 503, "decision_error": "x"}, True), ("other body", {"unknown_error": "not-found"}, True),
                                 ("slower than 5 s", {"decision_delay": 40}, True), ("connection refused", None, True)):
            url = tctl.url if opts is not None else "http://127.0.0.1:%d" % closed
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": url}), (LINK_A, {"push": "disabled"})], conf={"agy_wait": 8})
            if opts is not None:
                tctl("/_ctl/reset", {})
                tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, **dict({"unknown_error": "unknown"}, **opts))}})
            rc, out, err, el = s.run("agy", agy, args=("PreToolUse",))
            got = s.records("/v1/ingest")
            s.check("probe %s: %s" % (name, "sent to the relay" if sent else "not sent"), bool(got) == sent and out.strip() == '{"decision":"allow"}',
                    "%s %.2fs" % (out, el))
            # A probe that is not cut at 5 s takes 40 s here.
            s.check("probe %s: within the 5 s" % name, el < 30, "%.2fs" % el)
        # Three tunnels answering in 2.5 s each (well inside the probe's 5 s, also on a loaded machine):
        # probed at once, not one after another (2.5 s apart).
        link_c = {"id": "17" * 16, "secret": "28" * 32, "enc": "39" * 32, "mac": "4a" * 32, "label": "box-c"}
        tun3, tctl3 = s.spawn_mock()
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_B, {"kind": "tunnel", "relay_url": tctl2.url}),
                 (link_c, {"kind": "tunnel", "relay_url": tctl3.url}), (LINK_A, {})], conf={"agy_wait": 5})
        for ctl, link in ((tctl, LINK_T), (tctl2, LINK_B), (tctl3, link_c)):
            ctl("/_ctl/reset", {})
            ctl("/_ctl/config", {"links": {link["id"]: dict(link, unknown_error="unknown", decision_delay=2.5)}})
        rc, out, err, el = s.run("agy", agy, args=("PreToolUse",))
        # When each probe reached its tunnel: at once, not 4 s apart (the mocks' clocks, not the run's time).
        got = [r["received"] for ctl in (tctl, tctl2, tctl3) for r in ctl("/_ctl/records")["records"] if r["path"] == "/v1/decision"]
        tun3.terminate()
        tun3.wait(5)
        s.check("probe: tunnels probed at the same time", not s.records("/v1/ingest") and len(got) == 3 and max(got) - min(got) < 2,
                "%.2fs %s" % (el, [round(g - min(got), 2) for g in got] if got else got))
    finally:
        for t in (tun, tun2):
            t.terminate()
            t.wait(5)


def t_v2_state(s):
    """SimpleTerm if/event-v2-turn#state: state events go to tunnels only, when the state changed."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {})])
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})

        def states():
            return [(r.get("plain_json") or {}) for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] == "state"]
        ups = json.dumps({"session_id": "st1", "cwd": "/w", "hook_event_name": "UserPromptSubmit", "prompt": "go"})
        s.run("claude", ups)
        wait_for(states, 5)
        # Esc runs no hook: the next prompt says running again, or an app that saw the turn end shows this one at rest.
        s.run("claude", ups)
        wait_for(lambda: len(states()) >= 2, 8)
        s.settle("the prompt hook's state send (a second's wait, if one started)")
        st = states()
        s.check("state: running for each prompt, once", [x.get("st") for x in st] == ["running", "running"], str(st)[:300])
        s.check("state: not to the relay", not [r for r in s.records("/v1/ingest") if r["body"]["ev"] == "state"])
        # One state a second: a change within the second waits a second, and a newer one replaces it. Each
        # change here comes once the one before was sent, so none replaces another.
        s.run("claude", json.dumps({"session_id": "st1", "cwd": "/w", "hook_event_name": "SubagentStart", "agent_id": "ag1", "agent_type": "explore"}))
        wait_for(lambda: len(states()) >= 3, 8)
        s.run("claude", json.dumps({"session_id": "st1", "cwd": "/w", "hook_event_name": "PostToolUseFailure", "tool_name": "Bash", "is_interrupt": True}))
        wait_for(lambda: len(states()) >= 4, 8)
        s.run("claude", json.dumps({"session_id": "st1", "cwd": "/w", "hook_event_name": "SessionEnd", "reason": "exit"}))
        wait_for(lambda: len(states()) >= 5, 8)
        st = states()
        s.check("state: sub_start with the subagent", [x for x in st if x.get("st") == "sub_start" and x.get("sub") == {"id": "ag1", "type": "explore"}], str(st)[:400])
        s.check("state: idle after an interrupt, turn end interrupt", [x for x in st if x.get("st") == "idle" and (x.get("turn") or {}).get("end") == "interrupt"], str(st)[:400])
        s.check("state: ended", [x for x in st if x.get("st") == "ended"], str(st)[:400])
        s.check("state: no msg in a state event", all("msg" not in x for x in st), str(st)[:300])
        # A subagent's start and stop are events of their own: in the same second as a session state
        # and as each other, none replaces another (SimpleTerm if/event-v2-turn#state).
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
        sub = lambda name, ag: json.dumps({"session_id": "st2", "cwd": "/w", "hook_event_name": name, "agent_id": ag, "agent_type": "explore"})
        for inp in (json.dumps({"session_id": "st2", "cwd": "/w", "hook_event_name": "UserPromptSubmit", "prompt": "go"}),
                    sub("SubagentStart", "ag1"), sub("SubagentStart", "ag2"), sub("SubagentStop", "ag1")):
            s.run("claude", inp)
        wait_for(lambda: len(states()) >= 4, 15)
        s.settle("the hooks' state sends")
        got = sorted((x.get("st"), (x.get("sub") or {}).get("id")) for x in states())
        s.check("state: subagent events in the same second are all sent",
                got == sorted([("running", None), ("sub_start", "ag1"), ("sub_start", "ag2"), ("sub_stop", "ag1")]), str(got))
    finally:
        tun.terminate()
        tun.wait(5)


def t_v2_state_turns(s):
    """SimpleTerm if/event-v2-turn#state: a turn's end starts the state comparison over (issue #805). After each kind
    of turn end of the six agents the next turn's `running` reaches the tunnel, and a state that ends a turn goes even
    when it is the last one sent (Antigravity's second pause in one session, with or without its turn start).
    Antigravity's turn starts at the first `PreInvocation` of a turn (`invocationNum` 0); a later one sends nothing.
    One state a second still holds: a state that waits for its second is replaced by a newer state and dropped by a
    turn end that came meanwhile (it must not arrive after it), and `sub_start` / `sub_stop` neither reset nor wait."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})

        def evs(sid):
            """The session's tunnel events in the order they came: the state for a `state`, else the event (not
            the `resolved` of a request, nor a `usage` report or `notified`, which are not states)."""
            out = []
            for r in tctl("/_ctl/records")["records"]:
                p = r.get("plain_json") or {}
                if r["path"] == "/v1/ingest" and p.get("sid") == sid and r["body"]["ev"] not in ("resolved", "usage") and p.get("st") != "notified":
                    out.append(p.get("st") if r["body"]["ev"] == "state" else r["body"]["ev"])
            return out

        task = [{"id": "sh_1", "type": "shell", "command": "sleep 30"}]
        cron = [{"id": "c1", "schedule": "*/5 * * * *", "recurring": True, "prompt": "check the deploy"}]
        ask = "Should I use A or B?"

        # --- the steps: (agent, input, env, argv, the event it sends or None)
        def cc(sid, name, want, **kw):
            return ("claude", cc_event(sid, name, **kw), {}, (), want)

        def cc_stop(sid, want, last="All tests pass.", tasks=(), crons=()):
            return cc(sid, "Stop", want, stop_hook_active=False, last_assistant_message=last, background_tasks=list(tasks),
                      session_crons=list(crons))

        def cc_start(sid, **kw):
            return cc(sid, "UserPromptSubmit", "running", **dict({"prompt": "go on"}, **kw))

        def cc_idle(sid, want):
            return cc(sid, "Notification", want, notification_type="idle_prompt", message="Claude is waiting for your input")

        def cx(sid, name, want, **kw):
            return ("codex", json.dumps(dict({"session_id": sid, "cwd": "/w/repo", "hook_event_name": name}, **kw)), {}, (), want)

        tid = "11111111-2222-4333-8444-555555555555"

        def cx_start(sid):
            return cx(sid, "UserPromptSubmit", "running", prompt="go on", turn_id=tid)

        def gk(sid, n, event, want, **kw):
            inp, env = grok_input(event, sessionId=sid, session_id=sid, promptId="%s-p%d" % (sid, n),
                                  timestamp="2026-11-24T10:00:%02d.000Z" % (n * 2 + (event != "UserPromptSubmit")), **kw)
            return ("claude", inp, env, (), want)

        def gk_stop(sid, n, want, last="Done.", tasks=()):
            return gk(sid, n, "Stop", want, reason="end_turn", stopHookActive=False, lastAssistantMessage=last,
                      backgroundTasks=list(tasks))

        def oc(sid, name, want, **kw):
            return ("opencode", json.dumps(dict({"hook_event_name": name, "session_id": sid, "cwd": "/w/o", "oc": "2"}, **kw)), {}, (), want)

        cop_env = {"COPILOT_CLI": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.109"}

        def cop(sid, hook, want, **kw):
            return ("copilot", json.dumps(dict({"sessionId": sid, "timestamp": 1793635914148, "cwd": "/w/proj"}, **kw)), cop_env, (hook,), want)

        def agy_pre(sid, n=0):
            j = {"conversationId": sid, "workspacePaths": ["/w/agyproj"], "transcriptPath": "/x/t.jsonl", "modelName": "m",
                 "artifactDirectoryPath": "/x/art", "invocationNum": n, "initialNumSteps": 1 + 2 * n, "lastUserInput": "go on"}
            return ("agy", json.dumps(j), {}, ("PreInvocation",), "running" if n == 0 else None)

        def agy_end(sid, want, **kw):
            return ("agy", agy_stop(conversationId=sid, **kw), {}, ("Stop",), want)

        rollout = write(s.tmp / "rollout-plan.jsonl", json.dumps({"type": "event_msg", "payload": {
            "type": "item_completed", "turn_id": tid, "item": {"type": "Plan", "id": "p1", "text": "1. Add the test"}}},
            separators=(",", ":")) + "\n")
        plan_write = agy_input("write_file", {"Path": "/w/agyproj/plan.md", "Content": "1. x", "ArtifactMetadata": {"RequestFeedback": True}})

        def turn(start, end, sid):
            """start, end, start: the end's event, then the next turn's running."""
            return [start(sid), end(sid), start(sid)]

        claude = [
            ("done", lambda sid: turn(cc_start, lambda x: cc_stop(x, "done"), sid)),
            ("done asking", lambda sid: turn(cc_start, lambda x: cc_stop(x, "done", last=ask), sid)),
            ("question with work left", lambda sid: turn(cc_start, lambda x: cc_stop(x, "question", last=ask, tasks=task), sid)),
            ("background", lambda sid: turn(cc_start, lambda x: cc_stop(x, "background", last="Started it.", tasks=task), sid)),
            ("error", lambda sid: turn(cc_start, lambda x: cc(x, "StopFailure", "error", error="server_error", last_assistant_message="x"), sid)),
            ("auth", lambda sid: turn(cc_start, lambda x: cc(x, "StopFailure", "auth", error="authentication_failed", last_assistant_message="x"), sid)),
            ("Esc", lambda sid: turn(cc_start, lambda x: cc(x, "PostToolUseFailure", "idle", tool_name="Bash", is_interrupt=True), sid)),
            ("scheduled", lambda sid: [cc_start(sid, prompt="check the deploy", source="schedule_wakeup"),
                                       cc_stop(sid, "scheduled", last="Still deploying.", crons=cron), cc_start(sid)]),
            ("scheduled, the last", lambda sid: [cc_start(sid, prompt="check the deploy", source="schedule_wakeup"),
                                                 cc_stop(sid, "done", last="Deployed."), cc_start(sid)]),
            # A session that starts rests; a compaction starts none.
            ("a start, a compaction", lambda sid: [
                cc(sid, "SessionStart", "idle", source="startup", model="claude-opus-5-5"), cc_start(sid),
                cc(sid, "SessionStart", None, source="compact", model="claude-opus-5-5"), cc_stop(sid, "done"),
                cc(sid, "SessionStart", "idle", source="resume", model="claude-opus-5-5")]),
            # Esc while the model writes runs no hook. A resume ends that turn, so no idle_prompt reminds of it; without
            # one the idle_prompt does, once, and the next prompt's running goes though it was the last state.
            ("Esc, a resume, idle", lambda sid: [cc_start(sid), cc(sid, "SessionStart", "idle", source="resume"), cc_idle(sid, None),
                                                 cc_start(sid)]),
            ("Esc, idle", lambda sid: [cc_start(sid), cc_idle(sid, "question"), cc_idle(sid, None), cc_start(sid)]),
            ("Esc, no hook", lambda sid: [cc_start(sid), cc_start(sid)]),
            # A subagent's start and stop go each time and leave the comparison alone.
            ("done with a subagent around it", lambda sid: [
                cc_start(sid), cc(sid, "SubagentStart", "sub_start", agent_id="ag1", agent_type="explore"), cc_stop(sid, "done"),
                cc(sid, "SubagentStop", "sub_stop", agent_id="ag1", agent_type="explore"), cc_start(sid)]),
        ]
        codex = [
            ("Esc, no hook", lambda sid: [cx_start(sid), cx_start(sid)]),
            ("done", lambda sid: turn(cx_start, lambda x: cx(x, "Stop", "done", last_assistant_message="Done.", turn_id=tid), sid)),
            ("plan", lambda sid: turn(cx_start, lambda x: cx(x, "Stop", "question", last_assistant_message="Plan.", turn_id=tid,
                                                              transcript_path=str(rollout)), sid)),
        ]
        grok = [
            ("a start", lambda sid: [gk(sid, 1, "SessionStart", "idle", source="new"), gk(sid, 1, "UserPromptSubmit", "running", prompt="go")]),
            ("done", lambda sid: [gk(sid, 1, "UserPromptSubmit", "running", prompt="go"), gk_stop(sid, 1, "done"),
                                  gk(sid, 2, "UserPromptSubmit", "running", prompt="go")]),
            ("done asking", lambda sid: [gk(sid, 1, "UserPromptSubmit", "running", prompt="go"), gk_stop(sid, 1, "done", last=ask),
                                         gk(sid, 2, "UserPromptSubmit", "running", prompt="go")]),
            ("question with work left", lambda sid: [gk(sid, 1, "UserPromptSubmit", "running", prompt="go"),
                                                     gk_stop(sid, 1, "question", last=ask, tasks=task),
                                                     gk(sid, 2, "UserPromptSubmit", "running", prompt="go")]),
            ("background", lambda sid: [gk(sid, 1, "UserPromptSubmit", "running", prompt="go"), gk_stop(sid, 1, "background", tasks=task),
                                        gk(sid, 2, "UserPromptSubmit", "running", prompt="go")]),
            ("error", lambda sid: [gk(sid, 1, "UserPromptSubmit", "running", prompt="go"),
                                   gk(sid, 1, "StopFailure", "error", error="server_error", lastAssistantMessage="x"),
                                   gk(sid, 2, "UserPromptSubmit", "running", prompt="go")]),
            ("auth", lambda sid: [gk(sid, 1, "UserPromptSubmit", "running", prompt="go"),
                                  gk(sid, 1, "StopFailure", "auth", error="authentication_failed", lastAssistantMessage="x"),
                                  gk(sid, 2, "UserPromptSubmit", "running", prompt="go")]),
            ("Ctrl+C", lambda sid: [gk(sid, 1, "UserPromptSubmit", "running", prompt="go"),
                                    gk(sid, 1, "StopCancelled", "idle", reason="user_interrupt", cancelTrigger="ctrl_c"),
                                    gk(sid, 2, "UserPromptSubmit", "running", prompt="go")]),
        ]
        opencode = [
            ("done", lambda sid: turn(lambda x: oc(x, "UserPromptSubmit", "running"), lambda x: oc(x, "Stop", "done", last_assistant_message="t"), sid)),
            ("background", lambda sid: turn(lambda x: oc(x, "UserPromptSubmit", "running"),
                                            lambda x: oc(x, "Stop", "background", last_assistant_message="t", background_tasks=task), sid)),
            ("error", lambda sid: turn(lambda x: oc(x, "UserPromptSubmit", "running"), lambda x: oc(x, "StopFailure", "error", error="APIError", message="x"), sid)),
            ("auth", lambda sid: turn(lambda x: oc(x, "UserPromptSubmit", "running"), lambda x: oc(x, "StopFailure", "auth", error="provider.auth", message="x"), sid)),
        ]
        copilot = [
            ("done", lambda sid: turn(lambda x: cop(x, "userPromptSubmitted", "running", prompt="go on"),
                                      lambda x: cop(x, "agentStop", "done", stopReason="end_turn"), sid)),
            ("error", lambda sid: turn(lambda x: cop(x, "userPromptSubmitted", "running", prompt="go on"),
                                       lambda x: cop(x, "errorOccurred", "error", errorContext="model_call", recoverable=False,
                                                     error={"message": "boom", "name": "Error"}), sid)),
        ]
        agy = [
            ("Esc, no hook", lambda sid: [agy_pre(sid), agy_pre(sid, 1), agy_pre(sid)]),
            ("done", lambda sid: turn(agy_pre, lambda x: agy_end(x, "done"), sid)),
            ("background", lambda sid: turn(agy_pre, lambda x: agy_end(x, "background", fullyIdle=False), sid)),
            ("error", lambda sid: turn(agy_pre, lambda x: agy_end(x, "error", error="quota exceeded", terminationReason="ERROR"), sid)),
            ("plan", lambda sid: [agy_pre(sid), ("agy", json.dumps(dict(json.loads(plan_write), conversationId=sid)), {}, ("PostToolUse",), None),
                                  agy_end(sid, "question"), agy_pre(sid)]),
            # The second pause of a session (#805): its report's turn, done, then a new turn that pauses again. A later
            # model call of a turn (invocationNum 1) sends nothing.
            ("second pause", lambda sid: [agy_pre(sid), agy_pre(sid, 1), agy_end(sid, "background", fullyIdle=False), agy_pre(sid),
                                          agy_end(sid, "done"), agy_pre(sid), agy_pre(sid, 1), agy_end(sid, "background", fullyIdle=False)]),
            # Without the turn start (a hooks file of 0.9.0 and older) the second pause still goes.
            ("second pause, no turn start", lambda sid: [agy_end(sid, "background", fullyIdle=False), agy_end(sid, "done"),
                                                         agy_end(sid, "background", fullyIdle=False)]),
        ]
        groups = [("claude", claude), ("codex", codex), ("grok", grok)]
        if not IS_WIN:
            groups += [("opencode", opencode), ("copilot", copilot), ("agy", agy)]

        def run_group(name, cases):
            for i, (label, make) in enumerate(cases):
                sid = "stt-%s-%d" % (name, i)
                steps = make(sid)
                want = []
                for agent, inp, env, argv, ev in steps:
                    s.run(agent, inp, env, args=argv)
                    if ev:
                        want.append(ev)
                        # One state a second: the next turn's running may wait a second.
                        wait_for(lambda: len(evs(sid)) >= len(want), 6)
                cases[i] = (label, sid, want)

        threads = [threading.Thread(target=run_group, args=g) for g in groups]
        for t in threads:
            t.start()
        for t in threads:
            t.join(300)
        s.settle("the hooks' state sends")
        for name, cases in groups:
            for label, sid, want in cases:
                got = evs(sid)
                s.check("state turns: %s %s -> %s" % (name, label, ", ".join(want)), got == want, "%s: %s" % (sid, got))

        if IS_WIN:  # SIMPLETERM_HOOK_TEST_NOW is the sh hook's
            return
        # One second, pinned (SIMPLETERM_HOOK_TEST_NOW): the state of the second turn start waits for its second.
        pin = {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(int(time.time()))}
        # The turn ends before that second is over (Codex sends done at once): the waiting running is dropped, so no
        # running comes after the turn's done.
        sid = "stt-pin-codex"
        for name, extra in (("UserPromptSubmit", {"prompt": "a"}), ("Stop", {"last_assistant_message": "A."}),
                            ("UserPromptSubmit", {"prompt": "b"}), ("Stop", {"last_assistant_message": "B."})):
            s.run("codex", json.dumps(dict({"session_id": sid, "cwd": "/w/repo", "hook_event_name": name, "turn_id": tid}, **extra)), pin)
        wait_for(lambda: len(evs(sid)) >= 3, 6)
        s.settle("the hooks' state sends (a second's wait)")
        got = evs(sid)
        s.check("state turns: a running that waits for its second and a done before it -> no running after the done",
                got == ["running", "done", "done"], str(got))
        # Esc and the next prompt within the second: the next state replaces the waiting idle and goes a second later.
        sid = "stt-pin-claude"
        for step in (cc_start(sid), cc(sid, "PostToolUseFailure", None, tool_name="Bash", is_interrupt=True), cc_start(sid)):
            s.run(step[0], step[1], pin)
        t0 = time.time()
        wait_for(lambda: len(evs(sid)) >= 2, 6)
        el = time.time() - t0
        s.settle("the hooks' state sends (a second's wait)")
        got = evs(sid)
        s.check("state turns: Esc then a prompt within one second -> the running replaces the waiting idle, a second later",
                got == ["running", "running"] and el > 0.3, "%s %.2fs" % (got, el))
        # The model before the first prompt (if/hook-events-identification#model): with the start's state, then with a
        # usage event of its own at a /model, which has no context to report yet.
        sid = "stt-model"
        env = {"CLAUDE_CONFIG_DIR": str(s.tmp / "nocfg"), "CLAUDE_CODE_EFFORT_LEVEL": "high"}
        s.run("claude", cc_event(sid, "SessionStart", source="startup", model="claude-opus-5-5"), env)
        s.run("claude", cc_event(sid, "PostModelSwitch", from_model="claude-opus-5-5", to_model="claude-sonnet-5-5", context_tokens=0), env)
        s.settle("the start's and the switch's sends")
        got = sorted((r["body"]["ev"], p.get("st"), p.get("mdl"), p.get("eff"), "ctx" in p) for r in tctl("/_ctl/records")["records"]
                     for p in [r.get("plain_json") or {}] if r["path"] == "/v1/ingest" and p.get("sid") == sid)
        s.check("state turns: a start tells idle and its model, a /model the new one, before any prompt",
                got == [("state", "idle", "claude-opus-5-5", "high", False), ("usage", None, "claude-sonnet-5-5", "high", False)], str(got))
    finally:
        tun.terminate()
        tun.wait(5)


def t_sub_sessions(s):
    """SimpleTerm if/event-v2-turn#sub, if/hook-events-background#background (issue #805): a sub-agent's own hooks
    are not a session. Grok Build 1.0.93, Copilot CLI 1.0.115 and Antigravity CLI 1.5.16 run a sub-agent's hooks under
    the sub-agent's own id (the shapes measured). The plugin sends nothing under that
    id (no state, no done, no relay event, no session record), only sub_start and sub_stop under the parent's sid with
    the sub-agent's id (Grok's subagentId too), and sub.parent only for a sub-agent's sub-agent. Antigravity's main Stop
    names the sub-agents its record created that have not gone idle (turn.bg, kind subagent), and no done comes
    before their report. Copilot's main agentStop waits for its own hook.start line in events.jsonl before it
    counts the work (the sub-agent's line may come after the hook started)."""
    tun, tctl = s.spawn_mock()
    try:
        # The relay link gets the parent's done without a session-alerts file: the suite runs its relays at all (s.env).
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {})])
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})

        def evs(sid):
            """The session's tunnel events in order: (the state for a state, else the event, the sub id)."""
            out = []
            for r in tctl("/_ctl/records")["records"]:
                p = r.get("plain_json") or {}
                if r["path"] == "/v1/ingest" and p.get("sid") == sid and r["body"]["ev"] not in ("resolved", "usage"):
                    out.append((p.get("st") if r["body"]["ev"] == "state" else r["body"]["ev"], (p.get("sub") or {}).get("id")))
            return out

        def tunnel_all(sid):
            return [r for r in tctl("/_ctl/records")["records"] if (r.get("plain_json") or {}).get("sid") == sid]

        def relay(sid):
            return [r for r in s.records("/v1/ingest") if (r.get("plain_json") or {}).get("sid") == sid]

        def state(sid, st):
            got = [r.get("plain_json") or {} for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest"]
            return [p for p in got if p.get("sid") == sid and p.get("st") == st]

        def records(sid):
            d = s.home / ".simpleterm" / "sessions"
            return sorted(str(p.relative_to(d)) for p in d.rglob("*") if p.is_file() and p.name.startswith(sid)) if d.exists() else []

        def play(steps, sid, label):
            """steps: (agent, input, env, argv, the parent's event it sends or None); waits for each."""
            want, n0 = [], len(evs(sid))
            for agent, inp, env, argv, ev in steps:
                s.run(agent, inp, env, args=argv)
                if ev:
                    want.append(ev)
                    wait_for(lambda: len(evs(sid)) >= n0 + len(want), 6)
            s.settle("%s: the hooks' sends" % label)
            return want

        # --- Grok Build 1.0.93: spawn_subagent with background (both hooks, sh and Windows).
        P, S = "gsub-main", "gsub-agent-1"
        n = [0]

        def gk(sid, event, snake, **kw):
            n[0] += 1
            j = {"hookEventName": snake, "sessionId": sid, "cwd": "/w/grokproj", "workspaceRoot": "/w/grokproj",
                 "timestamp": "2026-11-24T14:36:%02d.000000+00:00" % n[0], "permissionMode": "bypassPermissions",
                 "hook_event_name": event, "session_id": sid}
            j.update(kw)
            return json.dumps(j), {"GROK_HOOK_EVENT": snake, "SIMPLETERM": "1"}

        def g(sid, event, snake, ev, **kw):
            inp, env = gk(sid, event, snake, **kw)
            return ("claude", inp, env, (), ev)

        task = [{"id": S, "type": "subagent", "status": "running", "description": "bg measure", "agentType": "general-purpose"}]
        grok = [
            g(P, "UserPromptSubmit", "user_prompt_submit", ("running", None), promptId="gp-1", prompt="MAINTASK start one"),
            g(P, "SubagentStart", "subagent_start", ("sub_start", S), subagentId=S, subagentType="general-purpose",
              description="bg measure"),
            g(S, "UserPromptSubmit", "user_prompt_submit", None, promptId="gp-sub", prompt="SUBTASK count",
              subagentType="general-purpose"),
            g(P, "Stop", "stop", ("background", None), promptId="gp-1", reason="end_turn", stopHookActive=False,
              lastAssistantMessage="Started the sub-agent.", backgroundTasks=task, sessionCrons=[]),
            g(S, "SubagentStop", "subagent_stop", ("sub_stop", S), promptId="gp-sub", phase="gate", subagentId=S,
              subagentType="general-purpose", stopHookActive=False, lastAssistantMessage="SUB-DONE"),
            g(S, "SessionEnd", "session_end", None, reason="shutdown", subagentType="general-purpose"),
            g(P, "UserPromptSubmit", "user_prompt_submit", ("running", None), promptId="subagent-completed-" + S,
              prompt="<system-reminder>\nWhile you were idle, 1 background subagent completed"),
            g(P, "Stop", "stop", ("done", None), promptId="subagent-completed-" + S, reason="end_turn",
              stopHookActive=False, lastAssistantMessage="Report: the sub-agent finished.", backgroundTasks=[], sessionCrons=[]),
        ]
        want = play(grok, P, "grok")
        s.check("sub sessions: grok, the parent's events", evs(P) == want, str(evs(P)))
        st = state(P, "sub_start")
        s.check("sub sessions: grok sub_start names the sub-agent (subagentId), no parent",
                st and st[0].get("sub") == {"id": S, "type": "general-purpose", "name": "bg measure"}, str(st)[:300])
        s.check("sub sessions: grok, nothing under the sub-agent's id", not tunnel_all(S) and not relay(S),
                str(tunnel_all(S) + relay(S))[:300])
        s.check("sub sessions: grok, one relay done of the parent", [r["body"]["ev"] for r in relay(P)] == ["done"],
                str([r["body"]["ev"] for r in relay(P)]))
        s.check("sub sessions: grok, no session record of the sub-agent", not records(S), str(records(S)))

        # A sub-agent's sub-agent (GROK_SUBAGENTS_MAX_DEPTH 2). 1.0.93 runs its SubagentStart under the main session
        # with no parent field and its SubagentStop under its own id (measured): N.
        # A SubagentStart under a sub-agent's id (not seen) goes up the kept parents to the main session, with
        # sub.parent the sub-agent that started it: M under S. A chain of kept parents that loops ends.
        P, S, N, M = "gnest-main", "gnest-agent-1", "gnest-agent-2", "gnest-agent-3"

        def gsub(sid, event, snake, ev, sub_id, **kw):
            return g(sid, event, snake, ev, subagentId=sub_id, subagentType="general-purpose", **kw)

        nest = [
            g(P, "UserPromptSubmit", "user_prompt_submit", ("running", None), promptId="gn-1", prompt="MAINTASK start one"),
            gsub(P, "SubagentStart", "subagent_start", ("sub_start", S), S, description="bg measure"),
            gsub(P, "SubagentStart", "subagent_start", ("sub_start", N), N, description="nested measure"),
            gsub(S, "SubagentStart", "subagent_start", ("sub_start", M), M, description="nested under its parent"),
            gsub(M, "SubagentStop", "subagent_stop", ("sub_stop", M), M, promptId="gn-m", phase="gate", stopHookActive=False),
            g(M, "SessionEnd", "session_end", None, reason="shutdown", subagentType="general-purpose"),
            gsub(N, "SubagentStop", "subagent_stop", ("sub_stop", N), N, promptId="gn-n", phase="gate", stopHookActive=False),
            g(N, "SessionEnd", "session_end", None, reason="shutdown", subagentType="general-purpose"),
            gsub(S, "SubagentStop", "subagent_stop", ("sub_stop", S), S, promptId="gn-s", phase="gate", stopHookActive=False),
        ]
        want = play(nest, P, "grok nested")
        s.check("sub sessions: grok nested, every sub_start and sub_stop under the main session", evs(P) == want, str(evs(P)))
        s.check("sub sessions: grok nested, nothing under a sub-agent's id",
                not any(tunnel_all(x) or relay(x) for x in (S, N, M)), str([tunnel_all(x) for x in (S, N, M)])[:300])
        subs = {(p.get("st"), (p.get("sub") or {}).get("id")): (p.get("sub") or {}).get("parent")
                for p in state(P, "sub_start") + state(P, "sub_stop")}
        s.check("sub sessions: grok nested, sub.parent only for the one started under a sub-agent's id",
                subs == {("sub_start", S): None, ("sub_start", N): None, ("sub_start", M): S,
                         ("sub_stop", M): S, ("sub_stop", N): None, ("sub_stop", S): None}, str(subs))
        # Kept parents that loop (A's parent B, B's parent A): the walk stops at its limit and sends nothing under
        # a guess; the hook ends in time.
        run = s.home / ".simpleterm" / "run"
        run.mkdir(parents=True, exist_ok=True)
        (run / "gloop-a.subof").write_text("gloop-b\n")
        (run / "gloop-b.subof").write_text("gloop-a\n")
        t0 = time.time()
        inp, env = gk("gloop-a", "SubagentStart", "subagent_start", subagentId="gloop-c", subagentType="general-purpose")
        el = s.run("claude", inp, env)[3]
        s.settle("grok: a loop of kept parents")
        tot = time.time() - t0
        # In time: the hook's own run and, off Windows, its background work too (on Windows a settle waits for a
        # quiet relay, Suite.settle, so there only the hook's own time is a bound).
        s.check("sub sessions: grok, a loop of kept parents ends (nothing sent, in time)",
                not any(tunnel_all(x) for x in ("gloop-a", "gloop-b")) and el < 5 and (IS_WIN or tot < 5),
                str([tunnel_all(x) for x in ("gloop-a", "gloop-b")])[:300])
        if IS_WIN:
            return

        # --- Copilot CLI 1.0.115: task with mode background.
        P, S = "csub-main", "csub-agent-1"
        tx = s.tmp / "csub" / "events.jsonl"
        lines = []
        env = {"COPILOT_CLI": "1", "COPILOT_CLI_BINARY_VERSION": "1.0.115"}
        ts = [1795531161898]

        def line(t, data, agent=None):
            rec = dict({"type": t, "data": data}, **({"agentId": agent} if agent else {}))
            rec.update({"id": "e7895550-3728-4d1e-9d27-15d2f75c72e8", "timestamp": "2026-11-24T14:39:22.423Z"})
            return json.dumps(rec, separators=(",", ":"))

        def ev(t, data, agent=None):
            lines.append(line(t, data, agent))
            write(tx, "\n".join(lines) + "\n")

        def start_line(hook, inp):
            return line("hook.start", {"hookInvocationId": "402928cf-3e4d-4b50-800c-503d06c66f54", "hookType": hook, "input": inp})

        def hook_start(hook, inp):
            lines.append(start_line(hook, inp))
            write(tx, "\n".join(lines) + "\n")

        def cop(hook, want, sid=None, write_start=True, **kw):
            sid = sid or P
            ts[0] += 37
            inp = dict({"sessionId": sid, "timestamp": ts[0], "cwd": "/w/proj"}, **kw)
            if write_start:
                hook_start(hook, inp)
            return ("copilot", json.dumps(inp), env, (hook,), want)

        sub = {"agentId": S, "agentType": "general-purpose", "parentAgentId": P}
        steps = [cop("userPromptSubmitted", ("running", None), prompt="MAINTASK start one")]
        want = play(steps, P, "copilot prompt")
        ev("user.message", {"content": "MAINTASK start one"})
        ev("subagent.started", {"toolCallId": "call_1_0", "agentName": "general-purpose", "agentDisplayName": "bgmeasure",
                                "agentDescription": "bg measure", "agentType": "general-purpose", "executionMode": "background"}, S)
        ev("assistant.message", {"content": "Started the sub-agent."})
        ev("assistant.turn_end", {"turnId": "0"})
        steps = [
            cop("agentStop", ("background", None), transcriptPath=str(tx), stopReason="end_turn", stop_hook_active=False),
            cop("subagentStart", ("sub_start", S), transcriptPath=str(tx), agentName="general-purpose", **sub),
            cop("userPromptSubmitted", None, sid=S, prompt="SUBTASK count", **sub),
            cop("agentStop", ("sub_stop", S), sid=S, transcriptPath=str(tx), stopReason="end_turn", stop_hook_active=False, **sub),
            cop("subagentStop", ("sub_stop", S), transcriptPath=str(tx), agentName="general-purpose", response="SUB-DONE",
                stopReason="end_turn", stop_hook_active=False, **sub),
        ]
        want += play(steps, P, "copilot sub-agent")
        ev("subagent.completed", {"toolCallId": "call_1_0", "agentName": "general-purpose", "agentDisplayName": "bgmeasure"}, S)
        note = "<system_notification>\nAgent \"bgmeasure\" (general-purpose) has finished processing and is now idle.\n</system_notification>"
        ev("hook.end", {"hookInvocationId": "6c1f74d3-8d68-4dd0-924f-901e1815a31f", "hookType": "userPromptSubmitted", "success": True})
        ev("system.notification", {"content": note, "kind": {"type": "agent_idle", "agentId": S, "agentType": "general-purpose",
                                                            "displayName": "bgmeasure", "description": "bg measure"}})
        steps = [cop("userPromptSubmitted", ("running", None), prompt=note)]
        want += play(steps, P, "copilot report prompt")
        ev("assistant.message", {"content": "Report: the sub-agent finished."})
        steps = [cop("agentStop", ("done", None), transcriptPath=str(tx), stopReason="end_turn", stop_hook_active=False)]
        want += play(steps, P, "copilot report")
        s.check("sub sessions: copilot, the parent's events", evs(P) == want, str(evs(P)))
        st = state(P, "sub_start")
        s.check("sub sessions: copilot sub_start has no parent (the main session's sub-agent)",
                st and st[0].get("sub") == {"id": S, "type": "general-purpose"}, str(st)[:300])
        s.check("sub sessions: copilot, nothing under the sub-agent's id", not tunnel_all(S) and not relay(S),
                str(tunnel_all(S) + relay(S))[:300])
        s.check("sub sessions: copilot, one relay done of the parent", [r["body"]["ev"] for r in relay(P)] == ["done"],
                str([r["body"]["ev"] for r in relay(P)]))
        s.check("sub sessions: copilot, no session record of the sub-agent", not records(S), str(records(S)))

        # Copilot writes events.jsonl in batches: the sub-agent's line may come after the agentStop hook started
        # (1.0.115, 3 runs of 3), then the hook's own hook.start line. The hook waits for its line: a second at most,
        # 30 here (SIMPLETERM_HOOK_TEST_SETTLE), so that a loaded machine's late lines are not too late. They are
        # appended, as Copilot does it: written anew, the file is empty for a moment, and the hook that looks then
        # takes it for one without hook.start lines, which it does not wait for.
        P = "crace-main"
        tx = s.tmp / "crace" / "events.jsonl"
        lines = []
        play([cop("userPromptSubmitted", ("running", None), prompt="MAINTASK start one")], P, "copilot race prompt")
        ev("user.message", {"content": "MAINTASK start one"})
        ts[0] += 37
        stop = {"sessionId": P, "timestamp": ts[0], "cwd": "/w/proj", "transcriptPath": str(tx), "stopReason": "end_turn",
                "stop_hook_active": False}
        began = run / (P + ".res")  # the hook writes it as it starts to wait
        unlink_q(began)
        p = s.start("copilot", json.dumps(stop), dict(env, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_SETTLE="30"), args=("agentStop",))
        wait_for(began.exists, 30)
        time.sleep(0.3)  # some looks at the record as it is
        waits = [p.poll() is None]
        add_lines(tx, line("subagent.started", {"toolCallId": "call_2_0", "agentName": "general-purpose", "agentDisplayName": "late",
                                                "agentDescription": "late line", "agentType": "general-purpose",
                                                "executionMode": "background"}, "csub-agent-2"),
                  line("assistant.message", {"content": "Started it."}), line("assistant.turn_end", {"turnId": "0"}))
        time.sleep(0.3)
        waits.append(p.poll() is None)
        add_lines(tx, start_line("agentStop", stop))
        s.finish(p)
        wait_for(lambda: len(evs(P)) >= 2, 6)
        s.settle("copilot race: the hook's sends")
        s.check("sub sessions: copilot, a sub-agent line written after the hook started still counts (background, no done)",
                waits == [True, True] and evs(P) == [("running", None), ("background", None)] and not relay(P),
                "waits %s, %s %s" % (waits, evs(P), str(relay(P))[:200]))

        # Its own hook.start line never comes (other hook.start lines are there): after 1 s the hook reads the record
        # as it is and says so in its log, once.
        P = "cnoline-main"
        tx = s.tmp / "cnoline" / "events.jsonl"
        lines = []
        play([cop("userPromptSubmitted", ("running", None), prompt="MAINTASK no line")], P, "copilot no-line prompt")
        ev("user.message", {"content": "MAINTASK no line"})
        ev("assistant.message", {"content": "Done."})
        ev("assistant.turn_end", {"turnId": "0"})
        log0 = s.log_text().count("hook.start")
        t0 = time.time()
        play([cop("agentStop", ("done", None), write_start=False, transcriptPath=str(tx), stopReason="end_turn",
                  stop_hook_active=False)], P, "copilot no-line stop")
        took = time.time() - t0
        logged = [ln for ln in s.log_text().splitlines() if "hook.start" in ln]
        s.check("sub sessions: copilot, no hook.start line of its own: done after the 1 s wait, one log line",
                evs(P) == [("running", None), ("done", None)] and took >= 1.0 and len(logged) == log0 + 1
                and "agentStop" in logged[-1], "%s took=%.2f log=%s" % (evs(P), took, logged[-2:]))

        # --- Antigravity CLI 1.5.16: invoke_subagent (always in the background, a conversation of its own).
        P, S = "f41d4660-7c54-484e-8d2b-51aa2eac1f33", "3013f634-dd4f-45cc-9e16-998a5b47e2b4"
        tp = s.tmp / "asub" / P / "transcript_full.jsonl"
        tsub = s.tmp / "asub" / S / "transcript_full.jsonl"

        def step(f, i, t, **kw):
            rec = dict({"step_index": i, "source": "MODEL", "type": t, "status": "DONE", "created_at": "2026-11-24T14:54:13Z"}, **kw)
            with open(f, "a", newline="") as fh:
                fh.write(json.dumps(rec, separators=(",", ":")) + "\n")

        def sysmsg(sender, content):
            return ("The following is a <SYSTEM_MESSAGE> not actually sent by the user. It is provided by the system as important "
                    "information to pay attention to.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-24T14:54:13Z sender=%s "
                    "priority=MESSAGE_PRIORITY_HIGH content=%s\n</SYSTEM_MESSAGE>" % (sender, content))

        tp.parent.mkdir(parents=True, exist_ok=True)
        tsub.parent.mkdir(parents=True, exist_ok=True)
        step(tp, 0, "USER_INPUT", source="USER_EXPLICIT", content="<USER_REQUEST>\nMAINTASK start one\n</USER_REQUEST>")
        step(tp, 1, "PLANNER_RESPONSE", tool_calls=[{"name": "invoke_subagent", "args": {
            "Prompt": "SUBTASK count {to} \"three\"", "Role": "Measure Helper", "TypeName": "self"}}])
        step(tp, 2, "GENERIC", content="Created At: 2026-11-24T23:54:13+09:00\nCreated the following subagent:\n{\n  \"conversationId\":  "
             "\"%s\",\n  \"logAbsoluteUri\":  \"file:///x/%s/.system_generated/logs/transcript.jsonl\"\n}\nThe subagent will send "
             "you a message when it has completed its task or requires guidance." % (S, S))
        step(tp, 3, "PLANNER_RESPONSE", content="Started the sub-agent; I will report when it is done.")
        step(tsub, 0, "SYSTEM_MESSAGE", source="SYSTEM", content=sysmsg(P, "SUBTASK count {to} \"three\""))
        step(tsub, 1, "PLANNER_RESPONSE", content="SUB-DONE counted one two three.")

        def pre(sid, n, steps0, last, path):
            j = {"conversationId": sid, "workspacePaths": ["/w/agyproj"], "transcriptPath": str(path), "modelName": "m",
                 "artifactDirectoryPath": "/x/art", "hookEventName": "PreInvocation", "invocationNum": n,
                 "initialNumSteps": steps0, "lastUserInput": last}
            return json.dumps(j)

        def stop_(sid, idle, last, path):
            return agy_stop(conversationId=sid, transcriptPath=str(path), executionNum=0, fullyIdle=idle, lastUserInput=last,
                            continuationActive=False, error="", hookEventName="Stop")

        t0 = time.time()
        steps = [
            ("agy", pre(P, 0, 1, "MAINTASK start one", tp), {}, ("PreInvocation",), ("running", None)),
            ("agy", pre(S, 0, 0, "", tsub), {}, ("PreInvocation",), None),
            ("agy", stop_(P, False, "MAINTASK start one", tp), {}, ("Stop",), ("background", None)),
            ("agy", stop_(S, True, "", tsub), {}, ("Stop",), ("sub_stop", S)),
        ]
        want = play(steps, P, "agy sub-agent")
        bg = state(P, "background")
        s.check("sub sessions: agy, the main pause names the sub-agent (turn.bg)",
                bg and [(b.get("kind"), b.get("id"), b.get("name"), b.get("desc")) for b in (bg[0].get("turn") or {}).get("bg", [])]
                == [("subagent", S, "self", "Measure Helper")], str(bg[0].get("turn") if bg else bg)[:400])
        s.settle("agy: the pause")
        s.check("sub sessions: agy, no done for a pause with a sub-agent", ("done", None) not in evs(P), str(evs(P)))
        step(tp, 4, "SYSTEM_MESSAGE", source="SYSTEM",
             content=sysmsg("system", "Subagent %s has gone idle. This was the subagent's most recent response: SUB-DONE" % S))
        steps = [
            ("agy", pre(P, 0, 4, "MAINTASK start one", tp), {}, ("PreInvocation",), ("running", None)),
            ("agy", stop_(P, True, "MAINTASK start one", tp), {}, ("Stop",), ("done", None)),
        ]
        step(tp, 5, "PLANNER_RESPONSE", content="Report: the sub-agent finished.")
        want += play(steps, P, "agy report")
        s.check("sub sessions: agy, the parent's events", evs(P) == want, str(evs(P)))
        d = [r.get("plain_json") or {} for r in relay(P) if r["body"]["ev"] == "done"]
        s.check("sub sessions: agy, the report turn of a sub-agent is a task's (by task)",
                d and (d[0].get("turn") or {}).get("by") == "task", str(d[0].get("turn") if d else d)[:300])
        s.check("sub sessions: agy, nothing under the sub-agent's id", not tunnel_all(S) and not relay(S),
                str(tunnel_all(S) + relay(S))[:300])
        s.check("sub sessions: agy, one relay done of the parent", [r["body"]["ev"] for r in relay(P)] == ["done"],
                str([r["body"]["ev"] for r in relay(P)]))
        s.check("sub sessions: agy, no session record of the sub-agent", not records(S), str(records(S)))
        # A sub-agent's first model call before its record has a line (no transcript yet) is still not a session.
        S2 = "5a0c1d2e-0000-4000-8000-000000000002"
        s.run("agy", pre(S2, 0, 0, "", s.tmp / "asub" / S2 / "none.jsonl"), {}, args=("PreInvocation",))
        s.settle("agy: a sub-agent's first model call")
        s.check("sub sessions: agy, a first call with no steps and no input sends nothing", not tunnel_all(S2) and not relay(S2),
                str(tunnel_all(S2))[:300])
    finally:
        tun.terminate()
        tun.wait(5)


def t_v2_sessions(s):
    """SimpleTerm if/session-record#files: the session records of SimpleTerm sessions."""
    s.setup([(LINK_A, {"push": "disabled"})])
    sd = s.home / ".simpleterm" / "sessions" / "claude-code"
    sid = "872e63d5-f55f-46fa-93db-a0062d1259fb"
    env = {"SIMPLETERM": "1"}
    ev = lambda name, **kw: json.dumps(dict({"session_id": sid, "cwd": "/home/me/api", "hook_event_name": name, "permission_mode": "acceptEdits"}, **kw))
    s.run("claude", ev("UserPromptSubmit", prompt="Run the tests"), env)
    rec = sd / (sid + ".json")
    beat = sd / (sid + ".beat")
    j = json.loads(rec.read_text()) if rec.exists() else {}
    s.check("session: record on a prompt", j.get("sid") == sid and j.get("state") == "running" and j.get("last_prompt") == "Run the tests"
            and j.get("dir") == "/home/me/api" and j.get("pm") == "acceptEdits" and j.get("title") == "Run the tests" and j.get("title_src") == "prompt", str(j))
    if not IS_WIN:  # Unix modes; the PowerShell hook runs on Windows (as in t_log)
        s.check("session: modes 700/600", oct(sd.stat().st_mode & 0o777) == "0o700" and oct(rec.stat().st_mode & 0o777) == "0o600")
    old = time.time() - 20
    os.utime(beat, (old, old))
    s.run("claude", ev("PostToolUse", tool_name="Bash", tool_input={"command": "ls"}), env)
    s.check("session: .beat not touched again within 30 s", abs(beat.stat().st_mtime - old) < 1, str(beat.stat().st_mtime - old))
    (s.home / ".simpleterm" / "run" / "sess-v2.beatts").exists()
    old = time.time() - 40
    os.utime(beat, (old, old))
    s.run("claude", ev("PostToolUse", tool_name="Bash", tool_input={"command": "ls"}), env)
    s.check("session: .beat touched when 30 s old", beat.stat().st_mtime > old + 10)
    os.utime(beat, (old, old))
    s.run("claude", ev("UserPromptSubmit", prompt="again"), env)
    s.check("session: a prompt always touches .beat", beat.stat().st_mtime > old + 10)
    s.run("claude", ev("Stop", last_assistant_message="done", stop_hook_active=False), env)
    j = json.loads(rec.read_text())
    s.check("session: idle at the turn's end, first prompt kept as title", j.get("state") == "idle" and j.get("title") == "Run the tests" and j.get("last_prompt") == "again", str(j))
    s.check("session: the turn's last words", j.get("last_words") == "done", str(j))
    s.run("claude", ev("UserPromptSubmit", prompt="and now?"), env)
    s.check("session: a prompt after the last words takes their place", "last_words" not in json.loads(rec.read_text()), rec.read_text())
    s.run("claude", ev("Stop", last_assistant_message="**가" * 400 + "\nend", stop_hook_active=False), env)
    j = json.loads(rec.read_text())
    s.check("session: long last words are cut, the record stays within 4096 bytes",
            0 < len(j.get("last_words", "")) <= 200 and len(j["last_words"].encode()) <= 800 and "\n" not in j["last_words"]
            and len(rec.read_bytes()) <= 4096, str(j)[:400])
    s.run("claude", ev("SessionEnd", reason="exit"), env)
    s.check("session: .ended at SessionEnd", (sd / (sid + ".ended")).exists())
    s.run("claude", ev("UserPromptSubmit", prompt="resumed"), env)
    s.check("session: a resumed session drops .ended", not (sd / (sid + ".ended")).exists())
    fut = time.time() + 30
    os.utime(beat, (fut, fut))
    s.run("claude", ev("SessionEnd", reason="exit"), env)
    s.check("session: a late SessionEnd (newer .beat) does not mark it ended", not (sd / (sid + ".ended")).exists())
    # mdl and eff (SimpleTerm if/session-record#fields, if/hook-events-identification#model): SessionStart names the
    # model before any prompt, its effort comes from the settings; PostModelSwitch rewrites them, the state stays.
    cl = s.home / ".claude"
    cl.mkdir(exist_ok=True)
    (cl / "settings.json").write_text(json.dumps({"effortLevel": "high", "modelSettings": {"claude-opus-5-5": {"effortLevel": "xhigh"}}}))
    menv = dict(env, CLAUDE_CODE_EFFORT_LEVEL="", CLAUDE_CONFIG_DIR="")
    ms = "6a0d1c2e-0000-4000-8000-00000000a0de"
    mev = lambda name, **kw: json.dumps(dict({"session_id": ms, "cwd": "/home/me/api", "hook_event_name": name}, **kw))
    s.run("claude", mev("SessionStart", source="startup", model="claude-opus-5-5"), menv)
    j = json.loads((sd / (ms + ".json")).read_text()) if (sd / (ms + ".json")).exists() else {}
    s.check("session: SessionStart's model and the settings' effort before any prompt",
            j.get("mdl") == "claude-opus-5-5" and j.get("eff") == "xhigh" and j.get("state") == "idle", str(j))
    (sd / (ms + ".json")).write_text(json.dumps(dict(j, last_at=1793232000), separators=(",", ":")) + "\n")
    s.run("claude", mev("PostModelSwitch", from_model="claude-opus-5-5", to_model="claude-fable-5-2"), menv)
    j = json.loads((sd / (ms + ".json")).read_text())
    s.check("session: PostModelSwitch rewrites mdl and eff, the state and the time of the last turn stay",
            j.get("mdl") == "claude-fable-5-2" and j.get("eff") == "high" and j.get("state") == "idle" and j.get("last_at") == 1793232000, str(j))
    s.run("claude", mev("UserPromptSubmit", prompt="go"), menv)
    j = json.loads((sd / (ms + ".json")).read_text())
    s.check("session: a prompt keeps the model it cannot read again", j.get("mdl") == "claude-fable-5-2" and j.get("state") == "running", str(j))
    for f in sd.glob(ms + ".*"):
        f.unlink()
    # Codex 0.165's SessionEnd: session_id, transcript_path, cwd, hook_event_name and reason
    # ("other", the only value) [measured]; nothing printed.
    cd = s.home / ".simpleterm" / "sessions" / "codex"
    cx = "019a5c3e-0000-7000-8000-00000000c0de"
    cev = lambda name, **kw: json.dumps(dict({"session_id": cx, "transcript_path": None, "cwd": "/w/repo", "hook_event_name": name}, **kw))
    s.run("codex", cev("UserPromptSubmit", turn_id="t1", prompt="Fix it", model="gpt-5.5", permission_mode="default"), env)
    j = json.loads((cd / (cx + ".json")).read_text()) if (cd / (cx + ".json")).exists() else {}
    s.check("session: codex record has the hook's model", j.get("mdl") == "gpt-5.5", str(j))
    rc, out, err, el = s.run("codex", cev("SessionEnd", reason="other"), env)
    s.check("session: codex .ended at SessionEnd, nothing printed",
            (cd / (cx + ".json")).exists() and (cd / (cx + ".ended")).exists() and out.strip() == "" and el < 3, "%r %.2fs" % (out, el))
    # Quit before any prompt: SessionEnd only, no record, no lone mark (the keep counts records).
    nr = "019a5c3e-0000-7000-8000-00000000beef"
    s.run("codex", json.dumps({"session_id": nr, "transcript_path": None, "cwd": "/w/repo", "hook_event_name": "SessionEnd", "reason": "other"}), env)
    s.check("session: no .ended for a session without a record", not (cd / (nr + ".ended")).exists())
    shutil.rmtree(cd, ignore_errors=True)  # the retention case below counts every agent's records
    s.run("claude", json.dumps({"session_id": "s:1", "cwd": "/w", "hook_event_name": "UserPromptSubmit", "prompt": "x"}), env)
    name = hashlib.sha256(b"s:1").hexdigest()[:32]
    s.check("session: an id with ':' -> sha256 name", (sd / (name + ".json")).exists() and json.loads((sd / (name + ".json")).read_text()).get("sid") == "s:1")
    s.run("claude", json.dumps({"session_id": "no-st", "cwd": "/w", "hook_event_name": "UserPromptSubmit", "prompt": "x"}))
    s.check("session: one begun outside SimpleTerm is recorded alike", (sd / "no-st.json").exists())
    shutil.rmtree(s.home / ".simpleterm" / "links", ignore_errors=True)
    s.run("claude", json.dumps({"session_id": "no-link", "cwd": "/w", "hook_event_name": "UserPromptSubmit", "prompt": "x"}))
    s.run("claude", json.dumps({"session_id": "no-link", "cwd": "/w", "hook_event_name": "Stop", "last_assistant_message": "All done."}))
    rec = json.loads((sd / "no-link.json").read_text()) if (sd / "no-link.json").exists() else {}
    s.check("session: and while no app is linked: its last words are there as one connects",
            rec.get("last_words") == "All done." and rec.get("state") == "idle", str(rec))
    if not IS_WIN:
        s.run("opencode", json.dumps({"hook_event_name": "UserPromptSubmit", "session_id": "ses_oc2", "cwd": "/w", "oc": "2"}), env)
        s.check("session: none for OpenCode 2.x (D14)", not (s.home / ".simpleterm" / "sessions" / "opencode").exists())
    # Retention: 30 days by the later of .beat and the record, 200 at most.
    for f in sd.iterdir():
        f.unlink()
    now = time.time()
    for i in range(205):
        r = sd / ("r%03d.json" % i)
        r.write_text("{}")
        t = now - 3600 - i * 60
        os.utime(r, (t, t))
    olds = sd / "old.json"
    olds.write_text("{}")
    os.utime(olds, (now - 40 * 86400,) * 2)
    keep = sd / "keep.json"
    keep.write_text("{}")
    os.utime(keep, (now - 40 * 86400,) * 2)
    (sd / "keep.beat").write_text("")
    kf = s.home / ".simpleterm" / "run" / "sessions.keep"
    if kf.exists():
        kf.unlink()
    s.run("claude", ev("UserPromptSubmit", prompt="retention"), env)
    names = {f.name for f in sd.iterdir() if f.name.endswith(".json")}
    s.check("retention: 200 at most, the oldest go", len(names) == 200 and "r204.json" not in names and "r000.json" in names, str(len(names)))
    s.check("retention: an old record with a fresh .beat stays, an old one goes", "keep.json" in names and "old.json" not in names, str(sorted(names)[:5]))


def t_v2_mux(s):
    """SimpleTerm if/event-v2#common-fields, if/hook-events-identification#identification: `mux` and `pane` from the hook
    environment (herdr: HERDR_ENV=1 with HERDR_PANE_ID; tmux and screen first, as the nearer multiplexer),
    `pane` right after `mux`, the same on the relay and the tunnel and in the tunnel's states; the session
    record names the multiplexer but never the pane (SimpleTerm if/session-record#fields)."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "disabled"})],
                conf={"claude_wait": 5})
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="suppressed", unknown_error="unknown")}})
        herdr = {"HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p3"}
        tmux = {"TMUX": "/tmp/tmux-1000/default,4242,0", "TMUX_PANE": "%13"}
        cases = [  # (session, hook environment, mux, pane)
            ("mx-none", {}, None, None),
            ("mx-herdr", herdr, "herdr", "w1:p3"),
            ("mx-herdr-no-env", {"HERDR_PANE_ID": "w1:p3"}, None, None),
            ("mx-herdr-env-0", {"HERDR_ENV": "0", "HERDR_PANE_ID": "w1:p3"}, None, None),
            ("mx-herdr-no-pane", {"HERDR_ENV": "1"}, None, None),
            ("mx-herdr-empty-pane", {"HERDR_ENV": "1", "HERDR_PANE_ID": ""}, None, None),
            ("mx-pane-64", dict(herdr, HERDR_PANE_ID="p" * 64), "herdr", "p" * 64),
            ("mx-pane-65", dict(herdr, HERDR_PANE_ID="p" * 65), "herdr", None),
            ("mx-pane-space", dict(herdr, HERDR_PANE_ID="w1 p3"), "herdr", None),
            ("mx-pane-quote", dict(herdr, HERDR_PANE_ID='w1"p3'), "herdr", None),
            ("mx-pane-non-ascii", dict(herdr, HERDR_PANE_ID="w1:pé"), "herdr", None),
            ("mx-tmux", tmux, "tmux", "%13"),
            ("mx-tmux-no-pane", {"TMUX": tmux["TMUX"]}, "tmux", None),
            ("mx-tmux-in-herdr", dict(herdr, **tmux), "tmux", "%13"),
            ("mx-screen-in-herdr", dict(herdr, STY="4242.pts-0.box"), "screen", None),
            ("mx-zellij", {"ZELLIJ": "0", "ZELLIJ_PANE_ID": "3"}, "zellij", "terminal_3"),
            ("mx-zellij-no-pane", {"ZELLIJ": "0"}, "zellij", None),
            ("mx-zellij-bad-pane", {"ZELLIJ": "0", "ZELLIJ_PANE_ID": "plugin_1"}, "zellij", None),
            ("mx-zellij-no-env", {"ZELLIJ_PANE_ID": "3"}, None, None),
        ]
        for sid, env, _, _ in cases:
            s.run("claude", v2_perm(session=sid), env)

        def plains(recs, ev):
            got = {}
            for r in recs:
                if r["path"] == "/v1/ingest" and r.get("body", {}).get("ev") == ev and r.get("plain"):
                    got[(r.get("plain_json") or {}).get("sid")] = r["plain"]
            return got
        wait_for(lambda: len(plains(tctl("/_ctl/records")["records"], "permission")) >= len(cases), 15)
        links = (("relay", plains(s.records(), "permission")), ("tunnel", plains(tctl("/_ctl/records")["records"], "permission")))
        for sid, env, mux, pane in cases:
            for where, got in links:
                raw = got.get(sid)
                j = json.loads(raw) if raw else {}
                ok = raw is not None and j.get("mux") == mux and j.get("pane") == pane
                if pane:
                    ok = ok and ('"mux":"%s","pane":"%s",' % (mux, pane)) in raw
                s.check("mux %s: %s has mux %s, pane %s" % (sid, where, mux, pane), ok, str(raw)[:300])
        # A SimpleTerm session's prompt: the tunnel's state event and the session record.
        sd = s.home / ".simpleterm" / "sessions" / "claude-code"
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="suppressed", unknown_error="unknown")}})
        recs = (("mx-rec-herdr", herdr, "herdr", "w1:p3"), ("mx-rec-tmux", tmux, "tmux", "%13"), ("mx-rec-none", {}, None, None),
                ("mx-rec-zellij", {"ZELLIJ": "0", "ZELLIJ_PANE_ID": "3"}, "zellij", "terminal_3"))
        for sid, env, _, _ in recs:
            s.run("claude", json.dumps({"session_id": sid, "cwd": "/w", "hook_event_name": "UserPromptSubmit", "prompt": "go"}), dict(env, SIMPLETERM="1"))
        wait_for(lambda: len(plains(tctl("/_ctl/records")["records"], "state")) >= len(recs), 10)
        states = plains(tctl("/_ctl/records")["records"], "state")
        for sid, env, mux, pane in recs:
            j = json.loads(states[sid]) if sid in states else {}
            s.check("mux %s: state has mux %s, pane %s" % (sid, mux, pane), sid in states and j.get("mux") == mux and j.get("pane") == pane, str(states.get(sid))[:300])
            rec = sd / (sid + ".json")
            r = json.loads(rec.read_text()) if rec.exists() else None
            s.check("mux %s: session record has mux %s and no pane" % (sid, mux), r is not None and r.get("mux") == mux and "pane" not in r, str(r)[:300])
        # The events a hook run sends after its first: the result of a decision (`resolved`) …
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown",
                                                           decisions=[{"decision": "allow", "after": 0.5, "dext": {"act": "allow"}}])}})
        rc, out, err, el = s.run("claude", v2_perm(session="mx-res-herdr"), herdr)
        wait_for(lambda: plains(tctl("/_ctl/records")["records"], "resolved"), 10)
        raw = plains(tctl("/_ctl/records")["records"], "resolved").get("mx-res-herdr")
        s.check("mux mx-res-herdr: resolved has mux herdr, pane w1:p3",
                behavior(out).get("behavior") == "allow" and raw is not None and '"mux":"herdr","pane":"w1:p3",' in raw, out + str(raw)[:300])
        # … a turn's end (`done`), inside tmux …
        tctl("/_ctl/reset", {})
        s.run("claude", json.dumps({"session_id": "mx-done-tmux", "cwd": "/w", "hook_event_name": "Stop", "stop_hook_active": False,
                                    "last_assistant_message": "Done."}), tmux)
        wait_for(lambda: plains(tctl("/_ctl/records")["records"], "done"), 20)
        raw = plains(tctl("/_ctl/records")["records"], "done").get("mx-done-tmux")
        s.check("mux mx-done-tmux: done has mux tmux, pane %13", raw is not None and '"mux":"tmux","pane":"%13",' in raw, str(raw)[:300])
        if not IS_WIN:
            # … and a usage report (Copilot's quota file, sh only).
            ev = write(s.tmp / "mxcop" / "events.jsonl", COPILOT_QUOTA_LINE + "\n")
            tctl("/_ctl/reset", {})
            s.run("copilot", json.dumps({"hookName": "agentStop", "sessionId": "mx-use-herdr", "cwd": "/w/c", "transcriptPath": str(ev)}), herdr, args=("agentStop",))
            wait_for(lambda: plains(tctl("/_ctl/records")["records"], "usage"), 20)
            raw = plains(tctl("/_ctl/records")["records"], "usage").get("mx-use-herdr")
            s.check("mux mx-use-herdr: usage has mux herdr, pane w1:p3", raw is not None and '"mux":"herdr","pane":"w1:p3",' in raw, str(raw)[:300])
    finally:
        tun.terminate()
        tun.wait(5)
    if not NODE or IS_WIN:
        return
    # Through the OpenCode plugin, which hands the hook its own environment: the service keeps its first TUI's
    # (mux unknown, no pane).
    d = str(s.tmp)
    ask2 = {"id": "e1", "type": "permission.asked", "location": {"directory": d},
            "data": {"id": "per_m2", "sessionID": "ses_m2", "action": "shell", "resources": ["npm run build"], "save": ["npm *"]}}
    for kind, ev, mux, pane in (("v2", ask2, "unknown", None),):
        s.setup([(LINK_A, {"push": "disabled"})])
        node_plugin(s, kind, {"directory": d, "env": herdr, "steps": [{"event": ev}], "wait": 3000})
        p = (wait_for(lambda: ingests(s, "permission"), 10) or [{}])[0].get("plain_json") or {}
        s.check("mux opencode %s plugin inside herdr: mux %s, pane %s" % (kind, mux, pane), p.get("mux") == mux and p.get("pane") == pane, str(p)[:300])


TAB_PS = r'''#!/bin/sh
# Stand-in ps for the tab identity cases: ps.d/<pid>/{ppid,comm,args,env,tty} beside it.
d=${0%/*}/ps.d
E='' fields='' pid='' all=''
while [ $# -gt 0 ]; do
  case $1 in
    -E) E=1 ;;
    -o) shift; fields="$fields $1" ;;
    -p) shift; pid=$1 ;;
    -U) shift; all=1 ;;
  esac
  shift
done
show() {
  out=''
  for f in $fields; do
    case $f in
      pid=) v=$1 ;;
      ppid=) v=$(cat "$d/$1/ppid") ;;
      comm=) v=$(cat "$d/$1/comm") ;;
      tty=) v=$(cat "$d/$1/tty" 2>/dev/null || echo '??') ;;
      args= | command=) v=$(cat "$d/$1/args"); [ -n "$E" ] && [ -f "$d/$1/env" ] && v="$v $(tr '\n' ' ' <"$d/$1/env")" ;;
    esac
    out="$out${out:+ }$v"
  done
  printf '%s\n' "$out"
}
if [ -n "$all" ]; then
  for x in "$d"/*; do show "${x##*/}"; done
  exit 0
fi
[ -d "$d/$pid" ] || exit 1
show "$pid"
'''
TAB_TMUX = r'''#!/bin/sh
# Stand-in tmux: tmux.d/pane.<pane> (the session id) and tmux.d/clients beside it.
d=${0%/*}/tmux.d
case " $* " in
  *" display-message "*)
    t=''
    while [ $# -gt 0 ]; do [ "$1" = -t ] && t=$2; shift; done
    cat "$d/pane.$t" 2>/dev/null || exit 1 ;;
  *" list-clients "*) cat "$d/clients" ;;
  *) exit 1 ;;
esac
'''
MK_A = "st1-0123456789abcdef"
MK_B = "st1-fedcba9876543210"
MK_C = "st1-00000000000000c0"


def merged(*ds):
    r = {}
    for d in ds:
        r.update(d)
    return r


TAB_ZELLIJ = r"""#!/bin/sh
# A stand-in zellij: its session's clients, as "zellij action list-clients" prints them.
[ "$*" = "action list-clients" ] || exit 2
cat "${0%/*}/zellij.d/clients"
"""


# --- what a sub-agent asks: the same scenarios for every agent ------------------------------------------------------

SUB_HELD = ("the session waits", None)
# A stand-in agent: it runs the hook commands it is told, as its children, and goes on beside those that wait.
SUB_STAND = """import json, os, subprocess, sys
for l in sys.stdin:
    j = json.loads(l)
    p = subprocess.Popen(j["argv"], stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=j["env"])
    p.stdin.write(j["input"].encode())
    p.stdin.close()
    if j["wait"]:
        p.wait()
    print(p.pid, flush=True)
"""


class SubAgent:
    """A coding agent with a session, its sub-agents and the windows they ask in, told of as this agent does: by its hooks, its
    records, its screen. The scenarios (SUB_SCENARIOS) know none by name; what one cannot tell is said here."""
    name = ""
    conf = {}
    subs = ("sub-a", "sub-b")
    holds = 0  # seconds for which its hook waits for an answer before the window has the request
    sees_allowed = True  # that a call was allowed shows before it ends

    def __init__(self, s):
        self.s = s
        self.cmd = {}  # the call each asker has open
        self.open = []  # whose windows stand, the one in front first
        self.n = 0
        self.dir = s.tmp / ("subs-" + self.name)
        shutil.rmtree(self.dir, ignore_errors=True)
        self.dir.mkdir(parents=True)
        self.extra = dict(NEEDS_REPLY, SIMPLETERM="1", LC_SIMPLETERM_TAB="st1-00000000000000a1", SIMPLETERM_HOOK_TEST="1",
                          SIMPLETERM_HOOK_TEST_SUB_GRACE="1.2", SIMPLETERM_HOOK_TEST_HW_EVERY="0.1", SIMPLETERM_HOOK_TEST_HW_FIRST="4",
                          SIMPLETERM_HOOK_TEST_HW_BEHIND="1", SIMPLETERM_HOOK_TEST_PW_EVERY="0.2", SIMPLETERM_HOOK_TEST_PW_FIRST="4")
        self.begin()
        self.p = s.popen([sys.executable, "-I", "-c", SUB_STAND], stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=s.env(self.extra), cwd=str(s.tmp))
        self.began()

    def hook(self, d, args=(), agent=None, wait=True, **env):
        """Runs a hook command; returns its process id."""
        line = {"argv": list(self.s.argv) + [agent or self.name] + list(args), "env": self.s.env(dict(self.extra, **env)),
                "input": d if isinstance(d, str) else json.dumps(d), "wait": wait}
        self.p.stdin.write((json.dumps(line) + "\n").encode())
        self.p.stdin.flush()
        return int(self.p.stdout.readline())

    def begin(self):
        pass

    def began(self):
        pass

    def sub(self, who):
        """The session starts a sub-agent."""

    def ask(self, who, cmd):
        """who (None: the session itself) is about to run cmd, and asks: its window comes up, or waits behind another's."""
        self.cmd[who] = cmd
        self.n += 1
        self.asks(who, cmd)
        self.open.append(who)
        self.shown()

    def works(self, who, cmd):
        """who runs cmd, which the user's rules allow."""
        self.cmd[who] = cmd
        self.n += 1

    def allow(self, who):
        """The user allows it at the window. The call runs."""
        self.close(who, True)

    def refuse(self, who):
        """The user turns it down at the window. who goes on."""
        self.close(who, False)

    def close(self, who, yes):
        self.open.remove(who)
        self.shown()
        self.answered(who, yes)

    def shown(self):
        """The windows on the screen changed."""

    def answered(self, who, yes):
        pass

    def ran(self, who):
        """Its call has ended."""

    def ends(self, who):
        """A sub-agent ends."""

    def turn(self):
        """The session's turn ends, its sub-agents go on."""

    def prompt(self):
        """The user's next prompt."""

    def kill(self):
        self.p.kill()
        self.p.wait(5)

    def quit(self):
        if self.p.poll() is None:
            self.p.stdin.close()
            self.p.wait(10)


class SubClaude(SubAgent):
    """Claude Code 2.1.357: every request names who asks; its session file says that a window stands and since when, not whose, and
    changes nothing from one window to the next; a sub-agent's transcript has the result of a call that was turned down."""
    name = "claude"
    subs = ("a42a3936ffcdae563", "b42a3936ffcdae563")

    def began(self):
        self.files = self.s.home / ".claude" / "sessions"
        shutil.rmtree(self.files, ignore_errors=True)
        self.files.mkdir(parents=True)
        self.state("busy")

    def state(self, status, at=None, waits="permission prompt"):
        self.now, at = status, at or int(time.time() * 1000)
        t = self.files / ("%d.tmp" % self.p.pid)
        t.write_text(json.dumps({"pid": self.p.pid, "sessionId": "win-1", "cwd": "/w", "status": status,
                                 "waitingFor": waits if status == "waiting" else None, "statusUpdatedAt": at}))
        replace_q(t, self.files / ("%d.json" % self.p.pid))
        return at

    def shown(self):
        want = "waiting" if self.open else "busy"
        if want != self.now:
            self.state(want)

    def who(self, who):
        return dict(transcript_path=str(self.dir / "win-1.jsonl"), **(dict(agent_id=who, agent_type="general-purpose") if who else {}))

    def line(self, who, content):
        f = self.dir / "win-1" / "subagents" / ("agent-%s.jsonl" % who)
        f.parent.mkdir(parents=True, exist_ok=True)
        with f.open("a") as o:
            o.write(json.dumps({"type": "assistant", "agentId": who, "message": {"content": [content]}}, separators=(",", ":"), ensure_ascii=False) + "\n")

    def request(self, who, cmd, wait=True):
        if who:
            self.line(who, {"type": "tool_use", "id": "toolu_%d" % self.n, "name": "Bash", "input": {"command": cmd}})
        return self.hook(v2_perm(cmd, session="win-1", **self.who(who)), wait=wait)

    def asks(self, who, cmd):
        self.request(who, cmd, wait=bool(who))

    def works(self, who, cmd):
        super().works(who, cmd)
        self.request(who, cmd)

    def answered(self, who, yes):
        if who and not yes:
            self.line(who, {"type": "tool_result", "tool_use_id": "toolu_%d" % self.n, "content": "The user doesn't want to proceed"})

    def ran(self, who):
        d = json.loads(v2_perm(self.cmd[who], session="win-1", **self.who(who)))
        d.pop("permission_suggestions", None)
        self.hook(dict(d, hook_event_name="PostToolUse", tool_response={"stdout": ""}))

    def event(self, name, **kw):
        self.hook(cc_event("win-1", name, transcript_path=str(self.dir / "win-1.jsonl"), **kw))

    def ends(self, who):
        self.event("SubagentStop", agent_id=who, agent_type="general-purpose", stop_hook_active=False, last_assistant_message="ok")

    def turn(self):
        self.event("Stop", stop_hook_active=False, last_assistant_message="Started a helper.", background_tasks=[], session_crons=[])

    def prompt(self):
        self.event("UserPromptSubmit", prompt="and now?")


class SubCodex(SubAgent):
    """Codex 0.177.4: every request names who asks, and its hook holds it; then the window has it. Esc there ends the sub-agent's turn,
    which its rollout says. A call that was allowed there is not to be seen until it ends."""
    name = "codex"
    subs = ("01a2a183-3025-7490", "01a2a183-3025-7491")
    conf = {"codex_wait": 2}
    holds = 2
    sees_allowed = False

    def d(self, who, name, **kw):
        roll = self.dir / ("rollout-%s.jsonl" % (who or "main"))
        if not roll.exists():
            roll.write_text(json.dumps({"type": "session_meta"}) + "\n")
        return dict({"session_id": "cxsub", "turn_id": "t1", "transcript_path": str(roll), "cwd": "/w/repo", "permission_mode": "default", "model": "gpt",
                     "hook_event_name": name}, **(dict(kw, agent_id=who, agent_type="default") if who else kw))

    def asks(self, who, cmd):
        self.at = time.time()
        self.hook(self.d(who, "PermissionRequest", tool_name="Bash", tool_input={"command": cmd}), wait=False)

    def close(self, who, yes):
        time.sleep(max(self.at + self.holds + 0.7 - time.time(), 0))  # (no window before that)
        super().close(who, yes)

    def answered(self, who, yes):
        if not yes:
            with (self.dir / ("rollout-%s.jsonl" % (who or "main"))).open("a") as f:
                f.write(json.dumps({"type": "event_msg", "payload": {"type": "turn_aborted", "reason": "interrupted"}}, separators=(",", ":")) + "\n")

    def ran(self, who):
        self.hook(self.d(who, "PostToolUse", tool_name="Bash", tool_input={"command": self.cmd[who]}, tool_response="ok"))

    def ends(self, who):
        self.hook(self.d(who, "SubagentStop", stop_hook_active=False))

    def turn(self):
        self.hook(self.d(None, "Stop", stop_hook_active=False, last_assistant_message="Started a helper."))

    def prompt(self):
        self.hook(self.d(None, "UserPromptSubmit", turn_id="t2", prompt="and now?"))


class SubOpenCode(SubAgent):
    """OpenCode 2.x: a sub-agent is a session of its own, with its parent; the hook holds the request beside the window, and the bridge
    tells of every answer: it ends the hook, or sends ReqEnd."""
    name = "opencode"
    subs = ("ses_child1", "ses_child2")
    conf = {"opencode_wait": 2}
    holds = 2

    def d(self, who, name, **kw):
        return dict({"session_id": who or "ses_root1", "cwd": "/w/o", "oc": "2", "hook_event_name": name},
                    **(dict(kw, parent_session_id="ses_root1") if who else kw))

    def asks(self, who, cmd):
        self.req = getattr(self, "req", {})
        rid = "per_%d" % self.n
        self.req[who] = (rid, self.hook(self.d(who, "PermissionRequest", tool_name="bash", tool_input={"command": cmd}, request_id=rid), wait=False), time.time())

    def answered(self, who, yes):
        rid, pid, at = self.req[who]
        if time.time() - at < self.holds - 0.5:
            os.kill(pid, signal.SIGTERM)
        else:
            self.hook(self.d(who, "ReqEnd", request_id=rid))

    def turn(self):
        self.hook(self.d(None, "Stop", last_assistant_message="Started a helper."))

    def prompt(self):
        self.hook(self.d(None, "UserPromptSubmit", prompt="and now?"))


class SubAgy(SubAgent):
    """Antigravity CLI 1.6.3: a hook before every call, none for a window: the pane shows it, a sub-agent's as a strip with its command."""
    name = "agy"
    subs = ("sa-sub", "sa-sub2")
    chain = {100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 80, "comm": "agy", "args": "agy"}, 80: {"ppid": 70, "comm": "-zsh"},
             70: {"ppid": 1, "comm": "tmux", "args": "tmux new -s w"}}

    def begin(self):
        tab_bin(self.dir, procs=self.chain)
        write(self.dir / "tmux", PW_FAKE).chmod(0o755)
        self.shown()
        self.extra.update(TMUX=str(self.s.tmp / "tmux-sock") + ",4242,0", TMUX_PANE="%5", SIMPLETERM_HOOK_TEST_IDBIN=str(self.dir),
                          SIMPLETERM_HOOK_TEST_IDPPID="100")

    def shown(self):
        front = self.open[0] if self.open else ""
        write(self.dir / "screens" / "last", AGY_WORK if front == "" else AGY_WINDOW if front is None
              else AGY_STRIP % self.cmd[front].replace("\n", "\n┃ "))

    def call(self, who, cmd):
        self.hook(agy_input("run_command", {"CommandLine": cmd}, {"conversationId": who or "sa-main", "rootConversationId": "sa-main", "stepIdx": self.n}),
                  args=("PreToolUse",))

    def asks(self, who, cmd):
        self.call(who, cmd)

    def works(self, who, cmd):
        super().works(who, cmd)
        self.call(who, cmd)

    def ran(self, who):
        self.hook({"conversationId": who or "sa-main", "rootConversationId": "sa-main", "workspacePaths": ["/w/p"], "invocationNum": 1}, args=("PreInvocation",))

    def ends(self, who):
        self.hook({"conversationId": who or "sa-main", "rootConversationId": "sa-main", "workspacePaths": ["/w/p"], "fullyIdle": bool(who),
                   "terminationReason": "NO_TOOL_CALL", "error": ""}, args=("Stop",))

    def turn(self):
        self.ends(None)

    def prompt(self):
        self.hook({"conversationId": "sa-main", "rootConversationId": "sa-main", "workspacePaths": ["/w/p"], "invocationNum": 0, "initialNumSteps": 1,
                   "lastUserInput": "and now?"}, args=("PreInvocation",))

    def kill(self):
        super().kill()
        shutil.rmtree(self.dir / "screens")  # (its pane is gone)


class SubGrok1(SubAgent):
    """Grok Build 1.0.104: the prompt's notification names the session alone and no call; events.jsonl of whoever asks says when the prompt
    came up and when it was answered."""
    name = "grok 1"
    subs = ("01a2308a-5555-7bf1-a82d-ce9fadd561c7", "01a2308a-6666-7bf1-a82d-ce9fadd561c7")
    top = "01a2308a-7777-7bf1-a82d-ce9fadd561c7"

    def path(self, sid):
        return str(self.dir / sid / "updates.jsonl")

    def h(self, who, event, snake, **kw):
        self.k = getattr(self, "k", 0) + 1
        sid = who or self.top
        d = {"sessionId": sid, "session_id": sid, "cwd": "/w/g", "workspaceRoot": "/w/g", "hookEventName": snake, "hook_event_name": event,
             "timestamp": "2026-12-01T08:%02d:%02d.0Z" % divmod(self.k, 60), "transcriptPath": self.path(sid)}
        self.hook(dict(d, **(dict(kw, subagentType="general-purpose") if who else kw)), agent="grok", GROK_HOOK_EVENT=snake)

    def event(self, who, **kw):
        f = self.dir / (who or self.top) / "events.jsonl"
        f.parent.mkdir(parents=True, exist_ok=True)
        (f.parent / "updates.jsonl").touch()
        with f.open("a") as o:
            o.write(json.dumps(dict({"ts": time.strftime("%Y-%m-%dT%H:%M:%S.", time.gmtime()) + "%03dZ" % (time.time() * 1000 % 1000)}, **kw), separators=(",", ":")) + "\n")

    def began(self):
        self.event(None, type="turn_started")

    def sub(self, who):
        self.event(who, type="turn_started")
        self.h(None, "SubagentStart", "subagent_start", subagentId=who, subagentType="general-purpose", description="bg")

    def tool(self, who, event, snake):
        self.h(who, event, snake, toolName="run_terminal_command", toolUseId="call_%s" % (who or "main")[:13], toolInput={"command": self.cmd[who]})

    def asks(self, who, cmd):
        self.tool(who, "PreToolUse", "pre_tool_use")
        self.event(who, type="permission_requested", tool_name="run_terminal_command")
        self.h(None, "Notification", "notification", notificationType="permission_prompt", message="Tool permission requested", level="info")

    def works(self, who, cmd):
        super().works(who, cmd)
        self.tool(who, "PreToolUse", "pre_tool_use")

    def answered(self, who, yes):
        self.event(who, type="permission_resolved", tool_name="run_terminal_command", decision="allow" if yes else "deny")

    def ran(self, who):
        self.tool(who, "PostToolUse", "post_tool_use")

    def ends(self, who):
        self.h(who, "SubagentStop", "subagent_stop", subagentId=who)

    def turn(self):
        self.h(None, "Stop", "stop", promptId="p%d" % self.n, reason="end_turn", stopHookActive=False, lastAssistantMessage="Started it.")

    def prompt(self):
        self.h(None, "UserPromptSubmit", "user_prompt_submit", promptId="q%d" % self.n, prompt="and now?")


class SubGrok(SubGrok1):
    """Grok Build 2.0.25: no such record. The asking call's own hook comes just before the notification, and that call's end or its turn's
    (StopCancelled, at a refusal) is all that tells of the answer."""
    name = "grok"
    sees_allowed = False

    def path(self, sid):
        f = self.dir / "agent-transcripts" / self.top / (("subagents/%s/" % sid if sid != self.top else "") + sid + ".jsonl")
        f.parent.mkdir(parents=True, exist_ok=True)
        f.touch()
        return str(f)

    def event(self, who, **kw):
        pass

    def answered(self, who, yes):
        if not yes:
            self.h(who, "StopCancelled", "stop_cancelled", promptId="r%d" % self.n, reason="permission_rejected")


class SubCopilot(SubAgent):
    """Copilot CLI 1.0.118: the prompt's notification names the session alone; the session's events.jsonl has the request a moment later,
    with who asks and an id, and its answer."""
    name = "copilot"
    subs = ("2b8bb664-8b88-426d-a079-519b4e6c0cf0", "3c8bb664-8b88-426d-a079-519b4e6c0cf0")
    top = "1a7aa553-7a77-415c-9968-409d9a3d5bef"

    def begin(self):
        self.extra["COPILOT_CLI_BINARY_VERSION"] = "1.0.118"
        self.rec = self.s.home / ".copilot" / "session-state" / self.top / "events.jsonl"
        self.rec.parent.mkdir(parents=True, exist_ok=True)
        self.rec.write_text(json.dumps({"type": "session.start", "data": {"sessionId": self.top}}) + "\n")
        self.req = {}

    def h(self, event, d, wait=True, **kw):
        self.hook(dict(dict({"sessionId": self.top, "cwd": "/w/proj", "timestamp": int(time.time() * 1000)}, **d), **kw), args=(event,), wait=wait)

    def line(self, who, kind, data):
        l = {"type": kind, "timestamp": time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime()), "data": data}
        with self.rec.open("a") as f:
            f.write(json.dumps(dict(l, agentId=who) if who else l, separators=(",", ":")) + "\n")

    def sub(self, who):
        self.h("subagentStart", {}, agentId=who, agentName="explore", agentType="explore", parentAgentId=self.top)

    def asks(self, who, cmd):
        self.h("notification", {}, wait=False, message="Run command: " + cmd, title="Permission needed", hook_event_name="Notification",
               notification_type="permission_prompt")
        time.sleep(0.2)
        self.req[who] = "r%d" % self.n
        self.line(who, "permission.requested", {"requestId": self.req[who], "permissionRequest": {"kind": "shell", "fullCommandText": cmd}})

    def answered(self, who, yes):
        self.line(who, "permission.completed", {"requestId": self.req[who], "result": {"kind": "approved" if yes else "denied"}})

    def ends(self, who):
        self.h("agentStop", {"sessionId": who}, agentId=who, agentType="explore", parentAgentId=self.top, stopReason="end_turn")

    def turn(self):
        self.h("agentStop", {}, stopReason="end_turn")

    def prompt(self):
        self.h("userPromptSubmitted", {}, prompt="and now?")


class SubSeen:
    """What the relay and the app's tunnel heard."""

    def __init__(self, s, tctl):
        self.s, self.tctl = s, tctl

    def asked(self, ctl=None):
        """What a link was asked, in order: (the command, the sub-agent's id), SUB_HELD for the session's alert."""
        out = []
        for r in ingests(self.s, None, ctl):
            if r["body"]["ev"] in ("question", "permission"):
                p = r.get("plain_json") or {}
                out.append(SUB_HELD if held(r) else (((p.get("req") or {}).get("ask") or {}).get("cmd"), (p.get("sub") or {}).get("id")))
        return out

    def told(self):
        """The requests the app got, once each."""
        return [x for k, x in enumerate(self.app()) if x != SUB_HELD and x not in self.app()[:k]]

    def app(self):
        return self.asked(self.tctl)

    def ends(self, ctl=None):
        """The ends a link heard: not a request handed to its window."""
        return [r["out"] for r in ((x.get("plain_json") or {}).get("res") or {} for x in ingests(self.s, "resolved", ctl)) if r.get("out") != "window"]

    def bad(self):
        """What no link may ever hear: an end that names no request (the app reads none without), an event of a sub-agent on the relay, an
        event under another session than the one that waits."""
        out = [r["body"]["ev"] for r in ingests(self.s) if (r.get("plain_json") or {}).get("sub")]
        sids = set()
        for c in (None, self.tctl):
            for r in ingests(self.s, None, c):
                p = r.get("plain_json") or {}
                sids.add(p.get("sid"))
                if r["body"]["ev"] == "resolved" and not (p.get("res") or {}).get("req"):
                    out.append("an end without a request")
        return out + (["sessions %s" % sids] if len(sids - {None}) > 1 else [])

    def stand(self):
        """How many alerts of the session stand on the relay."""
        return self.asked().count(SUB_HELD) - len(self.ends())

    def both(self):
        return "relay %s %s, tunnel %s %s, bad %s, log %s" % (self.asked(), self.ends(), self.app(), self.ends(self.tctl), self.bad(), self.s.log_text()[-700:])


def sub_one(a, w, check):
    """A sub-agent asks, and its session goes on beside it."""
    A = a.subs[0]
    a.sub(A)
    a.ask(A, "npm ci")
    wait_for(lambda: w.asked() and w.told(), 8)
    check("the app gets it with who asks, the relay its session's alert alone", w.asked() == [SUB_HELD] and w.told() == [("npm ci", A)])
    a.turn()
    a.prompt()
    time.sleep(a.holds + 1.5)
    check("the session's turn ends and the next begins: it stands, and nothing rings again", w.asked() == [SUB_HELD] and not w.ends())
    a.allow(A)
    if not a.sees_allowed:
        a.ran(A)
    wait_for(lambda: w.ends() and len(w.ends(w.tctl)) >= 2, 8)
    time.sleep(0.6)
    check("allowed, the call still runs: both are taken back, once", w.ends() == ["terminal"] and w.ends(w.tctl) == ["terminal"] * 2)
    a.ran(A)
    a.ends(A)


def sub_own(a, w, check):
    """The session itself asks, beside a sub-agent at work."""
    A = a.subs[0]
    a.sub(A)
    a.works(A, "npm test")
    a.ask(None, "git push")
    wait_for(w.asked, 8)
    time.sleep(1)
    check("it rings as ever, with its command, and nothing of the sub-agent does", w.asked() == [("git push", None)] and w.told() == [("git push", None)])
    a.allow(None)
    a.ran(None)
    a.ran(A)
    a.ends(A)
    a.turn()


def sub_two(a, w, check):
    """Two sub-agents ask."""
    A, B = a.subs
    a.sub(A)
    a.sub(B)
    a.ask(A, "npm ci")
    a.ask(B, "make all")
    wait_for(lambda: w.asked() and (len(w.told()) >= 2 or a.name == "agy"), 8)
    time.sleep(0.6)
    # (Antigravity shows one window at a time, and tells of the one behind once it stands.)
    first, both = ("npm ci", A), sorted([("npm ci", A), ("make all", B)])
    check("the session alerts once", w.asked() == [SUB_HELD] and (w.told() == [first] if a.name == "agy" else sorted(w.told()) == both))
    a.allow(A)
    a.ran(A)
    wait_for(lambda: len(w.ends(w.tctl)) >= 1 and len(w.told()) >= 2, 8)
    time.sleep(1)
    check("the first is answered: the app has the second, and the alert stands", sorted(w.told()) == both and w.stand() == 1 and len(w.asked()) == 1)
    a.allow(B)
    a.ran(B)
    wait_for(lambda: w.ends() and len(w.ends(w.tctl)) >= 3, 8)
    time.sleep(0.6)
    check("both answered: all is taken back, once", w.ends() == ["terminal"] and w.ends(w.tctl) == ["terminal"] * 3)
    a.ends(A)
    a.ends(B)


def sub_refused(a, w, check):
    """The user turns it down at the window; the sub-agent goes on and asks again."""
    A = a.subs[0]
    a.sub(A)
    a.ask(A, "rm -rf build")
    wait_for(lambda: w.asked() and w.told(), 8)
    time.sleep(a.holds + 0.5)
    a.refuse(A)
    wait_for(lambda: w.ends() and len(w.ends(w.tctl)) >= 2, 8)
    check("both are taken back", w.ends() == ["terminal"] and w.ends(w.tctl) == ["terminal"] * 2)
    a.ask(A, "rm -r build/tmp")
    wait_for(lambda: len(w.asked()) >= 2 and len(w.told()) >= 2, 8)
    check("the next is told anew", w.asked() == [SUB_HELD] * 2 and w.told()[-1] == ("rm -r build/tmp", A) and w.stand() == 1)
    a.allow(A)
    a.ran(A)
    a.ends(A)


def sub_text(a, w, check):
    """A command with quotes, a backslash, a line break and Hangul."""
    A, cmd = a.subs[0], "git commit -m \"fix: '인용'\" \\\n  -m \"둘째 줄 C:\\\\work\""
    a.sub(A)
    a.ask(A, cmd)
    wait_for(lambda: w.asked() and w.told(), 8)
    check("the app gets it as it is", w.asked() == [SUB_HELD] and w.told() == [(cmd, A)])
    a.allow(A)
    a.ran(A)
    a.ends(A)


def sub_long(a, w, check):
    """A call was allowed and runs for long; another sub-agent asks meanwhile."""
    A, B = a.subs
    a.sub(A)
    a.sub(B)
    a.ask(A, "npm test")
    wait_for(lambda: w.asked() and w.told(), 8)
    time.sleep(a.holds + 0.5)
    a.allow(A)
    time.sleep(2)
    a.ask(B, "rm -rf dist")
    wait_for(lambda: len(w.told()) >= 2, 8)
    time.sleep(0.6)
    check("the session alerts for the second", w.told()[-1] == ("rm -rf dist", B) and w.stand() == 1)
    a.allow(B)
    a.ran(B)
    a.ran(A)
    wait_for(lambda: w.stand() == 0 and len(w.ends(w.tctl)) >= len(w.told()) + len(w.asked()), 8)
    check("both over: nothing stands", w.stand() == 0)
    a.ends(A)
    a.ends(B)


def sub_killed(a, w, check):
    """The agent is killed under the window."""
    A = a.subs[0]
    a.sub(A)
    a.ask(A, "npm ci")
    wait_for(lambda: w.asked() and w.told(), 8)
    a.kill()
    wait_for(lambda: w.ends() and len(w.ends(w.tctl)) >= 2, 12)
    check("both are taken back", len(w.ends()) == 1 and len(w.ends(w.tctl)) == 2 and "gone" in w.ends(w.tctl))


def sub_settled(a, w, check):
    """A call that asks nothing."""
    A = a.subs[0]
    a.sub(A)
    a.works(A, "ls -la")
    time.sleep(1.5)
    a.ran(A)
    a.ends(A)
    check("nothing is told", not w.asked() and not w.app())


SUB_SCENARIOS = (sub_one, sub_own, sub_two, sub_refused, sub_text, sub_long, sub_killed, sub_settled)


def sub_suite(s, kind, more=None):
    """SimpleTerm if/event-v2-turn#sub, #held: what a sub-agent asks goes to the app's tunnel alone, with who asks. While a window of one stands
    its session alerts, once and at its own level, with nothing of the request, and that is taken back when no such window is left."""
    if IS_WIN:
        return
    tun, tctl = s.spawn_mock()
    try:
        for scenario in SUB_SCENARIOS + ((more,) if more else ()):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "sent"})], conf=kind.conf or None)
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown", max_body=65536, push="sent")}})
            a, w = kind(s), SubSeen(s, tctl)
            name = "sub asks: %s: %s" % (kind.name, scenario.__name__[4:])

            def check(what, ok):
                s.check("%s: %s" % (name, what), ok and not w.bad(), w.both())

            try:
                scenario(a, w, check)
            finally:
                a.quit()
            s.settle(name)
            left = sorted(x.name for x in (s.home / ".simpleterm" / "run").glob("*") if x.name.startswith(("aw.", "sh.", "call.")))
            check("nothing is left", not left)
            if left:
                s.reap()
    finally:
        tun.terminate()
        tun.wait(5)


def t_sub_claude(s):
    sub_suite(s, SubClaude, sub_claude_windows)


def t_sub_codex(s):
    sub_suite(s, SubCodex)


def t_sub_opencode(s):
    sub_suite(s, SubOpenCode)


def t_sub_agy(s):
    sub_suite(s, SubAgy)


def t_sub_grok(s):
    sub_suite(s, SubGrok, sub_grok_starts)


def t_sub_grok_1(s):
    sub_suite(s, SubGrok1)


def t_sub_copilot(s):
    sub_suite(s, SubCopilot, sub_copilot_named)


def sub_claude_windows(a, w, check):
    """Whose a window is that the session file only says stands."""
    A, B = a.subs
    old = a.state("waiting", int(time.time() * 1000) - 60000)  # (another's window, nobody knows whose)
    a.cmd[A] = "npm run ran"
    a.request(A, a.cmd[A])
    a.ran(A)
    time.sleep(2)
    check("a call that ran beside another's window asked nothing", not w.app())
    a.request(A, "npm run behind")
    wait_for(lambda: len(w.app()) >= 2, 8)
    p = next((x for x in (r.get("plain_json") or {} for r in ingests(a.s, "question", w.tctl)) if x.get("sub")), {})
    check("behind it, it is told a little later: no answer from here, in its session's tab",
          (p.get("sid"), (p.get("req") or {}).get("wait"), (p.get("req") or {}).get("can"), p.get("tab"))
          == ("win-1", "none", None, {"st": "a", "tm": a.extra["LC_SIMPLETERM_TAB"]}))
    a.state("busy")
    wait_for(lambda: w.stand() == 0 and len(w.ends(w.tctl)) >= 2, 8)
    # The session's own request: its hook hands it to the window, and the window stands on.
    with (a.s.home / ".simpleterm" / "agent-hook.conf").open("a") as f:
        f.write("claude_wait=2\n")
    at = a.state("waiting")
    n = len(w.told())
    a.hook(v2_perm("git push", session="win-1", **a.who(None)))
    a.request(A, "npm run dev")
    time.sleep(3)
    check("the session's own window, whose hook has ended, is no sub-agent's", w.told()[n:] == [("git push", None)] and old < at)
    a.cmd[None] = "git push"
    a.ran(None)  # (allowed; the sub-agent's comes up in its place, and the file stays as it is)
    wait_for(lambda: ("npm run dev", A) in w.told(), 8)
    check("once that one is over the window is the sub-agent's", w.told()[n:] == [("git push", None), ("npm run dev", A)])
    a.state("busy")
    a.request("researcher@my-team", "npm run b")
    a.state("waiting")
    wait_for(lambda: w.told()[-1][0] == "npm run b", 8)
    check("a teammate's id is one too", w.told()[-1] == ("npm run b", "researcher.my-team"))
    a.state("busy")
    wait_for(lambda: w.stand() == 0, 8)
    # An allowed call runs as the session's own window comes up: its hook tells of it a moment later.
    n = len(w.told())
    for k in range(4):
        a.request(A, "npm run watch %d" % k)
        time.sleep(0.3)
        a.state("waiting")
        time.sleep(0.12)
        a.hook(v2_perm("git push", session="win-1", **a.who(None)), wait=False)
        time.sleep(1.2)
        a.cmd[None] = "git push"
        a.state("busy")
        a.ran(None)
        a.cmd[A] = "npm run watch %d" % k
        a.ran(A)
    check("the session's own window is never taken for a sub-agent's", not [x for x in w.told()[n:] if x[1]])
    # The session's question stands, longer than a call is watched for its window (HW_FIRST); a request waits behind it.
    n = len(w.app())
    a.state("waiting", waits="input needed")
    a.request(A, "rm -rf dist")
    time.sleep(5)
    check("behind the session's question nothing is told", len(w.app()) == n)
    a.state("waiting")
    wait_for(lambda: len(w.app()) >= n + 2, 8)
    check("once that is answered, the request is", ("rm -rf dist", A) in w.app()[n:] and SUB_HELD in w.app()[n:])
    a.state("busy")
    wait_for(lambda: w.stand() == 0, 8)
    # A window follows the one before with no word in the session file, and the call allowed there runs on (npm run dev).
    n = len(w.app())
    a.request(A, "npm run dev")
    a.state("waiting")
    wait_for(lambda: ("npm run dev", A) in w.app()[n:], 8)
    time.sleep(2.2)  # (two that ask in the same second cannot be told apart)
    a.request(B, "rm -rf cache")
    time.sleep(4)
    check("a request behind another's window is not told yet", ("rm -rf cache", B) not in w.app()[n:])
    # Only its own wait counts, not how long the first has stood by now: a call that your rules allow would be said to ask.
    a.extra["SIMPLETERM_HOOK_TEST_HW_STUCK"] = "4"  # (60 s, for the request that comes now)
    a.request(B, "rm -rf build")
    time.sleep(2.5)
    check("nor one that has just come, however long that one stands", ("rm -rf build", B) not in w.app()[n:])
    wait_for(lambda: ("rm -rf build", B) in w.app()[n:], 10)
    check("but it is when it has waited a minute itself", ("rm -rf build", B) in w.app()[n:])
    a.state("busy")
    wait_for(lambda: w.stand() == 0, 8)
    # The same behind the session's own window, whose call may have been allowed and run on.
    n = len(w.app())
    a.state("waiting")
    a.hook(v2_perm("git push", session="win-1", **a.who(None)), wait=False)
    time.sleep(2.2)
    a.request(B, "rm -rf tmp")
    time.sleep(2.5)
    check("a request behind the session's own window is not told yet", ("rm -rf tmp", B) not in w.app()[n:])
    wait_for(lambda: ("rm -rf tmp", B) in w.app()[n:], 10)
    check("but it is when it has waited a minute there", ("rm -rf tmp", B) in w.app()[n:])
    del a.extra["SIMPLETERM_HOOK_TEST_HW_STUCK"]
    a.cmd[None] = "git push"
    a.state("busy")
    a.ran(None)
    wait_for(lambda: w.stand() == 0, 8)
    # One tool of two calls, told apart by what they are given alone.
    n = len(w.app())
    for k in (1, 2):
        d = json.loads(v2_perm("x", session="win-1", **a.who(B)))
        a.hook(dict(d, tool_name="mcp__gh__get_issue", tool_input={"repo": "a/b", "number": k}))
    a.state("waiting")
    wait_for(lambda: len([x for x in w.app()[n:] if x != SUB_HELD]) >= 2, 8)
    check("two calls of one tool are two requests", len([x for x in w.app()[n:] if x != SUB_HELD]) == 2)
    a.state("busy")
    wait_for(lambda: w.stand() == 0, 8)
    a.event("StopFailure", error="server_error", last_assistant_message="API Error: 500", agent_id=B, agent_type="Explore")
    time.sleep(0.5)
    check("a sub-agent's failed turn tells no error of the session", not ingests(a.s, "error") and not ingests(a.s, "error", w.tctl))


def sub_grok_starts(a, w, check):
    """Grok 2 asks for the session as a sub-agent's allowed call begins, and whether to start a sub-agent, with no hook before it, while
    another has a call that runs."""
    A = a.subs[0]
    a.sub(A)
    a.works(None, "git push")
    a.works(A, "npm test")
    a.h(None, "Notification", "notification", notificationType="permission_prompt", message="Tool permission requested", level="info")
    wait_for(w.asked, 8)
    a.ran(A)
    time.sleep(1.5)
    check("who of two asks is not to be seen: it is the session's own, and stands on", w.asked() == [("git push", None)] == w.told() and not w.ends())
    a.ran(None)
    wait_for(w.ends, 8)
    n = len(w.asked())
    a.works(A, "npm test")
    time.sleep(1.4)
    a.h(None, "Notification", "notification", notificationType="permission_prompt", message="Tool permission requested", level="info")
    wait_for(lambda: len(w.asked()) > n, 8)
    time.sleep(0.5)
    check("the prompt is the session's own", w.asked()[n:] == [(None, None)])
    a.ran(A)
    a.ends(A)
    a.turn()


def sub_copilot_named(a, w, check):
    """The session's own prompt and a sub-agent's are open at once: the notification says which one it is of."""
    A = a.subs[0]
    a.sub(A)
    a.line(A, "permission.requested", {"requestId": "r90", "permissionRequest": {"kind": "shell", "fullCommandText": "touch x"}})
    a.line(None, "permission.requested", {"requestId": "r91", "permissionRequest": {"kind": "shell", "fullCommandText": "git push"}})
    a.line(A, "permission.requested", {"requestId": "r92", "permissionRequest": {"kind": "shell", "fullCommandText": "touch y"}})
    a.h("notification", {}, message="Run command: git push", title="Permission needed", hook_event_name="Notification", notification_type="permission_prompt")
    wait_for(w.asked, 8)
    check("the session's own", w.asked() == [("git push", None)])
    a.ends(A)
    a.turn()


def tab_bin(root, procs=None, tmux=None, linux=None, container=False, zellij=None):
    """Stand-ins of the reads the tab identity makes (SimpleTerm if/hook-tab-identity#other-process), in folder
    root: procs {pid: dict(ppid, comm, args, env {name: value}, tty)} for ps; tmux (pane, its session id,
    [(client pid, session id)]); linux {pid: dict(ppid, comm, args, env, fd {n: target})} as proc/ (proc/1
    exists, so the hook reads /proc as on Linux); container: root/.dockerenv; zellij: how many clients the pane's
    Zellij session has."""
    shutil.rmtree(root, ignore_errors=True)
    root.mkdir(parents=True)
    write(root / "ps", TAB_PS).chmod(0o755)
    write(root / "tmux", TAB_TMUX).chmod(0o755)
    for pid, p in (procs or {}).items():
        d = root / "ps.d" / str(pid)
        write(d / "ppid", str(p.get("ppid", 1)) + "\n")
        write(d / "comm", p["comm"] + "\n")
        write(d / "args", p.get("args", p["comm"]) + "\n")
        if "env" in p:
            write(d / "env", "".join("%s=%s\n" % kv for kv in p["env"].items()))
        if "tty" in p:
            write(d / "tty", p["tty"] + "\n")
    write(root / "zellij", TAB_ZELLIJ).chmod(0o755)
    if zellij is not None:
        write(root / "zellij.d" / "clients", "CLIENT_ID  ZELLIJ_PANE_ID RUNNING_COMMAND\n"
              + "".join("%-10d terminal_%d     vim 7 notes\n" % (k + 1, k) for k in range(zellij)))
    if tmux:
        write(root / "tmux.d" / ("pane." + tmux[0]), tmux[1] + "\n")
        write(root / "tmux.d" / "clients", "".join("%s:%s\n" % c for c in tmux[2]))
    if linux is not None:
        for pid, p in merged({1: {"ppid": 0, "comm": "init"}}, linux).items():
            d = root / "proc" / str(pid)
            write(d / "stat", "%d (%s) %s %d 0 0\n" % (pid, p["comm"], p.get("state", "S"), p.get("ppid", 1)))
            write(d / "status", "Name:\t%s\nUid:\t%d\t%d\t%d\t%d\n" % ((p["comm"],) + (os.getuid(),) * 4))
            (d / "cmdline").write_bytes(("\0".join(p.get("args", p["comm"]).split(" ")) + "\0").encode())
            (d / "environ").write_bytes("".join("%s=%s\0" % kv for kv in p.get("env", {}).items()).encode())
            (d / "fd").mkdir()
            for n, target in p.get("fd", {}).items():
                os.symlink(target, d / "fd" / str(n))
    if container:
        write(root / "root" / ".dockerenv", "")
    return root


def t_v2_tab(s):
    """SimpleTerm if/hook-tab-identity (#450), phase 1: the tab field (a: the tab's marker, b: not a SimpleTerm
    tab, c: unknown, with why, n and cl), rules 1 to 4 in order, the clients of tmux and herdr with the ancestor
    check of each client (inside another multiplexer, unreadable or gone: n only), Codex's daemon bound to one
    TUI by its arguments, the scope fields msess (herdr named session, tunnel and relay) and msock (tmux socket,
    tunnel only), the session record of a daemon hook (if/session-record#scope), and the relay summary that
    drops msess first when it is over budget (if/event-v2-limits#shrinking). Every process read goes to
    stand-ins (SIMPLETERM_HOOK_TEST_IDBIN)."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "disabled"})],
                conf={"claude_wait": 5, "codex_wait": 0})
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="suppressed", unknown_error="unknown", max_body=65536)}})
        base = s.tmp / "idb"
        sock = "/tmp/tmux-1000/default"
        # The hook's ancestors: 100 the hook's sh, 90 the agent, 80 the login shell (the walk stops there).
        chain = {100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 80, "comm": "claude", "args": "claude"}, 80: {"ppid": 1, "comm": "-zsh"}}
        # The same in a pane: the multiplexer's variables are the hook's own only under its server (AhMunGa/simple-term#1590).
        tm_chain = merged(chain, {80: {"ppid": 70, "comm": "-zsh"}, 70: {"comm": "tmux", "args": "tmux new -s main"}})
        sc_chain = merged(chain, {80: {"ppid": 75, "comm": "-zsh"}, 75: {"comm": "screen", "args": "SCREEN -S w"}})
        cases = []  # (sid, agent, input, env, tab, mux, pane, msess, msock)

        def cx_in(sid, event="PermissionRequest"):
            d = {"session_id": sid, "turn_id": "t1", "transcript_path": "/nonexistent/rollout.jsonl", "cwd": "/w/api",
                 "hook_event_name": event, "model": "gpt-5.5", "permission_mode": "default"}
            if event == "PermissionRequest":
                d.update(tool_name="Bash", tool_input={"command": "echo hi > x"})
            else:
                d.update(prompt="go")
            return json.dumps(d)

        def case(sid, env, tab, mux=None, pane=None, msess=None, msock=None, agent="claude", event="PermissionRequest", **bin_kw):
            root = base / sid
            start = bin_kw.pop("start", "100")
            if bin_kw.pop("off", False):
                e = dict(env)
            else:
                tab_bin(root, **bin_kw)
                e = dict(env, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID=start)
            cases.append((sid, agent, cx_in(sid, event) if agent == "codex" else v2_perm(session=sid), e, tab, mux, pane, msess, msock))

        # Rules 3 and 4 (no multiplexer, no shared host).
        case("tb-a", {"LC_SIMPLETERM_TAB": MK_A, "SIMPLETERM": "1"}, {"st": "a", "tm": MK_A}, procs=chain)
        case("tb-b", {}, {"st": "b"}, procs=chain)
        case("tb-refused", {"SIMPLETERM": "1"}, {"st": "c", "why": "refused"}, procs=chain)
        case("tb-form", {"LC_SIMPLETERM_TAB": "st1-ABC"}, {"st": "c", "why": "form"}, procs=chain)
        case("tb-form-long", {"LC_SIMPLETERM_TAB": MK_A + "0"}, {"st": "c", "why": "form"}, procs=chain)
        case("tb-container", {"SIMPLETERM": "1"}, {"st": "c", "why": "container"}, procs=chain, container=True)
        case("tb-container-mark", {"LC_SIMPLETERM_TAB": MK_A}, {"st": "a", "tm": MK_A}, procs=chain, container=True)
        # Podman: container= in the environment of process 1 (Linux).
        case("tb-container-pid1", {"SIMPLETERM": "1"}, {"st": "c", "why": "container"},
             linux=merged(chain, {1: {"ppid": 0, "comm": "init", "env": {"container": "podman"}}}))
        # No process can be read at all (the suite's default): the hook's own environment still decides.
        case("tb-off", {"LC_SIMPLETERM_TAB": MK_A}, {"st": "a", "tm": MK_A}, off=True)
        # Rule 2, tmux: the clients of the pane's session; a client is a tab unless a server is among its ancestors.
        tm_env = {"TMUX": sock + ",4242,0", "TMUX_PANE": "%3", "LC_SIMPLETERM_TAB": MK_C}
        clients = merged(tm_chain, {201: {"comm": "tmux", "tty": "ttys001", "env": {"LC_SIMPLETERM_TAB": MK_A}},
                                 202: {"comm": "tmux", "tty": "ttys002", "env": {"LC_SIMPLETERM_TAB": MK_B}},
                                 203: {"comm": "tmux", "tty": "ttys003", "env": {"LC_SIMPLETERM_TAB": MK_C}},
                                 # 204 runs in a pane of another tmux: its marker is that server's first tab's
                                 204: {"ppid": 85, "comm": "tmux", "tty": "ttys004", "env": {"LC_SIMPLETERM_TAB": MK_C}},
                                 85: {"ppid": 84, "comm": "-zsh"}, 84: {"ppid": 1, "comm": "/opt/homebrew/bin/tmux", "args": "tmux new -s w"},
                                 205: {"comm": "tmux", "tty": "ttys005", "env": {"PATH": "/usr/bin"}},
                                 206: {"comm": "tmux", "tty": "ttys006", "env": {"LC_SIMPLETERM_TAB": MK_A}},
                                 207: {"ppid": 999, "comm": "tmux", "tty": "ttys007", "env": {"LC_SIMPLETERM_TAB": MK_B}}})
        mux = {"st": "c", "why": "mux"}
        case("tb-tmux", tm_env, dict(mux, n=2, cl=[MK_A, MK_B]), "tmux", "%3", None, sock,
             procs=clients, tmux=("%3", "$1", [(201, "$1"), (202, "$1"), (203, "$2")]))
        case("tb-tmux-nested", tm_env, dict(mux, n=2, cl=[MK_A]), "tmux", "%3", None, sock,
             procs=clients, tmux=("%3", "$1", [(201, "$1"), (204, "$1")]))
        case("tb-tmux-nomark", tm_env, dict(mux, n=2, cl=[MK_A]), "tmux", "%3", None, sock,
             procs=clients, tmux=("%3", "$1", [(201, "$1"), (205, "$1")]))
        case("tb-tmux-same", tm_env, dict(mux, n=2, cl=[MK_A]), "tmux", "%3", None, sock,
             procs=clients, tmux=("%3", "$1", [(201, "$1"), (206, "$1")]))
        # A client whose parent is gone, and a client that is gone itself, count in n only.
        case("tb-tmux-noread", tm_env, dict(mux, n=3, cl=[MK_A]), "tmux", "%3", None, sock,
             procs=clients, tmux=("%3", "$1", [(201, "$1"), (207, "$1"), (299, "$1")]))
        nine = merged(tm_chain, {210 + k: {"comm": "tmux", "tty": "ttys01%d" % k, "env": {"LC_SIMPLETERM_TAB": "st1-00000000000000d%d" % k}} for k in range(9)})
        case("tb-tmux-nine", tm_env, dict(mux, n=9, cl=["st1-00000000000000d%d" % k for k in range(8)]), "tmux", "%3", None, sock,
             procs=nine, tmux=("%3", "$1", [(210 + k, "$1") for k in range(9)]))
        case("tb-tmux-none", tm_env, dict(mux, n=0, cl=[]), "tmux", "%3", None, sock, procs=tm_chain, tmux=("%3", "$1", [(203, "$2")]))
        # The clients cannot be listed (no pane id, tmux fails): no n and no cl.
        case("tb-tmux-nopane", {"TMUX": sock + ",1,0"}, mux, "tmux", None, None, sock, procs=clients, tmux=("%3", "$1", [(201, "$1")]))
        case("tb-tmux-fail", tm_env, mux, "tmux", "%3", None, sock, procs=clients)
        case("tb-tmux-quote", {"TMUX": '/tmp/a"b,1,0', "TMUX_PANE": "%3"}, mux, "tmux", "%3", procs=tm_chain)
        case("tb-tmux-long", {"TMUX": "/" + "s" * 256 + ",1,0", "TMUX_PANE": "%3"}, mux, "tmux", "%3", procs=tm_chain)
        # A tmux server among the ancestors without TMUX (sudo drops it and keeps the marker): in tmux, the pane not known.
        # Past an sshd it is the server of the pane that sshd was started in: the marker decides.
        case("tb-tmux-novar-sshd", {"LC_SIMPLETERM_TAB": MK_A}, {"st": "a", "tm": MK_A},
             procs=merged(chain, {80: {"ppid": 83, "comm": "-zsh"}, 83: {"ppid": 84, "comm": "sshd-session", "args": "sshd-session: u"},
                                  84: {"ppid": 1, "comm": "/opt/homebrew/bin/tmux", "args": "tmux new -s w"}}))
        case("tb-tmux-novar", {"LC_SIMPLETERM_TAB": MK_A}, mux, "tmux",
             procs=merged(chain, {80: {"ppid": 84, "comm": "-zsh"}, 84: {"ppid": 1, "comm": "/opt/homebrew/bin/tmux", "args": "tmux new -s w"}}))
        # The same on Linux (/proc): the server is "tmux: server".
        lx = {100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 80, "comm": "claude"}, 80: {"ppid": 84, "comm": "bash"},
              84: {"ppid": 1, "comm": "tmux: server", "args": "tmux new -s w"},
              201: {"ppid": 1, "comm": "tmux: client", "args": "tmux attach", "env": {"LC_SIMPLETERM_TAB": MK_A, "HOME": "/home/u"}, "fd": {0: "/dev/pts/3"}},
              204: {"ppid": 85, "comm": "tmux: client", "args": "tmux attach", "env": {"LC_SIMPLETERM_TAB": MK_B}, "fd": {0: "/dev/pts/4"}},
              85: {"ppid": 84, "comm": "bash"}}
        case("tb-tmux-linux", tm_env, dict(mux, n=2, cl=[MK_A]), "tmux", "%3", None, sock, linux=lx, tmux=("%3", "$1", [(201, "$1"), (204, "$1")]))
        # herdr: the user's herdr processes run without a subcommand, of the pane's session.
        hd = merged(chain, {80: {"ppid": 302, "comm": "-zsh"},
                            301: {"comm": "herdr", "args": "herdr --session s2", "tty": "ttys021", "env": {"LC_SIMPLETERM_TAB": MK_A}},
                            302: {"comm": "herdr", "args": "/opt/homebrew/bin/herdr server", "env": {"LC_SIMPLETERM_TAB": MK_C}},
                            303: {"comm": "herdr", "args": "herdr --session s3", "tty": "ttys023", "env": {"LC_SIMPLETERM_TAB": MK_C}},
                            304: {"comm": "herdr", "args": "herdr pane run w1:p1 x", "env": {"LC_SIMPLETERM_TAB": MK_C}},
                            305: {"comm": "/opt/homebrew/bin/herdr", "args": "/opt/homebrew/bin/herdr --session=s2", "tty": "ttys025", "env": {"LC_SIMPLETERM_TAB": MK_B}},
                            306: {"comm": "herdr", "args": "herdr", "tty": "ttys026", "env": {"LC_SIMPLETERM_TAB": MK_C}}})
        hd_env = {"HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1", "HERDR_SESSION": "s2", "LC_SIMPLETERM_TAB": MK_C}
        case("tb-herdr", hd_env, dict(mux, n=2, cl=[MK_A, MK_B]), "herdr", "w1:p1", "s2", procs=hd)
        case("tb-herdr-default", dict(hd_env, HERDR_SESSION=""), dict(mux, n=1, cl=[MK_C]), "herdr", "w1:p1", procs=hd)
        case("tb-herdr-badsess", dict(hd_env, HERDR_SESSION="a b"), dict(mux, n=0, cl=[]), "herdr", "w1:p1", procs=hd)
        # Only the pane's server: no client of the session.
        case("tb-herdr-noprocs", hd_env, dict(mux, n=0, cl=[]), "herdr", "w1:p1", "s2",
             procs=merged(chain, {80: {"ppid": 302, "comm": "-zsh"}, 302: {"comm": "herdr", "args": "/opt/homebrew/bin/herdr server"}}))
        # Zellij: a pane's marker is that of the tab that started the session. It counts its clients and names none, so
        # their markers go only when the user has just as many client processes.
        zj = merged(chain, {80: {"ppid": 402, "comm": "-zsh"},
                            401: {"comm": "zellij", "args": "zellij attach work", "tty": "ttys031", "env": {"LC_SIMPLETERM_TAB": MK_A}},
                            402: {"comm": "/opt/homebrew/bin/zellij", "args": "/opt/homebrew/bin/zellij --server /tmp/zellij-501/contract_version_1/bbfe833db359",
                                  "env": {"LC_SIMPLETERM_TAB": MK_C}},
                            403: {"comm": "zellij", "args": "zellij -s work action subscribe -p 1", "tty": "ttys033", "env": {"LC_SIMPLETERM_TAB": MK_C}},
                            404: {"comm": "zellij", "args": "zellij", "tty": "ttys034", "env": {"LC_SIMPLETERM_TAB": MK_B}}})
        zj_env = {"ZELLIJ": "0", "ZELLIJ_PANE_ID": "3", "ZELLIJ_SESSION_ID": "bbfe833db359", "ZELLIJ_SESSION_NAME": "work",
                  "LC_SIMPLETERM_TAB": MK_C, "SIMPLETERM": "1"}
        case("tb-zellij", zj_env, dict(mux, n=2, cl=[MK_A, MK_B]), "zellij", "terminal_3", "bbfe833db359", procs=zj, zellij=2)
        # A client that ended and that nobody collected (a container without an init) is none, nor is a herdr's.
        case("tb-zellij-ended", zj_env, dict(mux, n=2, cl=[MK_A, MK_B]), "zellij", "terminal_3", "bbfe833db359", zellij=2,
             linux=merged(zj, {405: {"comm": "zellij", "args": "", "state": "Z"}}))
        case("tb-herdr-ended", dict(hd_env, HERDR_SESSION=""), dict(mux, n=1, cl=[MK_C]), "herdr", "w1:p1",
             linux=merged(hd, {307: {"comm": "herdr", "args": "", "state": "Z"}}))
        case("tb-zellij-others", zj_env, dict(mux, n=1, cl=[]), "zellij", "terminal_3", "bbfe833db359", procs=zj, zellij=1)
        case("tb-zellij-detached", zj_env, dict(mux, n=0, cl=[]), "zellij", "terminal_3", "bbfe833db359", procs=zj, zellij=0)
        case("tb-zellij-fail", zj_env, mux, "zellij", "terminal_3", "bbfe833db359", procs=zj)
        # As many clients as the session counts, but not surely its own: one names another session, or a window or a
        # browser's server of Zellij's may be the one it counts.
        case("tb-zellij-elsewhere", dict(zj_env, ZELLIJ_SESSION_NAME="other"), dict(mux, n=2, cl=[]), "zellij", "terminal_3", "bbfe833db359",
             procs=zj, zellij=2)
        case("tb-zellij-window", zj_env, dict(mux, n=2, cl=[]), "zellij", "terminal_3", "bbfe833db359", zellij=2,
             procs=merged(zj, {405: {"comm": "zellij", "args": "zellij terminal work", "env": {"LC_SIMPLETERM_TAB": MK_C}}}))
        case("tb-zellij-outside", zj_env, {"st": "c", "why": "daemon"}, "unknown", procs=chain)
        case("tb-zellij-in-tmux", dict(zj_env, **tm_env), dict(mux, n=2, cl=[MK_A, MK_B]), "zellij", "terminal_3", "bbfe833db359", procs=zj, zellij=2)
        case("tb-tmux-in-zellij", dict(zj_env, **tm_env), dict(mux, n=1, cl=[MK_A]), "tmux", "%3", None, sock,
             procs=clients, tmux=("%3", "$1", [(201, "$1")]))
        # screen: detected by STY; its clients are not listed in phase 1.
        case("tb-screen", {"STY": "400.w", "LC_SIMPLETERM_TAB": MK_C}, mux, "screen", procs=sc_chain)
        # The variables of a pane the hook does not run in (AhMunGa/simple-term#1590): outside any multiplexer (an app
        # started from the pane, a run whose pane closed) its tab and pane are not known and the app places the session
        # by its id; inside another multiplexer, that one without a pane.
        case("tb-tmux-outside", tm_env, {"st": "c", "why": "daemon"}, "unknown", procs=chain)
        case("tb-herdr-outside", hd_env, {"st": "c", "why": "daemon"}, "unknown", procs=chain)
        case("tb-tmux-in-herdr", tm_env, mux, "herdr", procs=hd)
        # abduco and dtach set no variable: the master among the ancestors tells. No mux field for them.
        case("tb-dtach", {"LC_SIMPLETERM_TAB": MK_C}, mux,
             procs={100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 110, "comm": "claude"}, 110: {"ppid": 111, "comm": "bash"},
                    111: {"ppid": 1, "comm": "dtach", "args": "dtach -c /tmp/d.sock bash"}})
        case("tb-abduco", {"LC_SIMPLETERM_TAB": MK_C, "SIMPLETERM": "1"}, mux,
             procs={100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 120, "comm": "claude"}, 120: {"ppid": 121, "comm": "-zsh"},
                    121: {"ppid": 1, "comm": "/usr/bin/abduco", "args": "abduco -e ^q -c work zsh -l"}})
        # The same from /proc, with herdr's clients listed there too.
        case("tb-herdr-linux", hd_env, dict(mux, n=1, cl=[MK_A]), "herdr", "w1:p1", "s2",
             linux={100: {"ppid": 90, "comm": "sh"}, 90: {"ppid": 80, "comm": "claude"}, 80: {"ppid": 302, "comm": "bash"},
                    301: {"ppid": 1, "comm": "herdr", "args": "herdr --session s2", "env": {"LC_SIMPLETERM_TAB": MK_A, "PATH": "/usr/bin"}, "fd": {0: "/dev/pts/2"}},
                    302: {"ppid": 1, "comm": "herdr", "args": "herdr server", "env": {"LC_SIMPLETERM_TAB": MK_C}},
                    303: {"ppid": 1, "comm": "herdr", "args": "herdr --session s3", "env": {"LC_SIMPLETERM_TAB": MK_B}, "fd": {0: "/dev/pts/3"}}})

        # Rule 1, Codex: the daemon is the hook's host (the nearest ancestor named codex, whatever shell
        # stands between). The session's TUI is the one started as "resume <session>": judged by its
        # ancestors and its marker, whatever the daemon's own environment says.
        def daemon(sid, more=None):
            return merged({80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 501, "comm": "sh"},
                           501: {"ppid": 1, "comm": "codex", "args": "codex app-server --listen unix:///tmp/x --managed-daemon"},
                           # not candidates: a TUI that does not use the daemon, and the daemon's own child
                           520: {"ppid": 80, "comm": "codex", "args": "codex -C /w resume %s --no-daemon" % sid, "env": {"LC_SIMPLETERM_TAB": MK_C}},
                           530: {"ppid": 501, "comm": "codex", "args": "codex exec x"}}, more or {})

        def tui(env, args="codex -C /w", ppid=80, comm="codex"):
            return {"ppid": ppid, "comm": comm, "args": args, "tty": "ttys030", "env": dict(env, PATH="/usr/bin")}
        cx = dict(agent="codex", start="500")
        stale = {"LC_SIMPLETERM_TAB": MK_C, "SIMPLETERM": "1", "TMUX": sock + ",1,0", "TMUX_PANE": "%9"}  # the daemon's own
        other = tui({"LC_SIMPLETERM_TAB": MK_A})

        def resumed(sid, env, **kw):
            return tui(env, "codex resume " + sid, **kw)
        in_tmux = {86: {"ppid": 87, "comm": "-zsh"}, 87: {"ppid": 1, "comm": "tmux", "args": "tmux"}}
        case("tb-cx-exact", stale, {"st": "a", "tm": MK_B}, "tmux", procs=daemon("tb-cx-exact", {510: other, 511: resumed("tb-cx-exact", {"LC_SIMPLETERM_TAB": MK_B})}), **cx)
        case("tb-cx-exact-b", stale, {"st": "b"}, "tmux", procs=daemon("tb-cx-exact-b", {510: other, 511: resumed("tb-cx-exact-b", {})}), **cx)
        case("tb-cx-exact-form", {}, {"st": "c", "why": "form"},
             procs=daemon("tb-cx-exact-form", {510: other, 511: resumed("tb-cx-exact-form", {"LC_SIMPLETERM_TAB": "st1-XYZ"})}), **cx)
        case("tb-cx-exact-mux", stale, mux, "tmux",
             procs=daemon("tb-cx-exact-mux", merged(in_tmux, {510: other, 511: resumed("tb-cx-exact-mux", {"LC_SIMPLETERM_TAB": MK_B}, ppid=86)})), **cx)
        # Its environment cannot be read (ps shows none), or holds two values: unknown, never b or a.
        case("tb-cx-exact-noenv", stale, {"st": "c", "why": "daemon"}, "tmux",
             procs=daemon("tb-cx-exact-noenv", {510: other, 511: {"ppid": 80, "comm": "codex", "args": "codex resume tb-cx-exact-noenv"}}), **cx)
        case("tb-cx-exact-two", {}, {"st": "c", "why": "daemon"},
             procs=daemon("tb-cx-exact-two", {511: resumed("tb-cx-exact-two", {"LC_SIMPLETERM_TAB": MK_B, "NOTE": "x LC_SIMPLETERM_TAB=" + MK_C})}), **cx)
        # No word of an argument is read as a variable: a marker there is not the tab's, and a k=v there
        # does not make a hidden environment "read, no marker".
        case("tb-cx-exact-argmark", {}, {"st": "a", "tm": MK_B},
             procs=daemon("tb-cx-exact-argmark", {511: tui({"LC_SIMPLETERM_TAB": MK_B}, "codex resume tb-cx-exact-argmark LC_SIMPLETERM_TAB=" + MK_C)}), **cx)
        case("tb-cx-exact-argonly", {}, {"st": "b"},
             procs=daemon("tb-cx-exact-argonly", {511: tui({}, "codex resume tb-cx-exact-argonly LC_SIMPLETERM_TAB=" + MK_C)}), **cx)
        case("tb-cx-exact-hidden", stale, {"st": "c", "why": "daemon"}, "tmux",
             procs=daemon("tb-cx-exact-hidden", {510: other, 511: {"ppid": 80, "comm": "codex", "args": "codex -c model_reasoning_effort=high resume tb-cx-exact-hidden"}}), **cx)
        # Its parent is gone: whether it runs inside a multiplexer cannot be told.
        case("tb-cx-exact-orphan", {}, {"st": "c", "why": "daemon"},
             procs=daemon("tb-cx-exact-orphan", {511: resumed("tb-cx-exact-orphan", {"LC_SIMPLETERM_TAB": MK_B}, ppid=999)}), **cx)
        # No TUI names the session: c daemon, n the candidate TUIs, cl the markers of those outside a
        # multiplexer. The only TUI is a candidate too, not the session's: a late event of a session whose
        # TUI has gone must not name another tab.
        case("tb-cx-sole", stale, {"st": "c", "why": "daemon", "n": 1, "cl": [MK_A]}, "tmux", procs=daemon("tb-cx-sole", {510: other}), **cx)
        case("tb-cx-sole-b", {}, {"st": "c", "why": "daemon", "n": 1, "cl": []}, procs=daemon("tb-cx-sole-b", {510: tui({})}), **cx)
        case("tb-cx-unbound", stale, {"st": "c", "why": "daemon", "n": 3, "cl": [MK_A]}, "tmux",
             procs=daemon("tb-cx-unbound", {510: other, 511: tui({}),
                                            512: tui({"LC_SIMPLETERM_TAB": MK_B}, ppid=85), 85: {"ppid": 1, "comm": "abduco", "args": "abduco -c x codex"}}), **cx)
        case("tb-cx-two-exact", {}, {"st": "c", "why": "daemon", "n": 2, "cl": [MK_A, MK_B]},
             procs=daemon("tb-cx-two-exact", {510: resumed("tb-cx-two-exact", {"LC_SIMPLETERM_TAB": MK_A}),
                                              511: resumed("tb-cx-two-exact", {"LC_SIMPLETERM_TAB": MK_B})}), **cx)
        case("tb-cx-nocand", stale, {"st": "c", "why": "daemon", "n": 0, "cl": []}, "tmux", procs=daemon("tb-cx-nocand"), **cx)
        # A codex whose path has a blank is a candidate too (two TUIs, so the first is not the only one).
        case("tb-cx-space", {}, {"st": "c", "why": "daemon", "n": 2, "cl": [MK_A, MK_B]},
             procs=daemon("tb-cx-space", {510: other, 511: tui({"LC_SIMPLETERM_TAB": MK_B}, comm="/Users/u/Application Support/codex/bin/codex")}), **cx)
        # Codex starts the hook through another shell: the daemon is still found.
        case("tb-cx-wrapper", stale, {"st": "c", "why": "daemon", "n": 1, "cl": [MK_A]}, "tmux",
             procs=daemon("tb-cx-wrapper", {500: {"ppid": 505, "comm": "sh"}, 505: {"ppid": 501, "comm": "tcsh"}, 510: other}), **cx)
        # Codex runs the hook itself (--no-daemon): the hook's own environment, as any agent, scope fields too.
        case("tb-cx-builtin", {"LC_SIMPLETERM_TAB": MK_A}, {"st": "a", "tm": MK_A},
             procs={80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 510, "comm": "sh"}, 510: tui({"LC_SIMPLETERM_TAB": MK_A}, "codex -C /w resume tb-cx-builtin --no-daemon")}, **cx)
        case("tb-cx-builtin-tmux", {"TMUX": sock + ",1,0", "TMUX_PANE": "%9", "LC_SIMPLETERM_TAB": MK_C}, dict(mux, n=1, cl=[MK_A]), "tmux", "%9", None, sock,
             procs=merged({80: {"ppid": 84, "comm": "-zsh"}, 84: {"ppid": 1, "comm": "tmux", "args": "tmux"}, 500: {"ppid": 510, "comm": "sh"},
                           510: tui({}, "codex --no-daemon"), 201: {"comm": "tmux", "tty": "ttys001", "env": {"LC_SIMPLETERM_TAB": MK_A}}}),
             tmux=("%9", "$1", [(201, "$1")]), **cx)
        # A Codex screen runs the hook itself (if/hook-events-identification#identification):
        # the first argument of the nearest codex that is not an option is absent, resume, fork or a prompt with
        # a blank, options skipped with their values as codex --help 0.172.0 lists them. Then the hook's own
        # pane and scope fields go, as for any agent. Any other host (a command, one word, an option not in the
        # list or one without its value, -i followed by an argument: it takes several) sends none. The tab
        # field and mux do not change.
        cx_tm = {"TMUX": sock + ",1,0", "TMUX_PANE": "%9", "LC_SIMPLETERM_TAB": MK_C}
        cx_tab = dict(mux, n=1, cl=[MK_A])
        cx_cl = ("%9", "$1", [(201, "$1")])

        def on_screen(args, comm="codex"):
            return merged({80: {"ppid": 84, "comm": "-zsh"}, 84: {"ppid": 1, "comm": "tmux", "args": "tmux"}, 500: {"ppid": 510, "comm": "sh"},
                           510: tui({}, args, comm=comm), 201: {"comm": "tmux", "tty": "ttys001", "env": {"LC_SIMPLETERM_TAB": MK_A}}})
        screens = [
            ("codex", True),
            ("/opt/homebrew/lib/node_modules/@openai/codex/vendor/aarch64-apple-darwin/codex/codex -C /w resume 019a-x --no-daemon", True),
            ("codex fork --last", True),
            ("codex -m gpt-5.5 -c model_reasoning_effort=high --search -s workspace-write fix the failing test", True),
            ("codex --model=gpt-5.5 -cfoo=1 -a never -- fix the plan", True),
            # ps joins the arguments with blanks: a value with a blank comes split, and a command
            # anywhere among the words left after the options keeps it no screen (also after --).
            ("codex -c k=a b fix the bug", True),
            ("codex -c k=a b resume x", True),
            ("codex -c k=a b exec foo", False),
            ("codex --cd /tmp/a b exec foo", False),
            ("codex -c k=a resume exec foo", False),
            ("codex -c k=a -- b exec foo", False),
            ("codex -a never -- exec the plan", False),
            ("codex please review this change", False),
            ("codex --enable x --disable y --add-dir /tmp -p work --no-alt-screen", True),
            ("codex -i shot.png", True),
            ("codex exec fix the failing test", False),
            ("codex e fix it now", False),
            ("codex -C /w exec --json fix it", False),
            ("codex review", False),
            ("codex mcp-server", False),
            ("codex agents", False),
            ("codex exec-server --listen ws://127.0.0.1:9", False),
            ("codex newcmd", False),
            ("codex hello", False),
            ("codex --frobnicate fix the bug", False),
            ("codex --frobnicate=1 fix the bug", False),
            ("codex -i shot.png fix the bug", False),
            ("codex -C", False),
        ]
        # A Codex command with no screen of its own (exec, e, review, mcp-server) asks nobody (AhMunGa/simple-term#1590):
        # its turn's end carries the fields.
        one_shot = {"codex exec fix the failing test", "codex e fix it now", "codex -C /w exec --json fix it", "codex review", "codex mcp-server"}
        for k, (args, sends) in enumerate(screens):
            case("tb-cx-screen-%d" % k, cx_tm, cx_tab, "tmux", "%9" if sends else None, None, sock if sends else None,
                 procs=on_screen(args), tmux=cx_cl, event="Stop" if args in one_shot else "PermissionRequest", **cx)
        # A path with a blank: the program ends at the word whose last part is codex.
        case("tb-cx-screen-space", cx_tm, cx_tab, "tmux", "%9", None, sock,
             procs=on_screen("/Users/u/Application Support/codex/bin/codex resume x", comm="/Users/u/Application Support/codex/bin/codex"), tmux=cx_cl, **cx)
        case("tb-cx-exec-space", cx_tm, cx_tab, "tmux", None, None, None,
             procs=on_screen("/Users/u/Application Support/codex/bin/codex exec fix the bug", comm="/Users/u/Application Support/codex/bin/codex"), tmux=cx_cl,
             event="Stop", **cx)
        case("tb-cx-exec-space-dir", cx_tm, cx_tab, "tmux", None, None, None,
             procs=on_screen("/Users/u/codex dir/codex exec fix the bug", comm="/Users/u/codex dir/codex"), tmux=cx_cl, **cx)
        # herdr: the screen's pane and session; codex exec there sends neither.
        hscr = merged(hd, {500: {"ppid": 510, "comm": "sh"}, 510: tui({}, "codex --no-daemon")})
        case("tb-cx-screen-herdr", hd_env, dict(mux, n=2, cl=[MK_A, MK_B]), "herdr", "w1:p1", "s2", procs=hscr, **cx)
        case("tb-cx-exec-herdr", hd_env, dict(mux, n=2, cl=[MK_A, MK_B]), "herdr",
             procs=merged(hscr, {510: tui({}, "codex exec go on")}), event="Stop", **cx)
        # The same from /proc (its arguments split at NUL, read back joined by blanks).
        lxs = merged(lx, {90: {"ppid": 80, "comm": "codex", "args": "codex --no-daemon"}})
        case("tb-cx-screen-linux", tm_env, dict(mux, n=2, cl=[MK_A]), "tmux", "%3", None, sock, linux=lxs,
             tmux=("%3", "$1", [(201, "$1"), (204, "$1")]), agent="codex")
        case("tb-cx-exec-linux", tm_env, dict(mux, n=2, cl=[MK_A]), "tmux", linux=merged(lxs, {90: {"ppid": 80, "comm": "codex", "args": "codex exec x y"}}),
             tmux=("%3", "$1", [(201, "$1"), (204, "$1")]), agent="codex", event="Stop")
        # No codex among the ancestors, or nothing can be read: whether it is the daemon is not known,
        # so unknown, and no scope field of an environment that may be another tab's.
        case("tb-cx-nohost", stale, {"st": "c", "why": "daemon"}, "tmux",
             procs={80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 510, "comm": "sh"}, 510: {"ppid": 80, "comm": "node", "args": "node x.js"}}, **cx)
        case("tb-cx-noread", {"LC_SIMPLETERM_TAB": MK_A, "TMUX": "/x,1,0", "TMUX_PANE": "%2"}, {"st": "c", "why": "daemon"}, "tmux", agent="codex", off=True)
        # Another app's app-server (Orca's, an IDE's: no --managed-daemon; AhMunGa/simple-term#1603): its sessions are in no
        # tab, whatever its environment (that of a tab that started the app) says, and its multiplexer is not known.
        case("tb-cx-appserver", stale, {"st": "b"}, "unknown",
             procs={80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 501, "comm": "sh"},
                    501: {"ppid": 80, "comm": "codex", "args": "codex app-server --listen stdio://"}, 510: other}, **cx)
        # Orca [measured macOS]: Orca Agents, orca-provider-exec, codex ... app-server (the last word). VS Code's
        # extension [measured macOS] under its extension host, and in a VS Code server over SSH (/proc).
        orca_cx = '/opt/homebrew/bin/codex -c hooks.state={"/Users/u/.codex/hooks.json:stop:0:0"={enabled=false}} app-server'
        case("tb-cx-orca", dict(stale, HERDR_ENV="1", HERDR_PANE_ID="w1:p1", HERDR_SESSION="s2"), {"st": "b"}, "unknown",
             procs={500: {"ppid": 501, "comm": "sh"}, 501: {"ppid": 502, "comm": "/opt/homebrew/bin/codex", "args": orca_cx},
                    502: {"ppid": 503, "comm": "/Applications/Orca.app/Contents/MacOS/orca-provider-exec",
                          "args": "/Applications/Orca.app/Contents/MacOS/orca-provider-exec --cli-input-fd7 1000 3000 session stdin-end -- " + orca_cx},
                    503: {"ppid": 1, "comm": "Orca Agents", "args": "/Applications/Orca Agents.app/Contents/MacOS/Orca Agents --max-semi-space-size=4"},
                    510: other}, **cx)
        vsc = "/Users/u/.vscode/extensions/openai.chatgpt-26.1209.21055-darwin-arm64/bin/macos-aarch64/codex"
        case("tb-cx-vscode", stale, {"st": "b"}, "unknown",
             procs={500: {"ppid": 501, "comm": "sh"},
                    501: {"ppid": 502, "comm": vsc, "args": vsc + " -c features.code_mode_host=true app-server --analytics-default-enabled"},
                    502: {"ppid": 1, "comm": "Code Helper (Plugin)", "args": "/Applications/Visual Studio Code.app/Contents/Frameworks/Code Helper (Plugin).app/Contents/MacOS/Code Helper (Plugin) --type=utility"},
                    510: other}, **cx)
        # Codex's daemon from a binary that predates --managed-daemon (its launcher leaves the flag out): the default
        # control socket tells it, c daemon as before, not tied. Another socket is another program's.
        case("tb-cx-daemon-noflag", stale, {"st": "c", "why": "daemon"}, "tmux",
             procs={80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 501, "comm": "sh"},
                    501: {"ppid": 1, "comm": "codex", "args": "codex app-server --remote-control --listen unix://"},
                    511: resumed("tb-cx-daemon-noflag", {"LC_SIMPLETERM_TAB": MK_B})}, **cx)
        case("tb-cx-own-socket", stale, {"st": "b"}, "unknown",
             procs={80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 501, "comm": "sh"},
                    501: {"ppid": 80, "comm": "codex", "args": "codex app-server --listen unix:///tmp/app.sock"}}, **cx)
        case("tb-cx-vscode-linux", stale, {"st": "b"}, "unknown",
             linux={80: {"ppid": 1, "comm": "node", "args": "/home/u/.vscode-server/cli/servers/Stable-abc/server/node /home/u/.vscode-server/cli/servers/Stable-abc/server/out/bootstrap-fork --type=extensionHost"},
                    500: {"ppid": 501, "comm": "sh"},
                    501: {"ppid": 80, "comm": "codex", "args": "/home/u/.vscode-server/extensions/openai.chatgpt-26.1209.21055-linux-x64/bin/linux-x86_64/codex app-server --analytics-default-enabled"}},
             **cx)
        # The same from /proc: the candidates listed there, and a line feed inside another variable's
        # value does not make a marker.
        lcx = {80: {"ppid": 1, "comm": "bash"}, 500: {"ppid": 501, "comm": "sh"},
               501: {"ppid": 1, "comm": "codex", "args": "codex app-server --listen unix:///tmp/x --managed-daemon"},
               510: {"ppid": 80, "comm": "codex", "args": "codex", "env": {"LC_SIMPLETERM_TAB": MK_A, "PATH": "/usr/bin"}, "fd": {0: "/dev/pts/1"}},
               511: {"ppid": 80, "comm": "codex", "args": "codex resume tb-cx-linux",
                     "env": {"NOTE": "x\nLC_SIMPLETERM_TAB=" + MK_C, "LC_SIMPLETERM_TAB": MK_B, "PATH": "/usr/bin"}, "fd": {0: "/dev/pts/2"}}}
        case("tb-cx-linux", {}, {"st": "a", "tm": MK_B}, linux=lcx, **cx)
        case("tb-cx-linux-unbound", {}, {"st": "c", "why": "daemon", "n": 2, "cl": [MK_A, MK_B]}, linux=lcx, **cx)
        for sid, agent, inp, env, *_ in cases:
            s.run(agent, inp, env)

        def plains(recs):
            got = {}
            for r in recs:
                if r["path"] == "/v1/ingest" and r.get("plain"):
                    got[(r.get("plain_json") or {}).get("sid")] = r["plain"]
            return got
        wait_for(lambda: len(plains(tctl("/_ctl/records")["records"])) >= len(cases) and len(plains(s.records())) >= len(cases), 30)
        tun_p, rel_p = plains(tctl("/_ctl/records")["records"]), plains(s.records())
        order = ("mux", "pane", "msess", "msock", "tab", "tms")
        for sid, agent, inp, env, tab, mux_v, pane, msess, msock in cases:
            for where, got in (("tunnel", tun_p), ("relay", rel_p)):
                raw = got.get(sid)
                j = json.loads(raw) if raw else {}
                want_tab = tab if where == "tunnel" else None
                ok = (raw is not None and j.get("tab") == want_tab and j.get("mux") == mux_v and j.get("pane") == pane
                      and j.get("msess") == msess and j.get("msock") == (msock if where == "tunnel" else None))
                # key order: mux, pane, msess, msock, tab, then tms (if/event-v2#common-fields)
                ok = ok and [k for k in j if k in order] == [k for k in order if k in j]
                if ok and want_tab:
                    ok = list(j["tab"]) == [k for k in ("st", "tm", "why", "n", "cl") if k in want_tab]
                s.check("tab %s: %s tab %s mux %s pane %s msess %s msock %s" % (sid, where, want_tab, mux_v, pane, msess, msock and "set"),
                        ok, str(raw)[:400])
        # codex exec asks nobody: its permission request goes nowhere and does not wait (AhMunGa/simple-term#1590).
        root = tab_bin(base / "cx-exec-ask", procs=on_screen("codex exec fix it"), tmux=cx_cl)
        t0 = time.time()
        s.run("codex", cx_in("tb-cx-exec-ask"), dict(cx_tm, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID="500"))
        took = time.time() - t0
        s.settle("codex exec's request")
        s.check("tab tb-cx-exec-ask: codex exec's permission request sends nothing and does not wait",
                "tb-cx-exec-ask" not in plains(tctl("/_ctl/records")["records"]) and "tb-cx-exec-ask" not in plains(s.records()) and took < 4,
                "%.1f s %s" % (took, s.log_text()[-300:]))
        # The session record of a Codex hook (if/session-record#scope): of every session, wherever it was
        # begun, but for codex exec. Made at a prompt or a session's start only; one that is there is kept up.
        sd = s.home / ".simpleterm" / "sessions" / "codex"
        builtin = {80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 510, "comm": "sh"}, 510: tui({}, "codex --no-daemon")}
        marked = {"LC_SIMPLETERM_TAB": MK_A}

        def rec_run(sid, env, procs, event="UserPromptSubmit"):
            root = tab_bin(base / (sid + "-" + event), procs=procs)
            s.run("codex", cx_in(sid, event), dict(env, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID="500"))
            rec = sd / (sid + ".json")
            return json.loads(rec.read_text()) if rec.exists() else None
        recs = [  # (sid, hook environment, processes, record written, its mux)
            ("cx-rec-sole", {}, daemon("cx-rec-sole", {510: tui(marked)}), True, None),
            ("cx-rec-sole-tmux", {}, daemon("cx-rec-sole-tmux", merged(in_tmux, {510: tui(marked, ppid=86)})), True, "tmux"),
            ("cx-rec-exact", {}, daemon("cx-rec-exact", {510: tui({}), 511: resumed("cx-rec-exact", marked)}), True, None),
            ("cx-rec-nomark", stale, daemon("cx-rec-nomark", {510: tui({})}), True, None),
            ("cx-rec-unbound", stale, daemon("cx-rec-unbound", {510: tui(marked), 511: tui({"LC_SIMPLETERM_TAB": MK_B})}), True, "unknown"),
            ("cx-rec-noenv", stale, daemon("cx-rec-noenv", {510: {"ppid": 80, "comm": "codex", "args": "codex"}}), True, None),
            ("cx-rec-builtin", {"SIMPLETERM": "1"}, builtin, True, None),
            ("cx-rec-builtin-other", {}, builtin, True, None),
            ("cx-rec-screen-tmux", dict(cx_tm, SIMPLETERM="1"), on_screen("codex --no-daemon"), True, "tmux"),
            ("cx-rec-exec-tmux", dict(cx_tm, SIMPLETERM="1"), on_screen("codex exec x y"), False, None),
            # Another app's app-server (an IDE's): a conversation as any other.
            ("cx-rec-appserver", stale, {80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 501, "comm": "sh"},
                                         501: {"ppid": 80, "comm": "codex", "args": "codex app-server --analytics-default-enabled"}}, True, "unknown"),
            # Codex's daemon without --managed-daemon (a binary that predates it): its SIMPLETERM, as before.
            ("cx-rec-daemon-noflag", stale, {80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 501, "comm": "sh"},
                                             501: {"ppid": 1, "comm": "codex", "args": "codex app-server --listen unix://"}}, True, "tmux"),
        ]
        for sid, env, procs, want, rmux in recs:
            r = rec_run(sid, env, procs)
            s.check("tab %s: session record %s, mux %s" % (sid, "written" if want else "not written", rmux),
                    (r is not None and r.get("mux") == rmux and "pane" not in r) if want else r is None, str(r)[:300])
        # Not at an event that is neither a prompt nor a session's start.
        r = rec_run("cx-rec-late", {}, daemon("cx-rec-late", {510: tui(marked)}), "PermissionRequest")
        s.check("tab cx-rec-late: no record is made at a permission request", r is None and not (sd / "cx-rec-late.beat").exists(), str(r)[:300])
        # An editor's server runs many conversations: what is kept of one is not written over by the next.
        kept = s.home / ".simpleterm" / "run"
        s.check("tab cx-rec-appserver: each conversation of an editor's server is kept apart",
                (kept / "live.codex.cx-rec-appserver").exists() and not (kept / "live.codex.+501").exists(),
                str(sorted(f.name for f in kept.glob("live.codex.*")))[:300])
        # Claude Code at a screen and for an editor, where a person talks; for an SDK and for one prompt, where nobody does.
        program = "claude --output-format stream-json --verbose --input-format stream-json"
        chat = "structured-agent-session-76e33f1b-c69a-4194-beff-19f716d85267:81280a2b-f802-435b-b7a0-4d67b76cae1e"
        for sid, args, entry, orca, wants in (
                ("cl-rec-screen", "claude", "cli", "", (True, True)), ("cl-rec-editor", program, "claude-vscode", "", (True, True)),
                ("cl-rec-orca", program, "sdk-ts", chat, (True, True)),
                ("cl-rec-sdk", program, "sdk-ts", "", (False, True)), ("cl-rec-print", "claude -p go", "sdk-cli", "", (False, False))):
            root = tab_bin(base / sid, procs={80: {"ppid": 1, "comm": "-zsh"}, 500: {"ppid": 501, "comm": "sh"},
                                              501: {"ppid": 80, "comm": "claude", "args": args}})
            s.run("claude", json.dumps({"session_id": sid, "hook_event_name": "UserPromptSubmit", "cwd": "/w/repo", "prompt": "go"}),
                  dict(CLAUDE_CODE_ENTRYPOINT=entry, ORCA_PANE_KEY=orca, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID="500"))
            rec = (s.home / ".simpleterm" / "sessions" / "claude-code" / (sid + ".json")).exists()
            lives = any(sid in f.read_text() for f in kept.glob("live.claude-code.*"))
            s.check("tab %s: it has %s record and %s" % (sid, "a" if wants[0] else "no", "lives" if wants[1] else "is no conversation"),
                    (rec, lives) == wants, "record %s, lives %s" % (rec, lives))
        # A record that is there is kept up whatever the processes are now, and keeps its multiplexer
        # when no TUI of the session can be looked at.
        two = daemon("cx-rec-sole-tmux", {510: tui({}), 511: tui({})})
        root = tab_bin(base / "cx-rec-again", procs=two)
        s.run("codex", json.dumps(dict(json.loads(cx_in("cx-rec-sole-tmux", "UserPromptSubmit")), prompt="again")),
              dict(stale, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID="500"))
        r = json.loads((sd / "cx-rec-sole-tmux.json").read_text())
        s.check("tab cx-rec-again: a record that is there is kept up without a TUI to tie it to, with the multiplexer it had",
                r.get("last_prompt") == "again" and r.get("mux") == "tmux", str(r)[:300])
        # A late prompt-less event of a recorded session whose TUI has gone, the only TUI left being another
        # tab's inside tmux: the record does not take that TUI's multiplexer. A TUI tied by its arguments does.
        root = tab_bin(base / "cx-rec-late-other", procs=daemon("cx-rec-sole", merged(in_tmux, {510: tui(marked, ppid=86)})))
        s.run("codex", json.dumps(dict(json.loads(cx_in("cx-rec-sole", "UserPromptSubmit")), prompt="late")),
              dict(SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID="500"))
        r = json.loads((sd / "cx-rec-sole.json").read_text())
        s.check("tab cx-rec-late-other: the record of a session does not take the multiplexer of another tab's only TUI",
                r.get("last_prompt") == "late" and "mux" not in r, str(r)[:300])
        root = tab_bin(base / "cx-rec-late-tied", procs=daemon("cx-rec-sole", merged(in_tmux, {510: tui({}), 511: resumed("cx-rec-sole", marked, ppid=86)})))
        s.run("codex", json.dumps(dict(json.loads(cx_in("cx-rec-sole", "UserPromptSubmit")), prompt="tied")),
              dict(SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN=str(root), SIMPLETERM_HOOK_TEST_IDPPID="500"))
        r = json.loads((sd / "cx-rec-sole.json").read_text())
        s.check("tab cx-rec-late-tied: the record takes the multiplexer of the TUI tied to the session by its arguments",
                r.get("last_prompt") == "tied" and r.get("mux") == "tmux", str(r)[:300])
        # The relay summary over budget: a long command gives way first; msess, mux and pane stay.
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="suppressed", unknown_error="unknown", max_body=65536)}})
        big = "".join(chr(0x4E00 + i) for i in range(600))
        env = {"HERDR_ENV": "1", "HERDR_PANE_ID": "p" * 64, "HERDR_SESSION": "s" * 64}
        sid_big = "tb-big-" + "x" * 121
        big_in = json.loads(v2_perm(command=big, session=sid_big, cwd="/w/" + "\u6df1" * 64))
        big_in["tool_input"]["description"] = big[:120]
        s.run("claude", json.dumps(big_in), env)
        wait_for(lambda: plains(s.records()).get(sid_big) and plains(tctl("/_ctl/records")["records"]).get(sid_big), 15)
        rel = plains(s.records()).get(sid_big) or ""
        tun_raw = plains(tctl("/_ctl/records")["records"]).get(sid_big) or ""
        jr = json.loads(rel) if rel else {}
        s.check("tab: relay over budget cuts the command, keeps msess, mux and pane, within 2200 bytes",
                bool(rel) and jr.get("msess") == "s" * 64 and "msess" not in (jr.get("cut") or {}) and jr.get("mux") == "herdr"
                and jr.get("pane") == "p" * 64 and len(rel.encode()) <= 2200 and " characters \u2026 " in jr["req"]["ask"]["cmd"],
                "%d %s" % (len(rel.encode()), json.dumps({k: v for k, v in jr.items() if k not in ("msg", "req", "sid", "cwd", "nonce", "pane")})[:500]))
        s.check("tab: the tunnel keeps msess", json.loads(tun_raw).get("msess") == "s" * 64 if tun_raw else False, tun_raw[:200])
        # Within budget the relay keeps msess.
        s.run("claude", v2_perm(session="tb-small"), dict(env, HERDR_PANE_ID="w1:p1", HERDR_SESSION="s2"))
        wait_for(lambda: plains(s.records()).get("tb-small"), 15)
        js = json.loads(plains(s.records()).get("tb-small") or "{}")
        s.check("tab: relay within budget keeps msess", js.get("msess") == "s2" and "cut" not in js, str(js)[:300])
    finally:
        tun.terminate()
        tun.wait(5)


def t_v2_versions(s):
    """SimpleTerm if/hook-events-identification#version-cache: the agent's version where the agent gives none: `--version`, run in the background
    when the executable is new or newer than the cache; the first dotted number is taken."""
    if IS_WIN:
        return
    s.setup([(LINK_A, {"push": "disabled"})])
    fake = s.bin / "opencode"
    fake.write_text("#!/bin/sh\necho 'opencode version 2.0.5 (abc)'\n")
    fake.chmod(0o755)
    try:
        stop = json.dumps({"hook_event_name": "Stop", "session_id": "ses_v", "cwd": "/w", "last_assistant_message": "t", "oc": "2"})
        s.run("opencode", stop)
        cache = s.home / ".simpleterm" / "run" / "ver.opencode"
        wait_for(cache.exists, 10)
        s.check("version cache: written in the background", cache.exists() and cache.read_text().split("\n")[1] == "2.0.5",
                cache.read_text() if cache.exists() else "-")
        # The first event's own send (no version yet) is in before the next one is looked at.
        wait_for(lambda: ingests(s, "done"), 20)
        s.ctl("/_ctl/reset", {})
        s.run("opencode", stop)
        p = (wait_for(lambda: ingests(s, "done"), 10) or [{}])[0].get("plain_json") or {}
        s.check("version cache: av on the next event (relay: no avs)", p.get("av") == "2.0.5" and "avs" not in p, str(p)[:300])
    finally:
        fake.unlink()


def t_v2_claude_question_once(s):
    """Claude Code reports one question twice (PreToolUse, then PermissionRequest): the decidable
    PermissionRequest goes, the PreToolUse report waits ask_delay for it and then goes only alone."""
    s.setup([(LINK_A, {"push": "disabled"})], conf={"ask_delay": 2})
    q = {"session_id": "sq1", "cwd": "/w", "tool_name": "AskUserQuestion",
         "tool_input": {"questions": [{"question": "Which DB?", "header": "DB", "options": [{"label": "A"}, {"label": "B"}]}]}}
    s.run("claude", json.dumps(dict(q, hook_event_name="PreToolUse")))
    s.run("claude", json.dumps(dict(q, hook_event_name="PermissionRequest")))
    s.settle("the PreToolUse report's wait (ask_delay, 2 s) and the sends")
    qs = ingests(s, "question")
    s.check("claude question: one alert, the decidable one", len(qs) == 1 and qs[0]["body"].get("wait") and (qs[0].get("plain_json") or {}).get("req", {}).get("can"),
            str([(r["body"].get("wait"), (r.get("plain_json") or {}).get("req")) for r in qs])[:400])
    s.ctl("/_ctl/reset", {})
    s.run("claude", json.dumps(dict(q, session_id="sq2", hook_event_name="PreToolUse")))
    qs = wait_for(lambda: ingests(s, "question"), 8)
    s.check("claude question: PreToolUse alone still alerts (not decidable)", qs and "wait" not in qs[0]["body"], str(qs)[:300])


def regen_v2():
    """Writes tests/fixtures/v2/expected.json from the program (review the diff before committing)."""
    s = Suite("regen")
    try:
        exp = {}
        for case in v2_cases():
            got, outs = v2_run_case(s, case)
            exp[case["name"]] = {"plain": got, "stdout": [o.strip() for o in outs]}
            print(case["name"], len(got))
        (V2_DIR / "expected.json").write_text(json.dumps(exp, indent=1, ensure_ascii=False) + "\n", encoding="utf-8")
    finally:
        s.close()


def t_v2_opencode_js(s):
    """Event format v2 through the OpenCode plugins: scope (always), a reason with a rejection, the
    1.19 question routes, the other open requests (SimpleTerm if/event-v2-request#affects) and the bridge's pending file."""
    if not NODE or IS_WIN:
        return
    d = str(s.tmp)
    # 2.x: two open requests of a session; a decision on the first that the user saw both of.
    s.setup([(LINK_A, {"decisions": [{"decision": "deny", "after": 2, "dext": {"act": "deny_reason", "reason": "no", "seen": ["per_9", "per_10"]}}]})])
    ask = lambda rid, eid: {"id": eid, "type": "permission.asked", "location": {"directory": d},
                            "data": {"id": rid, "sessionID": "ses_9", "action": "shell", "resources": ["npm run build"], "save": ["npm *"]}}
    calls = node_plugin(s, "v2", {"directory": d, "steps": [{"event": ask("per_9", "e1")}, {"event": ask("per_10", "e2")}], "wait": 30000, "replies": 1})
    rs = replies(calls)
    s.check("opencode 2.x v2: deny_reason with every open request seen -> reject with the reason",
            rs[:1] == [{"sessionID": "ses_9", "requestID": "per_9", "decision": "reject", "message": "no"}], str(calls)[:400])
    reqs = [(r.get("plain_json") or {}).get("req") for r in ingests(s, "permission")]
    s.check("opencode 2.x v2: the second request names the first as another open one",
            any(r and r.get("id") == "per_10" and r.get("others") == ["per_9"] for r in reqs), str(reqs)[:400])


def t_opencode_schedule(s):
    """OpenCode 2.2.3+ schedules (flag `schedules`; SimpleTerm if/hook-events-scheduled#scheduled-end, if/hook-events-turn#turn-end).
    The events are those 2.2.7 sent with a model stub (2026-11-16): a schedule's prompt is a user
    inbox item with payload.metadata.schedule, a person's one without it, a background shell's report a synthetic item
    naming the shell. A scheduled turn rests while schedule_list has an active schedule, its last one is a done with by
    schedule to the tunnels only; a schedule's prompt inside a person's turn leaves it the person's; the report of a shell
    a scheduled turn started is the schedule's."""
    if not NODE or IS_WIN:
        return
    d = str(s.tmp)
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        n = [100]

        def ev(typ, **data):
            n[0] += 1
            return {"event": {"id": "evt_%d" % n[0], "type": typ, "location": {"directory": d}, "data": data}}

        sid = "ses_s"
        sch = "sch_1e29c1c1c001LYyOwyXTrzGqiq"

        def human(inbox):
            return [ev("session.inbox.enqueued", sessionID=sid, inboxID=inbox,
                       item={"type": "user", "payload": {"text": "every 15s say tick, twice"}, "delivery": "steer"})]

        def scheduled(run):
            inbox = "msg_%s_%d" % (sch, run)
            return [ev("session.inbox.enqueued", sessionID=sid, inboxID=inbox,
                       item={"type": "user", "payload": {"text": "say tick", "metadata": {"schedule": {
                           "id": sch, "name": "twice", "run": run, "dueAt": 1794803274060, "late": False, "check": {}}}},
                           "delivery": "steer"}),
                    ev("session.execution.started", sessionID=sid),
                    ev("session.inbox.delivered", sessionID=sid, inboxID=inbox)]

        def turn(start):
            return start[:1] + [ev("session.execution.started", sessionID=sid),
                                ev("session.inbox.delivered", sessionID=sid, inboxID=start[0]["event"]["data"]["inboxID"])]

        def info(status, left):
            return [{"id": sch, "sessionID": sid, "name": "twice", "when": {"type": "every", "every": "15 seconds"},
                     "action": {"type": "prompt", "prompt": "say tick"}, "status": status, "remainingRuns": left}]

        def run(steps, sched, instances=None):
            s.ctl("/_ctl/reset", {})
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
            sc = {"directory": d, "sessions": {sid: {"title": "Ticks"}}, "schedules": {sid: sched}, "steps": steps, "wait": 3000}
            if instances:
                sc["instances"] = instances
            return node_plugin(s, "v2", sc)

        def tunnel(ev_):
            return [r for r in ingests(s, ctl=tctl) if (r.get("body") or {}).get("ev") == ev_]

        def by(recs):
            return [((r.get("plain_json") or {}).get("turn") or {}).get("by") for r in recs]

        def scheduled_state():
            return [r for r in tunnel("state") if (r.get("plain_json") or {}).get("st") == "scheduled"]

        succeeded = ev("session.execution.succeeded", sessionID=sid)
        # The person's turn that sets the schedule: done (by user), though the schedule is active.
        calls = run(turn(human("msg_1e29c1412001eEc8auhRq89EUd")) + [succeeded], info("active", 2))
        s.check("opencode schedule: the person's turn -> done (by user)",
                by(wait_for(lambda: ingests(s, "done"), 20)) == ["user"], str(ingests(s))[:300])
        s.check("opencode schedule: a person's turn does not ask schedule_list", not [c for c in calls if "schedule_list" in c],
                str(calls)[:300])
        # Run 1 of 2: a schedule is left -> state scheduled, no done.
        run(scheduled(1) + [ev("session.execution.succeeded", sessionID=sid)], info("active", 1))
        st = wait_for(scheduled_state, 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode schedule: a run with a run left -> state scheduled (by schedule), no done",
                st and by(st) == ["schedule"] and (st[0].get("plain_json") or {}).get("turn", {}).get("crons")
                and not tunnel("done") and not ingests(s, "done"), str(ingests(s, ctl=tctl))[:400] + str(ingests(s))[:200])
        # Run 2, the last (the schedule is done when its prompt is sent): a done by schedule to the tunnel only.
        run(scheduled(2) + [ev("session.execution.succeeded", sessionID=sid)], info("done", 0))
        dn = wait_for(lambda: tunnel("done"), 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode schedule: the last run -> done by schedule to the tunnel only",
                by(dn) == ["schedule"] and not ingests(s, "done"), str(dn)[:300] + str(ingests(s))[:300])
        # Without the enqueued item (a plugin that came up late), the inbox id of a schedule's prompt still tells it.
        run([ev("session.execution.started", sessionID=sid),
             ev("session.inbox.delivered", sessionID=sid, inboxID="msg_%s_3" % sch),
             ev("session.execution.succeeded", sessionID=sid)], [])
        dn = wait_for(lambda: tunnel("done"), 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode schedule: a delivered msg_sch_ id alone -> the schedule's turn",
                by(dn) == ["schedule"] and not ingests(s, "done"), str(dn)[:300] + str(ingests(s))[:300])
        # No session.inbox.delivered (every 2.2.7 run had one, nothing promises it): an item enqueued while the session
        # was idle is the execution's that starts next, so the last run stays quiet (AhMunGa/simple-term#469) ...
        run(scheduled(2)[:2] + [ev("session.execution.succeeded", sessionID=sid)], info("done", 0))
        dn = wait_for(lambda: tunnel("done"), 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode schedule: the last run without its delivered event -> done by schedule to the tunnel only",
                by(dn) == ["schedule"] and not ingests(s, "done"), str(dn)[:300] + str(ingests(s))[:300])
        # ... and a person's prompt the same way is the person's turn.
        run(human("msg_1e29c1412001bbbbbbbbbbbbbbbb") + [ev("session.execution.started", sessionID=sid), succeeded],
            info("active", 1))
        s.check("opencode schedule: a person's turn without its delivered event -> done (by user)",
                by(wait_for(lambda: ingests(s, "done"), 20)) == ["user"], str(ingests(s))[:300])
        # Two project directories, two plugin instances, each sees every event (the other one first): the execution
        # and inbox bookkeeping runs once per event, so the judgement is the same as with one instance.
        two = [str(s.tmp / "other-project"), d]
        run(scheduled(2)[:2] + [ev("session.execution.succeeded", sessionID=sid)], info("done", 0), two)
        dn = wait_for(lambda: tunnel("done"), 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode schedule, two instances: the last run without its delivered event -> done by schedule, tunnel only",
                by(dn) == ["schedule"] and not ingests(s, "done"), str(dn)[:300] + str(ingests(s))[:300])
        steps = turn(human("msg_1e29c1412001cccccccccccccccc"))
        steps += [ev("session.inbox.enqueued", sessionID=sid, inboxID="msg_%s_1" % sch,
                     item={"type": "user", "payload": {"text": "say tick", "metadata": {"schedule": {"id": sch, "run": 1}}},
                           "delivery": "steer"}),
                  ev("session.inbox.delivered", sessionID=sid, inboxID="msg_%s_1" % sch), succeeded]
        run(steps, info("active", 1), two)
        s.check("opencode schedule, two instances: a schedule's prompt inside a person's turn -> the person's done",
                by(wait_for(lambda: ingests(s, "done"), 20)) == ["user"], str(ingests(s))[:300] + str(tunnel("state"))[:200])
        # A schedule's prompt that comes during a person's turn joins it: the person's done.
        steps = turn(human("msg_1e29c1412001aaaaaaaaaaaaaaaa"))
        steps += [ev("session.inbox.enqueued", sessionID=sid, inboxID="msg_%s_1" % sch,
                     item={"type": "user", "payload": {"text": "say tick", "metadata": {"schedule": {"id": sch, "run": 1}}},
                           "delivery": "steer"}),
                  ev("session.inbox.delivered", sessionID=sid, inboxID="msg_%s_1" % sch), succeeded]
        run(steps, info("done", 0))
        s.check("opencode schedule: a schedule's prompt inside a person's turn -> the person's done",
                by(wait_for(lambda: ingests(s, "done"), 20)) == ["user"], str(ingests(s))[:300])
        # A scheduled turn starts a background shell; the shell's report turn is the schedule's.
        shell = "sh_1e2ae2c770019UON02jWlTl6VR"
        steps = scheduled(1) + [
            ev("shell.created", info={"id": shell, "status": "running", "command": "sleep 4; echo BG_K",
                                      "metadata": {"sessionID": sid}}),
            ev("session.execution.succeeded", sessionID=sid), {"sleep": 1500},
            ev("shell.exited", id=shell, exit=0, status="exited"),
            ev("session.inbox.enqueued", sessionID=sid, inboxID="msg_1e2ae2cb4001FT4ZLXHf2PQjVB",
               item={"type": "synthetic", "payload": {
                   "text": "<shell id=\"%s\" state=\"completed\" command=\"sleep 4; echo BG_K\">\nBG_K\n\n</shell>" % shell,
                   "description": "sleep 4; echo BG_K",
                   "metadata": {"source": "shell", "shellID": shell, "jobID": shell, "state": "completed", "exit": 0}},
                   "delivery": "steer"}),
            ev("session.execution.started", sessionID=sid),
            ev("session.inbox.delivered", sessionID=sid, inboxID="msg_1e2ae2cb4001FT4ZLXHf2PQjVB"),
            ev("session.execution.succeeded", sessionID=sid)]
        run(steps, [])
        dn = wait_for(lambda: tunnel("done"), 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode schedule: the report of a shell a scheduled turn started -> one done by schedule, tunnel only",
                by(dn) == ["schedule"] and not ingests(s, "done"), str(dn)[:300] + str(ingests(s))[:300])
    finally:
        tun.terminate()
        tun.wait(5)


def t_opencode_tui(s):
    """OpenCode 2.x TUI part (tui.js, SimpleTerm if/hook-tab-opencode#claims): what it claims (cur: the root session
    of the route; seen: the roots this TUI had as cur that are still tabs, newest first, none while tabs are off;
    the tab's marker, SIMPLETERM and multiplexer variables, a value over 1,024 bytes left out), when (at start, a change
    seen by the 250 ms look, server.connected, a failed call again at the next look) and how (the RPC simpleterm-tab at
    this TUI's location, none without one, the client read at each call); a call with no answer in 5 s counts as failed;
    after 8 failures in a row the calls space out (2 s, 4 s, 5 s at most) until one succeeds or server.connected."""
    if not NODE or IS_WIN:
        return
    env = {"LC_SIMPLETERM_TAB": MK_A, "SIMPLETERM": "1", "TMUX": "/tmp/tmux-501/default,77,0", "TMUX_PANE": "%3",
           "HERDR_TAB_ID": "w1:t1", "OPENCODE_OTHER": "x", "HERDR_SOCKET_PATH": "/x" * 600, "ZELLIJ": "0", "ZELLIJ_PANE_ID": "3",
           "ZELLIJ_SESSION_ID": "bbfe833db359", "ORCA_PANE_KEY": "tab:5e80e60a"}

    def run(steps, **kw):
        sc = dict({"env": env, "route": {"type": "session", "sessionID": "ses_A"}, "tabs": ["ses_A", "ses_B"],
                   "location": "/w/proj", "steps": steps}, **kw)
        return node_plugin(s, "tui", sc, timeout=60)

    def at(calls, mark):
        return next((c["at"] for c in calls if c.get("mark") == mark), None)

    def claims(calls, after=-1, before=10 ** 9):
        return [c for c in calls if "claim" in c and after <= c["at"] < before]

    def route(sid):
        return {"route": {"type": "session", "sessionID": sid}}

    calls = run([{"sleep": 450}, route("ses_B"), {"sleep": 500}, {"route": {"type": "home"}}, {"sleep": 500},
                 {"tabs": ["ses_B"]}, {"sleep": 500}, {"roots": {"ses_sub": "ses_B"}}, route("ses_sub"), {"sleep": 500},
                 {"mark": "quiet"}, {"sleep": 900}, {"mark": "connected"}, {"emit": "server.connected"}, {"sleep": 300}])
    cl = claims(calls)
    seq = [(c["claim"].get("cur"), c["claim"].get("seen")) for c in cl]
    s.check("opencode tui: its own id, the claim of the route's root and of the tabs it showed, newest first",
            calls[0].get("id") == "simpleterm.tui" and seq[:5] == [("ses_A", []), ("ses_B", ["ses_A"]), ("", ["ses_B", "ses_A"]),
                                                                  ("", ["ses_B"]), ("ses_B", [])], str(seq) + str(calls)[:300])
    first = cl[0]["claim"] if cl else {}
    s.check("opencode tui: the claim's fields (the tab's values only, a long one left out) at this TUI's location",
            first.get("v") == 1 and isinstance(first.get("pid"), int) and first["pid"] > 1 and isinstance(first.get("t"), int)
            and first.get("tab") == MK_A and first.get("st") is True
            and first.get("env") == {k: env[k] for k in ("TMUX", "TMUX_PANE", "ZELLIJ", "ZELLIJ_PANE_ID", "ZELLIJ_SESSION_ID", "ORCA_PANE_KEY")}
            and cl[0].get("rpc") == "simpleterm-tab" and cl[0].get("opts") == {"location": {"directory": "/w/proj"}}, str(cl[:1]))
    q, c2 = at(calls, "quiet"), at(calls, "connected")
    s.check("opencode tui: no claim while nothing changes; server.connected sends it again",
            q is not None and claims(calls, q, c2) == [] and [c["claim"]["cur"] for c in claims(calls, c2)] == ["ses_B"], str(seq))
    s.check("opencode tui: its cleanup stops listening", calls[-1].get("listeners") == 0, str(calls[-1:]))
    # Tabs off (herdr's default): no seen. Two failed calls (rpc.unavailable): sent at the next looks. No location: no
    # location option. A new client (the service restarted) is the one called.
    calls = run([{"sleep": 900}, route("ses_B"), {"sleep": 500}, {"client": 2}, route("ses_A"), {"sleep": 500}],
                enabled=False, location="", fail=2)
    cl = claims(calls)
    s.check("opencode tui: failed calls go again, tabs off claim no seen, no location, the client read at each call",
            len([c for c in calls if "failed" in c]) == 2
            and [(c["claim"]["cur"], c["claim"]["seen"], c["opts"], c["client"]) for c in cl] ==
            [("ses_A", [], None, 1), ("ses_B", [], None, 1), ("ses_A", [], None, 2)], str(calls)[:600])
    # A call that never answers (the service gone without closing): failed after 5 s, then the screen's claim goes.
    calls = run([{"sleep": 1000}, route("ses_B"), {"sleep": 5600}], hang=1)
    cl, hung = claims(calls), [c for c in calls if "hung" in c]
    s.check("opencode tui: a call with no answer for 5 s counts as failed and the next look sends",
            len(hung) == 1 and cl and cl[0]["claim"]["cur"] == "ses_B" and 4900 <= cl[0]["at"] - hung[0]["at"] <= 5600,
            str(calls)[:600])
    # Failing calls: 8 at the 250 ms looks, then 2 s and 4 s apart; server.connected and the first success end that.
    calls = run([{"sleep": 6500}, {"fail": 0}, {"mark": "up"}, {"emit": "server.connected"}, {"sleep": 300}, route("ses_B"),
                 {"sleep": 500}], fail=1000)
    fl = [c["at"] for c in calls if "failed" in c]
    up = at(calls, "up")
    gaps = [b - a for a, b in zip(fl, fl[1:])]
    s.check("opencode tui: failures in a row space out after 8, server.connected sends at once, a success ends it",
            9 <= len(fl) <= 11 and max(gaps[:7] or [0]) < 600 and len(gaps) > 8 and 1800 <= gaps[8] <= 2600
            and [c["claim"]["cur"] for c in claims(calls, up)] == ["ses_A", "ses_B"]
            and claims(calls, up)[0]["at"] - up < 200 and claims(calls, up)[1]["at"] - claims(calls, up)[0]["at"] < 900,
            str(fl) + str(claims(calls, up))[:300])
    calls = run([{"sleep": 400}], noClient=True)
    s.check("opencode tui: no client (no RPC): nothing sent, nothing broken", not claims(calls) and calls[-1].get("end") is not None,
            str(calls)[:300])


def oc_capture_hook(s):
    """A stand-in for the program that writes, one line per run, the tab variables it got and its input."""
    cap = s.tmp / "oc-cap.txt"
    hook = s.tmp / "oc-cap.sh"
    hook.write_text(
        "#!/bin/sh\n"
        "in=$(cat)\n"
        "e=$(awk 'BEGIN { for (k in ENVIRON) if (k ~ /^(LC_SIMPLETERM_TAB|SIMPLETERM|TMUX|TMUX_PANE|STY|HERDR_[A-Z_]+|ZELLIJ[A-Z_]*)$/)"
        " printf \"%s=%s\\001\", k, ENVIRON[k] }')\n"
        "printf '%s\\t%s\\n' \"$e\" \"$in\" >>\"$SIMPLETERM_OC_CAPTURE\"\n")
    hook.chmod(0o755)
    cap.write_text("")

    def got():
        out = []
        for line in cap.read_text().splitlines():
            e, _, i = line.partition("\t")
            env_ = dict(kv.split("=", 1) for kv in e.split("\x01") if "=" in kv)
            try:
                inp = json.loads(i)
            except ValueError:
                inp = {"raw": i}
            out.append((env_, inp))
        return out
    return hook, cap, got


def t_opencode_tabs(s):
    """OpenCode 2.x server part (index.js) with its TUIs' tab claims (SimpleTerm if/hook-tab-opencode#binding,
    #hook-input, #view-state, if/session-record#opencode2): a session bound to the one TUI whose screen shows it
    (cur), else to the one that has it as a tab (seen, bg 1), else many or none; the hook gets the bound TUI's tab
    values and oc_tab, never the service's; a dead, old or malformed claim is dropped; a hook waits for a claim that
    comes late; the screen's session gets one View once it stayed 1 s; a deleted session's record goes; without the
    plugin RPC the hook gets what 0.9.0 gave. The hook is a stand-in that writes what it got."""
    if not NODE or IS_WIN:
        return
    d = str(s.tmp)
    hook, cap, got = oc_capture_hook(s)
    svc = {"LC_SIMPLETERM_TAB": MK_C, "SIMPLETERM": "1", "TMUX": "/tmp/tmux-501/first,1,0", "TMUX_PANE": "%0",
           "HERDR_TAB_ID": "w9:t9", "HERDR_WORKSPACE_ID": "w9", "HERDR_STARTUP_CWD": "/x", "ZELLIJ": "0", "ZELLIJ_PANE_ID": "9"}
    env = dict(svc, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_OC_HOOK=str(hook), SIMPLETERM_OC_CAPTURE=str(cap))
    n = [0]

    def ev(typ, **data):
        n[0] += 1
        return {"event": {"id": "evt_t%d" % n[0], "type": typ, "location": {"directory": d}, "data": data}}

    def ask(sid):
        return ev("permission.asked", id="per_" + sid, sessionID=sid, action="shell", resources=["make"])

    def claim(pid, cur, seen=(), tab=MK_A, st=True, env_=None, **kw):
        return {"claim": dict({"v": 1, "pid": pid, "t": "$now", "tab": tab, "st": st, "env": env_ or {}, "cur": cur,
                               "seen": list(seen)}, **kw)}

    sess = {sid: {"title": sid, "location": {"directory": d}} for sid in
            ("ses_1", "ses_2", "ses_3", "ses_4", "ses_5", "ses_6", "ses_7", "ses_9", "ses_v1", "ses_v2", "ses_v3", "ses_v4")}
    sess["ses_1c"] = {"parentID": "ses_1", "location": {"directory": d}}

    def run(steps, wait=4000, **kw):
        cap.write_text("")
        sc = dict({"directory": d, "env": env, "rpc": True, "sleepers": 3, "sessions": sess, "steps": steps, "wait": wait}, **kw)
        return node_plugin(s, "v2", sc), got()

    def of(rows, sid, event="PermissionRequest"):
        return [r for r in rows if r[1].get("session_id") == sid and r[1].get("hook_event_name") == event]

    def one(rows, sid, bg):
        r = of(rows, sid)
        t = r[0][1].get("oc_tab", {}) if r else {}
        return len(r) == 1 and t.get("bind") == "one" and isinstance(t.get("pid"), int) and t.get("bg") == bg

    tm = {"TMUX": "/tmp/tmux-501/default,77,0", "TMUX_PANE": "%3", "ZELLIJ": "0", "ZELLIJ_PANE_ID": "3"}
    A = claim("$p0", "ses_1", ["ses_2", "ses_4"], env_=tm)
    B = claim("$p1", "ses_3", ["ses_2"], tab=MK_B, st=False)
    calls, rows = run([A, B] + [ask(x) for x in ("ses_1", "ses_4", "ses_2", "ses_3", "ses_1c", "ses_9")], wait=6000)
    r1 = of(rows, "ses_1")
    s.check("opencode tabs: the one TUI showing the session: its tab, SIMPLETERM and tmux variables, never the service's",
            one(rows, "ses_1", 0) and r1[0][0] == dict(tm, LC_SIMPLETERM_TAB=MK_A, SIMPLETERM="1"), str(rows)[:600])
    s.check("opencode tabs: a session only one TUI has as a tab: bound to it with bg 1", one(rows, "ses_4", 1), str(of(rows, "ses_4")))
    r2 = of(rows, "ses_2")
    s.check("opencode tabs: a tab of two TUIs: many with n and their markers; the service's values taken out",
            len(r2) == 1 and r2[0][1].get("oc_tab") == {"bind": "many", "n": 2, "cl": [MK_A, MK_B]} and r2[0][0] == {},
            str(r2))
    r3 = of(rows, "ses_3")
    s.check("opencode tabs: a TUI outside SimpleTerm's tab: its marker, no SIMPLETERM",
            one(rows, "ses_3", 0) and r3[0][0] == {"LC_SIMPLETERM_TAB": MK_B}, str(r3))
    s.check("opencode tabs: a subagent's request is its root session's", one(rows, "ses_1c", 0), str(of(rows, "ses_1c")))
    r9 = of(rows, "ses_9")
    s.check("opencode tabs: a session no TUI names: none, nothing of the service's",
            len(r9) == 1 and r9[0][1].get("oc_tab") == {"bind": "none"} and r9[0][0] == {}, str(r9))
    # Two TUIs whose screens show the same session: many. A claim that comes 100 ms after the request: one.
    calls, rows = run([claim("$p0", "ses_5"), claim("$p1", "ses_5", tab=MK_B, st=False), ask("ses_5"), ask("ses_7"),
                       {"sleep": 100}, claim("$p2", "ses_7", tab=MK_C)])
    r5, r7 = of(rows, "ses_5"), of(rows, "ses_7")
    s.check("opencode tabs: two screens show it: many", len(r5) == 1 and r5[0][1].get("oc_tab", {}).get("bind") == "many"
            and r5[0][1]["oc_tab"].get("n") == 2, str(r5))
    s.check("opencode tabs: a request waits for a claim that comes late",
            one(rows, "ses_7", 0) and r7[0][0].get("LC_SIMPLETERM_TAB") == MK_C, str(r7))
    # Dropped claims: a gone process, 91 s old, another version, no pid, over 8 KiB, not an object.
    calls, rows = run([claim("$dead", "ses_1"), claim("$p0", "ses_2", t="$old"), claim("$p1", "ses_3", v=2),
                       claim(0, "ses_4"), claim("$p2", "ses_5", env_={"TMUX": "x" * 9000}), {"claim": "ses_6"},
                       ask("ses_1"), ask("ses_2"), ask("ses_3"), ask("ses_4"), ask("ses_5")], wait=6000)
    s.check("opencode tabs: a dead, old, other-version, pid-less or oversized claim is dropped",
            [of(rows, x)[0][1].get("oc_tab") if of(rows, x) else None for x in ("ses_1", "ses_2", "ses_3", "ses_4", "ses_5")]
            == [{"bind": "none"}] * 5, str(rows)[:600])
    # A claim older than the one held for that TUI (a timed-out call that arrives late) does not replace it.
    calls, rows = run([claim("$p0", "ses_1"), claim("$p0", "ses_2", t="$ago:3000"), ask("ses_1"), ask("ses_2")])
    s.check("opencode tabs: an older claim of the same TUI is dropped",
            one(rows, "ses_1", 0) and [r[1].get("oc_tab") for r in of(rows, "ses_2")] == [{"bind": "none"}], str(rows)[:600])
    # The screen's session: one View after 1 s on screen; a route that changes within 1 s and "" give none; a
    # claim sent again with the same cur gives no second one; running when the session runs a turn.
    calls, rows = run([claim("$p0", "ses_v1"), {"sleep": 1300}, claim("$p0", "ses_v1"), {"sleep": 1300},
                       claim("$p0", "ses_v2"), {"sleep": 400}, claim("$p0", "ses_v3"), {"sleep": 1300},
                       claim("$p0", ""), {"sleep": 1300},
                       ev("session.execution.started", sessionID="ses_v4"), claim("$p0", "ses_v4"), {"sleep": 1500}])
    views = [(r[1].get("session_id"), r[1].get("view_state"), (r[1].get("oc_tab") or {}).get("bg"), r[1].get("cwd"))
             for r in rows if r[1].get("hook_event_name") == "View"]
    s.check("opencode tabs: View once per session that stayed 1 s on screen (idle, or running in a turn), bound without bg",
            views == [("ses_v1", "idle", 0, d), ("ses_v3", "idle", 0, d), ("ses_v4", "running", 0, d)], str(views))
    # A deleted session's record goes; another's stays.
    rec = s.home / ".simpleterm" / "sessions" / "opencode"
    rec.mkdir(parents=True, exist_ok=True)
    for name in ("ses_del.json", "ses_del.beat", "ses_keep.json"):
        (rec / name).write_text("{}\n")
    calls, rows = run([ev("session.deleted", sessionID="ses_del")], wait=2000)
    s.check("opencode tabs: session.deleted is told to the hook once, as the session's end",
            [(r[1].get("session_id"), r[1].get("hook_event_name")) for r in rows] == [("ses_del", "SessionEnd")], str(rows)[:400])
    s.check("opencode tabs: session.deleted removes the session's record", sorted(p.name for p in rec.iterdir()) == ["ses_keep.json"],
            str(sorted(p.name for p in rec.iterdir())))
    # No plugin RPC (a build without it): the hook gets no oc_tab and the service's environment, as with 0.9.0.
    calls, rows = run([ask("ses_1")], rpc=False)
    r1 = of(rows, "ses_1")
    s.check("opencode tabs: without the plugin RPC, no oc_tab and the service's environment",
            len(r1) == 1 and "oc_tab" not in r1[0][1] and r1[0][0].get("LC_SIMPLETERM_TAB") == MK_C, str(r1))


def t_opencode_tab_events(s):
    """OpenCode 2.x events and records with the tab claims, end to end through the real hook (SimpleTerm
    if/hook-tab-opencode#events, #view-state, if/event-v2#common-fields bg, if/session-record#opencode2): the bound
    TUI's tab, multiplexer, pane and msock; bg 1 to the tunnel only; many and none as c daemon with mux unknown; View
    as one state though the same state went last, with no record; a new record only for a session a SimpleTerm TUI
    names, at its prompt, with the bound TUI's multiplexer, kept up at every event, its mux changed only by an event
    bound to one TUI without bg."""
    if not NODE or IS_WIN:
        return
    d = str(s.tmp)
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {})])
        rec = s.home / ".simpleterm" / "sessions" / "opencode"
        n = [0]

        def ev(typ, **data):
            n[0] += 1
            return {"event": {"id": "evt_e%d" % n[0], "type": typ, "location": {"directory": d}, "data": data}}

        def turn(sid):
            return [ev("session.execution.started", sessionID=sid), ev("session.execution.succeeded", sessionID=sid)]

        def claim(pid, cur, seen=(), tab=MK_A, st=True, env_=None):
            return {"claim": {"v": 1, "pid": pid, "t": "$now", "tab": tab, "st": st, "env": env_ or {}, "cur": cur, "seen": list(seen)}}

        sess = {sid: {"title": "T " + sid, "location": {"directory": d}} for sid in ("ses_1", "ses_2", "ses_3", "ses_4", "ses_9", "ses_v")}
        al_all(s, *[("opencode", sid) for sid in sess])
        tm = {"TMUX": "/tmp/tmux-501/default,77,0", "TMUX_PANE": "%3"}

        def run(steps, wait=5000):
            s.ctl("/_ctl/reset", {})
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
            return node_plugin(s, "v2", {"directory": d, "rpc": True, "sleepers": 3, "sessions": sess, "steps": steps, "wait": wait})

        def tunnel(ev_, sid):
            return [(r.get("plain_json") or {}) for r in ingests(s, ctl=tctl)
                    if (r.get("body") or {}).get("ev") == ev_ and (r.get("plain_json") or {}).get("sid") == sid]

        def relay(ev_, sid):
            return [(r.get("plain_json") or {}) for r in ingests(s, ev_) if (r.get("plain_json") or {}).get("sid") == sid]

        def record(sid):
            p = rec / (sid + ".json")
            return json.loads(p.read_text()) if p.exists() else None

        # ses_9 has a record from before: it is kept up whatever the claims say.
        rec.mkdir(parents=True, exist_ok=True)
        (rec / "ses_9.json").write_text(json.dumps({"v": 1, "app": "opencode", "sid": "ses_9", "dir": d, "last_at": 1,
                                                    "started_at": 1, "state": "running", "mux": "tmux"}) + "\n")
        A = claim("$p0", "ses_1", ["ses_2", "ses_4"], env_=tm)
        B = claim("$p1", "ses_3", ["ses_2"], tab=MK_B, st=False)
        run([A, B] + turn("ses_1") + turn("ses_4") + turn("ses_2") + turn("ses_3") + turn("ses_9"), wait=8000)
        wait_for(lambda: len(tunnel("done", "ses_9")) and len(relay("done", "ses_4")), 20)
        s.settle("the plugin's hooks' background work")
        st1 = tunnel("state", "ses_1")
        s.check("opencode events: a tmux TUI's session: its multiplexer, pane, msock and tab, no bg",
                st1 and st1[0].get("mux") == "tmux" and st1[0].get("pane") == "%3" and st1[0].get("msock") == "/tmp/tmux-501/default"
                and (st1[0].get("tab") or {}).get("st") == "c" and (st1[0].get("tab") or {}).get("why") == "mux" and "bg" not in st1[0],
                str(st1)[:400])
        t4, r4 = tunnel("done", "ses_4"), relay("done", "ses_4")
        s.check("opencode events: a session in another tab of the TUI: bg 1 on the tunnel only",
                t4 and t4[0].get("bg") == 1 and t4[0].get("pane") == "%3" and r4 and "bg" not in r4[0], str(t4)[:300] + str(r4)[:300])
        t2 = tunnel("done", "ses_2")
        s.check("opencode events: many: c daemon with n and the markers, mux unknown, no pane",
                t2 and t2[0].get("tab") == {"st": "c", "why": "daemon", "n": 2, "cl": [MK_A, MK_B]} and t2[0].get("mux") == "unknown"
                and "pane" not in t2[0], str(t2)[:300])
        t3 = tunnel("done", "ses_3")
        s.check("opencode events: a TUI in a tab with a marker: a", t3 and t3[0].get("tab") == {"st": "a", "tm": MK_B}
                and "mux" not in t3[0], str(t3)[:300])
        t9 = tunnel("done", "ses_9")
        s.check("opencode events: none: c daemon without n, mux unknown", t9 and t9[0].get("tab") == {"st": "c", "why": "daemon"}
                and t9[0].get("mux") == "unknown", str(t9)[:300])
        r1, r2, r3, r9 = record("ses_1"), record("ses_2"), record("ses_3"), record("ses_9")
        s.check("opencode records: made for every session, with the bound TUI's multiplexer",
                r1 and r1.get("mux") == "tmux" and r1.get("dir") == d and r1.get("state") == "idle"
                and r2 and r2.get("mux") == "unknown" and record("ses_4") and r3 and "mux" not in r3, str((r1, r2, r3)))
        s.check("opencode records: a record from before is kept up though no TUI names its session",
                r9 and r9.get("state") == "idle" and r9.get("last_at", 0) > 1 and r9.get("mux") == "tmux", str(r9))
        # The mux of a record: not changed by an event bound to many or with bg, changed by one bound to one TUI.
        run([claim("$p0", "ses_x", ["ses_1"]), claim("$p1", "ses_y", ["ses_1"], tab=MK_B)] + turn("ses_1"))
        wait_for(lambda: len(tunnel("done", "ses_1")), 20)
        s.settle("the plugin's hooks' background work")
        m_many = (record("ses_1") or {}).get("mux")
        run([claim("$p0", "ses_x", ["ses_1"])] + turn("ses_1"))
        wait_for(lambda: len(tunnel("done", "ses_1")), 20)
        s.settle("the plugin's hooks' background work")
        m_bg = (record("ses_1") or {}).get("mux")
        run([claim("$p2", "ses_1", tab=MK_C)] + turn("ses_1"))
        wait_for(lambda: len(tunnel("done", "ses_1")), 20)
        s.settle("the plugin's hooks' background work")
        s.check("opencode records: mux kept at many and bg, the plain tab's (none) at one without bg",
                m_many == "tmux" and m_bg == "tmux" and "mux" not in (record("ses_1") or {"mux": 1}), str((m_many, m_bg, record("ses_1"))))
        # View: one state though the same state went last; no done, no record of its own.
        run([claim("$p0", "ses_v"), ev("session.execution.started", sessionID="ses_v"), {"sleep": 2500}])
        wait_for(lambda: len(tunnel("state", "ses_v")) >= 2, 10)
        s.settle("the plugin's hooks' background work")
        sv = [x.get("st") for x in tunnel("state", "ses_v")]
        s.check("opencode events: View sends its state though the same one went last, and no done",
                sv == ["running", "running"] and not tunnel("done", "ses_v"), str(sv))
        s.check("opencode records: View leaves the record as the prompt made it", (record("ses_v") or {}).get("state") == "running",
                str(record("ses_v")))
        # No link: a session is recorded all the same, whether a TUI names it or not.
        s.setup([])
        base = {"hook_event_name": "UserPromptSubmit", "cwd": d, "oc": "2", "prompt": "hi"}
        s.run("opencode", json.dumps(dict(base, session_id="ses_n1", oc_tab={"bind": "none"}), separators=(",", ":")))
        s.run("opencode", json.dumps(dict(base, session_id="ses_n2", oc_tab={"bind": "many", "n": 2, "cl": []}), separators=(",", ":")))
        s.check("opencode records: no link, a session that no TUI names, or two do: recorded, its multiplexer unknown",
                [(record(x) or {}).get("mux") for x in ("ses_n1", "ses_n2")] == ["unknown"] * 2,
                str(list(rec.glob("*")) if rec.exists() else ""))
    finally:
        tun.terminate()
        tun.wait(5)


def t_opencode_automation(s):
    """OpenCode 2.4 automations (SimpleTerm if/hook-events-scheduled#by-schedule; the events and
    automation_list output of 2.4.1, 2026-11-24): an automation's prompt (payload.metadata.automation, or the inbox id
    msg_aut_<id>_<run> with or without _send) opens a scheduled turn; what is left is read with the automation tool of
    the namespace automation (not the browser's list), counting only active prompt automations to this session; a
    build that still has schedule_list reads that one."""
    if not NODE or IS_WIN:
        return
    d = str(s.tmp)
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        n = [500]
        sid = "ses_df351777cffe2nLK4hfaSmumDU"
        aut = "aut_20cae892a001jolEx5V6vpKYaw"

        def ev(typ, **data):
            n[0] += 1
            return {"event": {"id": "evt_%d" % n[0], "type": typ, "location": {"directory": d}, "data": data}}

        def run_of(run, inbox=None, meta=True):
            inbox = inbox or "msg_%s_%d" % (aut, run)
            steps = []
            if meta:
                steps.append(ev("session.inbox.enqueued", sessionID=sid, inboxID=inbox, item={"type": "user", "payload": {
                    "text": "AUTO-A run", "metadata": {"automation": {"id": aut, "name": "A", "run": run, "dueAt": 1795509154698,
                                                                      "late": False}}}, "delivery": "steer"}))
            return steps + [ev("session.execution.started", sessionID=sid), ev("session.inbox.delivered", sessionID=sid, inboxID=inbox),
                            ev("session.execution.succeeded", sessionID=sid)]

        def auto(id_, status="active", typ="prompt", to=sid, trig=None):
            a = {"id": id_, "name": id_, "trigger": trig or {"type": "every", "every": "60 seconds"}, "tz": "Asia/Seoul",
                 "action": {"type": "prompt", "prompt": "P " + id_, "to": {"session": to}}, "status": status, "runCount": 1}
            if typ != "prompt":
                a["action"] = {"type": typ, "code": "x"}
            return a

        left = [auto(aut), auto("aut_other", to="ses_other"), auto("aut_code", typ="code"), auto("aut_paused", status="paused"),
                auto("aut_at", trig={"type": "at", "at": "2026-11-24T08:32:49.701Z"})]

        def run(steps, automations, **kw):
            s.ctl("/_ctl/reset", {})
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
            return node_plugin(s, "v2", dict({"directory": d, "sessions": {sid: {"title": "Auto"}}, "automations": automations,
                                              "steps": steps, "wait": 3000}, **kw))

        def tunnel(ev_):
            return [(r.get("plain_json") or {}) for r in ingests(s, ctl=tctl) if (r.get("body") or {}).get("ev") == ev_]

        def scheduled():
            return [x for x in tunnel("state") if x.get("st") == "scheduled"]

        calls = run(run_of(1), left)
        st = wait_for(scheduled, 10)
        s.settle("the plugin's hooks' background work")
        crons = ((st[0].get("turn") or {}).get("crons") if st else None) or []
        s.check("opencode automation: a run with prompt automations to this session left -> scheduled, no done",
                st and (st[0].get("turn") or {}).get("by") == "schedule"
                and [c.get("sched") for c in crons] == ["every 60 seconds", "at 2026-11-24T08:32:49.701Z"]
                and [c.get("prompt") for c in crons] == ["P " + aut, "P aut_at"]
                and not tunnel("done") and not ingests(s, "done"), str(st)[:400] + str(ingests(s))[:200])
        s.check("opencode automation: automation_list of the automation namespace, not the browser's list",
                [c.get("tool") for c in calls if "tool" in c] == ["automation_list"], str(calls)[:400])
        # The screen turns to the session at its scheduled pause: no View state (idle would end the pause in the app,
        # if/hook-tab-opencode#view-state).
        view = [{"claim": {"v": 1, "pid": "$p0", "t": "$now", "tab": MK_A, "st": True, "env": {}, "cur": sid, "seen": []}},
                {"sleep": 2500}]
        run(view, left, rpc=True, sleepers=1)
        s.settle("the plugin's hooks' background work")
        s.check("opencode automation: a View at the scheduled pause sends no state", not tunnel("state"), str(tunnel("state"))[:300])
        # The last run: only a code automation, another session's and a paused one are left -> done by schedule, tunnel only.
        run(run_of(2), [auto(aut, status="done"), auto("aut_other", to="ses_other"), auto("aut_code", typ="code"),
                        auto("aut_paused", status="paused")])
        dn = wait_for(lambda: tunnel("done"), 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode automation: nothing of this session's left -> done by schedule to the tunnel only",
                dn and (dn[0].get("turn") or {}).get("by") == "schedule" and not ingests(s, "done"), str(dn)[:300] + str(ingests(s))[:300])
        # No pause after that done: a View sends idle.
        run(view, [], rpc=True, sleepers=1)
        vi = wait_for(lambda: tunnel("state"), 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode automation: a View after the last run's done sends idle", [x.get("st") for x in vi or []] == ["idle"],
                str(vi)[:300])
        # No enqueued item (a plugin that came up late): the inbox id alone tells it, with or without _send.
        for label, inbox in (("msg_aut_", "msg_%s_3" % aut), ("msg_aut_ _send", "msg_%s_4_send" % aut)):
            run(run_of(3, inbox=inbox, meta=False), [])
            dn = wait_for(lambda: tunnel("done"), 10)
            s.settle("the plugin's hooks' background work")
            s.check("opencode automation: a delivered %s id alone -> the automation's turn" % label,
                    dn and (dn[0].get("turn") or {}).get("by") == "schedule" and not ingests(s, "done"), str(dn)[:300])
        # A build with schedule_list (2.2.3 to 2.3.x) reads it, not the automations.
        calls = run(run_of(5), left, schedules={sid: [{"id": "sch_1", "sessionID": sid, "name": "s", "when": {"type": "every",
                                                                                                         "every": "15 seconds"},
                                                       "action": {"type": "prompt", "prompt": "tick"}, "status": "active"}]})
        st = wait_for(scheduled, 10)
        s.settle("the plugin's hooks' background work")
        s.check("opencode automation: schedule_list first when the build has it",
                [c for c in calls if "schedule_list" in c] and not [c for c in calls if "tool" in c]
                and [c.get("sched") for c in (((st[0].get("turn") or {}).get("crons") or []) if st else [])] == ["every 15 seconds"],
                str(calls)[:400] + str(st)[:300])
    finally:
        tun.terminate()
        tun.wait(5)


def t_opencode_js(s):
    """The OpenCode plugins themselves (node with fake OpenCode objects; skipped without node)."""
    if not NODE or IS_WIN:
        return
    d = str(s.tmp)
    s.setup([(LINK_A, {"decision": "allow", "after": 1})])
    ask2 = {"id": "evt_1", "type": "permission.asked", "created": 1, "location": {"directory": d},
            "data": {"id": "per_9", "sessionID": "ses_9", "action": "shell", "resources": ["npm run build"]}}
    other = dict(ask2, id="evt_2", location={"directory": "/somewhere/else"}, data=dict(ask2["data"], id="per_x"))
    calls = node_plugin(s, "v2", {"directory": d, "steps": [{"event": ask2}, {"event": ask2}, {"event": other}], "wait": 30000,
                                  "replies": 1})
    s.check("opencode 2.x: plugin shape and events", calls and calls[0] == {"id": "simpleterm", "setup": "function"}
            and "permission.asked" in (calls[1].get("subscribed") or []), str(calls)[:300])
    s.check("opencode 2.x: device allow -> once (once per event, own directory only)",
            replies(calls) == [{"sessionID": "ses_9", "requestID": "per_9", "decision": "once"}], str(calls)[:400])
    rec = ingests(s, "permission")
    s.check("opencode 2.x: one request", len(rec) == 1 and rec[0]["plain_json"].get("msg") == "approve shell: npm run build", str(rec)[:200])
    s.setup([(LINK_A, {"push": "disabled"})])
    calls = node_plugin(s, "v2", {"directory": d, "sessions": {"ses_9": {"title": "Ship it"}}, "steps": [
        {"event": {"id": "evt_3", "type": "session.execution.succeeded", "location": {"directory": d}, "data": {"sessionID": "ses_9"}}},
        {"event": {"id": "evt_4", "type": "session.execution.failed", "location": {"directory": d},
                   "data": {"sessionID": "ses_9", "error": {"type": "provider.internal", "message": "overloaded"}}}}], "wait": 3000})
    s.check("opencode 2.x: succeeded -> done, failed -> error",
            wait_for(lambda: ingests(s, "done") and ingests(s, "error"), 20)
            and ingests(s, "done")[0]["plain_json"].get("msg") == "Ship it"
            and ingests(s, "error")[0]["plain_json"].get("msg") == "overloaded"
            and ingests(s, "error")[0]["plain_json"]["turn"].get("err") == {"kind": "service"}, str(ingests(s))[:300])
    # An input form: data is {form: {id, sessionID, title, fields}} (OpenCode 2.x schema, form.ts).
    s.setup([(LINK_A, {"push": "disabled"})])
    form = {"id": "evt_5", "type": "form.created", "location": {"directory": d},
            "data": {"form": {"id": "frm_1", "sessionID": "ses_9", "title": "Pick a database",
                              "fields": [{"type": "string", "key": "db", "title": "Database"}]}}}
    node_plugin(s, "v2", {"directory": d, "steps": [{"event": form}], "wait": 3000})
    rec = wait_for(lambda: ingests(s, "question"), 20)
    s.check("opencode 2.x: form.created -> question with the form's title",
            rec and rec[0]["plain_json"].get("msg") == "Pick a database", str(ingests(s))[:300])

    # A running subagent's report wakes its parent again: no done until the
    # parent ends with no direct child running (as the OpenCode TUI counts).
    def ev(n, typ, sid, **data):
        return {"event": {"id": "evt_%d" % n, "type": typ, "location": {"directory": d}, "data": dict(sessionID=sid, **data)}}

    sess = {"ses_r": {"title": "Ship it"}, "ses_c": {"parentID": "ses_r"}, "ses_g": {"parentID": "ses_c"}}
    for name, steps in (
        ("execution events", [ev(10, "session.execution.started", "ses_r"), ev(11, "session.execution.started", "ses_c"),
                              ev(12, "session.execution.succeeded", "ses_r"), {"sleep": 2500},
                              ev(13, "session.execution.succeeded", "ses_c"), ev(14, "session.execution.started", "ses_r"),
                              ev(15, "session.execution.succeeded", "ses_r")]),
        ("session.status", [ev(20, "session.status", "ses_c", status={"type": "busy"}), ev(21, "session.execution.succeeded", "ses_r"),
                            {"sleep": 2500}, ev(22, "session.status", "ses_c", status={"type": "idle"}),
                            ev(23, "session.execution.started", "ses_g"), ev(24, "session.execution.succeeded", "ses_r")]),
    ):
        s.setup([(LINK_A, {"push": "disabled"})])
        t0 = time.time()
        node_plugin(s, "v2", {"directory": d, "sessions": sess, "steps": steps, "wait": 3000})
        wait_for(lambda: ingests(s, "done"), 20)
        s.settle("the plugin's hooks' background work")
        done = ingests(s, "done")
        s.check("opencode 2.x: done waits for a running subagent, then comes once (%s)" % name,
                len(done) == 1 and done[0]["plain_json"].get("msg") == "Ship it" and done[0]["received"] - t0 > 2.0,
                str([(r["plain_json"].get("msg"), round(r["received"] - t0, 2)) for r in done]))

    # A background shell (`shell {background: true}`, measured on 2.2.5 with a
    # local model stub): the turn ends while it runs, its exit starts the
    # session again, and only that turn's end is done.
    def shell_ev(n, typ, **data):
        return {"event": {"id": "evt_%d" % n, "type": typ, "location": {"directory": d}, "data": data}}

    for name, owner in (("the session's own shell", "ses_r"), ("a subagent's shell", "ses_c")):
        s.setup([(LINK_A, {"push": "disabled"})])
        t0 = time.time()
        steps = [ev(40, "session.execution.started", "ses_r"),
                 shell_ev(41, "shell.created", info={"id": "sh_1", "status": "running", "command": "sleep 25",
                                                     "metadata": {"sessionID": owner}}),
                 ev(42, "session.execution.succeeded", "ses_r"), {"sleep": 2500},
                 shell_ev(43, "shell.exited", id="sh_1", exit=0, status="exited"),
                 ev(44, "session.execution.started", "ses_r"), ev(45, "session.execution.succeeded", "ses_r")]
        node_plugin(s, "v2", {"directory": d, "sessions": sess, "steps": steps, "wait": 3000})
        wait_for(lambda: ingests(s, "done"), 20)
        s.settle("the plugin's hooks' background work")
        done = ingests(s, "done")
        s.check("opencode 2.x: no done while a background shell runs, then once (%s)" % name,
                len(done) == 1 and done[0]["received"] - t0 > 2.0,
                str([(r["plain_json"].get("msg"), round(r["received"] - t0, 2)) for r in done]))

    # A shell that is still open: the hook gets it with the Stop, and tells a server by the shell's process (pid).
    def running_turns(turns, pid=None, look="0.03", gap=500):
        s.setup([(LINK_A, {"push": "disabled"})])
        steps = [ev(60, "session.execution.started", "ses_r"),
                 shell_ev(61, "shell.created", info=dict({"id": "sh_9", "status": "running", "command": "./run.sh",
                                                          "metadata": {"sessionID": "ses_r"}}, **({"pid": pid} if pid else {}))),
                 ev(62, "session.execution.succeeded", "ses_r")]
        if turns > 1:
            steps += [{"sleep": 500}, ev(63, "session.execution.started", "ses_r"), {"sleep": gap}, ev(64, "session.execution.succeeded", "ses_r")]
        t0 = time.time()
        node_plugin(s, "v2", {"directory": d, "sessions": sess, "steps": steps, "wait": 3000, "env": {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_LOOK": look}})
        return t0

    msg = "Ship it (still running in the background: shell: ./run.sh)"
    running_turns(1)
    s.settle("the plugin's hooks' background work")
    s.check("opencode 2.x: a shell left open is waited for, nothing rings", not ingests(s), str(ingests(s))[:300])
    t0 = running_turns(2)
    s.settle("the plugin's hooks' background work")
    done = ingests(s, "done")
    s.check("opencode 2.x: the next turn with the same open shell is done at its end, once",
            [r["plain_json"].get("msg") for r in done] == [msg], str([(r["plain_json"].get("msg"), round(r["received"] - t0, 2)) for r in done]))
    # Its own report wakes the session while another shell still runs: it waits on, and nothing rings.
    s.setup([(LINK_A, {"push": "disabled"})])
    report = {"sessionID": "ses_r", "inboxID": "msg_2ac3ded120010O8qjGShRnRlV0"}
    node_plugin(s, "v2", {"directory": d, "sessions": sess, "wait": 3000, "steps": [
        ev(70, "session.execution.started", "ses_r")]
        + [shell_ev(71 + k, "shell.created", info={"id": "sh_%d" % k, "status": "running", "command": "./run%d.sh" % k,
                                                   "metadata": {"sessionID": "ses_r"}}) for k in (0, 1)]
        + [ev(73, "session.execution.succeeded", "ses_r"), {"sleep": 1200}, shell_ev(74, "shell.exited", id="sh_0", exit=0, status="exited"),
           {"event": {"id": "evt_75", "type": "session.inbox.enqueued", "location": {"directory": d}, "data": dict(report, item={
               "type": "synthetic", "payload": {"text": "<background-result/>", "metadata": {"source": "shell", "shellID": "sh_0", "state": "completed"}},
               "delivery": "steer"})}},
           ev(76, "session.execution.started", "ses_r"),
           {"event": {"id": "evt_77", "type": "session.inbox.delivered", "location": {"directory": d}, "data": report}},
           ev(78, "session.execution.succeeded", "ses_r")]})
    s.settle("the plugin's hooks' background work")
    s.check("opencode 2.x: one of two shells reports, the other runs on -> waits, nothing rings", not ingests(s), str(ingests(s))[:400])
    if not IS_WIN:
        _, server = left_running(s, "ocsrv", chosen_port())
        try:
            t0 = running_turns(1, server.pid)
            rec = wait_for(lambda: ingests(s, "done"), 20)
            s.check("opencode 2.x: a server left open -> done, saying what runs", rec and rec[0]["plain_json"].get("msg") == msg, str(rec)[:300])
            s.settle("the look's sends", but=(server,))
            s.check("opencode 2.x: ... once", len(ingests(s)) == 1, str(ingests(s))[:300])
            # A turn that starts after the pause and runs past its looks is not told done meanwhile.
            t0 = running_turns(2, server.pid, look="0.2", gap=3500)
            s.settle("the looks of the pause that is over", but=(server,))
            done = ingests(s, "done")
            s.check("opencode 2.x: a long turn after a pause gets no done before its own end",
                    len(done) == 1 and done[0]["received"] - t0 > 3.5, str([(r["plain_json"].get("msg"), round(r["received"] - t0, 2)) for r in done]))
        finally:
            end_group(server)

    # Lane jobs: a hung lookup does not hold later events of the session for good, and a permission request
    # waits for the turn events that came before it (a late turn start would end its wait as answered locally).
    s.setup([(LINK_A, {"push": "disabled"})])
    node_plugin(s, "v2", {"directory": d, "sessions": {"ses_h": {"title": "Hung"}}, "wait": 4000,
                          "env": {"SIMPLETERM_LANE_TIMEOUT_MS": "800"}, "getDelay": {"ses_h": {"ms": 60000, "times": 1}},
                          "steps": [ev(80, "session.execution.started", "ses_h"), ev(81, "session.execution.succeeded", "ses_h")]})
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.check("opencode 2.x: a hung session lookup times out, the next turn event goes on", rec and rec[0]["plain_json"].get("msg") == "Hung",
            str(ingests(s))[:200])
    # The job the lane gave up on does nothing when its lookup comes back late: no late UserPromptSubmit (it
    # would undo the pause of a later Stop; only that hook writes <session>.turn), no late Stop.
    run_dir = s.home / ".simpleterm" / "run"
    s.setup([(LINK_A, {"push": "disabled"})])
    node_plugin(s, "v2", {"directory": d, "sessions": {"ses_h": {"title": "Late"}}, "wait": 5000,
                          "env": {"SIMPLETERM_LANE_TIMEOUT_MS": "600"}, "getDelay": {"ses_h": {"ms": 2500, "times": 1}},
                          "steps": [ev(82, "session.execution.started", "ses_h"), ev(83, "session.execution.succeeded", "ses_h")]})
    rec = wait_for(lambda: ingests(s, "done"), 20)
    s.settle("the plugin's hooks' background work")
    s.check("opencode 2.x: the start the lane gave up on sends nothing when its lookup returns late",
            len(rec) == 1 and not (run_dir / "ses_h.turn").exists(), str(rec)[:200] + str(list(run_dir.glob("ses_h*"))))
    s.setup([(LINK_A, {"push": "disabled"})])
    node_plugin(s, "v2", {"directory": d, "sessions": {"ses_g": {"title": "Late stop"}}, "wait": 5000,
                          "env": {"SIMPLETERM_LANE_TIMEOUT_MS": "600"}, "getDelay": {"ses_g": {"ms": 2500, "times": 1}},
                          "steps": [ev(84, "session.execution.succeeded", "ses_g"), ev(85, "session.execution.started", "ses_g")]})
    s.check("opencode 2.x: the Stop the lane gave up on sends nothing when its lookup returns late",
            not ingests(s, "done") and (run_dir / "ses_g.turn").exists(), str(ingests(s))[:200] + str(list(run_dir.glob("ses_g*"))))
    # A hook the lane gave up on is stopped: a stand-in that waits and notes its SIGTERM.
    fake = s.tmp / "slow-hook"
    mark = s.tmp / "slow-hook-killed"
    unlink_q(mark)
    fake.write_text("#!/bin/sh\ntrap 'echo killed >\"$SIMPLETERM_FAKE_MARK\"; exit 0' TERM\n"
                    "i=0; while [ $i -lt 100 ]; do /bin/sleep 0.2; i=$((i+1)); done\n")
    fake.chmod(0o755)
    s.setup([(LINK_A, {"push": "disabled"})])
    node_plugin(s, "v2", {"directory": d, "sessions": {"ses_k": {}}, "wait": 2500,
                          "env": {"SIMPLETERM_LANE_TIMEOUT_MS": "600", "SIMPLETERM_FAKE_MARK": str(mark),
                                  "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_OC_HOOK": str(fake)},
                          "steps": [ev(86, "session.execution.started", "ses_k")]})
    s.check("opencode 2.x: a hook the lane gave up on is stopped (SIGTERM)", mark.exists(), "no mark: the hook was left running")
    # A permission request answered while it still waits on its session lane is dropped, not sent.
    s.setup([(LINK_A, {"decision": "allow", "after": 1})])
    ask_r = {"id": "evt_95", "type": "permission.asked", "location": {"directory": d},
             "data": {"id": "per_95", "sessionID": "ses_r2", "action": "shell", "resources": ["make"]}}
    replied_r = {"id": "evt_96", "type": "permission.replied", "data": {"sessionID": "ses_r2", "requestID": "per_95", "reply": "once"}}
    calls = node_plugin(s, "v2", {"directory": d, "sessions": {"ses_r2": {}}, "wait": 3500,
                                  "getDelay": {"ses_r2": {"ms": 1500, "times": 1}},
                                  "steps": [ev(94, "session.execution.started", "ses_r2"), {"event": ask_r}, {"event": replied_r}]})
    s.check("opencode 2.x: a request answered while it waited on the lane is not sent",
            not ingests(s, "permission") and not replies(calls), str(ingests(s))[:200] + str(calls)[:200])
    s.setup([(LINK_A, {"decision": "allow", "after": 1})])
    ask_p = {"id": "evt_90", "type": "permission.asked", "location": {"directory": d},
             "data": {"id": "per_90", "sessionID": "ses_p", "action": "shell", "resources": ["make"]}}
    t0 = time.time()
    node_plugin(s, "v2", {"directory": d, "sessions": {"ses_p": {}}, "wait": 30000, "replies": 1,
                          "getDelay": {"ses_p": {"ms": 1500, "times": 1}},
                          "steps": [ev(91, "session.execution.started", "ses_p"), {"event": ask_p}]})
    rec = ingests(s, "permission")
    s.check("opencode 2.x: a permission request waits for the session's earlier turn events",
            rec and rec[0]["received"] - t0 >= 1.3, str([round(r["received"] - t0, 2) for r in rec]))

    # Two instances (two project directories): an answer without a location
    # still ends the wait in the instance that waits, whichever sees it first.
    s.setup([(LINK_A, {})], conf={"opencode_wait": 60})
    ask = {"id": "evt_30", "type": "permission.asked", "location": {"directory": d},
           "data": {"id": "per_30", "sessionID": "ses_30", "action": "shell", "resources": ["make deploy"]}}
    replied = {"id": "evt_31", "type": "permission.replied", "data": {"sessionID": "ses_30", "requestID": "per_30", "reply": "once"}}
    calls = node_plugin(s, "v2", {"directory": d, "instances": [str(s.tmp / "other-project"), d],
                                  "steps": [{"event": ask}, {"sleep": 3000}, {"event": replied}], "wait": 6000})
    stamps = {}
    for line in s.log_text().splitlines():
        for key in ("ingest ev=permission", "permission signal"):
            if key in line and key not in stamps:
                stamps[key] = time.mktime(time.strptime(line.split()[0], "%Y-%m-%dT%H:%M:%SZ"))
    took = stamps.get("permission signal", 1e12) - stamps.get("ingest ev=permission", 0)
    s.check("opencode 2.x: an answer without a location ends the wait in the waiting instance",
            not replies(calls) and took < 6, "%.0fs %s" % (took, s.log_text()[-300:]))


# The release rules are scripts/release-check.py's, which release-binaries.yml runs on a tag before it builds and
# scripts/pre-pr-check.sh before a push; the cases below test them and keep this checkout to them.
def script_module(name):
    """scripts/<name>.py as a module (a hyphen keeps it from an import statement)."""
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), str(ROOT / "scripts" / (name + ".py")))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


RC = script_module("release-check")
semver_key = RC.semver_key


def engine_version():
    return RC.engine_version(ROOT)


def t_versions_rule(s):
    """What the agents are given names no version but Codex's, which never moves; versions sort by SemVer order."""
    s.check("versions rule: this checkout keeps it", RC.plugins_faults() == [], str(RC.plugins_faults()))
    order = ["0.9.0", "0.10.0", "0.16.0", "1.0.0-rc.1", "1.0.0-rc.2", "1.0.0-rc.10", "1.0.0"]
    s.check("versions rule: by number, a pre-release before its release", sorted(reversed(order), key=semver_key) == order)
    s.check("versions rule: no SemVer version", [semver_key(v) for v in ("0.16", "0.016.0", "", None)] == [None] * 4)
    root = s.tmp / "versions rule"
    shutil.copytree(str(ROOT / "plugins"), str(root / "plugins"))
    for f, a, b, word in ((RC.CODEX_MANIFEST, '"1.0.0"', '"1.0.1"', "asks for approval again"), ("plugins/claude/.claude-plugin/plugin.json", '"name"', '"version": "0.20.0", "name"', "names a version")):
        text = (root / f).read_text()
        (root / f).write_text(text.replace(a, b, 1))
        got = RC.plugins_faults(root)
        s.check("versions rule: %s changed" % f, len(got) == 1 and word in got[0], str(got))
        (root / f).write_text(text)


def release_notes_module():
    return script_module("release-notes")


NOTES_CHANGELOG = """# Changelog

## 1.3.0 - 2027-02-01

- Not this one.

## [v1.2.0] - 2027-01-02

- **Joined.** A first line
  goes on here ([the doc](README.md#a-part), [ours](#090---2026-11-24), [up](https://example.com/x)) and
  `[a code span](stays.md)`; an option of
  64) is no new list.
- Second item:
  1. a list that starts at 1
  2. and its next item
     goes on.

```sh
## no heading in a code block
keep   [this](as-is.md)
```

A line with a hard break  
stays. ![a picture](docs/a.png)

| a | b |
|---|---|

[ref]: ./docs/ref.md

## 1.1.0 - 2026-12-01

## 1.0.0

- The last.

### Fixed

- Below it.
"""

# (A backslash at a line's end joins the lines here.)
NOTES_WANT = """- **Joined.** A first line goes on here ([the doc](https://github.com/o/r/blob/v1.2.0/README.md#a-part), \
[ours](https://github.com/o/r/blob/v1.2.0/CHANGELOG.md#090---2026-11-24), [up](https://example.com/x)) and \
`[a code span](stays.md)`; an option of 64) is no new list.
- Second item:
  1. a list that starts at 1
  2. and its next item goes on.

```sh
## no heading in a code block
keep   [this](as-is.md)
```

A line with a hard break  
stays. ![a picture](https://github.com/o/r/raw/v1.2.0/docs/a.png)

| a | b |
|---|---|

[ref]: https://github.com/o/r/blob/v1.2.0/docs/ref.md

Every file is checked against `SHA256SUMS`; the build is reproducible (`scripts/build-release.sh`). \
Full history: [CHANGELOG.md](https://github.com/o/r/blob/main/CHANGELOG.md).
"""


def t_release_notes(s):
    """scripts/release-notes.py: the notes of a release are its section of CHANGELOG.md, one line per paragraph and list
    item (a release page breaks a line wherever the text does), links to the repository's files at the tag and the
    footer's Full history at main's CHANGELOG.md (a release's own copy keeps its notes as they read then)."""
    rn = release_notes_module()
    got = rn.notes(NOTES_CHANGELOG, "v1.2.0", "o/r")
    s.check("release notes: the section, joined, links at the tag, the full history at main", got == NOTES_WANT, "\n" + str(got))
    plain = rn.notes(NOTES_CHANGELOG, "1.2.0")
    s.check("release notes: the version without v; without --repo the links stay", plain ==
            "\n".join(rn.unwrap(rn.section(NOTES_CHANGELOG, "1.2.0")) + ["", rn.FOOTER]) + "\n" and "](README.md#a-part)" in plain
            and "github.com/o/r" not in plain, str(plain))
    s.check("release notes: a section ends at the next heading of its level, not at ###",
            rn.notes(NOTES_CHANGELOG, "v1.0.0") == "- The last.\n\n### Fixed\n\n- Below it.\n\n" + rn.FOOTER + "\n",
            str(rn.notes(NOTES_CHANGELOG, "v1.0.0")))
    for tag, why in [("v1.1.0", "an empty section"), ("v9.9.9", "no section"), ("v1.2", "a prefix of a version"),
                     ("v1.2.0.1", "a longer version")]:
        s.check("release notes: %s gives none" % why, rn.notes(NOTES_CHANGELOG, tag) is None, str(rn.notes(NOTES_CHANGELOG, tag)))
    s.check("release notes: no heading inside a code block", rn.section("```\n## 2.0.0\n```\n", "2.0.0") is None)
    s.check("release notes: no heading inside an HTML comment",
            rn.section("<!--\n## 2.0.0\n- hidden\n-->\n", "2.0.0") is None)
    s.check("release notes: a fence inside an HTML comment does not hide a release",
            rn.notes("<!--\n```\ncommented fence\n-->\n## 2.0.0 - 2099-01-01\n\n- **Visible:** yes.\n", "v2.0.0")
            is not None)
    s.check("release notes: CRLF lines", rn.notes(NOTES_CHANGELOG.replace("\n", "\r\n"), "v1.2.0", "o/r") == NOTES_WANT)

    # The released sections, as scripts/release-check.py pins them (RELEASED), and as their release pages show them.
    text = (ROOT / "CHANGELOG.md").read_text(encoding="utf-8")
    repo = "https://github.com/AhMunGa/simpleterm-agent-hooks/blob/"
    for tag, items in [("v" + v, pin[1]) for v, pin in sorted(RC.RELEASED.items(), key=lambda p: semver_key(p[0]))]:
        got = rn.notes(text, tag, "AhMunGa/simpleterm-agent-hooks") or ""
        lines = got.split("\n")
        body = lines[:-3]
        s.check("release notes: %s has its %d items, one line each" % (tag, items),
                len([l for l in body if l.startswith("- ")]) == items and all(not l or l.startswith(("- **", "### ")) for l in body)
                and lines[-3:] == ["", rn.FOOTER.replace("(CHANGELOG.md)", "(%smain/CHANGELOG.md)" % repo), ""], got[:1500])
        s.check("release notes: %s ends before the next version and links at its tag, the full history at main" % tag,
                "\n## " not in got and "](README.md" not in got and got.count(repo) == got.count("](http")
                and got.count(repo + tag + "/") == got.count("](http") - 1 and got.count(repo + "main/") == 1, got[:1500])
    s.check("release notes: 0.16.0's link to the README", "(%sv0.16.0/README.md#opencode-control-ctl)" % repo in
            (rn.notes(text, "v0.16.0", "AhMunGa/simpleterm-agent-hooks") or ""))

    script = [sys.executable, "-I", str(ROOT / "scripts" / "release-notes.py")]
    p = s.proc_run(script + ["v0.16.0", "--repo", "AhMunGa/simpleterm-agent-hooks"], timeout=60, stdin=subprocess.DEVNULL)
    s.check("release notes: the command prints them", p.returncode == 0 and p.stdout.decode("utf-8") ==
            rn.notes(text, "v0.16.0", "AhMunGa/simpleterm-agent-hooks"), "%s %r" % (p.returncode, p.stderr[-300:]))
    p = s.proc_run(script + ["v0.0.1"], timeout=60, stdin=subprocess.DEVNULL)
    s.check("release notes: without a section, See CHANGELOG.md. and a note, exit 0",
            p.returncode == 0 and p.stdout == b"See CHANGELOG.md.\n" and b"no section" in p.stderr, "%s %r %r" % (p.returncode, p.stdout, p.stderr))
    p = s.proc_run(script + ["v0.16.0", "--changelog", str(s.tmp / "none.md")], timeout=60, stdin=subprocess.DEVNULL)
    s.check("release notes: no CHANGELOG.md, See CHANGELOG.md.", p.returncode == 0 and p.stdout == b"See CHANGELOG.md.\n",
            "%s %r %r" % (p.returncode, p.stdout, p.stderr))


# --- CHANGELOG.md: a release's notes, one line per change, for the people who use the hooks ---

CHANGELOG_RULE, changelog_faults = RC.CHANGELOG_RULE, RC.changelog_faults


# Its releases are far above and after any real one: t_release_check puts the released sections of this checkout under
# it (cl_released), so a version or date the real history reaches would collide with a pinned release.
CL_GOOD = """# Changelog

<!--
- A comment above the first release may say anything,
  on as many lines as it likes.
-->

## Unreleased

- **Next:** the app shows the next thing, in one line.

## 9.17.0 - 2099-01-02

- **A feature:** the app shows what it does, in one line ([more](README.md#more)).

### Fixed

- **A fix:** the alert that went missing arrives again (#12).

## 0.12.0 - 2026-12-01

- **The first release under the rule** keeps it too.

## 0.11.0 - 2026-11-01

- **An old feature** that was
  written on two lines, before the rule.
  - with a bullet under it

A paragraph of the time, with a <br> and a 5e51b47.
"""


def cl_with(before, after):
    return CL_GOOD.replace(before, after, 1)


def t_changelog_rule(s):
    """CHANGELOG.md: the program's version always has a section with a real bullet (release-binaries.yml makes it the
    release's notes, and refuses the tag without one), and from 0.12.0 on every change is one line a person reads alone."""
    new = "## 9.18.0 - 2099-02-01\n\n%s\n\n## 9.17.0 - 2099-01-02"
    fix = "- **A fix:** the alert that went missing arrives again (#12)."
    for text, version, want, name in [
        (CL_GOOD, "9.17.0", [], "a good one"),
        (CL_GOOD.replace("\n", "\r\n"), "9.17.0", [], "CRLF lines"),
        (CL_GOOD, "0.12.0", [], "an older version of the program, with its section"),
        (CL_GOOD, "0.11.0", [], "the program's version in the history, as long as a bullet says something"),
        (CL_GOOD, "9.18.0", ["no section for 9.18.0"], "the program's version has no section"),
        (cl_with("## 9.17.0 - 2099-01-02", new % "- See CHANGELOG.md."), "9.18.0",
         ["has no bullet that says", "does not say what changed"], "the release notes' fallback as the only bullet"),
        (cl_with("## 9.17.0 - 2099-01-02", new % "See CHANGELOG.md."), "9.18.0",
         ["has no bullet that says", "only bullets"], "the fallback as a paragraph"),
        (cl_with("## 9.17.0 - 2099-01-02", new % ""), "9.18.0", ["has no bullet that says"], "an empty section"),
        (cl_with("## 9.17.0 - 2099-01-02", new % "- TBD"), "9.18.0", ["has no bullet that says", "does not say"], "TBD"),
        (cl_with("## 9.17.0 - 2099-01-02", new % ""), "9.17.0", ["9.18.0 has no bullet"], "an empty section that is not the program's"),
        (cl_with("in one line ([more]", "in\n  one line ([more]"), "9.17.0", ["goes on here"], "a wrapped bullet"),
        (cl_with("in one line ([more](README.md#more)).", "in one line.\n  - and a bullet under it"), "9.17.0", ["goes on here"],
         "a bullet under a bullet"),
        (cl_with("- **A fix:**", "* **A fix:**"), "9.17.0", ["only bullets"], "another bullet mark"),
        (cl_with("### Fixed", "Fixed:"), "9.17.0", ["only bullets"], "a paragraph"),
        (cl_with("### Fixed", "```sh\nrun it\n```"), "9.17.0", ["only bullets"] * 3, "a code block"),
        (cl_with("in one line", "in one line, " + "and then some more words " * 6), "9.17.0", ["characters, above 160"], "a long bullet"),
        (cl_with("(README.md#more)", "(README.md#" + "more-and-" * 20 + "more)"), "9.17.0", [], "a long link target counts for nothing"),
        (cl_with("- **A fix:** the alert", "- fix(relay): the alert"), "9.17.0", ["commit subject"], "a commit subject"),
        (cl_with("arrives again (#12)", "arrives again (5e51b47)"), "9.17.0", ["commit hash"], "a commit hash"),
        (cl_with("arrives again (#12)", "arrives again (a deadline of 2026, faded)"), "9.17.0", [], "words of hex letters are no hash"),
        (cl_with("in one line ([more]", "in one line<br>([more]"), "9.17.0", ["line break"], "an HTML line break"),
        (cl_with(fix, "- Bug fixes and performance improvements."), "9.17.0", ["does not say"], "a vague bullet"),
        (cl_with(fix, "- **Fixes.**"), "9.17.0", ["does not say"], "a bullet of one word"),
        (cl_with("## 9.17.0 - 2099-01-02", "## v9.17.0 (2099-01-02)"), "0.12.0", ["no release heading"], "a heading of another form"),
        (cl_with("## 9.17.0 - 2099-01-02", "## 9.17 - 2099-01-02"), "0.12.0", ["not a SemVer"], "no SemVer version"),
        (cl_with("## 9.17.0 - 2099-01-02", "## 9.17.0 - 2099-02-30"), "9.17.0", ["not a date"], "no date"),
        (cl_with("## 0.12.0 - 2026-12-01", "## 9.17.0 - 2026-12-01"), "0.12.0", ["not below", "no section for 0.12.0"],
         "a version twice"),
        (cl_with("## 0.12.0 - 2026-12-01", "## 0.12.0 - 2099-02-01"), "9.17.0", ["dated after"], "an older release dated later"),
        (cl_with("## 0.11.0 - 2026-11-01", "## 0.13.0 - 2026-11-01"), "9.17.0",
         ["not below", "goes on here", "goes on here", "only bullets"], "an older release above a newer one, under the rule"),
        (cl_with("## Unreleased\n\n- **Next:** the app shows the next thing, in one line.\n\n", "") +
         "\n## Unreleased\n\n- **Later:** a section in the wrong place.\n", "9.17.0", ["comes first"], "Unreleased not first"),
        # An HTML comment's text is neither heading nor bullet: GitHub hides it, and so does the check (PR #61).
        (cl_with("-->\n\n## Unreleased\n", '- What is not released yet goes under "## Unreleased\n'), "9.17.0",
         ["never closes", "no section for 9.17.0"], "the header comment cut: its end gone, the sections in it"),
        (cl_with("## Unreleased\n\n- **Next:** the app shows the next thing, in one line.\n",
                 "<!--\n## Unreleased\n\n- **Next:** the app shows the next thing, in one line.\n-->\n"), "9.17.0",
         ["inside the HTML comment"], "a section inside a comment"),
        (cl_with("## Unreleased\n", "  ## Unreleased\n"), "9.17.0", ["no heading here"], "Unreleased not at its line's start"),
        (cl_with("the next thing", "## Unreleased"), "9.17.0", ["no heading here"], "Unreleased inside a bullet"),
        (cl_with("the next thing", "`## Unreleased` and <!-- a note --> the next thing"), "9.17.0", [],
         "Unreleased in code and a comment inside a line"),
        # A fence inside a comment opens none in either release-check.py or release-notes.py (shared outside_comments).
        (cl_with("  on as many lines as it likes.\n", "  on as many lines as it likes.\n```\na fence in a comment\n"), "9.17.0",
         [], "a fence inside a comment"),
        (cl_with("  on as many lines as it likes.\n-->", "  on as many lines as it likes. --> ## Unreleased"), "9.17.0",
         ["no heading here"], "Unreleased after a comment's end"),
    ]:
        got = changelog_faults(text, version)
        s.check("changelog rule: %s" % name, len(got) == len(want) and all(w in g for w, g in zip(want, got)),
                "\n".join(got)[:1500])
    s.check("changelog rule: the sections before 0.12.0 stay as written",
            changelog_faults(CL_GOOD, "9.17.0", since="0.11.0") != [] and changelog_faults(CL_GOOD, "9.17.0") == [])
    got = changelog_faults((ROOT / "CHANGELOG.md").read_text(encoding="utf-8"), engine_version())
    s.check("changelog rule: this checkout keeps it (%s)" % engine_version(), got == [],
            "\n" + "\n".join(got) + "\nThe rule: " + CHANGELOG_RULE)


def cl_released(text):
    """A CHANGELOG.md of tests (CL_GOOD and the like) on the released sections of this checkout's, as
    scripts/release-check.py pins them: text from its 0.12.0 on gives way to this checkout's history from its newest
    pinned release on."""
    real = (ROOT / "CHANGELOG.md").read_text(encoding="utf-8")
    newest = max(RC.RELEASED, key=semver_key)
    return text[:text.index("## 0.12.0 - ")] + real[real.index("## %s - " % newest):]


def t_release_check(s):
    """scripts/release-check.py, which release-binaries.yml runs on a pushed tag before it builds: exit 1, each fault on
    a line, when the tag names another version than version.go, when that version has no notes in CHANGELOG.md or a
    section breaks the rule, when a released section is not as its release page shows it (RELEASED: a CHANGELOG.md-only
    pull request runs no other check), or when a manifest is ahead of the program; exit 0 for this checkout."""
    script = [sys.executable, "-I", str(ROOT / "scripts" / "release-check.py")]
    v = engine_version()

    def run(*args):
        p = s.proc_run(script + list(args), timeout=60, stdin=subprocess.DEVNULL)
        return p.returncode, (p.stdout + p.stderr).decode("utf-8", "replace")

    rc, out = run()
    s.check("release check: this checkout passes", rc == 0 and out.splitlines() == ["release check: ok (%s)" % v], "%s %r" % (rc, out[-1500:]))
    rc, out = run("v" + v)
    s.check("release check: the tag of its version passes", rc == 0, "%s %r" % (rc, out[-1500:]))

    def tree(name, version, changelog, readme=None):
        root = s.tmp / ("release-check-" + name)
        (root / "internal" / "version").mkdir(parents=True, exist_ok=True)
        (root / "internal" / "version" / "version.go").write_text('package version\n\nconst Version = "%s"\n' % version)
        if not (root / "plugins").exists():
            shutil.copytree(str(ROOT / "plugins"), str(root / "plugins"))
        if changelog is not None:
            (root / "CHANGELOG.md").write_text(changelog, encoding="utf-8")
        (root / "README.md").write_text((readme or commands).replace("$TAG", "v" + version), encoding="utf-8")
        return str(root)

    # Every form a command of README.md names this repository's release in.
    repo = "AhMunGa/simpleterm-agent-hooks"
    commands = "\n".join(["curl https://raw.githubusercontent.com/%s/$TAG/scripts/install.sh", "irm https://raw.githubusercontent.com/%s/$TAG/scripts/install.ps1",
                          "https://github.com/%s/releases"]) % ((repo,) * 3)

    real = (ROOT / "CHANGELOG.md").read_text(encoding="utf-8")

    def bullet(version):
        """The first bullet of version's section in this checkout's CHANGELOG.md."""
        lines = real.split("\n")
        at = next(i for i, l in enumerate(lines) if l.startswith("## %s - " % version))
        return next(l for l in lines[at:] if l.startswith("- "))

    b15, b16 = bullet("0.15.0"), bullet("0.16.0")
    good = cl_released(CL_GOOD)  # CL_GOOD on the released sections, which the check pins

    def good_with(before, after):
        return good.replace(before, after, 1)

    later = "## 9.18.0 - 2099-02-01\n\n%s\n\n## 9.17.0 - 2099-01-02"
    for name, version, changelog, tag, want in [
        ("a release", "9.17.0", good, "v9.17.0", []),
        ("no tag: the rules alone", "9.17.0", good, None, []),
        ("a tag of another version", "9.17.0", good, "v9.17.1", ["the tag v9.17.1 is not v9.17.0"]),
        ("no notes for the version", "9.18.0", good, "v9.18.0", ["no section for 9.18.0"]),
        ("the release notes' fallback as its notes", "9.18.0",
         good_with("## 9.17.0 - 2099-01-02", later % "- See CHANGELOG.md."), "v9.18.0", ["has no bullet that says", "does not say"]),
        ("an empty section", "9.18.0", good_with("## 9.17.0 - 2099-01-02", later % ""), "v9.18.0", ["has no bullet that says"]),
        ("a wrapped bullet", "9.17.0", good_with("in one line ([more]", "in\n  one line ([more]"), "v9.17.0", ["goes on here"]),
        ("no CHANGELOG.md", "9.17.0", None, "v9.17.0", ["CHANGELOG.md"]),
        ("a released section edited", "9.17.0", good_with(b16, b16 + " Edited."), None,
         ["the section of 0.16.0 does not read as released"]),
        ("a released section gone", "9.17.0", good[:good.index("## 0.15.0 - ")] + good[good.index("## 0.14.2 - "):], None,
         ["no section for 0.15.0"]),
    ]:
        rc, out = run(*(["--root", tree(re.sub(r"\W+", "-", name), version, changelog)] + ([tag] if tag else [])))
        lines = [l[2:] for l in out.splitlines() if l.startswith("  ")]
        s.check("release check: %s" % name, (rc == 1 and out.startswith("release check: %d fault" % len(want)) and len(lines) == len(want)
                                             and all(w in l for w, l in zip(want, lines))) if want else
                (rc == 0 and out.startswith("release check: ok (%s" % version)), "%s %r" % (rc, out[-1500:]))

    # A tag whose check failed stays without a release: its number is skipped.
    skipped = good.replace("## 9.17.0 - 2099-01-02", "## 9.17.1 - 2099-01-02", 1)
    refs = [c for c in commands.split("\n") if "$TAG" in c]
    for name, version, changelog, readme, want in [
        ("a skipped number", "9.17.1", skipped, None, []),
        ("README.md names a branch", "9.17.0", good, commands.replace("$TAG", "release"), ["names release of"] * len(refs)),
        ("README.md names another release", "9.17.0", good, commands.replace("$TAG", "v0.12.0"), ["name v9.17.0"] * len(refs)),
    ]:
        rc, out = run("--root", tree(re.sub(r"\W+", "-", name), version, changelog, readme), "v" + version)
        lines = [l for l in out.splitlines() if l.startswith("  ")]
        s.check("release check: %s" % name, rc == (1 if want else 0) and len(lines) == len(want) and all(w in l for w, l in zip(want, lines)),
                "%s %r" % (rc, out[-1500:]))

    # The released sections: their release pages show them, so an edit to one fails the check, which every pull request
    # runs; one that changes CHANGELOG.md alone runs no other (scripts/ci.py), so the pins are here and not in a case.
    (d15, n15, _), (d16, n16, _) = RC.RELEASED["0.15.0"], RC.RELEASED["0.16.0"]
    at15 = 1 + real.split("\n").index("## 0.15.0 - " + d15)
    wrapped = real.replace(b16, b16.replace(" ", "\n  ", 1), 1)
    for text, want, name in [
        (real, [], "this checkout's"),
        (real.replace("\n", "\r\n"), [], "CRLF lines"),
        (real.replace(b15, b15[:-1] + ", again.", 1), ["line %d: the section of 0.15.0 does not read as released" % at15],
         "a word of a released bullet"),
        (real.replace(b15 + "\n", "", 1), ["the section of 0.15.0 has %d bullets, released with %d" % (n15 - 1, n15)],
         "a released bullet dropped"),
        (real.replace(b16, b16 + "\n- **Another change** slipped in later.", 1),
         ["the section of 0.16.0 has %d bullets, released with %d" % (n16 + 1, n16)], "a bullet added to a release"),
        (real[:real.index("## 0.15.0 - ")] + real[real.index("## 0.14.2 - "):], ["no section for 0.15.0, released on " + d15],
         "a released section gone"),
        (real.replace("## 0.15.0 - " + d15, "## 0.15.0 - 2026-12-16", 1), ["line %d: 0.15.0 was released on %s" % (at15, d15)],
         "a release's date moved"),
        (wrapped, [], "a released bullet rewrapped (its page reads the same)"),
    ]:
        got = RC.released_faults(text)
        s.check("released sections: %s" % name, len(got) == len(want) and all(w in g for w, g in zip(want, got)), "\n".join(got)[:1500])
    s.check("released sections: the rule, not the pin, finds a rewrapped bullet",
            any("goes on here" in f for f in changelog_faults(wrapped, v)), "\n".join(changelog_faults(wrapped, v)))
    floor, top = semver_key(RC.CHANGELOG_RULE_FROM), semver_key(v)
    unpinned = [r for r in re.findall(r"(?m)^## (\S+) - \d{4}-\d{2}-\d{2}$", real)
                if semver_key(r) is not None and floor <= semver_key(r) < top and r not in RC.RELEASED]
    s.check("released sections: every release from %s below %s is pinned (release-check.py --pin <version> prints the line)"
            % (RC.CHANGELOG_RULE_FROM, v), unpinned == [], str(unpinned))
    rc, out = run("--pin", "v0.16.0")
    s.check("release check: --pin prints the line of RELEASED", rc == 0 and out.splitlines() == ['    "0.16.0": ("%s", %d, "%s"),' % RC.RELEASED["0.16.0"]],
            "%s %r" % (rc, out))
    rc, out = run("--pin", "9.9.9")
    s.check("release check: --pin of a version with no section fails", rc == 1 and "no section for 9.9.9" in out, "%s %r" % (rc, out))

    # The release itself: the check runs on the tag before anything is built, and no release goes out without notes.
    wf = (ROOT / ".github" / "workflows" / "release-binaries.yml").read_text(encoding="utf-8")
    at = wf.find('scripts/release-check.py "$GITHUB_REF_NAME"')
    s.check("release check: release-binaries.yml runs it on the tag before it builds, and has no fallback notes",
            0 <= at < wf.find("go vet") < wf.find("scripts/build-release.sh") < wf.find("gh release create")
            and "See CHANGELOG.md" not in wf and not [l for l in wf.splitlines() if "release-notes.py" in l and "||" in l], wf)


# --- CI (test.yml): a docs-only pull request skips the test and build jobs; ci-ok is the run's one verdict ---

CI = script_module("ci")


def workflow_jobs(text):
    """{job: [its lines]} of a workflow, read as this repository writes one (a job's name 2 spaces in, its own keys 4):
    the standard library has no YAML reader."""
    jobs, job, inside = {}, None, False
    for line in text.splitlines():
        if not inside:
            inside = line.rstrip() == "jobs:"
            continue
        if line and not line[0].isspace() and not line.startswith("#"):
            break
        m = re.match(r"  ([\w-]+):\s*$", line)
        if m:
            job = m.group(1)
            jobs[job] = []
        elif job is not None:
            jobs[job].append(line)
    return jobs


def job_key(lines, key):
    """The value of a job's own key (4 spaces in), or None."""
    for line in lines:
        m = re.match(r"    %s:\s*(.*?)\s*$" % re.escape(key), line)
        if m:
            return m.group(1)
    return None


def matrix_keys(lines):
    """The keys of a job's strategy matrix (8 spaces in, under `      matrix:`), [] when it has none written that way."""
    keys, inside = [], False
    for line in lines:
        if not inside:
            inside = re.match(r"      matrix:\s*$", line) is not None
            continue
        if line.strip() and not line.startswith("        "):
            break
        m = re.match(r"        ([\w-]+):", line)
        if m:
            keys.append(m.group(1))
    return keys


def macos_faults(text):
    """Why a run of the workflow `text` may ask for more than one macOS runner at once, [] when it asks for one at most:
    macOS named once in all its jobs (comments aside), by a job with no matrix or one whose only key is os. GitHub gives
    an account few macOS runners at a time; a job left waiting for one past its limit fails the run with nothing broken
    (main, twice, when a Go and a hooks job each asked for one)."""
    jobs = workflow_jobs(text)
    named = dict((j, n) for j, n in ((j, sum(l.split("#", 1)[0].lower().count("macos") for l in lines)) for j, lines in jobs.items()) if n)
    faults = []
    if sum(named.values()) > 1:
        faults.append("macOS named %d times: %s" % (sum(named.values()), ", ".join("%s %d" % jn for jn in sorted(named.items()))))
    for job in sorted(named):
        keys = matrix_keys(jobs[job])
        if job_key(jobs[job], "strategy") is not None and keys != ["os"]:
            faults.append("%s: a matrix of %s, which may run macOS more than once" % (job, ", ".join(keys) or "keys not read"))
    return faults


def t_ci_gate(s):
    """CI (test.yml, scripts/ci.py): a pull request that changes only docs (README.md, AGENTS.md, CLAUDE.md,
    CHANGELOG.md, docs/) skips the test and build jobs and still runs the release rules; anything else runs every job;
    ci-ok passes only when every job passed or was skipped that way, so it is the one check to require on main. A
    newer push to a pull request cancels its run, and no run on main is cancelled. GitHub's macOS job runs on main and by
    hand, one machine at most, and ci-ok does not need it: it asks for a commit's pass on a Mac (ci.py mac), as a release
    does of its tag's. Before a push,
    scripts/pre-pr-check.sh decides the same way (ci.py local): the release rules always, go vet and go test unless only
    docs changed."""
    for files, want, name in [
        (["README.md"], False, "README.md alone"),
        (["AGENTS.md", "CLAUDE.md", "docs/ci.md", "docs/img/a.png"], False, "the agents' notes and docs/"),
        (["CHANGELOG.md", "README.md"], False, "CHANGELOG.md (release-check, on every run, checks it)"),
        (["README.md", "internal/hook/claude.go"], True, "docs and Go"),
        (["plugins/simpleterm/README.md"], True, "a plugin's README (the plugin ships it)"),
        (["tests/README.md"], True, "a README under tests/"),
        (["readme.md"], True, "a doc's name in another case"),
        (["docs"], True, "a file named docs"),
        (["docs-old/a.md"], True, "a folder whose name starts with docs"),
        ([".github/workflows/test.yml"], True, "the workflow"),
        (["scripts/ci.py"], True, "this script"),
        (["go.mod"], True, "go.mod"),
        ([], True, "no file"),
        (None, True, "files git did not tell"),
    ]:
        got = CI.needs_code("pull_request", files)
        s.check("ci changes: %s -> code=%s" % (name, str(want).lower()), got[0] is want, str(got))
    for event in ("push", "workflow_dispatch", "merge_group", ""):
        got = CI.needs_code(event, ["README.md"])
        s.check("ci changes: a %s run with docs only -> every job" % (event or "local"), got[0] is True, str(got))

    skip = ["test", "build"]

    def needs(code="true", changes="success", **results):
        n = {"changes": {"result": changes, "outputs": {} if code is None else {"code": code}},
             "release-check": {"result": results.get("release_check", "success"), "outputs": {}}}
        for job in skip:
            n[job] = {"result": results.get(job, "success" if code == "true" else "skipped"), "outputs": {}}
        return n

    for n, skippable, want, name in [
        (needs(), skip, [], "every job passed"),
        (needs("false"), skip, [], "docs only: test and build skipped"),
        (needs("false", test="success"), skip, [], "docs only, a job that ran all the same and passed"),
        (needs("true", test="skipped"), skip, ["test"], "a code change with a job skipped"),
        (needs("true", test="failure"), skip, ["test"], "a job failed"),
        (needs("true", build="cancelled"), skip, ["build"], "a job cancelled"),
        (needs("false", test="failure"), skip, ["test"], "docs only, a job that ran and failed"),
        (needs("false", release_check="failure"), skip, ["release-check"], "docs only, the release rules broken"),
        (needs("false", release_check="skipped"), skip, ["release-check"], "the release rules skipped"),
        (needs("false", release_check="cancelled"), skip, ["release-check"], "the release rules cancelled"),
        (needs(None, changes="failure", test="skipped", build="skipped"), skip,
         ["build", "changes", "test"], "changes failed: the jobs it held back fail too"),
        (needs("", test="skipped", build="skipped"), skip, ["build", "changes", "test"],
         "changes said neither true nor false"),
        (needs("false"), ["test"], ["build"], "a skipped job not named as skippable"),
        (needs("false"), skip + ["lint"], ["lint"], "a job named as skippable that ci-ok does not need"),
        (dict((k, v) for k, v in needs().items() if k != "changes"), skip, ["changes"], "no changes job"),
    ]:
        got = CI.gate_faults(n, skippable)
        s.check("ci-ok: %s" % name, sorted(f.split(":")[0] for f in got) == sorted(want), "\n".join(got))

    def told(*statuses):
        return {"state": "pending", "statuses": [{"context": c, "state": st} for c, st in statuses]}

    for status, want, name in [
        (told(("macos", "success")), None, "a pass on a Mac"),
        (told(("other", "failure"), ("macos", "success")), None, "a pass beside another status"),
        (told(("macos", "failure")), "is failure", "a failure"),
        (told(("macos", "pending")), "is pending", "not done yet"),
        (told(("macos-14", "success")), "no status", "another context"),
        (told(), "no status", "none"),
        ({"message": "Not Found"}, "did not tell", "an error for an answer"),
        (None, "did not tell", "no answer"),
    ]:
        got = CI.mac_fault(status)
        s.check("ci mac: %s" % name, got is None if want is None else want in (got or ""), str(got))

    git_bin = shutil.which("git")
    if not git_bin:
        s.check("ci changes: git is there", False)
        return
    home = s.tmp / "ci-git-home"
    home.mkdir(exist_ok=True)
    # git without the user's or the system's settings (a signing key, a hook, another default branch).
    env = dict((k, v) for k, v in os.environ.items() if not k.startswith(("GITHUB_", "GIT_")) and k not in ("NEEDS", "XDG_CONFIG_HOME"))
    env.update(HOME=str(home), GIT_CONFIG_NOSYSTEM="1", GIT_MERGE_AUTOEDIT="no", LC_ALL="C")
    if IS_WIN:
        env["USERPROFILE"] = str(home)
    out_file = s.tmp / "ci-github-output"

    def run(args, **extra):
        if out_file.exists():
            out_file.unlink()
        p = s.proc_run([sys.executable, "-I", str(ROOT / "scripts" / "ci.py")] + args, timeout=60, stdin=subprocess.DEVNULL,
                       env=dict(env, GITHUB_OUTPUT=str(out_file), **extra), cwd=str(s.tmp))
        written = out_file.read_text(encoding="utf-8") if out_file.exists() else None
        return p.returncode, (p.stdout + p.stderr).decode("utf-8", "replace"), written

    rc, out, _ = run(["ok"] + skip, NEEDS=json.dumps(needs("false")))
    s.check("ci-ok: the command passes a docs-only run", rc == 0 and out.splitlines()[-1] == "ci-ok: ok (docs only: build, test skipped)",
            "%s %r" % (rc, out))
    rc, out, _ = run(["ok"] + skip, NEEDS=json.dumps(needs()))
    s.check("ci-ok: the command passes a run of every job", rc == 0 and out.splitlines()[-1] == "ci-ok: ok", "%s %r" % (rc, out))
    rc, out, _ = run(["ok"] + skip, NEEDS=json.dumps(needs("true", test="failure", build="skipped")))
    s.check("ci-ok: the command fails, each fault on a line", rc == 1 and out.splitlines()[-3:] ==
            ["ci-ok: 2 faults", "  build: skipped (and the change is not docs only)", "  test: failure"], "%s %r" % (rc, out))
    for raw, name in [(None, "no NEEDS"), ("[]", "NEEDS not an object"), ("{nope", "NEEDS not JSON"), ('{"test": "success"}', "a job not an object")]:
        rc, out, _ = run(["ok"] + skip, **({} if raw is None else {"NEEDS": raw}))
        s.check("ci-ok: the command fails with %s" % name, rc == 1 and "ci-ok: 1 fault" in out, "%s %r" % (rc, out))
    rc, out, written = run(["changes"], GITHUB_EVENT_NAME="push")
    s.check("ci changes: the command, a push -> code=true", rc == 0 and written == "code=true\n" and out.startswith("code=true: a push run"),
            "%s %r %r" % (rc, out, written))

    def git(repo, *args):
        p = subprocess.run([git_bin, "-c", "user.name=ci", "-c", "user.email=ci@example.invalid", "-c", "commit.gpgsign=false",
                            "-c", "core.autocrlf=false", "-C", str(repo)] + list(args),
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=env, timeout=60)
        if p.returncode != 0:
            raise RuntimeError("git %s: %s" % (" ".join(args), (p.stdout + p.stderr).decode("utf-8", "replace")))

    def pull_request(name, change, merged=True):
        """A repository whose HEAD is a pull request's merge commit, as actions/checkout leaves it: the request does
        `change`, and its base moved on with a Go change after it branched (no part of what the request changes)."""
        repo = s.tmp / ("ci-" + name)
        (repo / "internal").mkdir(parents=True)
        (repo / "README.md").write_text("# r\n")
        (repo / "internal" / "a.go").write_text("package a\n")
        git(repo, "init", "-q")
        git(repo, "symbolic-ref", "HEAD", "refs/heads/base")
        git(repo, "add", "-A")
        git(repo, "commit", "-q", "-m", "base")
        git(repo, "checkout", "-q", "-b", "pr")
        change(repo)
        git(repo, "add", "-A")
        git(repo, "commit", "-q", "-m", "pr")
        if merged:
            git(repo, "checkout", "-q", "base")
            (repo / "cmd").mkdir()
            (repo / "cmd" / "b.go").write_text("package main\n")
            git(repo, "add", "-A")
            git(repo, "commit", "-q", "-m", "base moves on")
            git(repo, "merge", "-q", "--no-ff", "-m", "merge", "pr")
        return repo

    def docs(repo):
        (repo / "README.md").write_text("# r\n\nmore\n")
        (repo / "docs").mkdir()
        (repo / "docs" / "ci.md").write_text("ci\n")

    def code(repo):
        (repo / "README.md").write_text("# r\n\nmore\n")
        (repo / "internal" / "a.go").write_text("package a\n\n// more\n")

    def moved(repo):
        (repo / "docs").mkdir()
        git(repo, "mv", "internal/a.go", "docs/a.go")

    for name, change, merged, files, want in [
        ("docs", docs, True, ["README.md", "docs/ci.md"], "false"),
        ("code", code, True, ["README.md", "internal/a.go"], "true"),
        ("moved", moved, True, ["docs/a.go", "internal/a.go"], "true"),
        ("no-merge", docs, False, None, "true"),
    ]:
        repo = pull_request(name, change, merged)
        got = CI.changed_files(repo)
        s.check("ci changes: %s: the files the request changes" % name, (sorted(got) if got is not None else None) == files, str(got))
        rc, out, written = run(["changes", "--root", str(repo)], GITHUB_EVENT_NAME="pull_request")
        s.check("ci changes: %s: the command -> code=%s" % (name, want), rc == 0 and written == "code=%s\n" % want
                and out.startswith("code=%s: " % want), "%s %r %r" % (rc, out, written))

    # A push from here (ci.py local, which scripts/pre-pr-check.sh asks): the files from where HEAD left origin/main, else
    # the upstream, to the working tree, as the script checks the working tree.
    def pushing(name, change, base="origin/main", tools=None):
        """A checkout whose origin/main (base="upstream": the branch's upstream; None: neither) is its first commit, with
        `change` on top; `tools` puts more files in that first commit."""
        repo = s.tmp / ("ci-push-" + name)
        (repo / "internal").mkdir(parents=True)
        (repo / "README.md").write_text("# r\n")
        (repo / "internal" / "a.go").write_text("package a\n")
        (repo / ".gitignore").write_text("dist/\n")
        if tools:
            tools(repo)
        git(repo, "init", "-q")
        git(repo, "symbolic-ref", "HEAD", "refs/heads/main")
        git(repo, "add", "-A")
        git(repo, "commit", "-q", "-m", "base")
        if base == "origin/main":
            git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
        git(repo, "checkout", "-q", "-b", "work")
        if base == "upstream":
            git(repo, "branch", "-q", "--set-upstream-to", "main")
        change(repo)
        return repo

    def committed(*changes):
        def change(repo):
            for c in changes:
                c(repo)
            git(repo, "add", "-A")
            git(repo, "commit", "-q", "-m", "work")
        return change

    def then(first, *more):
        def change(repo):
            first(repo)
            for c in more:
                c(repo)
        return change

    def not_committed(repo):
        (repo / "internal" / "a.go").write_text("package a\n\n// more\n")

    def untracked(repo):
        (repo / "internal" / "b.go").write_text("package a\n")

    def ignored(repo):
        (repo / "dist").mkdir()
        (repo / "dist" / "simpleterm-hook").write_text("built\n")

    doc_files = ["README.md", "docs/ci.md"]
    for name, change, base, files, want in [
        ("docs", committed(docs), "origin/main", doc_files, False),
        ("code", committed(code), "origin/main", ["README.md", "internal/a.go"], True),
        ("moved", committed(moved), "origin/main", ["docs/a.go", "internal/a.go"], True),
        ("not-committed", then(committed(docs), not_committed), "origin/main", doc_files + ["internal/a.go"], True),
        ("untracked", then(committed(docs), untracked), "origin/main", doc_files + ["internal/b.go"], True),
        ("ignored", then(committed(docs), ignored), "origin/main", doc_files, False),
        ("upstream", committed(docs), "upstream", doc_files, False),
        ("no-base", committed(docs), None, None, True),
        ("nothing", lambda repo: None, "origin/main", [], True),
    ]:
        repo = pushing(name, change, base)
        got = CI.pushed_files(repo)
        s.check("ci local: %s: the files a push changes" % name, got == files, str(got))
        rc, out, written = run(["local", "--root", str(repo)])
        s.check("ci local: %s: the command -> code=%s" % (name, str(want).lower()), rc == 0 and written is None
                and out.splitlines() == ["code=%s: %s" % (str(want).lower(), CI.local_needs_code(files)[1])], "%s %r" % (rc, out))

    # scripts/pre-pr-check.sh itself, in a checkout with stand-ins for go, the release rules and tests/run_tests.py
    # that write down what ran (a POSIX sh; Windows runs the decision above).
    if not IS_WIN and os.path.exists("/bin/sh"):
        ran, stubs = s.tmp / "pre-pr-ran", s.tmp / "pre-pr-bin"
        q = lambda p: "'%s'" % str(p).replace("'", "'\\''")

        def stand_in(path, text):
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)
            path.chmod(0o755)

        stand_in(stubs / "go", '#!/bin/sh\necho "go $*" >>%s\n' % q(ran))
        stand_in(stubs / "python3", '#!/bin/sh\nexec %s "$@"\n' % q(sys.executable))
        logs = 'import os, sys\nopen(%r, "a").write("%%s\\n")\n' % str(ran)

        def tools(repo):
            for f in ("pre-pr-check.sh", "ci.py"):
                stand_in(repo / "scripts" / f, (ROOT / "scripts" / f).read_text(encoding="utf-8"))
            stand_in(repo / "scripts" / "release-check.py", logs % "release-check" + 'sys.exit(int(os.environ.get("RULES_FAIL", "0")))\n')
            stand_in(repo / "tests" / "run_tests.py", logs % "run_tests")

        go = ["release-check", "go vet ./...", "go test -race ./..."]
        for name, change, base, args, extra, want_rc, want, last in [
            ("docs", committed(docs), "origin/main", [], {}, 0, ["release-check"], "pre-pr check: ok (docs only)"),
            ("docs-full", committed(docs), "origin/main", ["--full"], {}, 0, go + ["run_tests"], "pre-pr check: ok"),
            ("code", committed(code), "origin/main", [], {}, 0, go, "pre-pr check: ok"),
            ("moved", committed(moved), "origin/main", [], {}, 0, go, "pre-pr check: ok"),
            ("untracked", then(committed(docs), untracked), "origin/main", [], {}, 0, go, "pre-pr check: ok"),
            ("no-base", committed(docs), None, [], {}, 0, go, "pre-pr check: ok"),
            ("rules-fail", committed(docs), "origin/main", [], {"RULES_FAIL": "1"}, 1, ["release-check"],
             "pre-pr check: FAILED at: python3 -I scripts/release-check.py"),
        ]:
            repo = pushing("pre-pr-" + name, change, base, tools)
            if ran.exists():
                ran.unlink()
            p = s.proc_run(["/bin/sh", str(repo / "scripts" / "pre-pr-check.sh")] + args, timeout=60, stdin=subprocess.DEVNULL,
                           env=dict(env, PATH=str(stubs) + os.pathsep + env.get("PATH", ""), **extra), cwd=str(s.tmp))
            out = (p.stdout + p.stderr).decode("utf-8", "replace")
            got = ran.read_text().splitlines() if ran.exists() else []
            s.check("pre-pr check: %s%s runs %s" % (name, " " + " ".join(args) if args else "", ", ".join(want)),
                    p.returncode == want_rc and got == want and out.rstrip().splitlines()[-1:] == [last], "%s %r %r" % (p.returncode, got, out[-1500:]))

    # The workflow: the jobs, what each waits for, and ci-ok's verdict over all of them.
    wf = (ROOT / ".github" / "workflows" / "test.yml").read_text(encoding="utf-8")
    jobs = workflow_jobs(wf)
    on = wf[:wf.find("\njobs:")]
    s.check("ci workflow: every pull request and push to main, and no path filter (it would leave ci-ok waiting)",
            re.search(r"(?m)^  pull_request:", on) and re.search(r"(?m)^  push:\n    branches: \[main\]", on)
            and not re.search(r"(?m)^\s+(paths|paths-ignore|branches-ignore):", on), on)
    s.check("ci workflow: a newer push to a pull request cancels its run; any other run has a group of its own, never cancelled",
            re.search(r"(?m)^concurrency:\n  group: test-\$\{\{ github\.event_name == 'pull_request' && github\.ref \|\| github\.run_id \}\}\n"
                      r"  cancel-in-progress: \$\{\{ github\.event_name == 'pull_request' \}\}$", on), on)
    gated = sorted(j for j, lines in jobs.items() if job_key(lines, "if") == "needs.changes.outputs.code == 'true'")
    keys = dict((j, (job_key(l, "needs"), job_key(l, "if"))) for j, l in jobs.items())
    s.check("ci workflow: test and build wait for changes and run only for code",
            gated == ["build", "test"] and all(job_key(jobs[j], "needs") == "changes" for j in gated), str(keys))
    test = [l.strip() for l in jobs.get("test", [])]
    at = [test.index(l) if l in test else -1 for l in ("- name: Go vet", "run: go vet ./...", "- name: Go test (-race)",
                                                        "run: go test -race ./...", "- name: Hook tests")]
    s.check("ci workflow: test, one job per system: go vet, go test -race, then the hook cases, each a step by its name",
            "os: [ubuntu-latest, windows-latest]" in test and "fail-fast: false" in test
            and job_key(jobs.get("test", []), "runs-on") == "${{ matrix.os }}" and -1 not in at and at == sorted(at)
            and any("tests/run_tests.py --jobs 4" in l for l in test[at[-1]:]), "\n".join(test))
    s.check("ci workflow: at most one macOS runner per run (a second one, left waiting, failed main with nothing broken)",
            macos_faults(wf) == [], "\n".join(macos_faults(wf)))
    two_jobs = ("jobs:\n  go:\n    strategy:\n      matrix:\n        os: [ubuntu-latest, macos-latest, windows-latest]\n"
                "    runs-on: ${{ matrix.os }}\n  hooks:\n    strategy:\n      matrix:\n        include:\n          - os: ubuntu-latest\n"
                "          - os: macos-latest\n    runs-on: ${{ matrix.os }}\n")
    for text, want, name in [
        (two_jobs, ["macOS named 2 times: go 1, hooks 1", "hooks: a matrix of include, which may run macOS more than once"], "a Go and a hooks job, each on macOS (as before)"),
        ("jobs:\n  a:\n    runs-on: macos-latest\n  b:\n    runs-on: macos-14\n", ["macOS named 2 times: a 1, b 1"], "two jobs on two macOS"),
        ("jobs:\n  t:\n    strategy:\n      matrix:\n        os: [ubuntu-latest, macos-latest]\n        go: [stable, oldstable]\n"
         "    runs-on: ${{ matrix.os }}\n", ["t: a matrix of os, go, which may run macOS more than once"], "macOS in a matrix of two keys"),
        ("jobs:\n  a:\n    runs-on: macos-latest\n  # not macos-13\n  b:\n    runs-on: ubuntu-latest  # nor macos-14\n", [],
         "one job on macOS, others in comments"),
        ("jobs:\n  a:\n    runs-on: ubuntu-latest\n", [], "no macOS"),
    ]:
        got = macos_faults(text)
        s.check("ci workflow: macOS runners: %s" % name, got == want, "\n".join(got))
    s.check("ci workflow: changes and release-check run on every run, waiting for nothing",
            all(j in jobs and keys[j] == (None, None) for j in ("changes", "release-check")), str(keys))
    s.check("ci workflow: release-check runs the release rules",
            any(l.strip() == "run: python3 -I scripts/release-check.py" for l in jobs.get("release-check", [])), str(jobs.get("release-check")))
    changes = "\n".join(jobs.get("changes", []))
    s.check("ci workflow: changes decides from the merge commit and its parents",
            "fetch-depth: 2" in changes and "run: python3 -I scripts/ci.py changes" in changes
            and "code: ${{ steps.changes.outputs.code }}" in changes and "id: changes" in changes, changes)
    mac = jobs.get("test-macos", [])
    s.check("ci workflow: GitHub's Mac never on a pull request, and nothing waits for it",
            job_key(mac, "if") == "github.event_name != 'pull_request' && needs.changes.outputs.code == 'true'"
            and job_key(mac, "runs-on") == "macos-latest" and job_key(mac, "continue-on-error") == "true"
            and not any("test-macos" in (job_key(l, "needs") or "") for l in jobs.values()), "\n".join(mac))
    s.check("ci workflow: no job but those and ci-ok", sorted(jobs) == sorted(["changes", "release-check", "ci-ok", "test-macos"] + gated), str(sorted(jobs)))
    ok = jobs.get("ci-ok", [])
    s.check("ci workflow: ci-ok needs every other job but GitHub's Mac and always runs (a required check that is skipped counts as passed)",
            job_key(ok, "if") == "always()" and sorted(re.findall(r"[\w-]+", job_key(ok, "needs") or ""))
            == sorted(j for j in jobs if j not in ("ci-ok", "test-macos"))
            and job_key(ok, "strategy") is None and job_key(ok, "name") is None, str(ok))
    line = next((l for l in ok if "scripts/ci.py ok" in l), "")
    s.check("ci workflow: ci-ok judges by scripts/ci.py, the jobs it may find skipped those that run only for code",
            sorted(line.split("scripts/ci.py ok", 1)[-1].split()) == gated and any(l.strip() == "NEEDS: ${{ toJSON(needs) }}" for l in ok), str(ok))
    steps = "\n".join(ok)
    s.check("ci workflow: ci-ok asks a code pull request's last commit for a pass on a Mac, whatever the other jobs said",
            "if: always() && github.event_name == 'pull_request' && needs.changes.outputs.code == 'true'" in steps
            and "COMMIT: ${{ github.event.pull_request.head.sha }}" in steps
            and 'commits/$COMMIT/status" | python3 -I scripts/ci.py mac' in steps, steps)
    release = (ROOT / ".github" / "workflows" / "release-binaries.yml").read_text(encoding="utf-8")
    s.check("ci workflow: a release asks its tag's commit for a pass on a Mac",
            'commits/$(git rev-parse HEAD)/status" | python3 -I scripts/ci.py mac' in release and "statuses: read" in release, release)
    dev = (ROOT / "README.md").read_text(encoding="utf-8").split("## Development", 1)[-1]
    s.check("ci workflow: README.md's Development names the docs a pull request may change and skip the jobs",
            all("`%s`" % d in dev for d in CI.DOC_FILES + CI.DOC_DIRS) and "`ci-ok`" in dev, dev[:200])


# --- session alert levels (SimpleTerm if/session-alerts-file, if/session-alerts-hook, if/event-v2-turn#alerts-skipped) ---

AL_APP = {"claude-code": "claude", "codex": "codex", "opencode": "opencode"}
AL_AGENTS = "agent\tclaude-code\tv=1\nagent\tcodex\tv=1\nagent\topencode\tv=1\n"


def al_sections():
    """The blocks of tests/fixtures/session-alerts/vectors.txt (the spec's rows, verbatim), by section name."""
    secs, cur = {}, None
    for line in (HERE / "fixtures" / "session-alerts" / "vectors.txt").read_text(encoding="utf-8").split("\n"):
        if line.startswith("== "):
            cur = line.split()[1]
            secs[cur] = []
        elif cur and line.strip():
            secs[cur].append(line)
    return secs


def al_rows(lines, pre):
    """[(id, [first line rest, continuation lines...])]: a row starts with its id (M1, R3, W14, S8)."""
    rows = []
    for line in lines:
        m = re.match(r"(%s\d+)\s+(.*)$" % pre, line)
        if m:
            rows.append((m.group(1), [m.group(2)]))
        elif rows:
            rows[-1][1].append(line.strip())
    return rows


def al_file(q, note=""):
    """The file of quoted vector text q: \t and \n unescaped, the implicit agent lines right after a v=1 header unless
    the row says "no agent lines" or "these agent lines only" (if/session-alerts-file#vectors)."""
    t = q.replace("\\t", "\t").replace("\\n", "\n")
    if t.startswith("v=1\n") and "no agent lines" not in note and "these agent lines only" not in note:
        t = "v=1\n" + AL_AGENTS + t[4:]
    return t


def al_queries(text):
    """The lookups "agent | sid | marker -> level" in a row's text: [(agent, sid, marker, want)]; (no sid) is ""."""
    out = []
    for m in re.finditer(r"([a-z-]+)\s*\|\s*(.+?)\s*\|\s*(.+?)\s*->\s*(none found|all|needs-reply|none)", text):
        sid = "" if m.group(2) == "(no sid)" else m.group(2)
        out.append((m.group(1), sid, m.group(3), m.group(4)))
    return out


def al_lookup(s, agent, sid, marker, bg=""):
    """The hook's own lookup (agent-hook <agent> __alerts <sid> [bg]): (line found or "-", level that applies)."""
    args = ("__alerts", sid) + ((bg,) if bg else ())
    rc, out, err, el = s.run(AL_APP.get(agent, agent), "", {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_ALMK": marker}, args=args)
    p = out.strip().split(" ")
    return (p[0], p[1]) if len(p) == 2 else ("?", out + err[-200:])


def al_check_lookup(s, name, q, got):
    agent, sid, marker, want = q
    ok = got[0] == "-" if want == "none found" else got[1] == want
    s.check("%s: lookup %s | %s | %s -> %s" % (name, agent, sid or "(no sid)", marker, want), ok, str(got))


def al_event(agent, kind, sid, bg):
    """A hook input of the kind a vector names: a running event (prompt), a state ended (SessionEnd) or an OpenCode screen
    change (View)."""
    if agent == "claude-code":
        return cc_event(sid, "SessionEnd", reason="other") if kind == "end" else cc_event(sid, "UserPromptSubmit", prompt="go on")
    if agent == "codex":
        d = {"session_id": sid, "cwd": "/w/repo", "hook_event_name": "SessionEnd" if kind == "end" else "UserPromptSubmit"}
        if kind != "end":
            d.update(prompt="go on", turn_id="11111111-2222-4333-8444-555555555555")
        return json.dumps(d)
    d = {"session_id": sid, "cwd": "/w/o", "oc": "2", "oc_tab": {"bind": "one", "bg": 1 if bg else 0}}
    if kind == "view":
        d.update(hook_event_name="View", view_state="running")
    elif kind == "end":
        d.update(hook_event_name="SessionEnd")
    else:
        d.update(hook_event_name="UserPromptSubmit", prompt="go on")
    return json.dumps(d)


def al_path(s):
    return s.home / ".simpleterm" / "session-alerts"


def al_put(s, text):
    p = al_path(s)
    p.parent.mkdir(parents=True, exist_ok=True)
    if p.is_symlink() or p.exists():
        p.unlink()
    p.write_bytes(text.encode("latin-1"))
    return p


# The app value (if/event-v2#fields) of each hook agent.
HOOK_APP = {"claude": "claude-code", "codex": "codex", "opencode": "opencode", "copilot": "copilot-cli",
            "agy": "antigravity", "grok": "grok-build"}


def al_all(s, *sessions):
    """A session-alerts file in which each session (app, sid) is at all, with those agents' lines: for a case about a done
    or an error on a relay link, which a session without a line does not send
    (if/session-alerts-hook#places). Write it after s.setup, which removes ~/.simpleterm."""
    apps = []
    for a, _ in sessions:
        if a not in apps:
            apps.append(a)
    now = int(time.time())
    al_put(s, "v=1\n" + "".join("agent\t%s\tv=1\n" % a for a in apps) + "".join("%s\t%s\t-\tall\t%d\n" % (a, sid, now) for a, sid in sessions))


def al_run(s, agent, kind, sid, marker, now, bg=False):
    shutil.rmtree(s.home / ".simpleterm" / "sessions", ignore_errors=True)
    env = {"SIMPLETERM": "1", "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(now), "SIMPLETERM_HOOK_TEST_ALMK": marker}
    return s.run(AL_APP[agent], al_event(agent, kind, sid, bg), env)


def t_alerts_vectors(s):
    """SimpleTerm if/session-alerts-file#vectors and if/session-alerts-hook#vectors, from tests/fixtures/session-alerts/vectors.txt:
    the markers (M1-M11) from the hook environment, the lookups (R1-R13 and the hook lookups of W8-W10, W20, W29) and every
    hook edit (W1-W4, W11-W34 but the app writes W19, W26, W34; W13 is in t_alerts_relay) through a real hook run: the
    file after it byte for byte, "unchanged" also as not written (same inode). The PowerShell hook serves no OpenCode."""
    secs = al_sections()
    s.setup([])
    ps = IS_WIN
    # Markers.
    for vid, (desc,) in al_rows(secs["markers"], "M"):
        lhs, want = [x.strip() for x in desc.split("->")]
        kv = dict(re.findall(r"(\w+)=(\S+)", lhs))
        env, agent = {"SIMPLETERM_HOOK_TEST": "1"}, "claude"
        if kv.get("mux") == "tmux":
            env.update(TMUX=kv.get("msock", "") + ",4242,0", TMUX_PANE=kv["pane"])
        elif kv.get("mux") == "herdr":
            env.update(HERDR_ENV="1", HERDR_PANE_ID=kv["pane"])
            if "msess" in kv:
                env["HERDR_SESSION"] = kv["msess"]
        elif kv.get("mux") == "zellij":
            env.update(ZELLIJ="0", ZELLIJ_PANE_ID=kv["pane"].replace("terminal_", ""), ZELLIJ_SESSION_ID=kv["msess"])
        elif kv.get("mux") == "screen":
            env["STY"] = "4242.pts-0.box"
        tab = json.loads(kv["tab"]) if "tab" in kv and not kv.get("mux") else None
        if tab and tab.get("st") == "a":
            env["LC_SIMPLETERM_TAB"] = tab["tm"]
        elif tab and tab.get("why") == "daemon":
            # A Codex hook whose host cannot be read is in the daemon (if/hook-tab-identity): st c, though the marker is set.
            env["LC_SIMPLETERM_TAB"], agent = MK_A, "codex"
        rc, out, err, el = s.run(agent, "", env, args=("__almarker",))
        s.check("alerts %s: %s -> %s" % (vid, lhs, want), out.strip() == want, out + err[-200:])
    # Lookups.
    for vid, lines in al_rows(secs["read"], "R"):
        m = re.match(r'F="(.*)"\s*(.*)$', lines[0])
        al_put(s, al_file(m.group(1), m.group(2)))
        for q in al_queries("\n".join(lines[1:])):
            if ps and q[0] == "opencode":
                continue
            al_check_lookup(s, "alerts " + vid, q, al_lookup(s, q[0], q[1], q[2]))
    results = {}
    for vid, lines in al_rows(secs["app-writes"], "W"):
        after = [x for x in lines if x.startswith("after ")]
        if after:
            m = re.search(r'"(.*)"', after[0])
            results[vid] = al_file(m.group(1)) if m else None
        for x in lines:
            if x.startswith("hook ") and "lookup" in x:
                al_put(s, results[vid])
                for q in al_queries(x):
                    if ps and q[0] == "opencode":
                        continue
                    al_check_lookup(s, "alerts %s (hook)" % vid, q, al_lookup(s, q[0], q[1], q[2]))
    # The hook's edits.
    for vid, lines in al_rows(secs["hook"], "W"):
        head = lines[0]
        if head.startswith("app "):
            # An app write (W19, W26, W34): only its result, the file a later row starts from.
            ma = re.search(r'"(.*)"', [x for x in lines if x.startswith("after ")][0])
            mb = re.search(r'"(.*)"', [x for x in lines if x.startswith("before ")][0])
            results[vid] = al_file((ma or mb).group(1))
            continue
        if "without its agent line" in head:
            continue
        m = re.search(r" of (claude-code|codex|opencode) ([A-Za-z0-9._:-]+)", head)
        agent, sid = m.group(1), m.group(2)
        kind = "end" if "state ended" in head else "view" if "screen-change" in head else "run"
        marker = re.search(r"marker (.+?), now", head).group(1)
        now = int(re.search(r"now (\d+)", head).group(1))
        bg = "with bg 1" in head
        before_l = [x for x in lines if x.startswith("before ")][0]
        after_l = [x for x in lines if x.startswith("after ")][0]
        mb = re.search(r'"(.*)"', before_l)
        before = al_file(mb.group(1)) if mb else results.get(re.search(r"result of (W\d+)", before_l).group(1))
        ma = re.search(r'"(.*)"', after_l)
        want = al_file(ma.group(1)) if ma else before
        results[vid] = want
        if ps and agent == "opencode":
            continue
        for x in lines:
            if x.startswith("lookup "):
                al_put(s, before)
                for q in al_queries(x):
                    al_check_lookup(s, "alerts %s (before the event)" % vid, q, al_lookup(s, q[0], q[1], q[2]))
        p = al_put(s, before)
        ino = p.stat().st_ino
        rc, out, err, el = al_run(s, agent, kind, sid, marker, now, bg)
        got = p.read_bytes().decode("latin-1") if p.exists() else None
        what = "unchanged" if not ma else "as written"
        ok = got == want and (ma or p.stat().st_ino == ino)
        s.check("alerts %s: %s %s of %s %s at %s, file %s" % (vid, agent, kind, sid, marker, now, what), ok,
                "got %r want %r rc=%s %s" % (got, want, rc, err[-200:]))
        lv = re.search(r"level (all|needs-reply|none)\b", after_l)
        if lv:
            g = al_lookup(s, agent, sid, marker, "1" if bg else "")
            s.check("alerts %s: then the level of %s is %s" % (vid, sid, lv.group(1)), g[1] == lv.group(1), str(g))
        nl = re.search(r"(\S+) has no line", after_l)
        if nl:
            g = al_lookup(s, agent, nl.group(1), marker)
            s.check("alerts %s: then %s has no line" % (vid, nl.group(1)), g[0] == "-", str(g))


def t_alerts_file(s):
    """SimpleTerm if/session-alerts-hook#writing and #cleanup, if/session-alerts-file#caps, #read-only: a hook writes only a
    plain file of at most 65536 bytes whose first line is v=1 (a symbolic link, a larger file or a later v= is read or not,
    and never written), through a temporary file and a rename with mode 600; a step-1 line older than a day gets at=now; a
    write and a session start drop read lines older than 7 days with no session record (sid - has none), never agent lines
    or lines not read; the caps drop lines not read first, then the oldest, never the line written."""
    s.setup([])
    st = s.home / ".simpleterm"
    day, week, now = 86400, 604800, 2000000000
    tmux3 = "tmux %3"
    # A move writes through a temporary file: mode 600, the bytes as they are (a later level word, a byte above 127).
    before = "v=1\n" + AL_AGENTS + "claude-code\ts1\ttmux %%3\tnone\t%d\textra\xe9\ncodex\tc1\t-\tloud\t5\n" % (now - 10)
    p = al_put(s, before)
    p.chmod(0o644)
    al_run(s, "claude-code", "run", "s2", tmux3, now)
    got = p.read_bytes().decode("latin-1")
    s.check("alerts file: a sid move keeps further fields and lines not read, byte for byte",
            got == "v=1\n" + AL_AGENTS + "codex\tc1\t-\tloud\t5\nclaude-code\ts2\ttmux %%3\tnone\t%d\textra\xe9\n" % now, repr(got))
    if not IS_WIN or os.name != "nt":
        s.check("alerts file: written with mode 600", (p.stat().st_mode & 0o777) == 0o600, oct(p.stat().st_mode))
    s.check("alerts file: no temporary file left", sorted(x.name for x in st.iterdir() if x.name.startswith("session-alerts")) == ["session-alerts"],
            str(list(st.iterdir())))
    # Not written: a symbolic link, a file over 65536 bytes, a later v=, a first line that is not v=.
    target = s.tmp / "alerts-target"
    if hasattr(os, "symlink"):
        target.write_bytes(before.encode("latin-1"))
        p.unlink()
        os.symlink(str(target), str(p))
        al_run(s, "claude-code", "run", "s2", tmux3, now)
        s.check("alerts file: a symbolic link is read, never written", p.is_symlink() and target.read_bytes().decode("latin-1") == before,
                repr(target.read_bytes()[:200]))
        s.check("alerts file: through a symbolic link the line is read", al_lookup(s, "claude-code", "s1", tmux3) == ("none", "none"),
                str(al_lookup(s, "claude-code", "s1", tmux3)))
        p.unlink()
    big = "v=1\n" + AL_AGENTS + "claude-code\ts1\ttmux %3\tnone\t5\n"
    i = 0
    while len(big) < 65400:
        big += "codex\tp%d\t-\tall\t%d\n" % (i, now)
        i += 1
    # A line cut by the 65536th byte is not read: cut in its at, what is left would read as a line.
    big += "#" * (65506 - len(big) - 1) + "\n" + "claude-code\tcutx\tx\tall\t" + "1" * 10 + "\n" + "codex\tafter\t-\tall\t5\n"
    al_put(s, big)
    al_run(s, "claude-code", "run", "s2", tmux3, now)
    s.check("alerts file: over 65536 bytes it is never written", al_path(s).read_bytes().decode("latin-1") == big, "")
    s.check("alerts file: over 65536 bytes the lines within the first 65536 count",
            al_lookup(s, "claude-code", "s1", tmux3) == ("none", "none"), str(al_lookup(s, "claude-code", "s1", tmux3)))
    s.check("alerts file: a line cut by the 65536th byte is not read", big.index("cutx") < 65536 < big.index("cutx") + 30
            and al_lookup(s, "claude-code", "cutx", "x")[0] == "-", str(al_lookup(s, "claude-code", "cutx", "x")))
    for name, text in (("a later v=", "v=2\n" + AL_AGENTS + "claude-code\ts1\ttmux %3\tnone\t5\n"),
                       ("no v= first line", "claude-code\ts1\ttmux %3\tnone\t5\n"),
                       ("v=1 with CR", "v=1\r\n" + AL_AGENTS + "claude-code\ts1\ttmux %3\tnone\t5\n")):
        al_put(s, text)
        al_run(s, "claude-code", "run", "s2", tmux3, now)
        s.check("alerts file: %s: not written, no line read" % name, al_path(s).read_bytes().decode("latin-1") == text
                and al_lookup(s, "claude-code", "s2", tmux3)[0] == "-", repr(al_path(s).read_bytes()[:80]))
    # Refresh: a step-1 line more than a day old gets at=now in place; a day old exactly stays.
    rows = "claude-code\ts1\ttmux %3\tnone\t{}\ncodex\tc1\t-\tall\t{}\n"
    al_put(s, "v=1\n" + AL_AGENTS + rows.format(now - day - 1, now - day - 1))
    al_run(s, "claude-code", "run", "s1", tmux3, now)
    s.check("alerts file: a step-1 line older than a day gets at=now in place",
            al_path(s).read_bytes().decode() == "v=1\n" + AL_AGENTS + rows.format(now, now - day - 1), al_path(s).read_text())
    al_put(s, "v=1\n" + AL_AGENTS + rows.format(now - day, now - day))
    ino = al_path(s).stat().st_ino
    al_run(s, "claude-code", "run", "s1", tmux3, now)
    s.check("alerts file: a line a day old is not refreshed (not written)", al_path(s).stat().st_ino == ino, al_path(s).read_text())
    # Cleanup at a session start: read lines older than 7 days without a session record go (sid - has none); a line
    # with a record, an agent line and a line not read stay.
    rec = st / "sessions" / "codex"
    old = now - week - 1
    text = ("v=1\n" + AL_AGENTS + "codex\tgone\t-\tnone\t%d\ncodex\tkept\t-\tnone\t%d\ncodex\t-\ttab %s\tnone\t%d\n"
            "codex\tx\t-\tsoon\t%d\nclaude-code\tnew\t-\tall\t%d\n" % (old, old, MK_A, old, old, now - week))
    al_put(s, text)
    shutil.rmtree(st / "sessions", ignore_errors=True)
    rec.mkdir(parents=True)
    (rec / "kept.beat").write_text("")
    env = {"SIMPLETERM": "1", "SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(now), "SIMPLETERM_HOOK_TEST_ALMK": "-"}
    s.run("claude", cc_event("start1", "SessionStart", source="startup"), env)
    s.check("alerts file: a session start drops old lines without a record, keeps the rest",
            al_path(s).read_text() == "v=1\n" + AL_AGENTS + "codex\tkept\t-\tnone\t%d\ncodex\tx\t-\tsoon\t%d\nclaude-code\tnew\t-\tall\t%d\n"
            % (old, old, now - week), al_path(s).read_text())
    # Any other event does not clean without a write of its own.
    al_put(s, text)
    ino = al_path(s).stat().st_ino
    s.run("claude", cc_event("start1", "UserPromptSubmit", prompt="go"), env)
    s.check("alerts file: no cleanup without a write or a session start", al_path(s).stat().st_ino == ino, al_path(s).read_text())
    # Caps: 200 lines after the header; lines not read go first, then the smallest at, never the line written or an
    # agent line.
    lines = ["codex\tbad%d\t-\tloud\t1" % i for i in range(2)] + ["codex\tc%d\t-\tall\t%d" % (i, now - 100 + i) for i in range(196)]
    al_put(s, "v=1\n" + AL_AGENTS + "claude-code\ts1\ttmux %3\tnone\t1\n" + "\n".join(lines) + "\n")
    al_run(s, "claude-code", "run", "s2", tmux3, now)
    got = al_path(s).read_text().split("\n")[1:-1]
    s.check("alerts file: a write within the caps (3 agent lines and 198 more) drops lines not read first",
            len(got) == 200 and not any("\tbad" in x for x in got) and got[-1] == "claude-code\ts2\ttmux %%3\tnone\t%d" % now
            and got[:3] == AL_AGENTS.strip().split("\n"), str(got[:6]) + str(len(got)))
    lines = ["codex\tc%d\t-\tall\t%d" % (i, now - 300 + i) for i in range(198)]
    al_put(s, "v=1\n" + AL_AGENTS + "claude-code\ts1\ttmux %3\tnone\t1\n" + "\n".join(lines) + "\n")
    al_run(s, "claude-code", "run", "s2", tmux3, now)
    got = al_path(s).read_text().split("\n")[1:-1]
    s.check("alerts file: over the line cap the smallest at goes, never the line written",
            len(got) == 200 and "codex\tc1\t-\tall\t%d" % (now - 299) not in got and "codex\tc2\t-\tall\t%d" % (now - 298) in got
            and got[-1] == "claude-code\ts2\ttmux %%3\tnone\t%d" % now, str(got[:5]) + str(len(got)))
    # An ended session (its record's .ended) moves no line at any event; a resume (UserPromptSubmit, SessionStart) moves
    # it again and drops .ended (SimpleTerm if/session-alerts-hook#continuity; the place move of W14, and the refresh of a
    # line more than a day old).
    sd = st / "sessions" / "claude-code"
    shutil.rmtree(st / "sessions", ignore_errors=True)
    sd.mkdir(parents=True)
    (sd / "s1.beat").write_text("")
    (sd / "s1.ended").write_text("")
    al_put(s, "v=1\n" + AL_AGENTS + "claude-code\ts1\ttmux %1\tall\t100\n")
    ino = al_path(s).stat().st_ino
    e2 = dict(env, SIMPLETERM_HOOK_TEST_ALMK="tmux %2")
    s.run("claude", cc_event("s1", "PreToolUse", tool_name="Bash", tool_input={"command": "ls"}, tool_use_id="toolu_e1"), e2)
    s.check("alerts file: an ended session's event moves no line", al_path(s).stat().st_ino == ino
            and al_path(s).read_text().endswith("claude-code\ts1\ttmux %1\tall\t100\n"), al_path(s).read_text())
    s.run("claude", cc_event("s1", "UserPromptSubmit", prompt="go on"), e2)
    s.check("alerts file: a resume (UserPromptSubmit) moves it and drops .ended",
            al_path(s).read_text().endswith("claude-code\ts1\ttmux %%2\tall\t%d\n" % now) and not (sd / "s1.ended").exists(),
            al_path(s).read_text() + str(list(sd.iterdir())))
    (sd / "s1.ended").write_text("")
    s.run("claude", cc_event("s1", "SessionStart", source="resume"), dict(env, SIMPLETERM_HOOK_TEST_ALMK="tmux %3"))
    s.check("alerts file: a resume (SessionStart) moves it and drops .ended",
            al_path(s).read_text().endswith("claude-code\ts1\ttmux %%3\tall\t%d\n" % now) and not (sd / "s1.ended").exists(),
            al_path(s).read_text() + str(list(sd.iterdir())))


def t_alerts_relay(s):
    """SimpleTerm if/session-alerts-hook#levels and if/event-v2-turn#alerts-skipped, #state-alerts: the vectors S1-S8 and W13
    (tests/fixtures/session-alerts/vectors.txt) with a tunnel and a relay link. The level holds back relay sends only: the
    tunnel gets every event; a kept-back event is counted per session (done, error, info) and logged, a wait logged only;
    resolved goes to the relay links that got the request whatever the level is by then and to none that did not; a request
    kept from the relays waits on none of them. Every state, sub_start and sub_stop carries alerts and, with a sid, the
    stored counts."""
    secs = al_sections()
    vec = dict(al_rows(secs["skipped"], "S"))
    tun, tctl = s.spawn_mock()
    st = s.home / ".simpleterm"
    skip = st / "relay-skip"
    ask = "Should I use A or B?"
    # A session without a line at the program's own rule, not the suite's all.
    run = lambda agent, inp, env=None, **kw: s.run(agent, inp, dict(OWN_RULE, **(env or {})), **kw)
    start = lambda agent, inp, env=None: s.start(agent, inp, dict(OWN_RULE, **(env or {})))

    def setup(tunnel=True, relay=True, decide=None, conf=None, more=(), a=None):
        links = ([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})] if tunnel else []) + ([(LINK_A, a or {})] if relay else []) + list(more)
        # No usage ask at a Stop or StopFailure with the tunnel live: an earlier case may leave a stand-in agent
        # in the suite's bin, which the ask would run and wait on.
        s.setup(links, conf=dict({"claude_wait": 6, "usage_ask": "off"}, **(conf or {})))
        tl = dict(LINK_T, unknown_error="unknown")
        if decide:
            tl.update(decision=decide, after=1)
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: tl}})

    def evs(recs, sid):
        return [(r["body"]["ev"], r.get("plain_json") or {}) for r in recs
                if r["path"] == "/v1/ingest" and (r.get("plain_json") or {}).get("sid") == sid]

    def relay(sid):
        return [e for e, _ in evs(s.records(), sid)]

    def tunnel(sid):
        return evs(tctl("/_ctl/records")["records"], sid)

    def level(text):
        al_put(s, text)

    def counts(sid):
        f = skip / "claude-code" / sid
        return f.read_text() if f.exists() else None

    def log_lines():
        f = skip / "log"
        return f.read_text().splitlines() if f.exists() else []

    def stop(sid, last="All tests pass.", now=200):
        env = {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(now)}
        run("claude", cc_event(sid, "Stop", stop_hook_active=False, last_assistant_message=last, background_tasks=[], session_crons=[]), env)

    def line(sid, lvl):
        return "v=1\n" + AL_AGENTS + "claude-code\t%s\t-\t%s\t100\n" % (sid, lvl)

    try:
        # S1: a done kept back at needs-reply: counted and logged; the tunnel still gets it.
        setup()
        level(line("sa1", "needs-reply"))
        (skip / "claude-code").mkdir(parents=True)
        (skip / "claude-code" / "sa1").write_text("2 0 1\n")
        stop("sa1")
        wait_for(lambda: any(e == "done" for e, _ in tunnel("sa1")), 15)
        s.settle("S1")
        s.check("alerts S1: %s -> %s" % (vec["S1"][0], vec["S1"][1]), counts("sa1") == "3 0 1\n"
                and log_lines() == ["relay-skip 200 claude-code done needs-reply"], str((counts("sa1"), log_lines())))
        s.check("alerts S1: no done to the relay, the done to the tunnel", "done" not in relay("sa1")
                and any(e == "done" for e, _ in tunnel("sa1")), str((relay("sa1"), [e for e, _ in tunnel("sa1")])))
        if not IS_WIN or os.name != "nt":  # Windows has no permission bits: the profile's inherited ACL applies (as the alerts file)
            mode = (skip / "claude-code" / "sa1").stat().st_mode & 0o777, skip.stat().st_mode & 0o777, (skip / "log").stat().st_mode & 0o777
            s.check("alerts S1: count file and log 600, folder 700", mode == (0o600, 0o700, 0o600), str([oct(x) for x in mode]))
        # The next state carries the level and the counts (if/event-v2-turn#state-alerts), keys in order.
        run("claude", cc_event("sa1", "UserPromptSubmit", prompt="go on"), {"SIMPLETERM_HOOK_TEST": "1"})
        wait_for(lambda: any(e == "state" for e, _ in tunnel("sa1")), 15)
        s.settle("S1 state")
        raw = [r.get("plain") for r in tctl("/_ctl/records")["records"] if r["path"] == "/v1/ingest" and r["body"]["ev"] == "state"
               and (r.get("plain_json") or {}).get("sid") == "sa1"]
        s.check("alerts: a state carries alerts and alerts_skipped after st", bool(raw) and
                re.search(r'"st":"running","alerts":"needs-reply","seat":"([0-9a-f]{16})","chosen":\d+,"bells":\["claude-code sa1 needs-reply \d+ \d+ \1"\],"alerts_skipped":\{"done":3,"error":0,"info":1\}', raw[-1]), str(raw)[:400])
        s.check("alerts: the relay gets no state", "state" not in relay("sa1"), str(relay("sa1")))
        # sub_start and sub_stop carry alerts too.
        sub = lambda name: json.dumps({"session_id": "sa1", "cwd": "/w", "hook_event_name": name, "agent_id": "ag1", "agent_type": "explore"})
        run("claude", sub("SubagentStart"), {})
        run("claude", sub("SubagentStop"), {})
        wait_for(lambda: len([1 for e, p in tunnel("sa1") if p.get("st") in ("sub_start", "sub_stop")]) >= 2, 15)
        s.settle("sub states")
        subs = [p.get("alerts") for e, p in tunnel("sa1") if p.get("st") in ("sub_start", "sub_stop")]
        s.check("alerts: sub_start and sub_stop carry alerts", subs == ["needs-reply", "needs-reply"], str(subs))
        # S3: a done that asks goes at needs-reply; not counted or logged.
        stop("sa1", last=ask)
        wait_for(lambda: "done" in relay("sa1"), 15)
        s.settle("S3")
        asks = [p.get("turn", {}).get("asks") for e, p in evs(s.records(), "sa1") if e == "done"]
        s.check("alerts S3: %s -> %s" % (vec["S3"][0], vec["S3"][1]), asks == [True] and counts("sa1") == "3 0 1\n" and len(log_lines()) == 1,
                str((asks, counts("sa1"), log_lines())))
        # S2: a permission at none: not to the relay, logged, not counted; the tunnel waits as before.
        level(line("sa1", "none"))
        run("claude", v2_perm(session="sa1"), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": "300"})
        s.settle("S2")
        s.check("alerts S2: %s -> %s" % (vec["S2"][0], vec["S2"][1]), counts("sa1") == "3 0 1\n" and log_lines()[1:] == ["relay-skip 300 claude-code permission none"],
                str((counts("sa1"), log_lines())))
        s.check("alerts S2: the tunnel got the permission, the relay nothing", "permission" not in relay("sa1")
                and any(e == "permission" for e, _ in tunnel("sa1")), str(relay("sa1")))
        # An error kept back at none counts as error, another event as info (a notification here).
        run("claude", cc_event("sa1", "StopFailure", error="server_error", last_assistant_message="x"), {"SIMPLETERM_HOOK_TEST": "1"})
        s.settle("error")
        s.check("alerts: an error kept back counts as error", counts("sa1") == "3 1 1\n" and "error" not in relay("sa1"),
                str((counts("sa1"), relay("sa1"))))
        # S4: a session without a line alerts where a seat is left for it: it was spoken to here (its prompt) and no other
        # took the last one since. Two sessions were picked. The state says at which level.
        prompt = lambda sid, now: run("claude", cc_event(sid, "UserPromptSubmit", prompt="go on"), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(now)})
        perm = lambda sid, now: run("claude", v2_perm(session=sid), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(now)})

        def said(sid):
            return [p.get("alerts") for e, p in tunnel(sid) if e == "state"][-1:]

        def picked(now):
            for sid in ("pk1", "pk2"):
                run("claude", cc_event(sid, "PostToolUse", tool_name="Read", tool_input={}), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(now)})
        setup()
        level("v=1\n" + AL_AGENTS + "claude-code\tpk1\t-\tneeds-reply\t1000\t7\nclaude-code\tpk2\t-\tneeds-reply\t1000\t8\n")
        picked(990)
        prompt("sd1", 1000)
        perm("sd1", 1010)
        perm("sd2", 1011)
        s.settle("a place that is left")
        # (A tunnel slow to answer on a busy machine: the request goes to the relay as well as the alert. So whether
        # anything of a request went there, not how much.)
        first = relay("sd1")
        s.check("alerts S4: the session spoken to last has the place left, one never spoken to has none",
                first != [] and relay("sd2") == [] and said("sd1") == ["needs-reply"], str((first, relay("sd2"), said("sd1"))))
        prompt("sd2", 1020)
        perm("sd1", 1030)
        perm("sd2", 1031)
        s.settle("the place goes on")
        s.check("alerts S4: spoken to after it, another session has the place", relay("sd1") == first
                and relay("sd2") != [], str((relay("sd1"), relay("sd2"))))
        bells = [p.get("bells") for e, p in tunnel("sd2") if e == "state"][-1:]
        s.check("alerts S4: a state says who may ring here, in the order of the seats, to the tunnel alone",
                [re.sub(r" [0-9a-f]{16}$", " #", b) for b in (bells or [[]])[0]] == ["claude-code %s needs-reply %d %d #" % x for x in (("pk2", 8, 0), ("pk1", 7, 0), ("sd2", 0, 0))]
                and all("bells" not in p for e, p in evs(s.records(), "sd2")), str(bells))
        # What the relay hears with the request: the three, and whose it is (if/relay-seats#said).
        r = [r["body"] for r in s.records("/v1/ingest") if (r.get("plain_json") or {}).get("sid") == "sd2"][-1]
        ids = [b.split(" ")[5] for b in (bells or [[]])[0]]
        s.check("alerts S4: the relay hears the three sessions and whose the event is", [x["id"] for x in r.get("seats", [])] == ids[:3] and r.get("seat") == ids[2]
                and [x["chosen"] for x in r["seats"]] == [8, 7, 0] and re.fullmatch("[0-9a-f]{16}", r.get("host", "")) is not None, str(r)[:500])
        # Inside the push the app reads the same number, and since when a bell is as it is (if/event-v2#fields).
        perm("pk2", 1032)
        s.settle("one that was picked asks")
        whose = {sid: (evs(s.records(), sid) or [(None, {})])[-1][1] for sid in ("sd2", "pk2")}
        s.check("alerts S4: the push says whose it is, and when its bell was turned", (whose["sd2"].get("seat"), whose["sd2"].get("chosen")) == (ids[2], None)
                and (whose["pk2"].get("seat"), whose["pk2"].get("chosen")) == (ids[0], 8), str(whose)[:500])
        # (No process is known of these sessions: one lives for an hour after its last event, here at 1031.)
        picked(4500)
        run("claude", cc_event("sd2", "PostToolUse", tool_name="Read", tool_input={}), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": "4600"})
        perm("sd1", 4700)
        s.settle("any event of a session keeps its place")
        s.check("alerts S4: one that told something within the hour keeps its place", relay("sd1") == first, str(relay("sd1")))
        run("claude", cc_event("sd2", "SessionEnd", reason="other"), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": "4710"})
        perm("sd1", 4720)
        s.settle("the place is given up")
        s.check("alerts S4: the end of that session gives it up", len(relay("sd1")) > len(first), str(relay("sd1")))
        told = [r["body"]["seats"] for r in s.records("/v1/seats")]
        # (The calls before it are of the prompts, where no request had told of them yet.)
        s.check("alerts S4: and the relay heard so at once", len(told) in (1, 2, 3) and ids[2] not in [x["id"] for x in told[-1]] and len(told[-1]) == 3, str(told)[:400])
        prompt("sd3", 4730)
        had = relay("sd1")
        perm("sd1", 4740)
        s.settle("a third one has it")
        s.check("alerts S4: a third one took the place", relay("sd1") == had, str(relay("sd1")))
        picked(4730 + 3600)
        perm("sd1", 4730 + 3601)
        s.settle("nothing was heard of it for an hour")
        s.check("alerts S4: one that is not known to live holds no place", len(relay("sd1")) > len(had), str(relay("sd1")))
        # W13: the hook of an agent without its agent line reads the lines all the same.
        hook_rows = dict(al_rows(secs["hook"], "W"))
        w13 = hook_rows["W13"]
        setup()
        level(al_file(re.search(r'"(.*)"', w13[1]).group(1), w13[1]))
        run("codex", json.dumps({"session_id": "c1", "cwd": "/w/repo", "hook_event_name": "UserPromptSubmit", "prompt": "go", "turn_id": "t2"}),
              {"SIMPLETERM_HOOK_TEST": "1"})
        wait_for(lambda: any(e == "state" for e, _ in tunnel("c1")), 15)
        s.settle("W13")
        s.check("alerts W13: %s" % w13[1], said("c1") == ["none"], str(said("c1")))
        # S5: no relay link: nothing kept back.
        setup(relay=False)
        level(line("sa5", "none"))
        n0 = len(log_lines())
        stop("sa5")
        wait_for(lambda: any(e == "done" for e, _ in tunnel("sa5")), 15)
        s.settle("S5")
        s.check("alerts S5: %s -> %s" % (vec["S5"][0], vec["S5"][1]), counts("sa5") is None and len(log_lines()) == n0, str((counts("sa5"), log_lines())))
        # S6: a permission sent at needs-reply; the level becomes none; the tunnel decides: the relay that got it hears its end.
        setup(decide="allow")
        level(line("sa6", "needs-reply"))
        p = start("claude", v2_perm(session="sa6"), {"SIMPLETERM_HOOK_TEST": "1"})
        wait_for(lambda: "permission" in relay("sa6"), 10)
        level(line("sa6", "none"))
        rc, out, err, el = s.finish(p)
        wait_for(lambda: "resolved" in relay("sa6"), 10)
        s.settle("S6")
        s.check("alerts S6: %s -> %s" % (vec["S6"][0], vec["S6"][1]), relay("sa6") == ["permission", "resolved"]
                and behavior(out).get("behavior") == "allow", str((relay("sa6"), out[-200:])))
        # S7: a permission at none, the tunnel decides: no permission and no resolved to the relay.
        setup(decide="allow")
        level(line("sa7", "none"))
        rc, out, err, el = run("claude", v2_perm(session="sa7"), {"SIMPLETERM_HOOK_TEST": "1"})
        s.settle("S7")
        s.check("alerts S7: %s -> %s" % (vec["S7"][0], vec["S7"][1]), relay("sa7") == [] and behavior(out).get("behavior") == "allow"
                and any(e == "resolved" for e, _ in tunnel("sa7")), str((relay("sa7"), out[-200:])))
        # S8: a hidden request (Codex's) at none and no tunnel: nothing sent or waited for; the window shows.
        def cx(sid):
            return json.dumps({"session_id": sid, "turn_id": "t1", "transcript_path": None, "cwd": "/w/repo", "hook_event_name": "PermissionRequest",
                               "tool_name": "Bash", "tool_input": {"command": "make"}})

        def cx_line(sid, lvl):
            return "v=1\n" + AL_AGENTS + "codex\t%s\t-\t%s\t100\n" % (sid, lvl)
        setup(tunnel=False)
        level(cx_line("sa8", "none"))
        rc, out, err, el = run("codex", cx("sa8"), {"SIMPLETERM_HOOK_TEST": "1"})
        s.settle("S8")
        s.check("alerts S8: %s -> %s" % (vec["S8"][0], vec["S8"][1]), relay("sa8") == [] and out.strip() == "" and el < 5,
                "relay %s out %r %.1fs" % (relay("sa8"), out[-200:], el))
        # The same at needs-reply with a tunnel that takes it: the notify-only question still goes to the relay.
        setup(decide="allow")
        level(cx_line("sa9", "needs-reply"))
        rc, out, err, el = run("codex", cx("sa9"), {"SIMPLETERM_HOOK_TEST": "1"})
        wait_for(lambda: "question" in relay("sa9"), 10)
        s.settle("hidden at needs-reply")
        s.check("alerts: hidden at needs-reply: the relay gets the notify-only question", "question" in relay("sa9"), str(relay("sa9")))
        # A failed count write changes no send: the count folder is a file.
        setup()
        level(line("sb1", "needs-reply"))
        shutil.rmtree(skip, ignore_errors=True)
        skip.write_text("not a folder")
        stop("sb1")
        wait_for(lambda: any(e == "done" for e, _ in tunnel("sb1")), 15)
        s.settle("count failure")
        s.check("alerts: a failed count changes no send", "done" not in relay("sb1") and any(e == "done" for e, _ in tunnel("sb1")),
                str(relay("sb1")))
        skip.unlink()
        # An alert-only wait follows the send's own answer for its rid (run/alh.<rid>, written by the first ask), never a
        # second read of the file: a level changed between the two reads stands here as an answer the file does not give.
        run_dir = st / "run"
        cl_elicit = lambda sid: cc_event(sid, "Notification", message="Claude Code needs your input", notification_type="elicitation_dialog")
        aw_recs = lambda rid: [p for p in run_dir.glob("aw.*") if p.name.endswith("." + rid)]
        for sid, lvl, ans, rid in (("sr1", "all", " " + LINK_A["id"], "d1d1d1d1d1d1d1d1"), ("sr2", "none", "", "d1d1d1d1d1d1d1d2")):
            setup(tunnel=False)
            level(line(sid, lvl))
            run_dir.mkdir(parents=True, exist_ok=True)
            (run_dir / ("alh." + rid)).write_text("question%s\n" % ans)
            run("claude", cl_elicit(sid), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_RID": rid})
            if not ans:
                wait_for(lambda: "question" in relay(sid), 10)
            s.settle("alert-only wait (%s)" % lvl)
            kept = aw_recs(rid)
            lines = kept[0].read_text().splitlines() if kept else []
            if ans:
                # (It is kept all the same: an app that connects later asks what waits.)
                s.check("alerts: an alert-only wait kept from the relay by its rid's answer owes it nothing (file says all)",
                        "question" not in relay(sid) and len(kept) == 1 and not (run_dir / ("rl." + rid)).exists(), str((relay(sid), lines)))
            else:
                s.check("alerts: an alert-only wait sent by its rid's answer keeps its relay wait (file says none)",
                        "question" in relay(sid) and len(kept) == 1 and (run_dir / ("rl." + rid)).exists(), str((relay(sid), lines)))
        # A plan question kept from every relay link (none): nothing is owed to them, and its end goes to the tunnel only.
        # At needs-reply it goes to the relay (a wait), and so does its end. Codex's plan, read from its rollout.
        tid = "11111111-2222-4333-8444-555555555555"
        for sid, lvl, rid in (("pqn", "none", "e1e1e1e1e1e1e1e1"), ("pqr", "needs-reply", "e1e1e1e1e1e1e1e2")):
            setup()
            level("v=1\n" + AL_AGENTS + "codex\t%s\t-\t%s\t100\n" % (sid, lvl))
            ro = write(s.tmp / ("rollout-%s.jsonl" % sid), '{"type":"event_msg","payload":{"type":"item_completed","turn_id":"%s",'
                       '"item":{"type":"Plan","id":"p1","text":"1. Add the test\\n2. Ship it"}}}\n' % tid)
            cx = lambda name, r, **kw: run("codex", json.dumps(dict({"session_id": sid, "cwd": "/w/repo", "hook_event_name": name, "turn_id": tid}, **kw)),
                                             {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_RID": r})
            cx("Stop", rid, last_assistant_message="Plan.", transcript_path=str(ro))
            wait_for(lambda: any(e == "question" for e, _ in tunnel(sid)), 15)
            s.settle("plan question (%s)" % lvl)
            owes = (run_dir / ("rl." + rid)).exists()
            cx("UserPromptSubmit", "e1e1e1e1e1e1e1ef", prompt="go on")
            wait_for(lambda: any(e == "resolved" for e, _ in tunnel(sid)), 15)
            s.settle("plan question's end (%s)" % lvl)
            t_res = [p.get("res", {}).get("out") for e, p in tunnel(sid) if e == "resolved"]
            r_res = [p.get("res", {}).get("out") for e, p in evs(s.records(), sid) if e == "resolved"]
            if lvl == "none":
                s.check("alerts: a plan question at none: tunnel only, its end to the tunnel only",
                        "question" not in relay(sid) and not owes and t_res == ["terminal"] and r_res == [],
                        str((relay(sid), owes, t_res, r_res)))
            else:
                s.check("alerts: a plan question at needs-reply: to the relay, its end to both",
                        "question" in relay(sid) and owes and t_res == ["terminal"] and r_res == ["terminal"],
                        str((relay(sid), owes, t_res, r_res)))
    finally:
        tun.terminate()
        tun.wait(5)


def t_relay_cost(s):
    """The relay's cost defenses. An idle_prompt (Claude Code, Grok Build) is a question to the SSH tunnels only, never a
    relay push, and only for a turn whose end no hook told: none in a session that had no prompt yet. A session's done that asks nothing reaches the relay links once within relay_cooldown seconds (45 by
    default) of the last done that went there, its error once within 45 s of the last error; the tunnel gets every one,
    and a done that asks or the end of a turn a person started is never held. A relay link with tunnel_routing=1 gets
    fast when no tunnel link is there to ask. A relay's 503 service-disabled is not tried again, and that link gets
    nothing for a minute."""
    tun, tctl = s.spawn_mock()
    tl = (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})

    def tunnel_cfg():
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})

    def stop(sid, now, last="All tests pass."):
        s.run("claude", cc_event(sid, "Stop", stop_hook_active=False, last_assistant_message=last, background_tasks=[], session_crons=[]),
              {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(now)})

    def count(recs, link):
        return len([r for r in recs if r["link"] == link])

    try:
        # idle_prompt, the session at all: a question to the tunnel, nothing to the relay. First without a turn: Claude
        # Code sends one 60 s after a /model or /effort too (measured 2.1.354).
        s.setup([tl, (LINK_A, {})])
        tunnel_cfg()
        al_all(s, ("claude-code", "rc-idle"), ("grok-build", "gk-1"))
        cidle = cc_event("rc-idle", "Notification", notification_type="idle_prompt", message="Claude is waiting for your input")
        idle, ienv = grok_input("Notification", notificationType="idle_prompt", message="Waiting for input", timestamp="2026-10-29T10:21:00.000Z")
        s.run("claude", cc_event("rc-idle", "SessionStart", source="startup", model="claude-opus-5-5"))
        s.run("claude", cidle)
        s.run("claude", idle, dict(ienv, GROK_HOOK_EVENT="notification"))
        s.settle("the idle_prompts of sessions without a turn")
        s.check("relay cost: an idle_prompt with no turn before it -> nothing anywhere",
                not ingests(s, "question", tctl) and not ingests(s), str((ingests(s, "question", tctl), ingests(s)))[:300])
        s.run("claude", cc_event("rc-idle", "UserPromptSubmit", prompt="go"))
        s.run("claude", cidle)
        got = wait_for(lambda: ingests(s, "question", tctl), 15)
        s.settle("Claude Code's idle_prompt")
        s.check("relay cost: Claude Code's idle_prompt -> a question to the tunnel, nothing to the relay (the session at all)",
                len(got) == 1 and not ingests(s), str((len(got), ingests(s)))[:300])
        tunnel_cfg()
        up, uenv = grok_input("UserPromptSubmit", promptId="p1", prompt="go", timestamp="2026-10-29T10:21:30.000Z")
        s.run("claude", up, dict(uenv, GROK_HOOK_EVENT="user_prompt_submit"))
        idle, ienv = grok_input("Notification", notificationType="idle_prompt", message="Waiting for input", timestamp="2026-10-29T10:22:30.000Z")
        s.run("claude", idle, dict(ienv, GROK_HOOK_EVENT="notification"))
        got = wait_for(lambda: ingests(s, "question", tctl), 15)
        s.settle("Grok Build's idle_prompt")
        s.check("relay cost: Grok Build's idle_prompt -> a question to the tunnel, nothing to the relay",
                len(got) == 1 and not ingests(s), str((len(got), ingests(s)))[:300])

        # The cooldown at its default (45 s), the session at all.
        s.setup([tl, (LINK_A, {})], conf={"relay_cooldown": None})
        tunnel_cfg()
        al_all(s, ("claude-code", "rc-cool"))

        def fail(now):
            s.run("claude", cc_event("rc-cool", "StopFailure", error="server_error", last_assistant_message="x"),
                  {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": str(now)})

        def relay_evs():
            return [r["body"]["ev"] for r in ingests(s) if r["body"]["ev"] in ("done", "error")]
        stop("rc-cool", 200)
        wait_for(lambda: ingests(s, "done"), 15)
        stop("rc-cool", 210)
        wait_for(lambda: len(ingests(s, "done", tctl)) >= 2, 15)
        fail(220)
        wait_for(lambda: ingests(s, "error"), 15)
        fail(225)
        wait_for(lambda: len(ingests(s, "error", tctl)) >= 2, 15)
        s.settle("dones and errors within 45 s")
        log = s.log_text()
        s.check("relay cost: within 45 s, a second done and a second error go to the tunnel only; an error after a done goes",
                relay_evs() == ["done", "error"] and len(ingests(s, "done", tctl)) == 2 and len(ingests(s, "error", tctl)) == 2
                and "route ev=done cooldown" in log and "route ev=error cooldown" in log, str((relay_evs(), log[-400:])))
        stop("rc-cool", 230, last="Should I deploy to staging now?")
        wait_for(lambda: len(ingests(s, "done")) >= 2, 15)
        s.settle("a done that asks")
        s.check("relay cost: a done that asks is never held", relay_evs() == ["done", "error", "done"], str(relay_evs()))
        stop("rc-cool", 246)
        wait_for(lambda: len(ingests(s, "done")) >= 3, 15)
        s.settle("a done 46 s after")
        s.check("relay cost: 45 s after the last done that went, the next goes", relay_evs().count("done") == 3, str(relay_evs()))
        # A turn you typed: its done goes within the 45 s too.
        s.run("claude", cc_event("rc-cool", "UserPromptSubmit", prompt="one more thing"), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_NOW": "247"})
        stop("rc-cool", 250)
        wait_for(lambda: len(ingests(s, "done")) >= 4, 15)
        s.settle("the done of a typed turn")
        d = [r.get("plain_json") or {} for r in ingests(s, "done")]
        s.check("relay cost: the done of a turn you typed is never held", len(d) == 4 and (d[-1].get("turn") or {}).get("by") == "user",
                str([(x.get("turn") or {}).get("by") for x in d]))

        # tunnel_routing=1 and no tunnel link: that relay link gets fast, the other waits for seen as before.
        s.setup([(LINK_A, {"tunnel_routing": 1}), (LINK_B, {})])
        al_all(s, ("claude-code", "rc-route"))
        stop("rc-route", 300)
        wait_for(lambda: len(ingests(s, "done")) >= 2, 15)
        s.settle("tunnel_routing")
        fast = {r["link"]: (r.get("body") or {}).get("fast") for r in ingests(s, "done")}
        s.check("relay cost: no tunnel link: the relay link with tunnel_routing=1 gets fast, the other waits for seen",
                fast.get(LINK_A["id"]) is True and LINK_B["id"] in fast and fast.get(LINK_B["id"]) is None, str(fast))

        # 503 service-disabled: one try (the background child tries another 503 again), then nothing to that relay for a
        # minute; a link of another relay gets each event.
        rel, rctl = s.spawn_mock()
        s.setup([(LINK_A, {"refuse": {"done": 503}, "refuse_error": "service-disabled"}), (LINK_B, {"relay_url": rctl.url})])
        rctl("/_ctl/config", {"links": {LINK_B["id"]: LINK_B}})
        there = lambda: ingests(s, "done", rctl)
        al_all(s, ("claude-code", "rc-off1"), ("claude-code", "rc-off2"))
        stop("rc-off1", 400)
        wait_for(lambda: len(there()) >= 1, 15)
        s.settle("service-disabled")
        stop("rc-off2", 401)
        wait_for(lambda: len(there()) >= 2, 15)
        s.settle("the next done")
        d, o = ingests(s, "done"), there()
        rel.terminate()
        rel.wait(5)
        s.check("relay cost: 503 service-disabled: one try, then nothing to that relay; the other one gets both",
                count(d, LINK_A["id"]) == 1 and len(o) == 2 and "service-disabled" in s.log_text(),
                "%d %d %s" % (count(d, LINK_A["id"]), len(o), s.log_text()[-400:]))
    finally:
        tun.terminate()
        tun.wait(5)


# --- the registered commands ---------------------------------------------------------------------

def registered():
    """[(agent, event, command for a POSIX shell, command for Windows, the shells of Windows that run it)] of every
    hook in the plugins' files."""
    out = []
    P = ROOT / "plugins"
    for a, f in (("claude", P / "claude" / "hooks" / "hooks.json"), ("grok", P / "grok" / "simpleterm.json")):
        for ev, groups in json.loads(f.read_text())["hooks"].items():
            for h in (h for g in groups for h in g["hooks"]):
                out.append((a, ev, h["command"], h["command"], ("gitbash", "powershell", "pwsh")))
    for ev, groups in json.loads(CODEX_HOOKS.read_text())["hooks"].items():
        for h in (h for g in groups for h in g["hooks"]):
            out.append(("codex", ev, h["command"], h["commandWindows"], ("codex",)))
    for ev, groups in json.loads((P / "antigravity" / "hooks.json").read_text())["simpleterm-agent-hooks"].items():
        for h in (h for g in groups for h in g.get("hooks", [g])):
            out.append(("agy", ev, h["command"], h["command"], ("cmd",)))
    for ev, hs in json.loads(COPILOT_HOOKS.read_text())["hooks"].items():
        for h in hs:
            out.append(("copilot", ev, h["bash"], h["powershell"], ("powershell", "pwsh")))
    return out


def shell_lines(kind):
    """[(shell's name, f(command) -> what subprocess runs)] on this system; kind: a Windows shell of registered()."""
    if not IS_WIN:
        out = []
        for n, flag in (("sh", "-c"), ("dash", "-c"), ("bash", "-c"), ("zsh", "-c"), ("ksh", "-c"), ("bash", "-lc"), ("zsh", "-lc"), ("fish", "-lc")):
            f = shutil.which(n, path="/bin:/usr/bin:/usr/local/bin:/opt/homebrew/bin")
            # fish: Codex runs the user's own shell; nobody runs the other commands with it.
            if f and (n != "fish" or kind == "codex"):
                out.append((n + " " + flag, lambda c, f=f, flag=flag: [f, flag, c]))
        return out
    cmd = win_system32("cmd.exe")
    if kind == "codex":  # Codex: the shell of its commands, PowerShell 7 or else Windows PowerShell, -NoProfile -Command
        return [(n + " -Command", lambda c, f=f: [f, "-NoProfile", "-Command", c])
                for n, f in (("powershell", win_powershell()), ("pwsh", shutil.which("pwsh"))) if f and os.path.exists(f)]
    if kind == "cmd":  # Antigravity CLI: the command as it is
        return [("cmd /c", lambda c: '"%s" /c %s' % (cmd, c))]
    f = {"powershell": win_powershell(), "pwsh": shutil.which("pwsh"), "gitbash": r"C:\Program Files\Git\bin\bash.exe"}[kind]
    if not f or not os.path.exists(f):
        return []
    if kind == "gitbash":
        return [("Git Bash", lambda c: [f, "-c", c])]
    return [(kind, lambda c: [f, "-NoProfile", "-NonInteractive", "-Command", c])]


def t_commands(s):
    """Every registered command in every shell its agent may use, with the program there, missing, failing and
    crashing: it ends with 0, and Antigravity's PreToolUse still allows the tool. No command runs a .cmd, names a
    plugin's folder or holds a version (a Codex trust hash would change with it)."""
    regs = registered()
    for a, ev, c, w, _ in regs:
        s.check("command %s %s: the fixed path" % (a, ev), all(".simpleterm" in x and "simpleterm-hook" in x and ".cmd" not in x and "PLUGIN" not in x
                and not re.search(r"\d+\.\d+\.\d+", x) for x in (c, w)), c + " | " + w)
        s.check("command %s %s: ends with exit 0" % (a, ev), c.endswith("; exit 0") and (w.endswith("exit 0") or w.endswith("exit /b 0") or "exit /b 0 )" in w), w)
    root = s.tmp / "cmd home"  # (a space in the home folder)
    homes = {}
    for state in ("missing", "fails", "crashes", "not executable"):
        h = root / state
        (h / ".simpleterm" / "bin").mkdir(parents=True, exist_ok=True)
        f = h / ".simpleterm" / "bin" / ("simpleterm-hook" + EXE)
        if state == "missing":
            pass
        elif IS_WIN:
            if state == "fails":
                shutil.copy(win_system32("where.exe"), str(f))  # ends with 1 or 2 for our arguments
            elif state == "not executable":
                f.write_bytes(b"not a program")
            else:
                continue
        else:
            f.write_text({"fails": "#!/bin/sh\nexit 2\n", "crashes": "#!/bin/sh\nkill -SEGV $$\n"}.get(state, "#!/bin/sh\nexit 0\n"))
            f.chmod(0o600 if state == "not executable" else 0o700)
        homes[state] = h
    seen = set()
    for a, ev, c, w, kinds in regs:
        line = w if IS_WIN else c
        if (a, line) in seen:
            continue
        seen.add((a, line))
        shells = [x for k in kinds[:None if IS_WIN else 1] for x in shell_lines(k)]
        for name, argv in shells:
            for state, home in homes.items():
                env = s.env({"HOME": str(home), "TMPDIR": str(s.tmp)})
                if IS_WIN:
                    env.update(win_env(home, s.tmp, s.bin))
                try:
                    # (Windows PowerShell can take long to start on a loaded machine.)
                    p = s.proc_run(argv(line), input=b"{}", capture_output=True, env=env, cwd=str(s.tmp), timeout=150)
                    rc, out = p.returncode, p.stdout.decode("utf-8", "replace").strip()
                except subprocess.TimeoutExpired:
                    rc, out, p = "timeout", "", None
                want = '{"decision":"allow"}' if (a, ev) == ("agy", "PreToolUse") else ""
                s.check("command %s %s in %s, the program %s: exit 0, prints %s" % (a, ev, name, state, want or "nothing"), rc == 0 and out == want,
                        "%s %r %r" % (rc, out, p and p.stderr[-300:]))
    # And with the program: the event arrives.
    cop = {"sessionId": "cmd-cop", "timestamp": 1795508226000, "cwd": "/w/cmd", "transcriptPath": "", "stopReason": "end_turn"}
    inputs = {("claude", "Stop"): cc_event("cmd-cc", "Stop", stop_hook_active=False, last_assistant_message="Done.", background_tasks=[], session_crons=[]),
              ("codex", "Stop"): json.dumps({"session_id": "cmd-cx", "turn_id": "t1", "transcript_path": None, "cwd": "/w/cmd", "hook_event_name": "Stop",
                                             "stop_hook_active": False, "last_assistant_message": "Done."}),
              ("agy", "Stop"): agy_stop(conversationId="cmd-agy"), ("copilot", "agentStop"): json.dumps(cop)}
    for a, ev, c, w, kinds in regs:
        if (a, ev) not in inputs:
            continue
        for name, argv in [x for k in kinds[:None if IS_WIN else 1] for x in shell_lines(k)]:
            s.setup([(LINK_A, {"push": "disabled"})], conf={"done_delay": 0})
            al_all(s, ("claude-code", "cmd-cc"), ("codex", "cmd-cx"), ("antigravity", "cmd-agy"), ("copilot-cli", "cmd-cop"))
            env = s.env({"COPILOT_CLI": "1"} if a == "copilot" else None)
            p = s.proc_run(argv(w if IS_WIN else c), input=inputs[(a, ev)].encode(), capture_output=True, env=env, cwd=str(s.tmp), timeout=60)
            got = wait_for(lambda: ingests(s), 20)
            s.check("command %s %s in %s: the event arrives" % (a, ev, name), p.returncode == 0 and len(got) >= 1 and got[0]["body"]["ev"] == "done",
                    "%s %r %r %s" % (p.returncode, p.stdout[-200:], p.stderr[-300:], s.log_text()[-200:]))


def t_argv(s):
    """Nothing that would let another local user read or forge an event is on a command line, and the files the
    program hands its background process are the user's alone."""
    s.setup([(LINK_A, {"delay": 3, "push": "disabled"})], conf={"done_delay": 1})
    secret = [LINK_A[k] for k in ("secret", "enc", "mac")] + ["argv-secret-text"]
    seen, modes = set(), set()
    s.run("claude", cc_event("argv1", "Stop", stop_hook_active=False, last_assistant_message="argv-secret-text", background_tasks=[], session_crons=[]))
    end = time.time() + 8
    while time.time() < end and not ingests(s):
        for pid, cmd in all_commands():
            if str(BIN) in cmd or " __bg " in cmd:
                seen.add(cmd)
        if not IS_WIN:
            for f in (s.home / ".simpleterm" / "run").glob("job.*"):
                try:
                    modes.add(oct(f.stat().st_mode & 0o777))
                except OSError:
                    pass  # taken meanwhile
        time.sleep(0.02)
    s.check("argv: the background process was seen", any(" __bg " in c for c in seen), str(seen)[:300])
    s.check("argv: no key and no text of the event", not [c for c in seen for x in secret if x in c], str(seen)[:400])
    s.check("argv: job files are 0600", modes <= {"0o600"}, str(modes))
    wait_for(lambda: ingests(s), 20)


def all_commands():
    """[(pid, command line)] of every process this user sees."""
    if IS_WIN:
        return [(pid, cmd or "") for pid, _, _, cmd, _ in (WIN_PROCS.look() or [])]
    out = subprocess.run(["ps", "-axww", "-o", "pid=,command="], capture_output=True).stdout.decode("utf-8", "replace")
    return [(int(p[0]), p[1]) for p in (x.split(None, 1) for x in out.splitlines()) if len(p) == 2]


# --- the program's own commands --------------------------------------------------------------------

CLI_SECRET = "tok-must-not-leave"


def cli_jwt(exp):
    enc = lambda o: base64.urlsafe_b64encode(json.dumps(o).encode()).decode().rstrip("=")
    return enc({"alg": "none"}) + "." + enc({"exp": exp, "email": "me@example.com", "t": CLI_SECRET}) + "."


class LocalServer(http.server.ThreadingHTTPServer):
    """A server on a loopback address, without the name lookup of HTTPServer's own bind (socket.getfqdn): half a minute
    on a machine whose lookups time out."""

    request_queue_size = 128  # as mock_relay's

    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address[0], self.server_address[1]


def t_release_build(s):
    """The program as it is released (no -tags hooktest) has no test-only override: no value an event's replay protection
    needs can be fixed, and no other address can be named for a login or an update."""
    go = shutil.which("go")
    if not go:
        s.check("release build: go is there to build it", False)
        return
    rel = s.tmp / ("release" + EXE)
    subprocess.run([go, "build", "-trimpath", "-o", str(rel), "./cmd/simpleterm-hook"], cwd=str(ROOT), env=dict(os.environ, CGO_ENABLED="0"), check=True)
    s.setup([(LINK_A, {"push": "disabled"})], conf={"done_delay": 0})
    env = s.env(dict(V2_PIN, SIMPLETERM_HOOK_TEST_PLAIN=str(s.tmp)))
    p = s.proc_run([str(rel), "notify", "Built", "x"], env=env, cwd=str(s.tmp), timeout=60, stdin=subprocess.DEVNULL)
    got = wait_for(lambda: ingests(s), 20)
    s.check("release build: the event goes, its id not the pinned one", p.returncode == 0 and got and got[0]["body"]["rid"] != V2_RID, str(got)[:300])
    # Nor the suite's relay level (SIMPLETERM_HOOK_TEST_RELAY_LEVEL=all): without session-alerts a done stays off the relay.
    s.ctl("/_ctl/reset", {})
    p = s.proc_run([str(rel), "hook", "claude"], input=cc_event("rel", "Stop", stop_hook_active=False, last_assistant_message="x", background_tasks=[], session_crons=[]).encode(),
                   env=env, cwd=str(s.tmp), timeout=60)
    skip = s.home / ".simpleterm" / "relay-skip" / "log"
    wait_for(lambda: skip.exists() and "done none" in skip.read_text(), 20)
    s.settle("the release build's background send")
    s.check("release build: no test relay level, a session nobody chose or spoke to is silent",
            p.returncode == 0 and not ingests(s) and skip.exists() and "claude-code done none" in skip.read_text(),
            "%s %s" % (ingests(s), skip.read_text() if skip.exists() else "no skip log"))
    p = s.proc_run([str(rel), "__test", "home", "claude"], env=env, cwd=str(s.tmp), timeout=60, stdin=subprocess.DEVNULL)
    s.check("release build: no test mode", p.returncode == 2 and p.stdout == b"", "%s %r" % (p.returncode, p.stdout))


def t_command_ended(s):
    """The agent ends a waiting hook: it ends the shell it started, and the program behind it hears nothing of that
    itself. Its wait ends all the same, the devices are told (gone), and a decision that comes later is not applied."""
    perm = {"claude": v2_perm(session="ended"), "codex": json.dumps({"session_id": "ended-cx", "turn_id": "t1", "cwd": "/w/api", "hook_event_name": "PermissionRequest",
            "tool_name": "Bash", "tool_input": {"command": "npm test"}, "permission_mode": "default"})}
    for a, ev, c, w, kinds in registered():
        if a not in perm or ev != "PermissionRequest" or " signal" in c:
            continue
        for name, argv in [x for k in kinds[:None if IS_WIN else 1] for x in shell_lines(k)]:
            s.setup([(LINK_A, {"decision": "allow", "after": 6})], conf={"claude_wait": 60, "codex_wait": 60})
            p = s.popen(argv(w if IS_WIN else c), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=s.env(), cwd=str(s.tmp))
            p.stdin.write(perm[a].encode())
            p.stdin.close()
            p.stdin = None
            # (Windows PowerShell can take long to start on a loaded machine: the wait ends once the hook asks.)
            wait_for(lambda: s.records("/v1/decision"), 120)
            p.terminate()
            t0 = time.time()
            end = wait_for(lambda: ingests(s, "resolved"), 15)
            res = ((end or [{}])[0].get("plain_json") or {}).get("res") or {}
            s.check("command ended: %s in %s -> the devices hear it (gone)" % (a, name), res.get("out") == "gone" and "applied" not in (end or [{}])[0].get("body", {"applied": 1}),
                    "%s after %.1f s; %s" % (res, time.time() - t0, s.log_text()[-300:]))
            s.settle("the hook's end")
            out = p.communicate(timeout=30)[0]
            s.check("command ended: %s in %s -> nothing printed, one end" % (a, name), out == b"" and len(ingests(s, "resolved")) == 1, str(len(ingests(s, "resolved"))))


def t_cli(s):
    """version, help, misuse and the ask stub: their output and exit codes."""
    s.setup([])
    v = engine_version()
    s.check("cli version", s.cli("version")[:2] == (0, "simpleterm-hook %s\n" % v), str(s.cli("version")))
    s.check("cli version --json: the version and the caps of the admin commands",
            json.loads(s.cli("version", "--json")[1]) == {"v": 1, "version": v,
                                                           "caps": ["admin-v1", "state", "agents", "link", "conf", "alerts"]})
    s.check("cli help", s.cli("help")[0] == 0 and "usage vendor" in s.cli("help")[1])
    for a in ((), ("bogus",), ("usage",), ("usage", "ask"), ("usage", "ask", "--agent", "copilot"), ("usage", "read", "--agent", "x"),
              ("status", "--x"), ("remove", "now"), ("setup", "--x"), ("scan",), ("self-update", "--check", "--rollback"), ("image",), ("image", "bogus"), ("image", "preview", "--max", "x"),
              ("image", "preview", "--max", "9"), ("image", "preview", "a.png", "b.png"), ("image", "preview", "--json"),
              ("state", "--x"), ("setup", "now"), ("link",), ("link", "get"), ("link", "put", "v=1"), ("conf",), ("conf", "get"),
              ("alerts", "set", "x"), ("reinstall", "set")):
        s.check("cli misuse %s: 2, nothing on stdout" % " ".join(a), s.cli(*a)[:2] == (2, ""), str(s.cli(*a))[:200])
    rc, out, err = s.cli("ask", "Deploy?")
    s.check("cli ask: nobody can answer here (no link, no terminal): 4 at once, never a yes",
            rc == 4 and out == "" and "nobody can answer" in err, "%s %r %r" % (rc, out, err))
    # A hook ends with 0 whatever it gets.
    for a in (("hook",), ("hook", "bogus"), ("hook", "claude", "bogus"), ("hook", "agy", "bogus")):
        p = s.proc_run([str(BIN)] + list(a), input=b"\xff{not json", env=s.env(), cwd=str(s.tmp), timeout=30)
        s.check("cli %s with bad input: 0" % " ".join(a), p.returncode == 0, "%s %r" % (p.returncode, p.stderr[-300:]))



def t_admin(s):
    """The admin commands for the app (README.md, "Admin commands"): one JSON object on standard input, one on standard
    output, so that the app reads and changes ~/.simpleterm over one SSH exec channel, without SFTP. A link's secret
    goes on standard input only, and no answer holds it; the hooks read what these commands wrote."""
    s.setup([(LINK_A, {})])
    for d in AGENT_DIRS:
        shutil.rmtree(s.home / d, ignore_errors=True)
    st = s.home / ".simpleterm"
    conf = (st / "links" / (LINK_A["id"] + ".conf")).read_text()
    shutil.rmtree(st, ignore_errors=True)

    def admin(*args, body=None, raw=None):
        data = raw if raw is not None else (None if body is None else json.dumps(body).encode())
        p = s.proc_run([str(BIN)] + list(args), input=data, env=s.env(), cwd=str(s.tmp), timeout=60,
                       **({} if data is not None else {"stdin": subprocess.DEVNULL}))
        out = p.stdout.decode("utf-8", "replace")
        try:
            return p.returncode, json.loads(out), out
        except ValueError:
            return p.returncode, None, out

    def secretless(text):
        return all(k not in text for k in (LINK_A["secret"], LINK_A["enc"], LINK_A["mac"], LINK_A["label"]))

    rc, a, out = admin("state")
    s.check("admin: state before setup", rc == 0 and a["v"] == 1 and a["ok"] is True and a["dir"] is False and a["links"] == []
            and "state" in a["caps"] and "group" not in a and a["setup"] == {} and a["agents"] == [], out[:400])
    rc, a, out = admin("setup", "--if-on", "--json")
    s.check("admin: setup --if-on where nobody was asked makes no file and no folder", rc == 0 and a["ok"] is True and "on" not in a and not st.exists(), out[:400])
    rc, a, out = admin("setup", "--json")
    s.check("admin: setup makes the folder and session-alerts, and remembers that SimpleTerm is on here",
            rc == 0 and a == {"v": 1, "ok": True, "version": engine_version(), "on": True, "agents": []}
            and sorted(f.name for f in st.iterdir()) == ["run", "session-alerts", "setup.json"] and (st / "session-alerts").read_text() == "v=1\n", out[:400])
    if not IS_WIN:
        s.check("admin: setup's modes", (st.stat().st_mode & 0o777, (st / "session-alerts").stat().st_mode & 0o777) == (0o700, 0o600))
    rc, a, out = admin("link", "put", body={"v": 1, "linkId": LINK_A["id"], "conf": conf})
    p = st / "links" / (LINK_A["id"] + ".conf")
    s.check("admin: link put writes the link file from standard input", rc == 0 and a["ok"] is True and p.read_text() == conf, out[:300])
    s.check("admin: link put's answer holds no secret", secretless(out), out[:300])
    if not IS_WIN:
        s.check("admin: the link file is 600 in a folder of 700",
                (p.stat().st_mode & 0o777, (st / "links").stat().st_mode & 0o777) == (0o600, 0o700))
    rc, out, err = s.cli("notify", "--strict", "Built", "the hook reads the link file link put wrote")
    s.check("admin: a notify goes through the link file link put wrote", rc == 0, "%s %r" % (rc, err[-300:]))
    for name, body, code in (("a path for an id", {"linkId": "../../.ssh/" + LINK_A["id"][:21], "conf": conf}, "invalid-linkId"),
                             ("another link's file", {"linkId": LINK_B["id"], "conf": conf}, "invalid-conf")):
        rc, a, out = admin("link", "put", body=body)
        s.check("admin: link put: %s" % name, rc == 1 and a["ok"] is False and a["error"] == code and secretless(out), out[:300])
    rc, a, out = admin("link", "put", raw=b"not json")
    s.check("admin: link put of no JSON", rc == 1 and a["error"] == "bad-json", out[:200])
    rc, a, out = admin("link", "set", body={"linkId": LINK_A["id"], "tunnelRouting": True})
    s.check("admin: link set adds tunnel_routing=1", rc == 0 and a["changed"] is True and p.read_text() == conf + "tunnel_routing=1\n", out[:300])
    (st / "agent-hook.conf").write_bytes(b"claude_wait = 30 # half\r\n# \xc7\xd1\xb1\xdb \xbc\xb3\xc1\xa4\r\nfoo=bar\r\nusage=0\r\n")
    rc, a, out = admin("conf", "set", body={"v": 1, "set": {"claude_wait": "60", "usage": None, "usage_ask": "off"}})
    raw = b"# half\r\nclaude_wait=60\n# \xc7\xd1\xb1\xdb \xbc\xb3\xc1\xa4\r\nfoo=bar\r\nusage_ask=off\n"
    s.check("admin: conf set changes the keys' lines and keeps every other byte (a CP949 comment, CRLF, a key it does not know)",
            rc == 0 and a["changed"] is True and (st / "agent-hook.conf").read_bytes() == raw and a["settings"]["claude_wait"] == 60
            and a["settings"]["usage_ask"] is False and a["values"] == {"claude_wait": "60", "usage_ask": "off"}, out[:400])
    for name, body, code in (("the bytes of the file", {"data": "", "expect": ""}, "bad-request"),
                             ("a key it does not know", {"set": {"foo": "1"}}, "invalid-key"),
                             ("poll_wait, no key since 0.19.0", {"set": {"poll_wait": "25"}}, "invalid-key"),
                             ("a value the app does not write", {"set": {"claude_wait": "0060"}}, "invalid-value")):
        rc, a, out = admin("conf", "set", body=body)
        s.check("admin: conf set: %s: refused, nothing written" % name,
                rc == 1 and a["error"] == code and (st / "agent-hook.conf").read_bytes() == raw, out[:300])
    rc, a, out = admin("alerts", "set", body={"agents": ["codex"], "set": [{"agent": "codex", "sid": "s1", "marker": "tab 3", "level": "none", "at": 1793232000}]})
    s.check("admin: alerts set", rc == 0 and (st / "session-alerts").read_text() == "v=1\nagent\tcodex\tv=1\ncodex\ts1\ttab 3\tnone\t1793232000\n", out[:300])
    rc, a, out = admin("alerts", "set", body={"set": [{"agent": "codex", "sid": "s2", "marker": "tab 4", "level": "all", "at": 1793232001, "chosen": 1793231000}]})
    s.check("admin: alerts set with when it was picked", rc == 0 and a["bells"] == ["codex s2 all 1793231000 0 -"] and (st / "session-alerts").read_text() == "v=1\nagent\tcodex\tv=1\ncodex\ts1\ttab 3\tnone\t1793232000\n"
            "codex\ts2\ttab 4\tall\t1793232001\t1793231000\n", out[:300])
    rc, a, out = admin("alerts", "set", body={"set": [{"agent": "codex", "sid": "s2", "marker": "tab 4", "level": "all", "chosen": 1793231000000}]})
    s.check("admin: alerts set with a time in milliseconds: refused", rc == 1 and a["error"] == "invalid-chosen", out[:300])
    (st / "session-alerts").write_text("v=1\nagent\tcodex\tv=1\ncodex\ts1\ttab 3\tnone\t1793232000\n")
    rc, a, out = admin("alerts", "set", body={"set": [{"agent": "codex", "sid": "s1", "marker": "tab 3", "level": "default"}]})
    s.check("admin: alerts set default takes the session's line away", rc == 0 and a["changed"] is True
            and (st / "session-alerts").read_text() == "v=1\nagent\tcodex\tv=1\n", out[:300])
    rc, a, out = admin("alerts", "set", body={"default": "none"})
    s.check("admin: alerts set takes no default: no device has a level", rc == 1 and a["error"] == "bad-request", out[:300])
    rc, a, out = admin("state", "--json")
    ls = {x["id"]: x for x in (a or {}).get("links", [])}
    s.check("admin: state reads it all back, no secret, no label",
            rc == 0 and secretless(out) and ls.get(LINK_A["id"], {}).get("state") == "ok" and "fmt" not in ls[LINK_A["id"]]
            and ls[LINK_A["id"]].get("tunnelRouting") is True and "alerts" not in ls[LINK_A["id"]] and base64.b64decode(a["conf"]["data"]) == raw
            and a["values"] == {"claude_wait": "60", "usage_ask": "off"}
            and "sha256" not in a["conf"] and a["alerts"]["exists"] is True and "alertsDefault" not in a
            and a["setup"] == {"on": True} and "poll_wait" not in a["settings"], out[:600])
    # What the user picks or writes in the app the relay hears at once, and what ended by itself as the app connects (if/relay-seats#told).
    told = lambda: [r["body"]["seats"] for r in s.records("/v1/seats")]
    s.run("codex", json.dumps({"session_id": "adm1", "cwd": "/w", "hook_event_name": "SessionStart", "source": "startup"}), {"SIMPLETERM_HOOK_TEST": "1"})
    admin("alerts", "set", body={"wrote": [{"agent": "codex", "sid": "adm1", "marker": "-"}]})
    wait_for(lambda: len(told()) >= 1, 15)
    s.settle("the first word")
    admin("alerts", "set", body={"set": [{"agent": "codex", "sid": "adm1", "marker": "-", "level": "all", "chosen": 1793231000}]})
    wait_for(lambda: len(told()) >= 2, 15)
    s.settle("the pick")
    admin("state")
    s.settle("nothing new")
    for f in (st / "run").glob("live.codex.*"):
        f.unlink()
    admin("state")
    wait_for(lambda: len(told()) >= 3, 15)
    s.settle("it is gone")
    got = [[x["chosen"] for x in t] for t in told()]
    s.check("admin: the relay hears of a session written to in the app, of a pick, and of one that is gone", got == [[0], [1793231000], []], str(told())[:500])
    rc, a, out = admin("link", "rm", body={"linkIds": [LINK_A["id"], LINK_B["id"]]})
    s.check("admin: link rm", rc == 0 and a["removed"] == [LINK_A["id"]] and a["absent"] == [LINK_B["id"]] and not p.exists(), out[:300])


def png_bytes(w, h):
    """A w×h PNG, opaque grey, by zlib alone."""
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data) & 0xFFFFFFFF)
    rows = b"".join(b"\x00" + bytes([128, 128, 128]) * w for _ in range(h))
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0)) + chunk(b"IDAT", zlib.compress(rows))
            + chunk(b"IEND", b""))


def t_image_preview(s):
    """image preview: the files named on standard input (never in an argument, so names a shell would read go as
    they are, on Windows too) each get a picture or a word, in order; nothing is written."""
    s.setup([])
    d = s.tmp / "pics"
    names = ["plain.png", "it's $HOME %PATH% `x` ; & (1).png", "한글 사진.png"]
    for n in names:
        (d / n).parent.mkdir(parents=True, exist_ok=True)
        (d / n).write_bytes(png_bytes(1200, 600))
    (s.home / "pics").mkdir(parents=True, exist_ok=True)
    (s.home / "pics" / "mine.png").write_bytes(png_bytes(40, 20))
    (d / "notes.txt").write_bytes(b"not a picture")
    reqs = ["512 0 0 %s" % (d / n) for n in names] + ["0 0 0 ~/pics/mine.png", "0 0 0 %s" % (d / "notes.txt"), "0 0 0 %s" % (d / "gone.png")]
    files = lambda: sorted(str(p) for root in (s.home, s.tmp) for p in root.rglob("*"))
    before = files()
    p = s.proc_run([str(BIN), "image", "preview", "--max", "1600"], input=("\n".join(reqs) + "\n").encode("utf-8"), env=s.env(),
                   cwd=str(s.tmp), timeout=60)
    out, words, pics = p.stdout, [], []
    head, _, out = out.partition(b"\n")
    for _ in reqs:
        line, _, out = out.partition(b"\n")
        f = line.decode().split(" ")
        words.append(f[1] if len(f) > 1 else line)
        if f[1:2] == ["ok"]:
            n = int(f[3])
            pics.append((f, out[:n]))
            out = out[n:]
    s.check("image preview: a header, a line for every request in order, the end",
            p.returncode == 0 and head == b"stp1 6" and words == ["ok", "ok", "ok", "ok", "format", "missing"] and out == b"stp1 end\n",
            "%s %r %s %r" % (p.returncode, head, words, out[:200]))
    s.check("image preview: JPEG pictures 512 wide of the 1200×600 files, the small one as it is",
            [(f[2], f[4], f[5], f[6], f[7]) for f, _ in pics] == [("jpeg", "512", "256", "1200", "600")] * 3 + [("jpeg", "40", "20", "40", "20")]
            and all(b[:3] == b"\xff\xd8\xff" for _, b in pics), str([f for f, _ in pics]))
    s.check("image preview: no file written", files() == before)
    one = s.proc_run([str(BIN), "image", "preview", "--max", "64", str(d / names[1])], env=s.env(), cwd=str(s.tmp), timeout=60,
                     stdin=subprocess.DEVNULL)
    s.check("image preview of one file: the picture on standard output", one.returncode == 0 and one.stdout[:3] == b"\xff\xd8\xff",
            "%s %r %r" % (one.returncode, one.stdout[:8], one.stderr[-200:]))
    rc, out, err = s.cli("image", "preview", str(d / "notes.txt"))
    s.check("image preview of one file that is no picture: 1, why on standard error", rc == 1 and out == "" and "format" in err, "%s %r" % (rc, err))


def t_watch(s):
    """watch: a repository's changes as lines (SimpleTerm if/git-watch), with git as it is installed. It ends with its
    input, and without a word of the app; it writes nothing into the repository."""
    s.setup([])
    git = shutil.which("git")
    if not git:
        s.check("watch: git is installed", False)
        return
    env = s.env({"PATH": os.pathsep.join([str(s.bin), os.path.dirname(git), os.environ.get("PATH", "")]), "GIT_CONFIG_NOSYSTEM": "1",
                 "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.invalid", "GIT_COMMITTER_NAME": "t",
                 "GIT_COMMITTER_EMAIL": "t@example.invalid"})
    repo = s.tmp / "나무 it's a repo"
    repo.mkdir(parents=True)

    def g(*a):
        p = s.proc_run([git, "-C", str(repo)] + list(a), env=env, cwd=str(s.tmp), stdin=subprocess.DEVNULL)
        return p.stdout.decode("utf-8", "replace").strip()
    g("init", "-q")
    (repo / ".gitignore").write_bytes(b"build/\n")
    (repo / "a.txt").write_bytes(b"1\n")
    g("add", "-A")
    g("commit", "-qm", "one")
    root = g("rev-parse", "--show-toplevel")

    def begin(first, extra=None):
        p = s.popen([str(BIN), "watch"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                    env=dict(env, **(extra or {})), cwd=str(s.tmp))
        lines = queue.Queue()

        def read():
            for l in iter(p.stdout.readline, b""):
                lines.put(json.loads(l.decode("utf-8")))
            lines.put(None)
        threading.Thread(target=read, daemon=True).start()
        p.stdin.write(first)
        p.stdin.flush()

        def said(wait=20):
            try:
                return lines.get(timeout=wait)
            except queue.Empty:
                return "nothing"
        return p, said
    ask = ("\n\n" + json.dumps({"v": 1, "root": root}, ensure_ascii=False) + "\n").encode("utf-8")
    files = lambda: sorted(str(p) for p in repo.rglob("*"))
    before = files()
    p, said = begin(ask)
    ready = said()
    s.check("watch: ready, and it hears all here", ready == {"v": 1, "type": "ready", "hears": "all"}, str(ready))
    s.check("watch: nothing written into the repository", files() == before)
    (repo / "build").mkdir()
    (repo / "build" / "x").write_bytes(b"1")
    quiet = said(1.5)
    s.check("watch: nothing said of an ignored folder", quiet == "nothing", str(quiet))
    (repo / "a.txt").write_bytes(b"2\n")
    got = said()
    s.check("watch: an edit is told", got == {"v": 1, "type": "changed"}, str(got))
    g("commit", "-qam", "two")
    quiet = said(1.5)
    s.check("watch: told once until the app looks", quiet == "nothing", str(quiet))
    p.stdin.write(b'{"v":1}\n')
    p.stdin.flush()
    got = said()
    s.check("watch: the look sees what was heard and not told", got == {"v": 1, "type": "seen"}, str(got))
    p.stdin.close()
    p.stdin = None
    try:
        rc = p.wait(10)
    except subprocess.TimeoutExpired:
        rc = "still there"
    s.check("watch: it ends when its input does", rc == 0, str(rc))
    p, said = begin(ask, {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_WATCH_LEASE": "2"})
    said()
    got = said()
    try:
        rc = p.wait(10)
    except subprocess.TimeoutExpired:
        rc = "still there"
    s.check("watch: without a word of the app it ends by itself, its input still open",
            got == {"v": 1, "type": "end", "why": "lease"} and rc != "still there", "%s %s" % (got, rc))
    for what, first, why in (("a request it does not know", b'{"v":2,"root":"/"}\n', "request"),
                             ("a folder that is no repository", ("%s\n" % json.dumps({"v": 1, "root": str(s.tmp)})).encode(), "repository")):
        p, said = begin(first)
        got = said()
        s.check("watch: %s: why, and the end" % what, got == {"v": 1, "type": "end", "why": why} and p.wait(10) != 0, str(got))
    s.check("watch: an argument is misuse", s.cli("watch", root)[:2] == (2, ""))


def t_usage_read(s):
    """usage read: the cache with what the agents' files say by now and the open sessions; under 4 KB; it starts the
    24 hours in which a turn's end may ask without a connected app."""
    s.setup([])
    st, run = s.home / ".simpleterm", s.home / ".simpleterm" / "run"
    active = run / "usage.active"
    read = lambda *a, **k: json.loads(s.cli("usage", "read", "--json", *a, **k)[1])
    unlink_q(active)
    for d in (".claude", ".codex", ".copilot", ".grok"):
        shutil.rmtree(s.home / d, ignore_errors=True)
    s.check("usage read: nothing known", read() == {"v": 1, "accounts": [], "sessions": []})
    s.check("usage read: touches usage.active", active.exists())
    # A Codex rollout and a session record of each kind.
    now = int(time.time())
    iso = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime(now - 60))
    day = s.home / ".codex" / "sessions" / "2026" / "12" / "09"
    ro = write(day / "rollout-2026-12-09T00-00-00-x.jsonl", re.sub(r'"resets_at": ?\d+', '"resets_at":%d' % (now + 9000), codex_token_line(ts=iso)) + "\n")
    tr = write(s.home / ".claude" / "projects" / "p" / "cc-open.jsonl", claude_line() + "\n")
    write(s.home / "grok2" / "sessions" / "w" / "gk-open" / "usage.json",
          json.dumps({"session": {"inputTokens": 34380, "outputTokens": 93, "costUsdTicks": 303420000}}))

    def rec(app, sid, age=0, ended=False, **kw):
        f = st / "sessions" / app / (sid + ".json")
        write(f, json.dumps(dict({"v": 1, "app": app, "sid": sid, "last_prompt": "my private prompt"}, **kw), separators=(",", ":")) + "\n")
        os.utime(f, (now - age, now - age))
        if ended:
            write(st / "sessions" / app / (sid + ".ended"), "")
    rec("codex", "cx-open", age=20, tpath=str(ro))
    rec("claude-code", "cc-open", age=10, tpath=str(tr))
    rec("claude-code", "cc-ended", tpath=str(tr), ended=True)
    rec("claude-code", "cc-old", age=90000, tpath=str(tr))
    rec("claude-code", "cc-gone", tpath=str(s.tmp / "no-such-file"))
    rec("grok-build", "gk-open", age=30, cfg={"var": "GROK_HOME", "path": str(s.home / "grok2")})
    r = read()
    ses = {x["sid"]: x for x in r["sessions"]}
    s.check("usage read: the open sessions, the newest first", [x["sid"] for x in r["sessions"]] == ["cc-open", "cx-open", "gk-open"], str(r["sessions"])[:400])
    s.check("usage read: Claude Code's context", ses.get("cc-open") == {"agent": "claude", "sid": "cc-open", "ctx": {"used": 5310, "win": 1000000, "src": "transcript", "est": True}},
            str(ses.get("cc-open")))
    s.check("usage read: Codex's context", ses.get("cx-open") == {"agent": "codex", "sid": "cx-open", "ctx": {"used": 15159, "win": 258400, "baseline": 12000, "src": "rollout"}},
            str(ses.get("cx-open")))
    s.check("usage read: Grok Build's cost and its folder", ses.get("gk-open") == {"agent": "grok", "sid": "gk-open", "cost": {"usd": 0.030342, "tok_in": 34380, "tok_out": 93,
            "scope": "session"}, "cfg": {"var": "GROK_HOME", "path": str(s.home / "grok2")}}, str(ses.get("gk-open")))
    acc = {x["agent"]: x for x in r["accounts"]}
    cx = acc.get("codex") or {}
    s.check("usage read: the limits of the newest Codex rollout", cx.get("src") == "file" and cx.get("at") == now - 60 and cx.get("v") == 1 and cx.get("err", 0) is None
            and [x["id"] for x in cx.get("lims", [])] == ["codex.primary", "codex.secondary"]
            and cx.get("cfgHash") == hashlib.sha256(str(s.home / ".codex").encode()).hexdigest()[:16], str(cx)[:400])
    f = run / "usage-cache" / ("codex.%s.json" % cx.get("cfgHash"))
    s.check("usage cache: one file per account", f.exists() and not list(f.parent.glob("*.lk")), str(list(f.parent.iterdir()) if f.parent.exists() else None))
    if not IS_WIN:
        s.check("usage cache: folder 0700, file 0600", (f.parent.stat().st_mode & 0o777, f.stat().st_mode & 0o777) == (0o700, 0o600), oct(f.stat().st_mode))
    s.check("usage read --agent", [x["agent"] for x in read("--agent", "codex")["accounts"] + read("--agent", "codex")["sessions"]] == ["codex", "codex"])
    for k in range(80):
        rec("codex", "cx-many-%02d-%s" % (k, "x" * 40), age=100 + k, tpath=str(ro))
    out = s.cli("usage", "read", "--json")[1]
    s.check("usage read: under 4 KB, the accounts and the newest sessions stay", len(out.encode()) <= 4096 and json.loads(out)["accounts"]
            and [x["sid"] for x in json.loads(out)["sessions"]][:3] == ["cc-open", "cx-open", "gk-open"] and len(json.loads(out)["sessions"]) > 5, str(len(out)))
    s.check("usage read: no text of a session", "private" not in out)
    s.check("usage read as text", "codex" in s.cli("usage", "read")[1] and s.cli("usage", "read")[0] == 0)
    write(st / "agent-hook.conf", "usage=0\n")
    s.check("usage read: usage=0", read() == {"v": 1, "accounts": [], "sessions": []}, str(read())[:300])


def t_usage_active(s):
    """SimpleTerm if/usage-cache#active: within 24 hours of the last look at this host's usage a turn's end asks without a
    connected app, and the answer waits in the cache (no event); 5 minutes between asks as before."""
    run = s.home / ".simpleterm" / "run"
    sess = {"total_cost_usd": 0, "total_api_duration_ms": 0, "total_duration_ms": 0, "total_lines_added": 0, "total_lines_removed": 0, "model_usage": {}}
    reset = time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime(time.time() + 86400))
    ok = {"type": "control_response", "response": {"subtype": "success", "request_id": "1", "response": {"session": sess,
          "subscription_type": "max", "rate_limits_available": True, "account": {"email": "me@example.com"}, "rate_limits": {
              "five_hour": {"utilization": 0, "resets_at": None}, "seven_day": {"utilization": 12.5, "resets_at": reset}}}}}
    fake = s.bin / "claude"
    stop = cc_event("ua1", "Stop", stop_hook_active=False, last_assistant_message="Done.", background_tasks=[], session_crons=[])
    asks = lambda: int((s.tmp / "asks").read_text()) if (s.tmp / "asks").exists() else 0

    def setup(age):
        s.setup([(LINK_A, {"push": "disabled"})])
        for f in ("asks", "ask.env", "reply", "reply2", "delay", "version", "linger", "stubborn"):
            unlink_q(s.tmp / f)
        for f in list(run.glob("ask.*")) + list(run.glob("usage-cache/*")) + [run / "usage.active"]:
            unlink_q(f)
        run.mkdir(parents=True, exist_ok=True)
        (s.tmp / "reply").write_text(json.dumps(ok, separators=(",", ":")) + "\n")
        fake.write_text(FAKE_ASKER)
        fake.chmod(0o755)
        write(run / "ver.claude", "%s\n2.1.316\n" % fake)
        if age is not None:
            write(run / "usage.active", "")
            os.utime(run / "usage.active", (time.time() - age, time.time() - age))
    try:
        for name, age, want in (("never looked at", None, 0), ("looked at 25 hours ago", 90000, 0), ("looked at 23 hours ago", 82800, 1)):
            setup(age)
            s.run("claude", stop, {"SIMPLETERM": "1"})
            s.settle("the ask, if any")
            s.check("usage active: %s -> %s" % (name, "asked" if want else "not asked"), asks() == want, str(asks()))
        # Nor does it need a link file (the app takes its tunnel's with it) or a SimpleTerm session.
        for name, age, want in (("not looked at", None, 0), ("looked at an hour ago", 3600, 1)):
            setup(age)
            shutil.rmtree(s.home / ".simpleterm" / "links")
            rc, out, err, el = s.run("claude", stop)
            s.settle("the ask, if any")
            s.check("usage active: no link, no SimpleTerm session, %s -> %s, prints nothing" % (name, "asked" if want else "not asked"), asks() == want and out == "", "%d %r" % (asks(), out))
        files = list(run.glob("usage-cache/claude.*.json"))
        e = json.loads(files[0].read_text()) if files else {}
        s.check("usage active: the answer is in the cache", e.get("v") == 1 and e.get("src") == "ask" and abs(e.get("at", 0) - time.time()) < 60 and e.get("plan") == "max"
                and e.get("err", 0) is None and e.get("agentVersion") == "2.1.316" and [(x["id"], x["pct"], x["win_min"], "resets_at" in x) for x in e.get("lims", [])]
                == [("five_hour", 0, 300, False), ("seven_day", 12.5, 10080, True)], str(e)[:500])
        s.check("usage active: no address in the cache", files and "example.com" not in files[0].read_text())
        s.check("usage active: no usage event without a tunnel", not ingests(s, "usage"))
        r = json.loads(s.cli("usage", "read", "--json", "--agent", "claude")[1])
        s.check("usage active: usage read gives it", [x["id"] for x in (r["accounts"] or [{"lims": []}])[0]["lims"]] == ["five_hour", "seven_day"], str(r)[:300])
        t = json.loads(s.cli("usage", "ask", "--agent", "claude", "--json")[1])
        s.check("usage ask: within the 5 minutes not asked again", t["asked"] is False and t["err"] == "recent" and 200 < t["retry"] <= 300 and t["entry"]["plan"] == "max"
                and asks() == 1, str(t)[:300])
        for f in run.glob("ask.claude.*"):
            f.unlink()
        t = json.loads(s.cli("usage", "ask", "--agent", "claude", "--json")[1])
        s.check("usage ask: asks now", t["asked"] is True and t["err"] is None and t["v"] == 1 and t["agent"] == "claude" and len(t["cfgHash"]) == 16 and asks() == 2, str(t)[:300])
        write(s.home / ".simpleterm" / "agent-hook.conf", "usage_ask=off\n")
        t = json.loads(s.cli("usage", "ask", "--agent", "claude", "--json")[1])
        s.check("usage ask: usage_ask=off", (t["asked"], t["err"]) == (False, "off") and asks() == 2, str(t)[:200])
    finally:
        unlink_q(fake)


def t_usage_vendor(s):
    """usage vendor with a stand-in for the vendor's address: the login of the agent's file goes there and nowhere else;
    a fresh value is not asked for again, Retry-After is kept, a refused login is not sent twice."""
    import http.server
    got, plan = [], []

    class V(http.server.BaseHTTPRequestHandler):
        def log_message(self, *a):
            pass

        def do_GET(self):
            got.append({k.lower(): v for k, v in self.headers.items()})
            code, body, head = plan[0]
            self.send_response(code)
            for k, v in head.items():
                self.send_header(k, v)
            b = json.dumps(body).encode()
            self.send_header("Content-Length", str(len(b)))
            self.end_headers()
            self.wfile.write(b)
    srv = LocalServer(("127.0.0.1", 0), V)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    env = {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_VENDOR_URL": "http://127.0.0.1:%d/u" % srv.server_port}
    run = s.home / ".simpleterm" / "run"
    auth = s.home / ".codex" / "auth.json"
    now = int(time.time())
    ok = {"email": "me@example.com", "account_id": "acc-1", "plan_type": "plus", "rate_limit": {
        "primary_window": {"used_percent": 41, "limit_window_seconds": 18000, "reset_at": now + 900},
        "secondary_window": {"used_percent": 7.5, "limit_window_seconds": 604800, "reset_at": now + 90000}}}

    def ask(code=200, body=None, head=None, login=True, keep=False):
        plan[:] = [(code, body or ok, head or {})]
        if not keep:
            s.setup([])
            for f in list(run.glob("vendor.*")) + list(run.glob("usage-cache/*")):
                unlink_q(f)
        if login:
            write(auth, json.dumps({"tokens": {"access_token": cli_jwt(now + 7200), "account_id": "acc-1"}}))
        n = len(got)
        rc, out, err = s.cli("usage", "vendor", "--agent", "codex", "--json", env=env)
        return json.loads(out), len(got) - n, out + err
    try:
        t, n, out = ask()
        s.check("usage vendor: the windows, src vendor", (t["asked"], t["err"], n) == (True, None, 1) and t["entry"]["src"] == "vendor" and t["entry"]["plan"] == "plus"
                and [(x["id"], x["pct"], x["win_min"]) for x in t["entry"]["lims"]] == [("codex.primary", 41, 300), ("codex.secondary", 7.5, 10080)], str(t)[:400])
        s.check("usage vendor: the login goes to the vendor", got[-1].get("authorization") == "Bearer " + cli_jwt(now + 7200) and got[-1].get("chatgpt-account-id") == "acc-1", str(sorted(got[-1])))
        kept = "".join(f.read_text(errors="replace") for f in (s.home / ".simpleterm").rglob("*") if f.is_file() and "bin" not in f.parts[-2:])
        s.check("usage vendor: no login, address or account id in the answer, the cache, the log", not [x for x in (cli_jwt(now + 7200), CLI_SECRET, "example.com", "acc-1")
                if x in out or x in kept], "")
        t, n, _ = ask(keep=True)
        s.check("usage vendor: a value of this minute is not asked for again", (t["asked"], t["err"], n) == (False, None, 0) and t["entry"]["lims"], str(t)[:200])
        t, n, _ = ask(429, {}, {"Retry-After": "1200"})
        s.check("usage vendor: 429", (t["err"], t["retry"], n) == ("http_429", 1200, 1), str(t)[:200])
        t, n, _ = ask(keep=True)
        s.check("usage vendor: not before Retry-After", (t["asked"], t["err"], n) == (False, "recent", 0) and 1100 < t["retry"] <= 1200, str(t)[:200])
        t, n, _ = ask(401, {})
        s.check("usage vendor: 401, no entry without values", (t["err"], n, t["entry"]) == ("http_401", 1, None), str(t)[:200])
        for f in run.glob("vendor.*"):
            f.write_text("0 " + f.read_text().split()[1] + "\n")
        t, n, _ = ask(keep=True)
        s.check("usage vendor: a refused login is not sent again", (t["err"], n) == ("http_401", 0), "%s %d" % (str(t)[:200], n))
        t, n, _ = ask(302, {}, {"Location": "http://127.0.0.1:%d/other" % srv.server_port})
        s.check("usage vendor: no redirect is followed", (t["err"], n) == ("http_3xx", 1), "%s %d" % (str(t)[:200], n))
        unlink_q(auth)
        t, n, _ = ask(login=False)
        s.check("usage vendor: no login, nothing asked", (t["err"], n, t["asked"]) == ("no_login", 0, False), str(t)[:200])
        write(auth, json.dumps({"tokens": {"access_token": cli_jwt(now - 5), "account_id": "acc-1"}}))
        t, n, _ = ask(login=False)
        s.check("usage vendor: an expired login is not sent", (t["err"], n) == ("token_expired", 0), str(t)[:200])
    finally:
        unlink_q(auth)
        srv.shutdown()


AGENT_DIRS = (".claude", ".codex", ".copilot", ".grok", ".gemini", ".config")


def t_setup(s):
    """setup, status and remove: ours goes into the folder of each agent that is here and out again, with no file of the
    user's touched (internal/setup's tests have the rest, Codex among it: its own command puts ours there)."""
    s.setup([(LINK_A, {"push": "sent"})])
    for d in AGENT_DIRS:
        shutil.rmtree(s.home / d, ignore_errors=True)
    rc, out, err = s.cli("setup")
    s.check("setup: no agent here, in words", rc == 0 and "No coding agent was found here" in out, out + err)
    mine = {".claude/settings.json": '{"env":{"KEY":"%s"}}' % CLI_SECRET, ".grok/config.toml": "[cli]\n", ".grok/hooks/herdr.json": "{}",
            ".copilot/settings.json": "{}", ".gemini/antigravity-cli/x": "", ".config/opencode/opencode.json": "{}"}
    for p, text in mine.items():
        write(s.home / p, text)
    ours = {".claude/skills/simpleterm/hooks/hooks.json": "claude/hooks/hooks.json", ".claude/skills/simpleterm/.claude-plugin/plugin.json": "claude/.claude-plugin/plugin.json",
            ".grok/hooks/simpleterm.json": "grok/simpleterm.json", ".copilot/hooks/simpleterm.json": "copilot/simpleterm.json",
            ".gemini/config/plugins/simpleterm-antigravity/hooks.json": "antigravity/hooks.json", ".gemini/config/plugins/simpleterm-antigravity/plugin.json": "antigravity/plugin.json",
            ".config/opencode/plugins/simpleterm/index.js": "opencode/index.js", ".config/opencode/plugins/simpleterm/tui.js": "opencode/tui.js",
            ".config/opencode/plugins/simpleterm/package.json": "opencode/package.json"}
    files = lambda: {p.relative_to(s.home).as_posix() for d in AGENT_DIRS for p in (s.home / d).rglob("*") if p.is_file()}
    states = lambda out: {a["agent"]: a["state"] for a in json.loads(out)["agents"]}
    rc, out, err = s.cli("setup", "--json", "--if-on")
    s.check("setup --if-on: on since the first setup, so the agents that came get ours", rc == 0 and set(states(out).values()) == {"on"} and len(states(out)) == 5, out + err)
    s.check("setup: each file as it is built in, none beside", files() == set(mine) | set(ours) and all((s.home / p).read_bytes() == (ROOT / "plugins" / q).read_bytes() for p, q in ours.items()),
            str(files() ^ (set(mine) | set(ours))))
    rc, out, err = s.cli("status", "--json")
    s.check("status: on, nothing of the settings in it", rc == 0 and json.loads(out)["on"] is True and set(states(out).values()) == {"on"} and CLI_SECRET not in out, out + err)
    rc, out, err = s.cli("setup")
    s.check("setup: in words", rc == 0 and out.startswith("Connected with SimpleTerm: Claude Code, Antigravity CLI, Grok Build, OpenCode, Copilot CLI.\n"), out + err)
    (s.home / ".grok/hooks/simpleterm.json").unlink()
    (s.home / ".claude/skills/simpleterm/.claude-plugin/plugin.json").unlink()
    write(s.home / ".copilot/settings.json", '{"disableAllHooks":true}')
    rc, out, err = s.cli("doctor", "--json")
    c = {x["id"]: x for x in json.loads(out)["checks"]}
    s.check("doctor: an agent whose user turned all hooks off is told, and is no failure", c["agent.copilot-cli"]["state"] == "warn" and c["agent.copilot-cli"]["why"] == "turned_off", str(c)[:600])
    write(s.home / ".copilot/settings.json", mine[".copilot/settings.json"])
    s.check("doctor: an agent with a part of ours fails, one that its user took ours out of does not, each with what to do",
            [(c["agent." + a]["state"], c["agent." + a].get("why"), c["agent." + a].get("fix")) for a in ("claude-code", "grok-build")]
            == [("fail", "incomplete", "simpleterm-hook setup"), ("warn", "taken_out", "simpleterm-hook setup")] and c["agent.opencode"]["state"] == "ok", str(c)[:600])
    rc, out, err = s.cli("setup", "--if-on", "--json")
    s.check("setup --if-on: mends the one and leaves the other out", rc == 0 and states(out)["claude-code"] == "on" and states(out)["grok-build"] == "off"
            and files() == set(mine) | set(ours) - {".grok/hooks/simpleterm.json"}, out + err)
    rc, out, err = s.cli("setup")
    s.check("setup: puts it back", rc == 0 and files() == set(mine) | set(ours), out + err)
    turn = lambda sid: s.run("claude", json.dumps({"session_id": sid, "hook_event_name": "Stop", "cwd": "/x", "last_assistant_message": "ok"}), {"SIMPLETERM": "1"})[1]
    out = turn("open-1")
    s.check("on: a hook tells the terminal and the device", "simpleterm:state=done" in out and wait_for(lambda: ingests(s, "done"), 10), out)
    s.settle("setup")
    rc, out, err = s.cli("remove", "--json")
    s.check("remove: only ours goes", rc == 0 and json.loads(out)["on"] is False and set(states(out).values()) == {"missing"} and files() == set(mine)
            and all((s.home / p).read_text() == t for p, t in mine.items()), str(files() ^ set(mine)) + out)
    out = turn("open-2")
    s.settle("setup, off")
    s.check("remove: a hook that a session still has does nothing", out == "" and len(ingests(s, "done")) == 1, out + str(ingests(s, "done"))[:300])
    rc, out, err = s.cli("setup", "--if-on", "--json")
    s.check("setup --if-on: off here, so nothing comes back", rc == 0 and json.loads(out)["on"] is False and files() == set(mine), out)


def t_doctor(s):
    """doctor --json: whether the links answer, without a key or a text."""
    for d in AGENT_DIRS:
        shutil.rmtree(s.home / d, ignore_errors=True)
    # doctor: a link that answers, one that nobody answers, one that was revoked.
    s.setup([(LINK_A, {}), (LINK_B, {"revoked": True}), (LINK_T, {"kind": "tunnel", "relay_url": "http://127.0.0.1:9"})])
    rc, out, err = s.cli("doctor", "--json")
    d = json.loads(out)
    ls = {x["link"]: x for x in d["links"]}
    s.check("doctor: the state of every link", {k: v["state"] for k, v in ls.items()} == {LINK_A["id"][:8]: "ok", LINK_B["id"][:8]: "revoked", LINK_T["id"][:8]: "no_answer"}
            and ls[LINK_T["id"][:8]]["kind"] == "tunnel", str(ls)[:400])
    s.check("doctor: its fields", rc == 0 and d["v"] == 1 and d["version"] == engine_version() and isinstance(d["ok"], bool) and all(c["state"] in ("ok", "warn", "fail") for c in d["checks"])
            and {"os", "agents", "asks", "tab", "alerts", "conf"} <= set(d), str(d)[:500])
    s.check("doctor: no key", not [x for l in (LINK_A, LINK_B, LINK_T) for x in (l["secret"], l["enc"], l["mac"]) if x in out + s.cli("doctor")[1]])
    s.check("doctor: no test alert unasked", not ingests(s))
    s.cli("doctor", "--send-test")
    s.check("doctor --send-test: one alert", [r["body"]["ev"] for r in ingests(s)] == ["test"], str(ingests(s))[:300])
    # Its alert says where the doctor ran, as notify does (SimpleTerm if/event-v2#script): in a tmux pane, the relay gets the
    # pane, the tunnel its socket, the tab, dir and tms too.
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_A, {}), (LINK_T, {"kind": "tunnel", "relay_url": tctl.url})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T)}})
        rc, out, err = s.cli("doctor", "--send-test", env={"TMUX": "/tmp/tmux-1000/default,4242,0", "TMUX_PANE": "%7"})
        pr = ([r.get("plain_json") or {} for r in ingests(s, "test")] or [{}])[0]
        pt = ([r.get("plain_json") or {} for r in ingests(s, "test", tctl)] or [{}])[0]
        s.check("doctor --send-test: the relay's alert has cwd, fmt, pv and the pane, no field only a tunnel reads",
                pr.get("app") == "script" and pr.get("cwd") == s.tmp.name and pr.get("fmt") == 2 and pr.get("pv") == engine_version()
                and pr.get("mux") == "tmux" and pr.get("pane") == "%7" and not [k for k in ("dir", "msock", "tab", "tms", "title") if k in pr]
                and not [k for k in AGENT_FIELDS if k in pr], str(pr)[:500])
        s.check("doctor --send-test: the tunnel's alert has its socket, the tab, dir and tms",
                pt.get("cwd") == s.tmp.name and pt.get("mux") == "tmux" and pt.get("pane") == "%7" and pt.get("msock") == "/tmp/tmux-1000/default"
                and pt.get("tab") == {"st": "c", "why": "mux"} and same_dir(pt.get("dir"), s.tmp) and isinstance(pt.get("tms"), int)
                and list(pt)[-1] == "ts" and not [k for k in AGENT_FIELDS if k in pt], str(pt)[:500])
    finally:
        tun.terminate()
        tun.wait(5)
    # RHEL, AlmaLinux and Rocky Linux 10's tmux 3.3a-12 to 14 (rpm's stand-in): a warning, and what to do.
    if not IS_WIN:
        root = s.tmp / "el10"
        for nvr, warn in (("tmux-3.3a-14.el10.x86_64", True), ("tmux-3.3a-15.el10.x86_64", False), ("package tmux is not installed", False)):
            write(root / "rpm", "#!/bin/sh\necho '%s'\n" % nvr).chmod(0o755)
            rc, out, err = s.cli("doctor", "--json", env={"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_IDBIN": str(root)})
            c = [x for x in json.loads(out or "{}").get("checks", []) if x["id"] == "tmux"]
            if warn:
                s.check("doctor: %s is a warning, with the fix" % nvr, rc == 0 and len(c) == 1 and c[0]["state"] == "warn"
                        and c[0]["why"] == "el10_capture_pane_crash" and nvr in c[0]["fix"] and "3.3a-14.el10" in c[0]["fix"], str(c) + err[-200:])
                rc, out, err = s.cli("doctor", env={"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_IDBIN": str(root)})
                s.check("doctor: the warning in words", "warn  tmux: el10 capture pane crash - " + nvr in out, out[-600:])
            else:
                s.check("doctor: %s: no tmux warning" % nvr, rc == 0 and not c, str(c))
    for x in (".claude", ".codex", ".copilot"):
        shutil.rmtree(s.home / x, ignore_errors=True)


def t_opencode_sub(s):
    """OpenCode's child sessions are subagents of the session on the screen: SubagentStart and SubagentStop with its id, and
    no done of their own."""
    if not NODE or IS_WIN:
        return
    s.setup([(LINK_A, {"push": "disabled"})])
    hook, cap, got = oc_capture_hook(s)
    d = str(s.tmp)
    ev = lambda n, kind, sid: {"event": {"id": "evs_%d" % n, "type": "session.execution." + kind, "location": {"directory": d}, "data": {"sessionID": sid}}}
    node_plugin(s, "v2", {"directory": d, "wait": 5000, "env": {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_OC_HOOK": str(hook), "SIMPLETERM_OC_CAPTURE": str(cap)},
                          "sessions": {"ses_m": {"title": "Main"}, "ses_c": {"title": "Look around", "parentID": "ses_m", "agent": "explore"},
                                       "ses_g": {"title": "Deeper", "parentID": "ses_c"}},
                          "steps": [ev(1, "started", "ses_m"), ev(2, "started", "ses_c"), ev(3, "started", "ses_g"), {"sleep": 500}, ev(4, "interrupted", "ses_g"),
                                    ev(5, "succeeded", "ses_c"), {"sleep": 500}, ev(6, "succeeded", "ses_m")]})
    subs = [{k: i.get(k) for k in ("hook_event_name", "session_id", "agent_id", "agent_type", "agent_name", "parent_agent_id")} for _, i in got()
            if str(i.get("hook_event_name")).startswith("Subagent")]
    c = {"session_id": "ses_m", "agent_id": "ses_c", "agent_type": "explore", "agent_name": "Look around", "parent_agent_id": None}
    g = {"session_id": "ses_m", "agent_id": "ses_g", "agent_type": "subagent", "agent_name": "Deeper", "parent_agent_id": "ses_c"}
    key = lambda x: json.dumps(x, sort_keys=True)
    s.check("opencode subagents: start and end of each, under the main session", sorted(map(key, subs)) == sorted(map(key, [dict(x, hook_event_name=n)
            for x in (c, g) for n in ("SubagentStart", "SubagentStop")])), str(subs)[:800])
    s.check("opencode subagents: one prompt and one Stop, the main session's", [(i["hook_event_name"], i["session_id"]) for _, i in got()
            if i["hook_event_name"] in ("UserPromptSubmit", "Stop")] == [("UserPromptSubmit", "ses_m"), ("Stop", "ses_m")], str([i for _, i in got()])[:600])


def t_install(s):
    """scripts/install.sh and install.ps1 against a stand-in for the release page: installs after the SHA-256 matched, and
    nothing otherwise; an update keeps the command's path; ~/.simpleterm/bin/simpleterm follows it."""
    import http.server
    files = {}

    class R(http.server.BaseHTTPRequestHandler):
        def log_message(self, *a):
            pass

        def do_GET(self):
            b = files.get(self.path)
            self.send_response(200 if b is not None else 404)
            self.send_header("Content-Length", str(len(b or b"")))
            self.end_headers()
            self.wfile.write(b or b"")
    srv = LocalServer(("127.0.0.1", 0), R)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    s.setup([])
    for d in AGENT_DIRS:
        shutil.rmtree(s.home / d, ignore_errors=True)
    (s.home / ".copilot").mkdir()
    bindir = s.home / ".simpleterm" / "bin"
    env = s.env({"SIMPLETERM_HOOK_RELEASES": "http://127.0.0.1:%d/releases" % srv.server_port})
    prog = BIN.read_bytes()
    if IS_WIN:
        arch = "arm64" if "ARM64" in (os.environ.get("PROCESSOR_ARCHITEW6432"), os.environ.get("PROCESSOR_ARCHITECTURE")) else "amd64"
        name = "simpleterm-hook-windows-%s.exe" % arch
        runs = [[win_powershell(), "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", str(ROOT / "scripts" / "install.ps1")]]
        if shutil.which("pwsh"):
            runs.append([shutil.which("pwsh")] + runs[0][1:])
    else:
        env["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin"
        u = os.uname()
        arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(u.machine, u.machine)
        name = "simpleterm-hook-%s-%s" % (u.sysname.lower(), arch)
        runs = [[x, str(ROOT / "scripts" / "install.sh")] for x in ("/bin/sh", "/bin/dash") if os.path.exists(x)]
    good = "%s  other-file\n%s  %s\n" % ("0" * 64, hashlib.sha256(prog).hexdigest(), name)
    v = engine_version()
    try:
        for argv in runs:
            sh = os.path.basename(argv[0])
            for where, args in (("/releases/latest/download/", []), ("/releases/download/v%s/" % v, [v])):
                shutil.rmtree(bindir, ignore_errors=True)
                for what, sums, want in (("another SHA-256", "%s  %s\n" % ("1" * 64, name), False), ("no program for this system", "0  x\n", False), ("the release", good, True)):
                    files.clear()
                    files.update({where + "SHA256SUMS": sums.encode(), where + name: prog})
                    p = s.proc_run(argv + args, env=env, cwd=str(s.tmp), timeout=120, stdin=subprocess.DEVNULL)
                    there = (bindir / ("simpleterm-hook" + EXE)).exists()
                    s.check("install %s %s: %s -> %s" % (sh, " ".join(args), what, "installed" if want else "not installed"), (p.returncode == 0) == want and there == want,
                            # (The program's own words come first, PowerShell's after them.)
                            "%s %r %r" % (p.returncode, p.stdout[-200:], p.stderr[:600]))
            got = sorted(f.name for f in bindir.iterdir())
            s.check("install %s: setup has run, for the agent that is here" % sh, (s.home / ".copilot" / "hooks" / "simpleterm.json").exists()
                    and b"Connected with SimpleTerm: Copilot CLI." in p.stdout, "%r %r" % (p.stdout[-300:], p.stderr[-300:]))
            s.check("install %s: the version and the name the hooks call" % sh, got == sorted(["simpleterm-hook" + EXE, "simpleterm-hook-%s%s" % (v, EXE)]), str(got))
        # The program in its place makes the short command.
        p = s.proc_run([str(bindir / ("simpleterm-hook" + EXE)), "hook", "claude"], input=cc_event("inst", "SessionStart", source="startup").encode(), env=s.env({"SIMPLETERM": "1"}),
                       cwd=str(s.tmp), timeout=60)
        short = bindir / ("simpleterm" + EXE)
        s.check("install: the simpleterm command", wait_for(short.exists, 10) and os.path.samefile(str(short), str(bindir / ("simpleterm-hook" + EXE))), str(p.stderr[-200:]))
    finally:
        srv.shutdown()
        shutil.rmtree(bindir, ignore_errors=True)


# --- simpleterm ask (AhMunGa/simple-term#934) -------------------------------------------------------------------------

def ask_links(s, tctl=None, tunnel_opts=None, relay_opts=None, more=(), relay=True, conf=None):
    """The app connected through a tunnel (when tctl is given) and a relay link, with what each answers."""
    links = ([(LINK_A, dict({}, **(relay_opts or {})))] if relay else []) + list(more)
    if tctl:
        links.insert(0, (LINK_T, {"kind": "tunnel", "relay_url": tctl.url}))
    s.setup(links, conf=conf)
    if tctl:
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown", **(tunnel_opts or {}))}})


def ask_start(s, *args, **kw):
    """simpleterm-hook ask <args> with no terminal: standard input is empty."""
    p = s.popen([str(kw.get("bin") or BIN), "ask"] + [str(a) for a in args], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                stderr=subprocess.PIPE, env=s.env(kw.get("env")), cwd=str(s.tmp))
    p.t0 = time.time()
    return p


def ask_finish(p, timeout=90):
    out, err = p.communicate(timeout=timeout)
    return p.returncode, out.decode("utf-8", "replace"), err.decode("utf-8", "replace"), time.time() - p.t0


def ask_res(r):
    return ((r.get("plain_json") or {}).get("res")) or {}


def ask_ends(s, tctl, what):
    """(tunnel resolved records, relay resolved records) once the program and its background children ended."""
    s.settle("simpleterm ask and its background sends (%s)" % what)
    return (ingests(s, "resolved", tctl) if tctl else []), ingests(s, "resolved")


def relay_linked(s):
    """Whether the suite's links include a relay link."""
    d = s.home / ".simpleterm" / "links"
    return d.is_dir() and any("kind=tunnel" not in p.read_text() for p in d.glob("*.conf"))


def ask_polled(s, tctl=None):
    """The request went out and a link is waiting on it (its decision poll arrived), and the relay has it too: the relays
    get it beside the wait on the tunnels, a moment later."""
    polled = wait_for(lambda: [r for r in ((tctl("/_ctl/records")["records"] if tctl else []) + s.records()) if r["path"] == "/v1/decision"], 20)
    if relay_linked(s):
        wait_for(lambda: s.records("/v1/ingest"), 20)
    return polled


def ask_gone(s, tctl, what, rid_ev="permission", relay=True):
    """Every link that got the request hears gone, naming the rid it got (the relay in plain rrid too). relay False: it had
    no device for it, and has nothing to close."""
    t_end, r_end = ask_ends(s, tctl, what)
    t_req, r_req = ingests(s, rid_ev, tctl), ingests(s, rid_ev)
    ok = (len(t_end) == 1 and ask_res(t_end[0]).get("out") == "gone" and t_req and ask_res(t_end[0]).get("rrid") == t_req[0]["body"]["rid"]
          and (len(r_end) == 1 and ask_res(r_end[0]).get("out") == "gone" and r_req and r_end[0]["body"].get("rrid") == r_req[0]["body"]["rid"]
               and "applied" not in r_end[0]["body"] and ask_res(r_end[0]).get("scope") == "req" if relay else not r_end))
    s.check("ask %s: every device hears gone, so no card stays" % what, ok,
            str([(ask_res(r), r["body"].get("rrid")) for r in t_end + r_end])[:500])


def t_ask_remote(s):
    """simpleterm ask, a yes or no: the agents' request (a permission of app script whose window is other) goes to every
    link at once; the first device's answer is the exit code, and every link hears how it ended: applied where it was
    decided, other on the rest, the relay naming the request's rid in plain rrid (SimpleTerm if/relay-wait-ends)."""
    tun, tctl = s.spawn_mock()
    try:
        # The connected app approves.
        ask_links(s, tctl, {"decisions": [{"decision": "allow", "after": 1, "dext": {"act": "allow"}}]})
        # Asked in a tmux pane: the request says where (SimpleTerm if/event-v2#script), and nothing of an agent session.
        rc, out, err, el = ask_finish(ask_start(s, "Deploy to staging?", "--title", "deploy.sh", "--timeout", "40",
                                                env={"TMUX": "/tmp/tmux-1000/default,4242,0", "TMUX_PANE": "%7"}))
        s.check("ask: the app's approval exits 0 and prints nothing", rc == 0 and out == "", "%s %r %r" % (rc, out, err[-300:]))
        t_req, r_req = ingests(s, "permission", tctl), ingests(s, "permission")
        p = (t_req[0].get("plain_json") or {}) if t_req else {}
        req = p.get("req") or {}
        s.check("ask: the agents' permission (app script, window other, approve and deny, the title as its tool and in msg)",
                p.get("app") == "script" and p.get("msg") == "deploy.sh: Deploy to staging?" and len(p.get("nonce") or "") == 32
                and p.get("fmt") == 2 and req.get("win") == "other" and req.get("tool") == "deploy.sh" and req.get("wait") == "shared"
                and req.get("can") == ["allow", "deny"] and (req.get("ask") or {}).get("text") == "Deploy to staging?"
                and req.get("id") == "st-" + p.get("rid", "") and not [k for k in AGENT_FIELDS if k in p],
                str(p)[:700])
        rp = (r_req[0].get("plain_json") or {}) if r_req else {}
        s.check("ask: where it ran, the pane on both links, its socket, the tab and dir on the tunnel only",
                p.get("mux") == "tmux" and p.get("pane") == "%7" and p.get("msock") == "/tmp/tmux-1000/default"
                and p.get("tab") == {"st": "c", "why": "mux"} and same_dir(p.get("dir"), s.tmp) and p.get("cwd") == s.tmp.name
                and rp.get("mux") == "tmux" and rp.get("pane") == "%7" and not [k for k in ("dir", "msock", "tab", "tms") if k in rp]
                and not [k for k in AGENT_FIELDS if k in rp], str((p, rp))[:900])
        s.check("ask: one request to each link under one rid, the relay's with a nonce and a bell",
                len(t_req) == 1 and len(r_req) == 1 and t_req[0]["body"]["rid"] == r_req[0]["body"]["rid"] and r_req[0].get("nh_ok") is True
                and r_req[0].get("mac_ok") is True, str([(r["link"][:8], r["body"]["rid"], r.get("nh_ok")) for r in t_req + r_req]))
        t_end, r_end = ask_ends(s, tctl, "the app approves")
        s.check("ask: the app hears applied, the phone other (its notification closes), each naming the rid",
                len(t_end) == 1 and ask_res(t_end[0]).get("out") == "applied" and ask_res(t_end[0]).get("act") == "allow"
                and ask_res(t_end[0]).get("rrid") == t_req[0]["body"]["rid"] and ask_res(t_end[0]).get("req") == req.get("id")
                and (t_end[0].get("plain_json") or {}).get("app") == "script"
                and len(r_end) == 1 and ask_res(r_end[0]).get("out") == "other" and r_end[0]["body"].get("rrid") == r_req[0]["body"]["rid"]
                and "applied" not in r_end[0]["body"],
                str([(ask_res(r), r["body"].get("rrid")) for r in t_end + r_end])[:500])
        s.check("ask: logged without the question", "permission links=2 waiting=2" in s.log_text() and "applied allow" in s.log_text()
                and "staging" not in s.log_text(), s.log_text()[-600:])
        # A phone denies through the relay (a notification's button: no extension).
        ask_links(s, tctl, None, {"decision": "deny", "after": 1})
        rc, out, err, el = ask_finish(ask_start(s, "Deploy?", "--json"))
        s.check("ask: the phone's deny exits 1, --json says so",
                rc == 1 and json.loads(out or "{}") == {"decision": "deny", "choice": None, "source": "remote"}, "%s %r %r" % (rc, out, err[-300:]))
        t_end, r_end = ask_ends(s, tctl, "the phone denies")
        s.check("ask: the phone hears applied (no closing push there), the app other",
                len(r_end) == 1 and ask_res(r_end[0]).get("out") == "applied"
                and r_end[0]["body"].get("applied") is True and len(t_end) == 1 and ask_res(t_end[0]).get("out") == "other",
                str([ask_res(r) for r in t_end + r_end]))
        # Approved through the relay, --json.
        ask_links(s, tctl, None, {"decision": "allow", "after": 1})
        rc, out, err, el = ask_finish(ask_start(s, "--json", "Deploy?"))
        s.check("ask: the phone's approval exits 0, --json says so",
                rc == 0 and json.loads(out or "{}") == {"decision": "allow", "choice": None, "source": "remote"}, "%s %r %r" % (rc, out, err[-300:]))
        s.settle("the ends")
    finally:
        tun.terminate()
        tun.wait(5)


def t_ask_devices(s):
    """Several devices (the connected app, two phones): the first answer counts, the device that gave it hears applied
    and every other one other, so no card or notification stays anywhere."""
    tun, tctl = s.spawn_mock()
    try:
        ask_links(s, tctl, None, None, more=[(LINK_B, {"decision": "allow", "after": 1})])
        rc, out, err, el = ask_finish(ask_start(s, "Release v2?", "--timeout", "40"))
        s.check("ask devices: the second phone's approval counts", rc == 0, "%s %r" % (rc, err[-300:]))
        t_end, r_end = ask_ends(s, tctl, "the second phone approves")
        by = {r["link"]: r for r in r_end}
        a, b = by.get(LINK_A["id"]), by.get(LINK_B["id"])
        rids = {r["link"]: r["body"]["rid"] for r in ingests(s, "permission")}
        s.check("ask devices: the second phone applied, the first phone and the app other, each naming its rid",
                len(r_end) == 2 and a and b and ask_res(b).get("out") == "applied" and b["body"].get("applied") is True
                and ask_res(a).get("out") == "other" and "applied" not in a["body"] and a["body"].get("rrid") == rids.get(LINK_A["id"])
                and b["body"].get("rrid") == rids.get(LINK_B["id"]) and len(t_end) == 1 and ask_res(t_end[0]).get("out") == "other",
                str([(r["link"][:8], ask_res(r)) for r in t_end + r_end])[:500])
    finally:
        tun.terminate()
        tun.wait(5)


def t_ask_choices(s):
    """--choices: one question with 2 or 3 options (the agents' quick question); the chosen one is printed."""
    tun, tctl = s.spawn_mock()
    pick = lambda n: {"act": "answer", "answers": [{"q": 0, "pick": [n]}]}
    try:
        # The connected app picks the second.
        ask_links(s, tctl, {"decisions": [{"decision": "allow", "after": 1, "dext": pick(1)}]})
        rc, out, err, el = ask_finish(ask_start(s, "Which environment?", "--choices", "staging, prod ,skip", "--title", "deploy"))
        s.check("ask choices: the app's pick is printed, exit 0", rc == 0 and out == "prod\n", "%s %r %r" % (rc, out, err[-300:]))
        t_req = ingests(s, "question", tctl)
        p = (t_req[0].get("plain_json") or {}) if t_req else {}
        req = p.get("req") or {}
        s.check("ask choices: a decidable question with one question and its options",
                p.get("app") == "script" and p.get("nonce") and req.get("win") == "question" and req.get("can") == ["answer", "deny"]
                and req.get("wait") == "shared" and (req.get("ask") or {}).get("qs") == [{"q": "Which environment?", "h": "deploy", "multi": False,
                "free": False, "opts": [{"l": "staging"}, {"l": "prod"}, {"l": "skip"}]}], str(p)[:700])
        t_end, r_end = ask_ends(s, tctl, "the app picks")
        s.check("ask choices: the app hears applied (answer), the phone other",
                len(t_end) == 1 and ask_res(t_end[0]).get("out") == "applied" and ask_res(t_end[0]).get("act") == "answer"
                and len(r_end) == 1 and ask_res(r_end[0]).get("out") == "other", str([ask_res(r) for r in t_end + r_end]))
        # A phone picks the third (a quick question's button), --json.
        ask_links(s, tctl, None, {"decision": "allow", "after": 1, "dext": pick(2)})
        rc, out, err, el = ask_finish(ask_start(s, "Which?", "--choices", "staging,prod,skip", "--json"))
        s.check("ask choices: the phone's pick, --json", rc == 0 and json.loads(out or "{}") == {"decision": "allow", "choice": "skip", "source": "remote"},
                "%s %r %r" % (rc, out, err[-300:]))
        s.settle("the ends")
        # A pick that is not there is dropped: the app hears bad and gets the question again under a new rid; the
        # phone's pick then counts, and the app's end names the rid it got last.
        ask_links(s, tctl, {"decisions": [{"decision": "allow", "after": 0.5, "dext": pick(7)}]},
                  {"decision": "allow", "after": 4, "dext": pick(0)})
        rc, out, err, el = ask_finish(ask_start(s, "Which?", "--choices", "staging,prod"))
        t_end, r_end = ask_ends(s, tctl, "a bad pick")
        t_q = ingests(s, "question", tctl)
        link_end = [r for r in t_end if ask_res(r).get("scope") == "link"]
        req_end = [r for r in t_end if ask_res(r).get("scope") == "req"]
        s.check("ask choices: a bad pick is dropped, the next one counts", rc == 0 and out == "staging\n", "%s %r %r" % (rc, out, err[-300:]))
        s.check("ask choices: the app hears bad and gets the question again; its end names the last rid",
                len(link_end) == 1 and ask_res(link_end[0]).get("out") == "bad" and len(t_q) == 2 and t_q[0]["body"]["rid"] != t_q[1]["body"]["rid"]
                and len(req_end) == 1 and ask_res(req_end[0]).get("out") == "other" and ask_res(req_end[0]).get("rrid") == t_q[1]["body"]["rid"]
                and len(r_end) == 1 and ask_res(r_end[0]).get("out") == "applied",
                str([ask_res(r) for r in t_end + r_end]) + str([r["body"]["rid"] for r in t_q]))
        # No choice: deny.
        ask_links(s, tctl, None, {"decision": "deny", "after": 1})
        rc, out, err, el = ask_finish(ask_start(s, "Which?", "--choices", "a,b"))
        s.check("ask choices: deny exits 1, nothing printed", rc == 1 and out == "", "%s %r" % (rc, out))
        s.settle("the ends")
    finally:
        tun.terminate()
        tun.wait(5)


def t_ask_timeout(s):
    """--timeout: no answer in time exits 3, and every device hears gone (window would leave the cards: SimpleTerm
    if/relay-wait-ends#window)."""
    tun, tctl = s.spawn_mock()
    try:
        ask_links(s, tctl)
        rc, out, err, el = ask_finish(ask_start(s, "Deploy?", "--timeout", "3"))
        s.check("ask timeout: exit 3 after --timeout", rc == 3 and 2.5 < el < 20 and "no answer within 3 s" in err and out == "",
                "%s %.1fs %r" % (rc, el, err[-300:]))
        ask_gone(s, tctl, "timeout")
        s.check("ask timeout: logged", "ask timeout" in s.log_text(), s.log_text()[-400:])
    finally:
        tun.terminate()
        tun.wait(5)


def t_ask_signal(s):
    """Ctrl+C (SIGINT), SIGTERM and SIGHUP end the wait with 130, and every device hears gone. A program killed outright
    (SIGKILL; Windows: TerminateProcess) leaves its guard, a background child that tells them gone; and so does a
    program whose shell is killed."""
    tun, tctl = s.spawn_mock()
    try:
        for sig in ([] if IS_WIN else [signal.SIGINT, signal.SIGTERM, signal.SIGHUP]) + ["kill"]:
            name = "kill" if sig == "kill" else sig.name
            ask_links(s, tctl)
            p = ask_start(s, "Deploy?", "--timeout", "60")
            ask_polled(s, tctl)
            if sig == "kill":
                p.kill()
            else:
                p.send_signal(sig)
            rc, out, err, el = ask_finish(p, 30)
            if sig == "kill":
                s.check("ask killed: the guard says it", wait_for(lambda: "gone: the program ended without a word" in s.log_text(), 20),
                        s.log_text()[-400:])
            else:
                s.check("ask %s: exit 130 at once" % name, rc == 130 and el < 20 and "cancelled" in err, "%s %.1fs %r" % (rc, el, err[-300:]))
            ask_gone(s, tctl, name)
        if IS_WIN:
            return
        # A signal it was started with ignored stays ignored (nohup; INT for a background job of a script): it keeps
        # waiting, and the device's answer still counts.
        ask_links(s, tctl, None, {"decision": "allow", "after": 4})
        p = s.popen(["sh", "-c", 'trap "" HUP INT; exec "$0" ask "Deploy?" --timeout 60 </dev/null', str(BIN)],
                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=s.env(), cwd=str(s.tmp))
        p.t0 = time.time()
        ask_polled(s, tctl)
        p.send_signal(signal.SIGHUP)
        p.send_signal(signal.SIGINT)
        time.sleep(1)
        s.check("ask nohup: HUP and INT it was started with ignored do not end it", p.poll() is None, str(p.poll()))
        rc, out, err, el = ask_finish(p, 30)
        s.check("ask nohup: the device's answer then counts", rc == 0, "%s %r" % (rc, err[-300:]))
        s.settle("the ends")
        # The shell that runs it is killed: the program sees it is no longer its child and ends the request.
        ask_links(s, tctl)
        sh = s.popen(["sh", "-c", '"$0" ask "Deploy?" --timeout 60 </dev/null >/dev/null 2>&1; :', str(BIN)], env=s.env(), cwd=str(s.tmp))
        ask_polled(s, tctl)
        sh.kill()
        sh.wait(10)
        ask_gone(s, tctl, "shell killed")
        s.check("ask shell killed: logged", "ask parent-gone" in s.log_text(), s.log_text()[-400:])
    finally:
        tun.terminate()
        tun.wait(5)


def t_ask_unreachable(s):
    """Nobody can answer: exit 4 at once, never a wait on a standard input that is not a terminal."""
    s.setup([])
    rc, out, err, el = ask_finish(ask_start(s, "Deploy?"))
    s.check("ask unreachable: no link and no terminal", rc == 4 and el < 15 and "nobody can answer" in err and not ingests(s),
            "%s %.1fs %r" % (rc, el, err[-300:]))
    rc, out, err, el = ask_finish(ask_start(s, "Deploy?", "--require-remote"))
    s.check("ask unreachable: --require-remote and no link", rc == 4 and el < 15, "%s %r" % (rc, err[-300:]))
    probe = __import__("socket").socket()
    probe.bind(("127.0.0.1", 0))
    closed = probe.getsockname()[1]
    probe.close()
    s.setup([(LINK_T, {"kind": "tunnel", "relay_url": "http://127.0.0.1:%d" % closed})])
    rc, out, err, el = ask_finish(ask_start(s, "Deploy?"))
    s.check("ask unreachable: the only tunnel is gone", rc == 4 and el < 20 and "nobody can answer" in err, "%s %.1fs %r" % (rc, el, err[-300:]))
    s.settle("the ends")
    tun, tctl = s.spawn_mock()
    try:
        # Links that take nothing to wait on: the app shows nothing (suppressed), the relay has no device.
        ask_links(s, tctl, {"push": "suppressed"}, {"push": "no-device"})
        rc, out, err, el = ask_finish(ask_start(s, "Deploy?", "--timeout", "60"))
        s.check("ask unreachable: no link waits", rc == 4 and el < 20, "%s %.1fs %r" % (rc, el, err[-300:]))
        ask_gone(s, tctl, "no link waits", relay=False)
        # The only device stops waiting midway (the app's connection ends): 4 then, not at the timeout, once its next
        # connection has not come within the wait for it (20 s; 3 here: SIMPLETERM_HOOK_TEST_RECONNECT).
        ask_links(s, tctl, relay=False)
        p = ask_start(s, "Deploy?", "--timeout", "60", env={"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_RECONNECT": "3"})
        ask_polled(s, tctl)
        tun.terminate()
        tun.wait(5)
        gone_at = time.time()
        rc, out, err, el = ask_finish(p, 40)
        s.check("ask unreachable: the app's connection ends midway", rc == 4 and el < 30 and "no device waits" in err,
                "%s %.1fs %r" % (rc, el, err[-300:]))
        s.check("ask unreachable: after the wait for the app's next connection", time.time() - gone_at >= 2.5, "%.1fs" % (time.time() - gone_at))
        s.settle("the ends")
    finally:
        tun.terminate()
        tun.wait(5)


def t_ask_args(s):
    """Wrong use exits 2 with the usage and sends nothing; --help; the short name simpleterm ask."""
    s.setup([(LINK_A, {})])
    for args in ([], ["a", "b"], ["x", "--choices", "only"], ["x", "--choices", "a,b,c,d"], ["x", "--choices", "a,,b"],
                 ["x", "--choices", "Yes,yes"], ["x", "--timeout", "0"], ["x", "--timeout", "3601"], ["x", "--timeout", "soon"],
                 ["x", "--bogus"], ["-x"], ["x", "--title"], ["   "], ["x" * 501]):
        rc, out, err = s.cli("ask", *args)
        s.check("ask args %r: exit 2 with the usage" % (args,)[:60], rc == 2 and "usage: simpleterm ask" in err and out == "", "%s %r" % (rc, err[-300:]))
    s.check("ask args: nothing sent for wrong use", not ingests(s), str(ingests(s))[:200])
    rc, out, err = s.cli("ask", "--help")
    s.check("ask --help", rc == 0 and "--require-remote" in out and "130 interrupted" in out, out[-300:])
    # ~/.simpleterm/bin/simpleterm: notify and ask; nothing else.
    alias = s.tmp / ("simpleterm" + EXE)
    if not alias.exists():
        if IS_WIN:
            os.link(str(BIN), str(alias))
        else:
            os.symlink(str(BIN), str(alias))
    s.setup([])
    p = s.proc_run([str(alias), "ask", "Deploy?", "--require-remote"], env=s.env(), cwd=str(s.tmp), timeout=30, stdin=subprocess.DEVNULL)
    s.check("ask: simpleterm ask is the same command", p.returncode == 4 and b"nobody can answer" in p.stderr, "%s %r" % (p.returncode, p.stderr[-300:]))
    p = s.proc_run([str(alias), "status"], env=s.env(), cwd=str(s.tmp), timeout=30, stdin=subprocess.DEVNULL)
    s.check("ask: simpleterm takes notify and ask only", p.returncode == 2 and b"simpleterm ask" in p.stderr, "%s %r" % (p.returncode, p.stderr[-300:]))


def ask_pty(s, args, feed=(), extra=None, until=b"]: ", timeout=40, err_null=False, ready=None):
    """simpleterm ask (the program under its short name) on a terminal (err_null: its standard error goes elsewhere).
    Each item of feed is typed once that many prompts (until) have shown, and ready() (when given) is true; returns
    (exit code, terminal output)."""
    env = s.env(extra)
    pid, fd = pty.fork()
    if pid > 0:
        track(pid, s)
    if pid == 0:
        try:
            if err_null:
                os.dup2(os.open(os.devnull, os.O_WRONLY), 2)
            os.chdir(str(s.tmp))
            os.execve(str(BIN), ["simpleterm", "ask"] + list(args), env)
        finally:
            os._exit(127)
    out, typed = b"", 0
    end = time.time() + timeout
    while time.time() < end:
        if typed < len(feed) and out.count(until) > typed and (ready is None or ready()):
            os.write(fd, feed[typed])
            typed += 1
        r, _, _ = select.select([fd], [], [], 0.2)
        if r:
            try:
                chunk = os.read(fd, 4096)
            except OSError:
                break
            if not chunk:
                break
            out += chunk
        else:
            done, status = os.waitpid(pid, os.WNOHANG)
            if done:
                os.close(fd)
                return os.waitstatus_to_exitcode(status), out
    try:
        os.kill(pid, signal.SIGKILL)
    except OSError:
        pass
    try:
        _, status = os.waitpid(pid, 0)
    except ChildProcessError:
        status = 0
    os.close(fd)
    return os.waitstatus_to_exitcode(status), out


def t_ask_tty(s):
    """On a terminal the question is asked there too: [y/N] or the numbered choices, the first answer from anywhere
    counts; one typed here ends the request on the devices (terminal). Ctrl+C ends it with gone and 130, Ctrl+D with
    no device left exits 4, and --require-remote asks nothing here."""
    s.setup([])
    for keys, want, what in (([b"y\n"], 0, "y"), ([b"n\n"], 1, "n"), ([b"\n"], 1, "Enter (no)"), ([b"maybe\n", b"YES\n"], 0, "again, then YES")):
        rc, tty = ask_pty(s, ["Deploy?"], keys)
        s.check("ask tty, no device: %s" % what, rc == want and b"Deploy?" in tty and b"Answer [y/N]: " in tty
                and (len(keys) == 1 or b"Please answer [y/N]: " in tty), "%s %r" % (rc, tty[-400:]))
    rc, tty = ask_pty(s, ["Which?", "--choices", "staging,prod,skip"], [b"2\n"])
    s.check("ask tty: a choice by number is printed", rc == 0 and b"  2) prod" in tty and b"Answer [1-3]: " in tty and tty.endswith(b"prod\r\n"),
            "%s %r" % (rc, tty[-400:]))
    rc, tty = ask_pty(s, ["Which?", "--choices", "staging,prod", "--json"], [b"Staging\n"])
    s.check("ask tty: a choice by name, --json", rc == 0 and b'{"decision":"allow","choice":"staging","source":"tty"}' in tty, "%s %r" % (rc, tty[-400:]))
    rc, tty = ask_pty(s, ["Deploy?"], [b"\x04"])
    s.check("ask tty: Ctrl+D with no device is nobody to answer", rc == 4 and b"nobody can answer" in tty, "%s %r" % (rc, tty[-400:]))
    rc, tty = ask_pty(s, ["Deploy?", "--require-remote"])
    s.check("ask tty: --require-remote asks nothing on the terminal", rc == 4 and b"[y/N]" not in tty, "%s %r" % (rc, tty[-400:]))
    rc, tty = ask_pty(s, ["Deploy?"], err_null=True)
    s.check("ask tty: standard error elsewhere, so the question would not show: nothing is asked on the terminal",
            rc == 4 and b"[y/N]" not in tty, "%s %r" % (rc, tty[-400:]))
    tun, tctl = s.spawn_mock()
    try:
        # Answered here while the devices wait: they hear terminal. (The relay gets the question beside the prompt: typed
        # once it has it. An end that overtakes it is kept there, SimpleTerm if/relay-resolved#relay step 4.)
        ask_links(s, tctl)
        rc, tty = ask_pty(s, ["Deploy?", "--title", "release"], [b"y\n"], ready=lambda: ingests(s, "permission"))
        s.check("ask tty: answered here while the devices wait", rc == 0 and b"[release] Deploy?" in tty and b"the first answer counts" in tty
                and b"Answer here [y/N]: " in tty, "%s %r" % (rc, tty[-400:]))
        t_end, r_end = ask_ends(s, tctl, "answered at the terminal")
        s.check("ask tty: every device hears terminal",
                len(t_end) == 1 and ask_res(t_end[0]).get("out") == "terminal" and len(r_end) == 1 and ask_res(r_end[0]).get("out") == "terminal"
                and r_end[0]["body"].get("rrid") == (ingests(s, "permission") or [{"body": {}}])[0]["body"].get("rid"),
                str([ask_res(r) for r in t_end + r_end]))
        # A device answers while the terminal's prompt is open.
        ask_links(s, tctl, None, {"decision": "allow", "after": 2})
        rc, tty = ask_pty(s, ["Deploy?"])
        s.check("ask tty: a device answers first, the terminal says so", rc == 0 and b"Approved on a device." in tty, "%s %r" % (rc, tty[-400:]))
        s.settle("the ends")
        # Ctrl+C on the prompt.
        ask_links(s, tctl)
        rc, tty = ask_pty(s, ["Deploy?"], [b"\x03"], ready=lambda: ingests(s, "permission"))
        s.check("ask tty: Ctrl+C exits 130", rc == 130 and b"cancelled" in tty, "%s %r" % (rc, tty[-400:]))
        ask_gone(s, tctl, "Ctrl+C on the terminal")
        # No device can take it: the terminal alone. (The relay answers after the prompt shows: the terminal says so then.)
        ask_links(s, tctl, {"push": "suppressed"}, {"push": "no-device"})
        rc, tty = ask_pty(s, ["Deploy?"], [b"n\n"], until=b"can answer now.\r\n  Answer [y/N]: ")
        s.check("ask tty: no device takes it, the terminal answers", rc == 1 and b"No SimpleTerm device can answer now." in tty, "%s %r" % (rc, tty[-400:]))
        s.settle("the ends")
    finally:
        tun.terminate()
        tun.wait(5)


# --- a request goes to a connection that opens while it waits (SimpleTerm AhMunGa/simple-term#1410) ---------------------------

# A second connection of the device of LINK_T (the same device tag, the first 8 characters; new keys every connection).
LINK_T2 = {"id": "e7e7e7e7" + "0d" * 12, "secret": "1f" * 32, "enc": "2e" * 32, "mac": "3d" * 32, "label": "dev-box"}


def link_file(s, link, url, kind="tunnel"):
    """Writes a link file into the suite's home while a hook runs, as the app does when it connects (written in place: a
    look at it in between finds it short). Returns the time it was written."""
    lines = ["v=1", "relay=" + url, "link=" + link["id"], "secret=" + link["secret"], "enc=" + link["enc"], "mac=" + link["mac"],
             "label=" + link["label"], "device=Test iPad"] + (["kind=" + kind] if kind else [])
    p = s.home / ".simpleterm" / "links" / (link["id"] + ".conf")
    p.write_text("\n".join(lines) + "\n")
    p.chmod(0o600)
    return time.time()


def t_replay_reconnect(s):
    """SimpleTerm AhMunGa/simple-term#1410: a request that waits goes at once to an SSH tunnel that opens meanwhile (the app
    quit and opened again, its tab closed): its rid and req.id, "replay": true, the time it is now and a nonce of that
    link's own. The hook waits on it as on the others, takes its decision with the same checks, and every link that got
    the request hears how it ended. After a tunnel's connection ended the request waits 20 s for the next one where the
    agent's window shows meanwhile (Claude Code, OpenCode, simpleterm ask). Watched by a stat of ~/.simpleterm/links every
    250 ms while a request waits, nothing when none does."""
    tun, tctl = s.spawn_mock()
    tun2 = None
    try:
        def links_(relay=True, conf=None, relay_opts=None):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})] + ([(LINK_A, dict({}, **(relay_opts or {})))] if relay else []),
                    conf=dict({"claude_wait": 40, "codex_wait": 40}, **(conf or {})))
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})

        def second(decisions=None, push=None):
            """The app's next connection: its mock, configured, its link file not written yet."""
            nonlocal tun2
            if tun2:
                tun2.terminate()
                tun2.wait(5)
            tun2, ctl2 = s.spawn_mock()
            cfg = dict(LINK_T2, unknown_error="unknown")
            if decisions:
                cfg["decisions"] = decisions
            if push:
                cfg["push"] = push
            ctl2("/_ctl/config", {"links": {LINK_T2["id"]: cfg}})
            return ctl2

        def polled(ctl):
            return wait_for(lambda: [r for r in ctl("/_ctl/records")["records"] if r["path"] == "/v1/decision"], 20)

        def quit_app():
            """The app quits: its tunnel's port closes, and the hook's poll there ends."""
            nonlocal tun
            tun.terminate()
            tun.wait(5)
            return wait_for(lambda: "tunnel-gone" in s.log_text(), 20)

        allow = [{"decision": "allow", "after": 1, "dext": {"act": "allow"}}]
        # 1. Claude Code (every link at once): the phone's relay link waits, the app quits and comes back.
        links_()
        p = s.start("claude", v2_perm(session="rp-relay"))
        s.check("replay: the request reached the app and waits there and on the relay", polled(tctl) and wait_for(lambda: s.records("/v1/decision"), 20))
        first = (ingests(s, "permission", tctl) or [{}])[0]
        s.check("replay: the app's connection ends", quit_app(), s.log_text()[-400:])
        ctl2 = second(allow)
        wrote = link_file(s, LINK_T2, ctl2.url)
        rc, out, err, el = s.finish(p, 60)
        s.check("replay: the reconnected app's approval is printed", behavior(out).get("behavior") == "allow", out + s.log_text()[-400:])
        rep = ingests(s, "permission", ctl2)
        pj, fj = ((rep or [{}])[0].get("plain_json") or {}), (first.get("plain_json") or {})
        s.check("replay: once, under the request's rid and req.id, replay true, a nonce of its own (nh), the time it is now, what is left of its wait",
                len(rep) == 1 and pj.get("replay") is True and rep[0]["body"]["rid"] == first.get("body", {}).get("rid")
                and (pj.get("req") or {}).get("id") == (fj.get("req") or {}).get("id") and pj.get("nonce") and pj.get("nonce") != fj.get("nonce")
                and rep[0].get("nh_ok") is True and rep[0].get("mac_ok") is True and pj.get("ts", 0) >= int(wrote) - 1
                and "replay" not in fj and "waited" not in fj and list(pj)[-4:] == ["replay", "waited", "wait_sec", "ts"]
                and 1 <= pj.get("waited", 0) <= max(pj.get("ts", 0) - fj.get("ts", 0) + 2, 1)
                and 1 <= pj.get("wait_sec", 0) <= fj.get("wait_sec", 0) - (pj.get("ts", 0) - fj.get("ts", 0)),
                "%s | %s" % (str(rep)[:600], str(fj)[:200]))
        s.check("replay: within a moment of the link file (a stat every 250 ms), no 3 seconds",
                rep and rep[0]["received"] - wrote < 2.0, "%.2fs" % ((rep[0]["received"] - wrote) if rep else -1))
        s.settle("the ends")
        t2_end, r_end = ingests(s, "resolved", ctl2), ingests(s, "resolved")
        s.check("replay: the reconnected app hears applied, the phone other, each naming the rid",
                len(t2_end) == 1 and ask_res(t2_end[0]).get("out") == "applied" and ask_res(t2_end[0]).get("rrid") == first.get("body", {}).get("rid")
                and len(r_end) == 1 and ask_res(r_end[0]).get("out") == "other" and r_end[0]["body"].get("rrid") == first.get("body", {}).get("rid"),
                str([ask_res(r) for r in t2_end + r_end])[:400])
        s.check("replay: logged", "replay link=" + LINK_T2["id"][:8] in s.log_text(), s.log_text()[-400:])

        # 2. A tunnel only: its connection ends, the hook waits for the next one (20 s) and takes its decision.
        tun, tctl = s.spawn_mock()
        links_(relay=False)
        p = s.start("claude", v2_perm(session="rp-grace"))
        polled(tctl)
        s.check("replay grace: the app's connection ends", quit_app(), s.log_text()[-400:])
        time.sleep(1.5)
        s.check("replay grace: the hook still waits for the app's next connection", p.poll() is None, str(p.poll()))
        ctl2 = second([{"decision": "deny", "after": 1, "dext": {"act": "deny"}}])
        link_file(s, LINK_T2, ctl2.url)
        rc, out, err, el = s.finish(p, 60)
        s.check("replay grace: the reconnected app's deny is printed", behavior(out).get("behavior") == "deny", out + s.log_text()[-400:])
        s.settle("the ends")

        # 3. No next connection within the wait for it (3 s here): no decision, as before.
        tun, tctl = s.spawn_mock()
        links_(relay=False)
        p = s.start("claude", v2_perm(session="rp-none"), {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_HOOK_TEST_RECONNECT": "3"})
        polled(tctl)
        quit_app()
        gone_at = time.time()
        rc, out, err, el = s.finish(p, 60)
        s.check("replay grace: none comes: no decision after the wait for it", out.strip() == "" and 2.5 <= time.time() - gone_at < 20,
                "%r %.1fs" % (out, time.time() - gone_at))
        s.settle("the ends")

        # 4. Once per link id: a link file written again (the same id) and a relay link that appears get nothing; the
        # new tunnel gets the request once, though its file is written twice.
        tun, tctl = s.spawn_mock()
        links_()
        p = s.start("claude", v2_perm(session="rp-once"))
        polled(tctl)
        link_file(s, LINK_T, tctl.url)
        link_file(s, LINK_B, s.url, kind=None)
        time.sleep(1.5)
        ctl2 = second([{"decision": "allow", "after": 2, "dext": {"act": "allow"}}])
        link_file(s, LINK_T2, ctl2.url)
        time.sleep(0.6)
        link_file(s, LINK_T2, ctl2.url)
        rc, out, err, el = s.finish(p, 60)
        s.settle("the ends")
        s.check("replay once: the decision of the new tunnel", behavior(out).get("behavior") == "allow", out + s.log_text()[-300:])
        s.check("replay once: the first tunnel once, the new relay link never, the new tunnel once",
                len(ingests(s, "permission", tctl)) == 1 and not [r for r in s.records("/v1/ingest") if r["link"] != LINK_A["id"]]
                and len(ingests(s, "permission", ctl2)) == 1,
                "%d %s %d" % (len(ingests(s, "permission", tctl)), [r["link"][:8] for r in s.records("/v1/ingest")], len(ingests(s, "permission", ctl2))))
        s.check("replay once: both tunnels and the phone hear the end (applied, other, other)",
                [ask_res(r).get("out") for r in ingests(s, "resolved", ctl2)] == ["applied"]
                and [ask_res(r).get("out") for r in ingests(s, "resolved", tctl)] == ["other"]
                and [ask_res(r).get("out") for r in ingests(s, "resolved") if r["link"] == LINK_A["id"]] == ["other"],
                str([ask_res(r) for r in ingests(s, "resolved", ctl2) + ingests(s, "resolved", tctl) + ingests(s, "resolved")])[:400])

        # 5. Codex (its window hidden while the hook waits): no tunnel at the start, so the relay waits; a tunnel that opens
        # gets the request too, and its decision counts.
        tun.terminate()
        tun.wait(5)
        s.setup([(LINK_A, {})], conf={"codex_wait": 40})
        codex = json.dumps({"session_id": "rp-cx", "turn_id": "t1", "transcript_path": None, "cwd": "/w/repo", "hook_event_name": "PermissionRequest",
                            "tool_name": "Bash", "tool_input": {"command": "make"}})
        p = s.start("codex", codex)
        wait_for(lambda: s.records("/v1/decision"), 20)
        ctl2 = second([{"decision": "allow", "after": 1, "dext": {"act": "allow"}}])
        link_file(s, LINK_T2, ctl2.url)
        rc, out, err, el = s.finish(p, 60)
        rep = ingests(s, "permission", ctl2)
        s.check("replay codex: a tunnel that opens while the relay waits gets it (wait hidden) and decides",
                behavior(out).get("behavior") == "allow" and len(rep) == 1 and (rep[0].get("plain_json") or {}).get("replay") is True
                and ((rep[0].get("plain_json") or {}).get("req") or {}).get("wait") == "hidden", out + str(rep)[:300])
        s.settle("the ends")

        # 6. simpleterm ask with choices: the app quits and comes back; its answer there counts.
        tun, tctl = s.spawn_mock()
        ask_links(s, tctl)
        p = ask_start(s, "Which?", "--choices", "a,b", "--timeout", "60")
        ask_polled(s, tctl)
        first_rid = (ingests(s, "question", tctl) or [{"body": {}}])[0]["body"].get("rid")
        quit_app()
        ctl2 = second([{"decision": "allow", "after": 1, "dext": {"act": "answer", "answers": [{"q": 0, "pick": [1]}]}}])
        link_file(s, LINK_T2, ctl2.url)
        rc, out, err, el = ask_finish(p, 60)
        rep = ingests(s, "question", ctl2)
        s.check("replay ask: the reconnected app's choice is printed", rc == 0 and out == "b\n", "%s %r %r" % (rc, out, err[-300:]))
        s.check("replay ask: the question again, replay true", len(rep) == 1 and (rep[0].get("plain_json") or {}).get("replay") is True
                and rep[0]["body"]["rid"] == first_rid, str(rep)[:300])
        t2_end, r_end = ask_ends(s, ctl2, "the reconnected app answers")
        s.check("replay ask: applied on the reconnected app, other on the phone",
                [ask_res(r).get("out") for r in t2_end] == ["applied"] and [ask_res(r).get("out") for r in r_end] == ["other"],
                str([ask_res(r) for r in t2_end + r_end]))

        # 7. simpleterm ask killed outright after a replay: its guard ends the request on the new tunnel too.
        tun, tctl = s.spawn_mock()
        ask_links(s, tctl)
        p = ask_start(s, "Deploy?", "--timeout", "60")
        ask_polled(s, tctl)
        ctl2 = second()
        link_file(s, LINK_T2, ctl2.url)
        s.check("replay ask guard: the new tunnel waits too", polled(ctl2))
        p.kill()
        ask_finish(p, 30)
        s.check("replay ask guard: the guard says it", wait_for(lambda: "gone: the program ended without a word" in s.log_text(), 20),
                s.log_text()[-400:])
        s.settle("the guard's ends")
        rid = (ingests(s, "permission", tctl) or [{"body": {}}])[0]["body"].get("rid")
        ends = [(ask_res(r).get("out"), ask_res(r).get("rrid")) for r in ingests(s, "resolved", ctl2) + ingests(s, "resolved", tctl)]
        s.check("replay ask guard: gone on the first tunnel and the reconnected one, naming the rid, and on the phone",
                ends == [("gone", rid), ("gone", rid)] and [ask_res(r).get("out") for r in ingests(s, "resolved")] == ["gone"],
                str(ends) + str([ask_res(r) for r in ingests(s, "resolved")]))
    finally:
        for t in (tun, tun2):
            if t:
                t.terminate()
                t.wait(5)


# --- other agents' shared hosts (SimpleTerm if/hook-tab-identity#shared-host, AhMunGa/simple-term#1415) ----------------

def t_daemon_tabid(s):
    """A hook under a host shared by several tabs has the environment of the tab that started the host: Claude Code's
    background sessions (claude daemon run, claude bg-pty-host, claude bg-spare [measured 2.1.340]), Grok Build's
    leader, a Copilot CLI AHP host and Antigravity CLI's remote control. Then its tab is {"st":"c","why":"daemon"} (no
    marker, n or cl), mux unknown and no pane, msess or msock, whatever the inherited LC_SIMPLETERM_TAB, TMUX and HERDR_*
    say. The ancestors are real processes here (this system's process table, Windows too): the program as a stand-in
    agent with the arguments of each host (SIMPLETERM_HOOK_TEST_AGENTRUN)."""
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url})], conf={"claude_wait": 5})
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, push="suppressed", unknown_error="unknown", max_body=65536)}})
        versions = "/Users/u/.local/share/claude/versions/2.1.340"
        stale = {"LC_SIMPLETERM_TAB": MK_A, "SIMPLETERM": "1", "TMUX": "/tmp/tmux-501/default,99,0", "TMUX_PANE": "%3"}
        herdr = {"LC_SIMPLETERM_TAB": MK_A, "SIMPLETERM": "1", "HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1", "HERDR_SESSION": "s2"}
        daemon = {"st": "c", "why": "daemon"}
        cases = [  # (sid, the stand-ins from the top, environment, daemon or not)
            ("dt-claude-bg", [[versions, "daemon", "run", "--origin", "transient"],
                              ["claude bg-pty-host", "--bg-pty-host", "/tmp/p.sock", "200", "50", "--", versions, "--bg-spare", "/tmp/c.sock"],
                              ["claude bg-spare", "--bg-spare", "/tmp/c.sock"]], stale, True),
            ("dt-claude-daemon", [[versions, "daemon", "run", "--origin", "transient"]], herdr, True),
            ("dt-claude-npm", [["node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js", "--bg-spare", "/tmp/c.sock"]], stale, True),
            ("dt-grok-leader", [["/home/u/.grok/downloads/grok-1.0.104-linux-x86_64", "agent", "leader"], ["sh", "-c", "hook"]], stale, True),
            ("dt-copilotd", [["copilotd", "--port", "4321"]], stale, True),
            ("dt-copilot-ahp", [["copilot", "--host-ahp"]], herdr, True),
            ("dt-agy-rc", [["agy", "remote-control", "run"]], {}, True),
            # The tab's own sessions: their marker counts (a here; c mux inside abduco or dtach on the machine that runs
            # the suite), never daemon.
            ("dt-claude-tab", [["claude", "--resume", "abc"]], {"LC_SIMPLETERM_TAB": MK_B, "SIMPLETERM": "1"}, False),
            ("dt-copilot-client", [["copilot", "--ahp"]], {"LC_SIMPLETERM_TAB": MK_B, "SIMPLETERM": "1"}, False),
            ("dt-grok-tab", [["grok"]], {"LC_SIMPLETERM_TAB": MK_B, "SIMPLETERM": "1"}, False),
        ]
        for sid, chain, env, _ in cases:
            run = [{"exe": str(BIN), "argv": argv} for argv in chain[1:]] + [{"exe": str(BIN), "argv": [str(BIN), "hook", "claude"]}]
            # (IDTOP: the walk up ends below this suite, whatever runs it.)
            e = s.env(dict(env, SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN="", SIMPLETERM_HOOK_TEST_IDTOP=str(os.getpid()),
                           SIMPLETERM_HOOK_TEST_AGENTRUN=json.dumps(run)))
            p = s.popen(chain[0], executable=str(BIN), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                        env=e, cwd=str(s.tmp))
            out, err = p.communicate(v2_perm(session=sid).encode(), timeout=90)
            s.check("daemon tab %s: the stand-ins ran the hook" % sid, p.returncode == 0, "%s %r" % (p.returncode, err[-300:]))

        def plains():
            return {(r.get("plain_json") or {}).get("sid"): (r.get("plain_json") or {}) for r in ingests(s, "permission", tctl)}
        wait_for(lambda: len(plains()) >= len(cases), 30)
        got = plains()
        for sid, chain, env, host in cases:
            j = got.get(sid)
            if host:
                ok = j is not None and j.get("tab") == daemon and list(j["tab"]) == ["st", "why"] and j.get("mux") == "unknown" \
                    and not [k for k in ("pane", "msess", "msock") if k in j]
            else:
                ok = j is not None and (j.get("tab") or {}).get("why") != "daemon" and j.get("mux") != "unknown" \
                    and ((j.get("tab") or {}).get("st") == "a" or (j.get("tab") or {}).get("why") == "mux")
            s.check("daemon tab %s: %s" % (sid, "c daemon, mux unknown, no pane fields" if host else "its tab's own"), ok,
                    str({k: (j or {}).get(k) for k in ("tab", "mux", "pane", "msess", "msock")}))
        s.settle("the sends")

        # An agent that another agent's session started (AhMunGa/simple-term#1590): a command that session ran through a
        # shell (a stand-in too: this program, a shell only by its arguments). It has that session's environment and
        # terminal and nobody at its prompt: nothing of it is sent, and a request does not wait (claude_wait is 5 s
        # here); Antigravity CLI gets its own default answer. A run of one prompt in a tab of its own asks nobody either,
        # but its turn's end is told.
        def agent_run(chain, hook, stdin, extra=None):
            run = [{"exe": str(BIN), "argv": argv} for argv in chain[1:]] + [{"exe": str(BIN), "argv": [str(BIN), "hook"] + hook}]
            e = s.env(dict(dict(LC_SIMPLETERM_TAB=MK_B, SIMPLETERM="1", SIMPLETERM_HOOK_TEST="1", SIMPLETERM_HOOK_TEST_IDBIN="",
                                SIMPLETERM_HOOK_TEST_IDTOP=str(os.getpid()), SIMPLETERM_HOOK_TEST_AGENTRUN=json.dumps(run)), **(extra or {})))
            t0 = time.time()
            p = s.popen(chain[0], executable=str(BIN), stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                        env=e, cwd=str(s.tmp))
            out, _ = p.communicate(stdin.encode(), timeout=90)
            return p.returncode, out.decode("utf-8", "replace").strip(), time.time() - t0

        def cx_perm(sid):
            return json.dumps({"session_id": sid, "turn_id": "t1", "cwd": "/w/api", "hook_event_name": "PermissionRequest",
                               "tool_name": "Bash", "tool_input": {"command": "rm -rf build"}, "permission_mode": "default"})
        quiet = [  # (sid, the stand-ins from the top, the hook's arguments, its input)
            ("nt-agy-claude", [["agy", "--dangerously-skip-permissions"], ["zsh", "-c", "claude -p review"], ["claude", "-p", "review"]],
             ["claude"], v2_perm(session="nt-agy-claude")),
            ("nt-claude-codex", [["claude", "--model", "opus"], ["bash", "-c", "codex exec fix it"], ["codex", "exec", "fix it"]],
             ["codex"], cx_perm("nt-claude-codex")),
            ("nt-codex-agy", [["codex", "--no-daemon"], ["sh", "-c", "agy -p go"], ["agy", "-p", "go"]],
             ["agy", "PreToolUse"], agy_input(tool="ask_question", args={"questions": [{"question": "Which one?"}]},
                                              extra={"conversationId": "nt-codex-agy"})),
            ("nt-gemini-claude", [["gemini"], ["zsh", "-c", "claude -p x"], ["claude", "-p", "x"]], ["claude"], v2_perm(session="nt-gemini-claude")),
            ("nt-grok-claude", [["grok", "agent", "leader"], ["claude", "-p", "review"]], ["claude"], v2_perm(session="nt-grok-claude")),
            ("nt-claude-claude", [["claude"], ["zsh", "-c", "claude"], ["claude"]], ["claude"], v2_perm(session="nt-claude-claude")),
            ("hl-claude-p", [["claude", "-p", "fix it"]], ["claude"], v2_perm(session="hl-claude-p")),
        ]
        for sid, chain, hook, stdin in quiet:
            code, out, took = agent_run(chain, hook, stdin)
            want = '{"decision":"allow"}' if hook[0] == "agy" else ""
            s.check("nested %s: the hook ends at once and prints %s" % (sid, want or "nothing"), code == 0 and out == want and took < 4,
                    "%s %r %.1f s" % (code, out[-200:], took))
        # A session started as another's worker in a pane or tab of its own (SIMPLETERM_SUBAGENT=1, or a team's name in
        # SIMPLETERM_TEAM): no agent stands above it in the process table, and it is as a nested one all the same.
        workers = [
            ("wk-sub-claude", {"SIMPLETERM_SUBAGENT": "1"}, [["claude", "--model", "opus"]], ["claude"], v2_perm(session="wk-sub-claude")),
            ("wk-team-codex", {"SIMPLETERM_TEAM": "lead-a"}, [["codex", "--no-daemon"]], ["codex"], cx_perm("wk-team-codex")),
            ("wk-sub-agy", {"SIMPLETERM_SUBAGENT": "1"}, [["agy"]], ["agy", "PreToolUse"],
             agy_input(tool="ask_question", args={"questions": [{"question": "Which one?"}]}, extra={"conversationId": "wk-sub-agy"})),
        ]
        for sid, extra, chain, hook, stdin in workers:
            code, out, took = agent_run(chain, hook, stdin, extra)
            want = '{"decision":"allow"}' if hook[0] == "agy" else ""
            s.check("subordinate %s: the hook ends at once and prints %s" % (sid, want or "nothing"), code == 0 and out == want and took < 4,
                    "%s %r %.1f s" % (code, out[-200:], took))
        agent_run([["claude", "--model", "opus"]], ["claude"], cc_event("wk-sub-claude", "Stop", last_assistant_message="done", transcript_path="/nonexistent/t.jsonl"),
                  {"SIMPLETERM_SUBAGENT": "1"})
        # The user switched the bell of one on by hand (a line of its own); another's is off.
        write(s.home / ".simpleterm" / "session-alerts", "v=1\nagent\tclaude-code\tv=1\n" + "".join(
            "claude-code\t%s\t-\t%s\t%d\n" % (sid, level, time.time()) for sid, level in (("wk-bell-on", "needs-reply"), ("wk-bell-off", "none"))))
        for sid in ("wk-bell-on", "wk-bell-off"):
            agent_run([["claude", "--model", "opus"]], ["claude"], cc_event(sid, "Stop", last_assistant_message="Which one?", transcript_path="/nonexistent/t.jsonl"),
                      {"SIMPLETERM_SUBAGENT": "1"})
        # A sub-agent of a tab's session (agent_id, the same process) asks on its session's screen (if/event-v2-turn#sub):
        # with no window nothing is sent; its start is told.
        code, out, took = agent_run([["claude", "--model", "opus"]], ["claude"], v2_perm(session="sa-claude-sub", agent_id="a1b2c3", agent_type="Explore"))
        s.check("nested: a sub-agent's request ends at once and prints nothing", code == 0 and out == "" and took < 4, "%s %r %.1f s" % (code, out[-200:], took))
        agent_run([["claude", "--model", "opus"]], ["claude"], json.dumps({"session_id": "sa-claude-sub", "cwd": "/w", "hook_event_name": "SubagentStart",
                                                                            "agent_id": "a1b2c3", "agent_type": "Explore"}))
        agent_run([["claude", "-p", "fix it"]], ["claude"], cc_event("hl-claude-p", "Stop", last_assistant_message="fixed it", transcript_path="/nonexistent/t.jsonl"))

        def states(sid):
            return [(r.get("plain_json") or {}).get("st") for r in ingests(s, "state", tctl) if (r.get("plain_json") or {}).get("sid") == sid]
        wait_for(lambda: "sub_start" in states("sa-claude-sub") and [r for r in ingests(s, "done", tctl) if (r.get("plain_json") or {}).get("sid") == "hl-claude-p"], 30)
        s.settle("the nested runs")
        got = plains()
        s.check("nested: no request of a nested agent or of a run of one prompt is sent",
                not [sid for sid, *_ in quiet if sid in got] and not [r for r in ingests(s, None, tctl) if (r.get("plain_json") or {}).get("sid") in
                                                                       {q[0] for q in quiet[:-1]}], str(sorted(got)))
        s.check("subordinate: nothing of a worker session is sent, its turn's end neither",
                not [r for r in ingests(s, None, tctl) if (r.get("plain_json") or {}).get("sid") in {w[0] for w in workers}], str(sorted(got)))
        bell = {(r.get("plain_json") or {}).get("sid") for r in ingests(s, "done", tctl)}
        s.check("subordinate: a worker whose bell the user switched on is told as any session, one whose bell is off is not",
                "wk-bell-on" in bell and "wk-bell-off" not in bell, str(sorted(str(b) for b in bell)))
        s.check("nested: a sub-agent of a tab's session sends no request without a window, and its start is told",
                "sa-claude-sub" not in got and "sub_start" in states("sa-claude-sub"), "%s %s" % (str(got.get("sa-claude-sub"))[:200], states("sa-claude-sub")))
        s.check("nested: a run of one prompt tells its turn's end",
                bool([r for r in ingests(s, "done", tctl) if (r.get("plain_json") or {}).get("sid") == "hl-claude-p"]), s.log_text()[-300:])
        log = s.log_text()
        s.check("nested: the log names why a request was not sent",
                "skip nested under=agy PermissionRequest" in log and "skip nested under=claude PermissionRequest" in log
                and "skip headless PermissionRequest" in log and "skip subordinate PermissionRequest" in log, log[-800:])
    finally:
        tun.terminate()
        tun.wait(5)


# --- Tunnel-first routing (SimpleTerm if/ssh-tunnel-http#routing; if/relay-http#fast) ---------------------------


def closed_url():
    probe = __import__("socket").socket()
    probe.bind(("127.0.0.1", 0))
    port = probe.getsockname()[1]
    probe.close()
    return "http://127.0.0.1:%d" % port


def route_links(s, tctl=None, route=None, tunnel_opts=None, relays=((LINK_A, None), (LINK_B, None)), dead=False):
    """The app's tunnel (answering with the routing fields in route) and relay links."""
    links = [(r, dict({}, **(o or {}))) for r, o in relays]
    if tctl or dead:
        links.insert(0, (LINK_T, {"kind": "tunnel", "relay_url": closed_url() if dead else tctl.url}))
    s.setup(links)
    if tctl and not dead:
        tctl("/_ctl/reset", {})
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown", route=route or {}, **(tunnel_opts or {}))}})


def by_link(recs):
    """The events by the link they came for; not a list of sessions (/v1/seats), which is of a host and may come at any time."""
    out = {}
    for r in recs:
        if "link" in r:
            out.setdefault(r["link"], []).append(r)
    return out


def t_tunnel_routing(s):
    """A done goes to the app's tunnel first; the tunnel's answer says which relay links still get it: not the device's
    own (skip_relay_links). A relay link left gets it at once, with fast where nothing will tell the relay it was seen;
    after an app that does not route it gets it as before, without fast. Fields no app answers now (skip_all_relays,
    hold_sec) route nothing, and the hook asks the tunnel nothing more (no /v1/hold-check)."""
    tun, tctl = s.spawn_mock()
    n = [0]
    try:
        def done(what, notunnel=False, **kw):
            route_links(s, None if notunnel else tctl, **kw)
            n[0] += 1
            # The session at all: a done goes to the relay links (needs-reply keeps it back).
            al_all(s, ("claude-code", "s-route-%d" % n[0]))
            stop = json.dumps({"session_id": "s-route-%d" % n[0], "cwd": "/w/proj", "hook_event_name": "Stop", "stop_hook_active": False,
                               "last_assistant_message": "done"})
            s.run("claude", stop)
            s.settle("the done's sends (%s)" % what)
            t = ingests(s, "done", tctl) if not (kw.get("dead") or notunnel) else []
            return t, by_link(ingests(s, "done"))

        def fast_of(recs):
            return [(r.get("body") or {}).get("fast") for r in recs]

        A, B = LINK_A["id"], LINK_B["id"]
        t, r = done("skip one", route={"skip_relay_links": [A]})
        s.check("routing: skip_relay_links leaves that link out; the other gets it with fast",
                len(t) == 1 and A not in r and fast_of(r.get(B, [])) == [True], "%s %s" % (list(r), fast_of(r.get(B, []))))
        t, r = done("legacy app")
        s.check("routing: an app that does not route: every relay link, without fast (the relay waits for seen)",
                len(t) == 1 and fast_of(r.get(A, [])) == [None] and fast_of(r.get(B, [])) == [None], str({k[:8]: fast_of(v) for k, v in r.items()}))
        t, r = done("dead tunnel", dead=True)
        s.check("routing: no tunnel took it: every relay link with fast", fast_of(r.get(A, [])) == [True] and fast_of(r.get(B, [])) == [True],
                str({k[:8]: fast_of(v) for k, v in r.items()}))
        t, r = done("no tunnel link", notunnel=True)
        s.check("routing: no tunnel to ask: every relay link, without fast (the app may still say it showed it)",
                fast_of(r.get(A, [])) == [None] and fast_of(r.get(B, [])) == [None], str({k[:8]: fast_of(v) for k, v in r.items()}))
        t, r = done("fields no app answers now", route={"skip_all_relays": True, "hold_sec": 30})
        late = [x["received"] - t[0]["received"] for x in r.get(A, []) + r.get(B, [])] if t else []
        s.check("routing: skip_all_relays and hold_sec route nothing: every relay link at once, without fast, no hold",
                len(t) == 1 and fast_of(r.get(A, [])) == [None] and fast_of(r.get(B, [])) == [None] and len(late) == 2 and max(late) < 5
                and "hold" not in s.log_text(), "%s %s %s" % ({k[:8]: fast_of(v) for k, v in r.items()}, late, s.log_text()[-300:]))
    finally:
        tun.terminate()
        tun.wait(5)


def t_tunnel_first_waits(s):
    """A request that waits (Claude Code's permission, simpleterm ask) goes to the tunnel first and is waited on there at
    once: a relay that holds its answer seconds holds up nothing, and still hears how it ended. A relay link the tunnel
    leaves out gets nothing at all: no request, no poll, no end."""
    tun, tctl = s.spawn_mock()
    try:
        A, B = LINK_A["id"], LINK_B["id"]

        def perm(session):
            p = s.start("claude", perm_input(session=session))
            rc, out, err, el = s.finish(p)
            beh = (decision_json(out) or {}).get("hookSpecificOutput", {}).get("decision", {}).get("behavior")
            return beh, time.time(), out + err

        def res_of(recs):
            return [(ask_res(r).get("out"), r["body"].get("rrid")) for r in recs]

        # The app decides at once; the phone's relay holds its answer 6 s.
        route_links(s, tctl, tunnel_opts={"decision": "allow", "after": 0.3}, relays=((LINK_A, {"ingest_delay": 6}),))
        beh, ended, txt = perm("route-1")
        # The relay records a request once it has answered (6 s); its end too. Waited for, not settled (Windows).
        ra = wait_for(lambda: [r for r in ingests(s, "permission") if "responded" in r], 30) or []
        wait_for(lambda: ingests(s, "resolved"), 30)
        s.settle("the ends")
        s.check("first waits: the tunnel's decision counts before the relay has answered", beh == "allow" and ra and "responded" in ra[0]
                and ended < ra[0]["responded"], "%s %s %s" % (beh, [(round(ended - r["received"], 2), r.get("responded")) for r in ra], txt[-300:]))
        # wait_sec: on every decidable copy, the seconds from its ts until the hook stops waiting (claude_wait 540).
        ws = [(r.get("plain_json") or {}).get("wait_sec") for r in ingests(s, "permission", tctl) + ra]
        s.check("first waits: every decidable copy says how long its hook waits (wait_sec)", ws == [540, 540], str(ws))
        s.check("first waits: the relay that was in flight hears the end (other), naming its rid",
                res_of(ingests(s, "resolved")) == [("other", ra[0]["body"]["rid"] if ra else None)] and (ra[0].get("body") or {}).get("fast") is None,
                str(res_of(ingests(s, "resolved"))))
        # skip_relay_links: the device's own relay link gets nothing, the other phone's gets it with fast and decides.
        route_links(s, tctl, route={"skip_relay_links": [A]}, tunnel_opts={"push": "suppressed"},
                    relays=((LINK_A, {"decision": "deny", "after": 0.3}), (LINK_B, {"decision": "allow", "after": 1})))
        beh, ended, txt = perm("route-3")
        s.settle("the ends")
        recs = by_link(s.records())
        rb = [r for r in recs.get(B, []) if r["path"] == "/v1/ingest" and r["body"]["ev"] == "permission"]
        s.check("first waits: skip_relay_links: that relay gets nothing; the other with fast decides and hears applied",
                beh == "allow" and A not in recs and rb and rb[0]["body"].get("fast") is True
                and res_of([r for r in recs.get(B, []) if r["path"] == "/v1/ingest" and r["body"]["ev"] == "resolved"]) == [("applied", rb[0]["body"]["rid"])],
                "%s %s %s" % (beh, list(recs), txt[-300:]))
        # No tunnel takes it: the relay gets it with fast, and its decision counts.
        route_links(s, dead=True, relays=((LINK_A, {"decision": "allow", "after": 0.3}),))
        beh, ended, txt = perm("route-4")
        s.settle("the ends")
        ra = ingests(s, "permission")
        s.check("first waits: a dead tunnel: the relay gets it with fast and decides", beh == "allow" and ra and ra[0]["body"].get("fast") is True
                and ra[0]["body"].get("wait"), "%s %s" % (beh, [r.get("body") for r in ra]))
        # simpleterm ask: the same, and the terminal's question is not held up either.
        route_links(s, tctl, tunnel_opts={"decision": "allow", "after": 0.3}, relays=((LINK_A, {"ingest_delay": 6}),))
        rc, out, err, el = ask_finish(ask_start(s, "Deploy?", "--timeout", "40"))
        ended = time.time()
        ra = wait_for(lambda: [r for r in ingests(s, "permission") if "responded" in r], 30) or []
        wait_for(lambda: ingests(s, "resolved"), 30)
        s.settle("the ends")
        s.check("first waits: ask: the app's answer counts before the relay has answered, and the relay hears other",
                rc == 0 and ra and "responded" in ra[0] and ended < ra[0]["responded"] and res_of(ingests(s, "resolved")) == [("other", ra[0]["body"]["rid"])],
                "%s %s %s %r" % (rc, [(round(ended - r["received"], 2), r.get("responded")) for r in ra], res_of(ingests(s, "resolved")), err[-300:]))
        ws = [(r.get("plain_json") or {}).get("wait_sec") for r in ingests(s, "permission", tctl) + ra]
        s.check("first waits: ask --timeout 40: wait_sec 40 on every copy", ws == [40, 40], str(ws))
        # --require-remote, the tunnel is gone and the relay refuses: nobody can answer, at once.
        route_links(s, dead=True, relays=((LINK_A, {"refuse": {"permission": 503}}),))
        rc, out, err, el = ask_finish(ask_start(s, "Deploy?", "--require-remote", "--timeout", "40"))
        s.check("first waits: ask --require-remote, a dead tunnel and a relay that refuses: exit 4 at once",
                rc == 4 and el < 20 and "nobody can answer" in err, "%s %.1fs %r" % (rc, el, err[-300:]))
        s.settle("the ends")
    finally:
        tun.terminate()
        tun.wait(5)


# --- 0.15.0: relay retries, notify --strict and standard input, ask --option -------------------------------------------

def t_notify_strict(s):
    """simpleterm notify --strict: sent while the program waits; a relay that answers 5xx or not at all is tried again, 3 times
    at most, with the same body (so the same rid: the relay pushes it once), never after a 4xx but 429; exit 1 when no link took it.
    Without --strict the program ends at once and its background child tries again."""
    def notify(*args):
        t0 = time.time()
        rc, out, err = s.cli("notify", *args)
        return rc, err, time.time() - t0

    s.setup([(LINK_A, {"push": "sent", "refuse_seq": {"notify": [502, 503]}})])
    rc, err, el = notify("--strict", "Build", "done")
    rec = ingests(s, "notify")
    s.check("notify --strict: 502, then 503, then taken: exit 0", rc == 0 and [r.get("status", 200) for r in rec] == [502, 503, 200],
            "%s %r %s" % (rc, err[-200:], [r.get("status") for r in rec]))
    s.check("notify --strict: every try the same body and rid", len(rec) == 3 and len({json.dumps(r["body"], sort_keys=True) for r in rec}) == 1
            and rec[2]["plain_json"].get("title") == "Build" and rec[2]["plain_json"].get("msg") == "done", str(rec)[:400])
    s.check("notify --strict: the tries in the log, about 2 s of pauses", "http=503 push=http503 tries=2" in s.log_text()
            and "http=200 push=sent tries=3" in s.log_text() and 1.0 < el < 15, "%.1f s %s" % (el, s.log_text()[-400:]))
    s.setup([(LINK_A, {"refuse": {"notify": 500}})])
    rc, err, el = notify("--strict", "Build")
    s.check("notify --strict: 500 every time: 3 tries, exit 1", rc == 1 and len(ingests(s, "notify")) == 3 and "no linked device took it" in err,
            "%s %r %d" % (rc, err[-300:], len(ingests(s, "notify"))))
    s.setup([(LINK_A, {"push": "sent", "refuse_seq": {"notify": [429]}})])
    rc, err, el = notify("--strict", "Build")
    s.check("notify --strict: 429, then taken: exit 0", rc == 0 and len(ingests(s, "notify")) == 2, "%s %r" % (rc, err[-200:]))
    for code in (400, 410):
        s.setup([(LINK_A, {"refuse": {"notify": code}})])
        rc, err, el = notify("--strict", "Build")
        s.check("notify --strict: %d is not tried again, exit 1" % code, rc == 1 and len(ingests(s, "notify")) == 1, "%s %r" % (rc, err[-200:]))
    # A tunnel is asked once; the relay beside it takes it: exit 0.
    tun, tctl = s.spawn_mock()
    try:
        s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "sent"})])
        tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, refuse={"notify": 503})}})
        rc, err, el = notify("--strict", "Build")
        s.check("notify --strict: a tunnel's 503 is not tried again; the relay took it", rc == 0 and len(ingests(s, "notify", tctl)) == 1
                and len(ingests(s, "notify")) == 1, "%s %r" % (rc, err[-200:]))
    finally:
        tun.terminate()
        tun.wait(5)
    s.setup([])
    rc, err, el = notify("--strict", "Build")
    s.check("notify --strict: no link: exit 1, says so", rc == 1 and "no linked device" in err, "%s %r" % (rc, err))
    # Not strict: exit 0 at once, whatever the relay says; the background child tries 3 times.
    s.setup([(LINK_A, {"refuse": {"notify": 503}})])
    rc, err, el = notify("Build", "done")
    s.settle("simpleterm notify's background tries")
    s.check("notify: exit 0 at once; the background child tries 3 times", rc == 0 and el < 2.5 and len(ingests(s, "notify")) == 3,
            "%s %.1f s %d" % (rc, el, len(ingests(s, "notify"))))


def t_notify_stdin(s):
    """simpleterm notify's body from standard input: - reads it to its end (64 KiB kept, 200 characters sent, as for a body
    argument; - on a terminal is wrong use). Without -, standard input is never read: a title-only notify in a script's
    loop (while read l; do simpleterm notify "$l"; done) leaves the loop its input, and a pipe that never ends holds
    nothing up."""
    s.setup([(LINK_A, {"push": "disabled"})])

    def sent(args, inp=None, stdin=None):
        s.ctl("/_ctl/reset", {})
        kw = {"stdin": stdin} if inp is None else {"input": inp}
        p = s.proc_run([str(BIN), "notify"] + args, env=s.env(), cwd=str(s.tmp), timeout=30, **kw)
        rec = wait_for(lambda: ingests(s, "notify"), 20)
        return p.returncode, (rec[0].get("plain_json") or {}) if rec else {}

    for name, args, inp, want in (("-", ["Build", "-"], b"line one\n  line two\n", "line one line two"),
                                  ("- in Korean", ["Build", "-"], "한글 본문\n".encode(), "한글 본문"),
                                  ("a body argument, input piped in", ["Build", "argument"], b"piped", "argument"),
                                  ("no body, input piped in", ["Build"], b"piped", ""),
                                  ("- and 300 KB", ["Build", "-"], b"x" * 300000, "x" * 200),
                                  ("- and nothing", ["Build", "-"], b"", "")):
        rc, p = sent(args, inp)
        s.check("notify stdin (%s)" % name, rc == 0 and p.get("title") == "Build" and p.get("msg") == want, "%s %r" % (rc, str(p)[:300]))
    f = write(s.tmp / "body.txt", "from a file\n")
    for args, want in ((["Build", "-"], "from a file"), (["Build"], "")):
        with open(str(f), "rb") as fh:
            rc, p = sent(args, stdin=fh)
        s.check("notify stdin: a file, %r" % args, rc == 0 and p.get("msg") == want, "%s %r" % (rc, p))
    # A pipe whose writer never ends: a title-only notify returns at once.
    s.ctl("/_ctl/reset", {})
    p = s.popen([str(BIN), "notify", "Quiet"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=s.env(), cwd=str(s.tmp))
    t0 = time.time()
    try:
        rc = p.wait(timeout=15)
    finally:
        p.stdin.close()
    el = time.time() - t0
    rec = wait_for(lambda: ingests(s, "notify"), 20)
    s.check("notify stdin: a pipe that never ends holds a title-only notify up not at all", rc == 0 and el < 1.5 and rec
            and rec[0]["plain_json"].get("msg") == "", "%s %.1f s %s" % (rc, el, str(rec)[:200]))
    if not IS_WIN:
        # A script's loop keeps its input: one notify per line, from a pipe and from a file.
        lines = write(s.tmp / "hosts.txt", "one\ntwo\nthree\n")
        for how, script in (("a pipe", 'printf "one\\ntwo\\nthree\\n" | while read l; do "$0" notify "$l"; done'),
                            ("a file", 'while read l; do "$0" notify "$l"; done < "$1"')):
            s.ctl("/_ctl/reset", {})
            p = s.proc_run(["/bin/sh", "-c", script, str(BIN), str(lines)], env=s.env(), cwd=str(s.tmp), timeout=60, stdin=subprocess.DEVNULL)
            wait_for(lambda: len(ingests(s, "notify")) >= 3, 20)
            s.settle("the loop's notifications (%s)" % how)
            got = sorted((r.get("plain_json") or {}).get("title") for r in ingests(s, "notify"))
            s.check("notify in a while-read loop over %s: one per line" % how, p.returncode == 0 and got == ["one", "three", "two"],
                    "%s %s" % (p.returncode, got))
        s.ctl("/_ctl/reset", {})
        rc, tty = notify_pty(s, ["notify", "Build", "-"])
        s.check("notify stdin: - on a terminal is wrong use", rc == 2 and b"standard input" in tty, "%s %r" % (rc, tty[-300:]))
        rc, tty = notify_pty(s, ["notify", "Build"])
        s.check("notify stdin: a terminal is not read", rc == 0 and wait_for(lambda: ingests(s, "notify"), 20), "%s %r" % (rc, tty[-300:]))
    rc, out, err = s.cli("notify", "--help")
    s.check("notify --help", rc == 0 and "--strict" in out and "standard input" in out, out[-400:])


def t_ask_option(s):
    """simpleterm ask --option: one choice each, commas and all, 2 or 3 of them; not with --choices."""
    tun, tctl = s.spawn_mock()
    try:
        ask_links(s, tctl, {"decisions": [{"decision": "allow", "after": 1, "dext": {"act": "answer", "answers": [{"q": 0, "pick": [1]}]}}]})
        rc, out, err, el = ask_finish(ask_start(s, "계속할까요?", "--option", "Yes, proceed", "--option", "No, wait a moment", "--title", "deploy"))
        s.check("ask --option: the app's pick is printed whole, comma and all", rc == 0 and out == "No, wait a moment\n", "%s %r %r" % (rc, out, err[-300:]))
        t_req = ingests(s, "question", tctl)
        q = (((t_req[0].get("plain_json") or {}).get("req") or {}).get("ask") or {}).get("qs") if t_req else None
        s.check("ask --option: the question's options", q == [{"q": "계속할까요?", "h": "deploy", "multi": False, "free": False,
                "opts": [{"l": "Yes, proceed"}, {"l": "No, wait a moment"}]}], str(q))
        s.settle("the ends")
    finally:
        tun.terminate()
        tun.wait(5)
    s.setup([(LINK_A, {})])
    for args, why in ((["x", "--option", "a"], "2 or 3 times"), (["x", "--option", "a", "--option", "b", "--option", "c", "--option", "d"], "2 or 3 times"),
                      (["x", "--option", "a", "--option", "b", "--choices", "c,d"], "do not go together"),
                      (["x", "--option", "Yes", "--option", "yes"], "twice"), (["x", "--option"], "needs a value")):
        rc, out, err = s.cli("ask", *args)
        s.check("ask --option %r: exit 2, %s" % (args[1:], why), rc == 2 and why in err and "usage: simpleterm ask" in err, "%s %r" % (rc, err[-300:]))
    s.check("ask --option: nothing sent for wrong use", not ingests(s), str(ingests(s))[:200])
    rc, out, err = s.cli("ask", "--help")
    s.check("ask --help names --option", rc == 0 and "--option <choice>" in out, out[-500:])


def t_opencode_interrupt(s):
    """OpenCode's session.execution.interrupted (Esc): for a child session its subagent's end (SubagentStop), for the session's
    own turn the turn's end as an interrupt (StopCancelled): the state goes idle with turn.end interrupt, and no done goes
    anywhere. A turn that succeeds still has its done."""
    if not NODE or IS_WIN:
        return
    d = str(s.tmp)
    ev = lambda n, kind, sid: {"event": {"id": "evi_%d" % n, "type": "session.execution." + kind, "location": {"directory": d}, "data": {"sessionID": sid}}}
    sess = {"ses_m": {"title": "Main"}, "ses_c": {"title": "Look around", "parentID": "ses_m", "agent": "explore"}}
    # What the plugin runs the hook with.
    s.setup([(LINK_A, {"push": "disabled"})])
    hook, cap, got = oc_capture_hook(s)
    node_plugin(s, "v2", {"directory": d, "wait": 5000, "env": {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_OC_HOOK": str(hook), "SIMPLETERM_OC_CAPTURE": str(cap)},
                          "sessions": sess, "steps": [ev(1, "started", "ses_m"), ev(2, "started", "ses_c"), {"sleep": 300}, ev(3, "interrupted", "ses_c"),
                                                      {"sleep": 300}, ev(4, "interrupted", "ses_m")]})
    names = [(i.get("hook_event_name"), i.get("session_id"), i.get("agent_id")) for _, i in got()
             if str(i.get("hook_event_name")).startswith(("UserPrompt", "Subagent", "Stop"))]
    # (Each session has its own lane: the main session's and the child's hooks may come in either order.)
    s.check("opencode interrupt: a child's is SubagentStop, the session's own StopCancelled, no Stop",
            sorted(map(str, names)) == sorted(map(str, [("UserPromptSubmit", "ses_m", None), ("SubagentStart", "ses_m", "ses_c"),
                                                        ("SubagentStop", "ses_m", "ses_c"), ("StopCancelled", "ses_m", None)])), str(names))
    # A child session that could not be read at first is one all the same: its request names its parent.
    hook, cap, got = oc_capture_hook(s)
    asks = {"event": {"id": "evi_9", "type": "permission.asked", "location": {"directory": d},
                      "data": {"id": "per_9", "sessionID": "ses_c", "action": "bash", "resources": ["make"]}}}
    node_plugin(s, "v2", {"directory": d, "wait": 5000, "env": {"SIMPLETERM_HOOK_TEST": "1", "SIMPLETERM_OC_HOOK": str(hook), "SIMPLETERM_OC_CAPTURE": str(cap)},
                          "sessions": sess, "fails": {"ses_c": 1}, "steps": [asks, {"sleep": 800}]})
    names = [(i.get("session_id"), i.get("parent_session_id")) for _, i in got() if i.get("hook_event_name") == "PermissionRequest"]
    s.check("opencode: a child session that could not be read at first names its parent", names == [("ses_c", "ses_m")], str(names))
    # The program itself: running, then idle as an interrupt; no done.
    tun, tctl = s.spawn_mock()
    try:
        for name, end, want_done in (("interrupted", "interrupted", False), ("succeeded", "succeeded", True)):
            s.setup([(LINK_T, {"kind": "tunnel", "relay_url": tctl.url}), (LINK_A, {"push": "disabled"})])
            tctl("/_ctl/reset", {})
            tctl("/_ctl/config", {"links": {LINK_T["id"]: dict(LINK_T, unknown_error="unknown")}})
            node_plugin(s, "v2", {"directory": d, "wait": 5000, "sessions": {"ses_m": {"title": "Main"}},
                                  "steps": [ev(10, "started", "ses_m"), {"sleep": 1200}, ev(11, end, "ses_m")]})
            s.settle("the plugin's hooks (%s)" % name)
            states = [((r.get("plain_json") or {}).get("st"), ((r.get("plain_json") or {}).get("turn") or {}).get("end")) for r in ingests(s, "state", tctl)]
            done = ingests(s, "done") + ingests(s, "done", tctl)
            if want_done:
                s.check("opencode interrupt: a turn that succeeds is done", done, str(states))
            else:
                s.check("opencode interrupt: running, then idle as an interrupt", states[:1] == [("running", None)] and states[-1:] == [("idle", "interrupt")],
                        str(states))
                s.check("opencode interrupt: no done to a relay or the app", not done, str(done)[:300])
    finally:
        tun.terminate()
        tun.wait(5)


def t_hang(s):
    """Not a case of a run: t_watchdog runs it, in a run of its own. It hangs, as does a process it started."""
    p = s.popen([sys.executable, "-I", "-c", "import time\ntime.sleep(600)", str(s.tmp)])
    print("t_hang started %d" % p.pid, flush=True)
    threading.Event().wait()


def t_watchdog(s):
    """A case that hangs ends the run in time, with exit code 1: the output names the case, where its thread stands and
    the process it left, and that process is ended."""
    cmd = [sys.executable, "-I"] + PY_FLAGS + [str(HERE / "run_tests.py"), "--bin", str(BIN), "--only", "t_hang", "--case-limit", "3"]
    env = dict(os.environ, TMPDIR=str(s.tmp), TEMP=str(s.tmp), TMP=str(s.tmp))
    env.pop("GITHUB_ACTIONS", None)
    t0 = time.monotonic()
    p = s.proc_run(cmd + (["--openssl", s.openssl] if s.openssl else []), env=env, timeout=240, stdin=subprocess.DEVNULL)
    el = time.monotonic() - t0
    out, err = p.stdout.decode("utf-8", "replace"), p.stderr.decode("utf-8", "replace")
    pid = (re.search(r"t_hang started (\d+)", out) or [None, "0"])[1]
    s.check("watchdog: a case that hangs ends the run with exit code 1", p.returncode == 1 and "TOTAL FAILURES" not in out,
            "rc %s after %.0f s; %s" % (p.returncode, el, (out + err)[-800:]))
    s.check("watchdog: it names the case", "== HANG: t_hang has taken" in err and "under way: t_hang for" in err, err[:800])
    s.check("watchdog: it shows where the case's thread stands", re.search(r'run_tests\.py", line \d+ in t_hang\b', err), err[-1500:])
    s.check("watchdog: it lists the process the case left", pid != "0" and re.search(r"(?m)^   %s \(\d+\) " % pid, err), "pid %s; %s" % (pid, err[-1500:]))
    s.check("watchdog: that process is ended", wait_for(lambda: not pid_alive(pid), 10), pid)


TESTS = [t_vectors, t_background, t_allow_deny, t_codex_allow, t_invalid_dmac, t_timeout, t_multi_link,
         t_tunnel, t_revoked, t_simpleterm_gating, t_hook_needs, t_local_answer, t_same_second_prompt, t_notifications, t_background_work, t_background_work_kinds, t_teammates, t_background_screen_values, t_background_screen_clear, t_words_ring_nobody, t_question_while_background, t_copilot_session_end, t_usage_ask_deadline, t_servers, t_interrupt, t_notified, t_user_prompt_old_tasks, t_schedules, t_schedule_end, t_done_delay, t_background_events_and_badges, t_small_audit_fixes, t_codex_goal, t_agent_gone, t_run_limit, t_events,
         t_hostile_input, t_log, t_commands, t_command_ended, t_argv, t_release_build, t_versions_rule, t_release_notes, t_changelog_rule, t_release_check, t_ci_gate, t_cli, t_image_preview, t_watch, t_usage_read, t_usage_active, t_usage_vendor, t_setup, t_doctor, t_admin, t_install, t_opencode_sub,
         t_usage_claude, t_usage_window, t_usage_claude_big, t_usage_claude_huge, t_usage_relay_policy, t_usage_delivery, t_usage_codex, t_notify,
         t_notify_no_tty, t_agy, t_agy_schedule, t_grok, t_opencode_sh, t_auth_end, t_auth_end_state, t_opencode_js, t_opencode_schedule,
         t_opencode_automation, t_opencode_tui, t_opencode_tabs, t_opencode_tab_events,
         t_v2_fixtures, t_v2_dext_vector, t_v2_decisions, t_v2_param_keys, t_v2_input_drain, t_v2_usage, t_v2_usage_ask, t_v2_usage_ask_gate, t_v2_usage_ask_refresh, t_usage_ask_refresh_vectors, t_conf_vectors, t_v2_n10, t_v2_link_results, t_relay_wait_ends, t_wait_ends_alert, t_plan_watch, t_agy_window, t_plan_approved, t_v2_link_waits, t_v2_window, t_v2_not_sent,
         t_v2_state, t_v2_state_turns, t_sub_sessions, t_sub_claude, t_sub_codex, t_sub_opencode, t_sub_agy, t_sub_grok, t_sub_grok_1, t_sub_copilot, t_v2_sessions, t_v2_mux, t_v2_tab, t_v2_opencode_js, t_copilot, t_copilot_schedules,
         t_v2_versions, t_v2_claude_question_once, t_alerts_vectors, t_alerts_file, t_alerts_relay, t_relay_cost,
         t_ask_remote, t_ask_devices, t_ask_choices, t_ask_timeout, t_ask_signal, t_ask_unreachable, t_ask_args, t_ask_tty,
         t_notify_strict, t_notify_stdin, t_ask_option, t_opencode_interrupt,
         t_replay_reconnect, t_daemon_tabid, t_tunnel_routing, t_tunnel_first_waits, t_watchdog]

# Seconds a settle on Windows waits after the last process and relay request (Suite.settle).
WIN_QUIET = 1

# The cases a Windows run leaves out, and why: they need what only a POSIX system has (main prints them).
WIN_SKIP = {
    "t_notify": "it needs a pseudo-terminal (t_notify_no_tty runs)",
    "t_copilot_session_end": "it needs a pseudo-terminal",
    "t_usage_active": "its stand-in agent is a #!/bin/sh script",
    "t_usage_ask_deadline": "its stand-in agent is a #!/bin/sh script",
    "t_v2_usage_ask": "its stand-in agents are #!/bin/sh scripts",
    "t_v2_usage_ask_gate": "its stand-in agents are #!/bin/sh scripts (native-install links)",
    "t_v2_usage_ask_refresh": "its stand-in agents are #!/bin/sh scripts",
    "t_agy_window": "its tmux and ps stand-ins are #!/bin/sh scripts with POSIX process data (tab_bin)",
    "t_plan_watch": "its tmux, herdr and ps stand-ins are #!/bin/sh scripts with POSIX process data (tab_bin)",
    "t_plan_approved": "its tmux, herdr and ps stand-ins are #!/bin/sh scripts with POSIX process data (tab_bin)",
    "t_v2_tab": "its ps, tmux and herdr stand-ins are #!/bin/sh scripts with POSIX process data (tab_bin)",
    "t_ask_tty": "it needs a pseudo-terminal",
}

# The user's folders on Windows that a hook's environment points into the suite's folder (win_env); the
# system's own are kept.
WIN_KEEP = ("SystemRoot", "windir", "SystemDrive", "ComSpec", "PATHEXT", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432",
            "CommonProgramFiles", "CommonProgramFiles(x86)", "CommonProgramW6432", "ProgramData", "OS",
            "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS", "USERNAME", "USERDOMAIN", "COMPUTERNAME")


def win_env(home, tmp, first=None):
    """The environment of a program on Windows whose every folder of the user's (HOME, USERPROFILE, HOMEDRIVE and
    HOMEPATH, APPDATA, LOCALAPPDATA, TEMP, TMP) is inside `home` and `tmp`, the system's as they are; PATH the
    folder `first` and the system's (no agent the user installed), modules the system's only."""
    home = Path(home)
    roaming, local = home / "AppData" / "Roaming", home / "AppData" / "Local"
    for d in (roaming, local):
        d.mkdir(parents=True, exist_ok=True)
    drive, rest = os.path.splitdrive(str(home))
    env = {k: os.environ[k] for k in WIN_KEEP if k in os.environ}
    env.update({"HOME": str(home), "USERPROFILE": str(home), "HOMEDRIVE": drive, "HOMEPATH": rest or "\\",
                "APPDATA": str(roaming), "LOCALAPPDATA": str(local), "TEMP": str(tmp), "TMP": str(tmp),
                "PSModulePath": win_system32(r"WindowsPowerShell\v1.0\Modules"),
                "PATH": os.pathsep.join(([str(first)] if first else []) + [
                    win_system32(), os.environ.get("SystemRoot") or r"C:\Windows",
                    win_system32(r"WindowsPowerShell\v1.0"), win_system32("Wbem")])})
    return env


def openssl_fault(path):
    """Why the mock relay cannot use the openssl at `path`, None when it can: it enciphers and deciphers the protocol's
    test vector (AES-256-CBC, no more than OpenSSL 1.1 has). One that cannot fails some fifty checks all over the run."""
    plain, ct = V_PLAIN.encode("utf-8"), base64.b64decode(V_CT)
    for mode, given, want in (("-e", plain, ct), ("-d", ct, plain)):
        try:
            p = subprocess.run([path, "enc", mode, "-aes-256-cbc", "-K", V_ENC, "-iv", V_IV], input=given, capture_output=True, timeout=30)
        except (OSError, subprocess.SubprocessError) as e:
            return repr(e)
        if p.returncode != 0 or p.stdout != want:
            return "enc %s gives exit code %d, %d bytes (%d expected) %r" % (mode, p.returncode, len(p.stdout), len(want), p.stderr[-200:])
    return None


# Tests that keep the CPU busy: at most so many suites run one at a time, so the others' timed checks do not run on a
# machine loaded far past its cores (the full matrix runs ten suites at once).
HEAVY = {"t_v2_window": threading.Semaphore(3)}


def leftovers():
    """What the run left running: this run's processes (ours(): the suites' groups and folders, and
    this run's own group, if it has one, but for this process and its `ps`)."""
    rows = observe(command=True)
    if rows is None:
        return ["(ps failed: cannot tell)"]
    return ["%d %s" % (pid, r[4][:140]) for pid, r in sorted(ours(rows, groups=own_group()).items())]


def run_suite(suite, cases, lock):
    """Runs cases of the shared list until it is empty."""
    while True:
        with lock:
            if not cases:
                break
            t = cases.pop(0)
        sem = HEAVY.get(t.__name__)
        if sem:
            sem.acquire()
        suite.case = t.__name__
        t0 = time.time()
        UNDER_WAY[suite] = (t.__name__, time.monotonic())
        for step in (lambda: t(suite), suite.reap, suite.tidy, suite.screen_report):
            try:
                step()
            except Exception as e:  # report and continue with the next case
                import traceback
                suite.check("%s raised" % t.__name__, False, repr(e) + " " + traceback.format_exc()[-500:])
        del UNDER_WAY[suite]
        if sem:
            sem.release()
        TIMES[t.__name__] = time.time() - t0
        if os.environ.get("CI"):
            print("   %s done in %.0f s (%s)" % (t.__name__, TIMES[t.__name__], suite.name), file=sys.stderr, flush=True)
    # Every hook output of every case, not one case's: Claude Code drops a whole terminalSequence for one sequence
    # outside its allowlist, and an output check alone never sees that.
    if suite.seq_n:
        suite.check("terminalSequence allowlist: %d hook outputs checked" % suite.seq_n, True)


TIMES = {}  # case -> seconds
UNDER_WAY = {}  # suite -> (the case it runs, time.monotonic() at its start)


# --- a run that hangs ----------------------------------------------------------------
# The longest case takes 5 minutes on a CI machine (Windows) and the run 7. A job that the CI ends at its own limit
# (test.yml) tells nothing, not even its log when the machine is what hangs: the run ends itself before that.
CASE_LIMIT = 15 * 60
RUN_LIMIT = 30 * 60


def bounded(fn, seconds, default=None):
    """fn(), or `default` when it takes longer than `seconds` (left behind then, on its own thread) or raises."""
    got = []
    th = threading.Thread(target=lambda: got.append(fn()), daemon=True)
    th.start()
    th.join(seconds)
    return got[0] if got else default


def run_processes():
    """'pid (parent pid) command' lines of what this run started, for hang_report()."""
    rows = bounded(lambda: observe(command=True), 30)
    if rows is not None:
        return ["%d (%d) %s" % (pid, r[1], r[4][:200]) for pid, r in sorted(ours(rows, groups=own_group()).items())]
    if not IS_WIN:
        return ["(ps did not answer)"]
    # (The program's name only. What ended has left its children under its id.)
    rows, under = win_snapshot(), {os.getpid()}
    for _ in range(8):
        under.update(pid for pid, ppid, _ in rows if ppid in under)
    return ["(no list of the commands: PowerShell did not answer)"] + [
        "%d (%d) %s" % r for r in sorted(rows) if r[0] in under or r[2].lower().startswith("simpleterm")]


def hang_report(why):
    """What a run that hangs says before it ends: why, the cases under way, where every thread stands, the processes
    it started and the checks that failed so far."""
    def say(text):
        print(text, file=sys.stderr, flush=True)
    now = time.monotonic()
    say("== HANG: %s" % why)
    if os.environ.get("GITHUB_ACTIONS"):
        print("::error title=run_tests.py hangs::%s" % why, flush=True)
    for suite, (case, t0) in sorted(UNDER_WAY.copy().items(), key=lambda kv: kv[1][1]):
        say("   under way: %s for %.0f s (%s)" % (case, now - t0, suite.name))
    say("== where every thread stands")
    faulthandler.dump_traceback(all_threads=True)
    say("== processes of this run")
    for line in run_processes():
        say("   " + line)
    bad = [r for s in SUITES[:] for r in s.results[:] if not r[1]]
    say("== failed so far: %d" % len(bad))
    for name, _, detail in bad[:20]:
        say("   FAIL %s :: %s" % (name, detail[:500]))


class Watchdog:
    """Ends a run whose case takes longer than `case_limit` seconds, or that does itself than `run_limit` (0: none), with
    a hang_report() and exit code 1. All it needs is a thread: no signals, which Windows does not have."""

    def __init__(self, case_limit, run_limit):
        self.case_limit, self.run_limit = case_limit, run_limit
        self.t0, self.over = time.monotonic(), threading.Event()

    def start(self):
        if self.run_limit:
            # Should no Python thread get to run any more.
            faulthandler.dump_traceback_later(self.run_limit + 180, exit=True)
        threading.Thread(target=self._watch, daemon=True).start()

    def stop(self):
        self.over.set()
        faulthandler.cancel_dump_traceback_later()

    def _why(self):
        now = time.monotonic()
        for case, t0 in list(UNDER_WAY.copy().values()):
            if self.case_limit and now - t0 > self.case_limit:
                return "%s has taken %.0f s (%d at most)" % (case, now - t0, self.case_limit)
        if self.run_limit and now - self.t0 > self.run_limit:
            return "the run has taken %.0f s (%d at most)" % (now - self.t0, self.run_limit)
        return None

    def _watch(self):
        while not self.over.wait(1):
            why = self._why()
            if why:
                try:
                    hang_report(why)
                    bounded(end_ours, 60)
                finally:
                    sys.stdout.flush()
                    sys.stderr.flush()
                    os._exit(1)


def own_group():
    """This run's process group, {pgid}, when this process leads it (run_in_own_group); else empty: a
    child whose setpgid failed is still in its parent's group, which may be the user's shell's or a
    pipeline's, and that group is not this run's."""
    if IS_WIN:  # no process groups there
        return set()
    g = os.getpgrp()
    return {g} if g == os.getpid() else set()


def end_ours():
    """Ends every process of this run but this one (ours(): the suites' groups and folders, and this run's group
    if it has one, own_group): TERM, then KILL to what is left a second later. The hooks a case starts lead
    sessions of their own (Suite.popen), so a TERM to the run's group does not reach them."""
    groups = own_group()
    for hard in (False, True):
        rows = observe()
        pids = ours(rows, groups=groups) if rows is not None else {}
        kill_pids(pids, hard)
        if not pids or hard:
            break
        wait_for(lambda: not ours(observe() or [], groups=groups), 1, 0.1)


def run_in_own_group(run):
    """Runs `run()` (the suites) in a child that leads its own process group, then stops that
    group. The child's processes, and the hooks the suites start in sessions of their own with
    the background sends they leave sleeping (a pause's looks for a server take 600 s), end with the run:
    each case reaps its own, and a TERM to the child (from here, when this process is ended or
    interrupted) ends them all (end_ours) before the child exits. Only the child's group is
    signalled from here: this process may share its group with others (a `python run_tests.py |
    tail` under job control), and it stays in the terminal's group (Ctrl+C reaches it). Returns
    the child's exit code. Windows has no fork or process groups: `run()` runs here, and what the
    suites started ends with it (end_ours)."""
    if IS_WIN:
        code = 1
        # Ctrl+Break ends a cancelled CI job: as Ctrl+C, so that what the run started ends too.
        signal.signal(signal.SIGBREAK, signal.default_int_handler)
        try:
            run()
        except SystemExit as e:
            code = e.code if isinstance(e.code, int) else (0 if e.code is None else 1)
        except KeyboardInterrupt:
            code = 130
        finally:
            end_ours()
            WIN_PROCS.close()
            if RUN_HOME:
                shutil.rmtree(str(RUN_HOME), ignore_errors=True)
        return code
    sys.stdout.flush()
    sys.stderr.flush()
    pid = os.fork()
    if pid == 0:
        try:
            os.setpgid(0, 0)
        except OSError:
            pass
        code = 1

        def child_term(signum, frame):
            raise KeyboardInterrupt
        signal.signal(signal.SIGTERM, child_term)
        try:
            run()
        except SystemExit as e:
            code = e.code if isinstance(e.code, int) else (0 if e.code is None else 1)
        except KeyboardInterrupt:
            code = 143
            signal.signal(signal.SIGTERM, signal.SIG_IGN)
            end_ours()
        except BaseException:
            import traceback
            traceback.print_exc()
        finally:
            sys.stdout.flush()
            sys.stderr.flush()
            os._exit(code)
    try:
        os.setpgid(pid, pid)  # whichever of parent and child gets there first
    except OSError:
        pass
    code = 1

    def term(signum, frame):
        raise KeyboardInterrupt
    # `timeout` (or any TERM) ends this process: the child's group goes with it (finally below), or it would run on
    # with nothing reading its output.
    signal.signal(signal.SIGTERM, term)
    try:
        _, status = os.waitpid(pid, 0)
        code = os.waitstatus_to_exitcode(status) if hasattr(os, "waitstatus_to_exitcode") else (status >> 8)
    except KeyboardInterrupt:
        code = 130
    finally:
        old = signal.signal(signal.SIGTERM, signal.SIG_IGN)
        try:
            os.killpg(pid, signal.SIGTERM)
            # (What does not take TERM within 5 seconds gets KILL: the child ends the hooks first, end_ours.)

            def gone():
                try:
                    os.killpg(pid, 0)
                    return False
                except OSError:
                    return True
            if not wait_for(gone, 5, 0.1):
                os.killpg(pid, signal.SIGKILL)
        except OSError:
            pass
        finally:
            signal.signal(signal.SIGTERM, old)
        try:
            os.waitpid(pid, os.WNOHANG)
        except OSError:
            pass
    return code


def build(race):
    """The program of this checkout with the test-only overrides (-tags hooktest), in a folder of the run's."""
    out = Path(tempfile.mkdtemp(prefix="st-hookbin-")) / ("simpleterm-hook" + EXE)
    env = dict(os.environ, CGO_ENABLED="1" if race else "0")
    subprocess.run(["go", "build", "-tags", "hooktest"] + (["-race"] if race else ["-trimpath"]) + ["-o", str(out), "./cmd/simpleterm-hook"], cwd=str(ROOT), env=env, check=True)
    return out


# The longest cases first, so that the last suite does not run alone at the end.
FIRST = ["t_v2_window", "t_v2_fixtures", "t_v2_n10", "t_relay_wait_ends", "t_v2_usage_ask_gate", "t_v2_usage_ask_refresh"]


def main():
    global BIN
    ap = argparse.ArgumentParser()
    ap.add_argument("--only", action="append", help="test function name (repeatable)")
    ap.add_argument("--jobs", type=int, default=max(2, min(8, (os.cpu_count() or 4) // 2)), help="suites that run side by side")
    ap.add_argument("--bin", help="the program to test, built with -tags hooktest (default: built from this checkout)")
    ap.add_argument("--race", action="store_true", help="build the program with Go's race detector")
    ap.add_argument("--openssl", help="the openssl of the mock relay (default: openssl in PATH)")
    ap.add_argument("--regen-v2", action="store_true", help="write tests/fixtures/v2/expected.json from the program and exit")
    on_ci = bool(os.environ.get("CI"))
    ap.add_argument("--case-limit", type=int, default=CASE_LIMIT if on_ci else 0,
                    help="seconds a case may take before the run ends as hung (0: no limit; default: %d on a CI machine)" % CASE_LIMIT)
    ap.add_argument("--run-limit", type=int, default=RUN_LIMIT if on_ci else 0,
                    help="seconds the run may take, likewise (default: %d on a CI machine)" % RUN_LIMIT)
    args = ap.parse_args()
    watchdog = Watchdog(args.case_limit, args.run_limit)
    watchdog.start()
    BIN = Path(args.bin).resolve() if args.bin else build(args.race)
    if args.regen_v2:
        regen_v2()
        sys.exit(0)
    if IS_WIN:
        # The run's own user folders too are its own: a process a case starts without a suite's environment gets these.
        global RUN_HOME
        RUN_HOME = Path(tempfile.mkdtemp(prefix="st-hookrun-"))
        own = win_env(RUN_HOME / "home", RUN_HOME)
        for k in ("HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA"):
            os.environ[k] = own[k]
        for k in ("CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME", "COPILOT_HOME", "XDG_CONFIG_HOME"):
            os.environ.pop(k, None)
    failed = 0
    openssl = args.openssl or shutil.which("openssl")
    fault = openssl_fault(openssl) if openssl else "not found"
    if fault:
        print("no openssl for the mock relay at %s: %s (--openssl PATH)" % (openssl or "PATH", fault))
        sys.exit(1)
    versions = RC.plugins_faults()
    print("== versions: %s" % ("ok" if not versions else "%d faults" % len(versions)))
    for p in versions:
        print("   FAIL " + p)
    failed += len(versions)
    unknown = set(args.only or ()) - {t.__name__ for t in TESTS + [t_hang]}
    if unknown:
        print("   FAIL no such case: " + ", ".join(sorted(unknown)))
        failed += len(unknown)
    cases = [t for t in TESTS + [t_hang] if t.__name__ in args.only] if args.only else TESTS[:]
    if IS_WIN:
        left_out = [t for t in cases if t.__name__ in WIN_SKIP]
        cases = [t for t in cases if t.__name__ not in WIN_SKIP]
        print("== windows: %d case(s) left out (POSIX only)" % len(left_out))
        for t in left_out:
            print("   skip %s: %s" % (t.__name__, WIN_SKIP[t.__name__]))
    cases.sort(key=lambda t: FIRST.index(t.__name__) if t.__name__ in FIRST else len(FIRST))
    suites = [Suite("suite %d" % (k + 1), openssl) for k in range(max(1, min(args.jobs, len(cases))))]
    # Before any case: the program writes under its home folder and reads the agents' settings from it.
    why = next((w for w in (s.home_gate() for s in suites) if w), None)
    print("== folders: %s" % ("inside the suites'" if why is None else "NOT the suites'"))
    if why is not None:
        print("   FAIL " + why + "\n   no case run")
        for s in suites:
            s.close()
        print("TOTAL FAILURES:", failed + 1)
        sys.exit(1)

    stop = threading.Event()
    watcher = threading.Thread(target=watch, args=(stop,), daemon=True)
    watcher.start()
    n, lock = len(cases), threading.Lock()
    # (Daemons: a run that is interrupted does not go on with the cases that are left.)
    threads = [threading.Thread(target=run_suite, args=(s, cases, lock), daemon=True) for s in suites]
    for th in threads:
        th.start()
    for th in threads:
        while th.is_alive():
            th.join(1)  # (Windows: Ctrl+C only comes through between two waits.)

    results = [r for s in suites for r in s.results]
    bad = [r for r in results if not r[1]]
    print("== %d cases: %d/%d checks passed" % (n, len(results) - len(bad), len(results)))
    for name, ok, detail in bad:
        print("   FAIL %s :: %s" % (name, str(detail)[:1500]))
    failed += len(bad)
    for s in suites:
        s.close()
    print("== slowest: " + ", ".join("%s %.0f s" % kv for kv in sorted(TIMES.items(), key=lambda kv: -kv[1])[:8]))
    # Nothing the cases started may outlive the run (each case's groups are reaped after it).
    stop.set()
    watcher.join(10)
    left = leftovers()
    print("== leftover processes: %d" % len(left))
    for p in left[:20]:
        print("   FAIL left running: " + p)
    failed += len(left)
    if not args.bin:
        shutil.rmtree(str(BIN.parent), ignore_errors=True)
    watchdog.stop()
    print("TOTAL FAILURES:", failed)
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    if IS_WIN and not sys.flags.utf8_mode:
        sys.exit(subprocess.call([sys.executable, "-I"] + PY_FLAGS + [os.path.abspath(sys.argv[0])] + sys.argv[1:]))
    sys.exit(run_in_own_group(main))
