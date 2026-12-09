#!/bin/sh
# Runs tests/run_tests.py on a Windows test PC over SSH, in a new timestamped folder
# under %USERPROFILE%\simpleterm-test (made when missing and kept between runs); the run's folder is removed at
# the end (WIN_REMOTE_KEEP=1 keeps it). Nothing else on the machine is touched: no policy, profile, PATH,
# program or service; the suite gives every hook its own HOME inside the run's folder and stops before any
# case otherwise.
#
#   tests/win-remote.sh <ssh target> [run_tests.py arguments...]
#
# The tree is this checkout's HEAD (git archive), the program is built from it here (go; WIN_ARCH=arm64 for such a
# PC). The target's SSH default shell may be cmd or PowerShell:
# every remote step is one powershell -EncodedCommand. The caller's ssh setup applies (config, agent); SSH and
# SCP may name other commands (with options). WIN_REMOTE_OUT: the local folder for the output (default: a new
# temporary folder). The remote run is
#   py -3 -I tests\run_tests.py --bin simpleterm-hook.exe --openssl "C:\Program Files\Git\usr\bin\openssl.exe" [arguments]
# with TEMP and TMP in the folder and no CLAUDE_CONFIG_DIR, CODEX_HOME, GROK_HOME or XDG_CONFIG_HOME. Never a bare
# bash or sh on the target (bash.exe there may be WSL's).
set -eu

[ $# -ge 1 ] || { echo "usage: $0 <ssh target> [run_tests.py arguments...]" >&2; exit 2; }
target=$1
shift
SSH=${SSH:-ssh}
SCP=${SCP:-scp}
# A dead connection ends a step within about 2 minutes instead of holding the run open.
SSHO='-o ServerAliveInterval=30 -o ServerAliveCountMax=4'
here=$(cd "$(dirname "$0")/.." && pwd)
name=st-hooktest-$(date +%Y%m%d-%H%M%S)-$$
local_dir=${WIN_REMOTE_OUT:-$(mktemp -d "${TMPDIR:-/tmp}/win-remote.XXXXXX")}
mkdir -p "$local_dir"

extra=''
for a in "$@"; do
  case $a in *\"* | *\'* | *\`*) echo "argument with a quote: $a" >&2; exit 2 ;; esac
  extra="$extra \"$a\""
done

# PowerShell script $1 on the target, its output on stdout.
remote_ps() {
  enc=$(printf '%s' "$1" | iconv -f UTF-8 -t UTF-16LE | base64 | tr -d '\n')
  $SSH $SSHO -n "$target" "powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand $enc"
}

pre='$ProgressPreference = "SilentlyContinue"; [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false
'

rs=''
out="$local_dir/$name.log"
fetched=0
# The run's output, once: after the run step, and from cleanup when that step did not get there (it failed, or the
# run was stopped).
fetch() {
  [ "$fetched" = 0 ] || return 0
  fetched=1
  [ -n "$rs" ] || { echo "(no out.txt)" >"$out"; : >"$out.err"; return 0; }
  $SCP $SSHO -q "$target:$rs/out.txt" "$out" || echo "(no out.txt)" >"$out"
  $SCP $SSHO -q "$target:$rs/err.txt" "$out.err" 2>/dev/null || : >"$out.err"
  echo "== output: $out"
}

cleanup() {
  trap - EXIT INT TERM
  fetch || :
  echo "== cleanup of $name"
  # The folder is found from the run's name, as it was made: the trap is set before the folder exists.
  remote_ps "$pre"'$n = "'"$name"'"; $d = Join-Path (Join-Path $env:USERPROFILE "simpleterm-test") $n
function Ours { @(Get-CimInstance Win32_Process | Where-Object { ([string]$_.CommandLine).Contains($n) -or ([string]$_.ExecutablePath).Contains($n) }) }
$o = Ours
foreach ($p in $o) { "stop " + $p.ProcessId + " " + $p.CommandLine }
$tk = Join-Path $env:SystemRoot "System32\taskkill.exe"
foreach ($p in $o) { & $tk /T /F /PID $p.ProcessId 2>&1 | Out-Null }
if ($o.Count) { Start-Sleep -Seconds 2 }
if ("'"${WIN_REMOTE_KEEP:-0}"'" -ne "1" -and (Split-Path -Leaf $d) -eq $n -and (Split-Path -Leaf (Split-Path -Parent $d)) -eq "simpleterm-test" -and (Test-Path -LiteralPath $d)) { Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue }
$left = @(Ours | ForEach-Object { "process " + $_.ProcessId + " " + $_.CommandLine })
if ((Test-Path -LiteralPath $d) -and "'"${WIN_REMOTE_KEEP:-0}"'" -ne "1") { $left += "folder " + $d }
if ("'"${WIN_REMOTE_KEEP:-0}"'" -eq "1") { "kept: " + $d }
if ($left.Count) { "left: " + ($left -join "; ") } else { "left: none" }' | tr -d '\r'
}
trap cleanup EXIT
trap 'exit 130' INT TERM

rd=$(remote_ps "$pre"'$ErrorActionPreference = "Stop"
$b = Join-Path $env:USERPROFILE "simpleterm-test"
if (-not (Test-Path -LiteralPath $b)) { New-Item -ItemType Directory -Path $b | Out-Null }
$d = Join-Path $b "'"$name"'"
if (Test-Path -LiteralPath $d) { throw "$d exists" }
New-Item -ItemType Directory -Path $d | Out-Null
[Console]::Out.Write($d)' | tr -d '\r')
case $rd in
  *"$name") ;;
  *) echo "could not make the remote folder (got: $rd)" >&2; exit 1 ;;
esac
rq=$(printf '%s' "$rd" | sed "s/'/''/g")    # inside a PowerShell '...' string
rs=$(printf '%s' "$rd" | tr '\\' '/')       # for scp

zip="$local_dir/$name.zip"
git -C "$here" archive --format=zip -o "$zip" HEAD
mkdir "$local_dir/$name"
git -C "$here" archive HEAD | tar -x -C "$local_dir/$name"
(cd "$local_dir/$name" && CGO_ENABLED=0 GOOS=windows GOARCH="${WIN_ARCH:-amd64}" go build -tags hooktest -trimpath -o "$local_dir/$name.exe" ./cmd/simpleterm-hook)
echo "== $(git -C "$here" rev-parse --short HEAD) to $rd"
$SCP $SSHO -q "$zip" "$target:$rs/st.zip"
$SCP $SSHO -q "$local_dir/$name.exe" "$target:$rs/simpleterm-hook.exe"

remote_ps "$pre"'$ErrorActionPreference = "Stop"
$d = '"'$rq'"'
Expand-Archive -LiteralPath (Join-Path $d "st.zip") -DestinationPath (Join-Path $d "tree")
$t = Join-Path $d "tmp"
New-Item -ItemType Directory -Path $t | Out-Null
$env:TEMP = $t; $env:TMP = $t
foreach ($k in "CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME", "XDG_CONFIG_HOME") { Remove-Item -LiteralPath ("Env:" + $k) -ErrorAction SilentlyContinue }
$a = '"'-3 -I tests\run_tests.py --bin ..\simpleterm-hook.exe --openssl \"C:\Program Files\Git\usr\bin\openssl.exe\"$extra'"'
$p = Start-Process -FilePath py -ArgumentList $a -WorkingDirectory (Join-Path $d "tree") -NoNewWindow -PassThru -RedirectStandardOutput (Join-Path $d "out.txt") -RedirectStandardError (Join-Path $d "err.txt")
[void]$p.Handle
$p.WaitForExit()
"exit=" + $p.ExitCode' | tr -d '\r' >"$local_dir/$name.exit" || true

fetch
cat "$out"
if [ -s "$out.err" ]; then echo "== stderr"; cat "$out.err"; fi
code=$(sed -n 's/^exit=//p' "$local_dir/$name.exit")
echo "== remote exit ${code:-unknown}; output: $out"
cleanup
[ "${code:-1}" = 0 ]
