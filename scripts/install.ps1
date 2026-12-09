# Installs simpleterm-hook, the program the SimpleTerm agent hooks run, for this user: takes the
# file for this system from the GitHub release, checks its SHA-256 against the release's
# SHA256SUMS and has it put itself into %USERPROFILE%\.simpleterm\bin. Nothing else is changed.
#   powershell -ExecutionPolicy Bypass -File install.ps1 [version]      (default: the newest release)
param([string]$Version = '')

& {
  param([string]$Version)
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue'
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
  $base = $env:SIMPLETERM_HOOK_RELEASES
  if (-not $base) { $base = 'https://github.com/AhMunGa/simpleterm-agent-hooks/releases' }
  if ($Version) { $base += '/download/v' + $Version.TrimStart('v') } else { $base += '/latest/download' }
  $cpu = $env:PROCESSOR_ARCHITEW6432
  if (-not $cpu) { $cpu = $env:PROCESSOR_ARCHITECTURE }
  $arch = if ($cpu -eq 'ARM64') { 'arm64' } else { 'amd64' }
  $name = "simpleterm-hook-windows-$arch.exe"
  $tmp = Join-Path ([IO.Path]::GetTempPath()) ('simpleterm-' + [Guid]::NewGuid().ToString('N'))
  [void](New-Item -ItemType Directory -Path $tmp)
  try {
    $sums = Join-Path $tmp 'SHA256SUMS'
    $file = Join-Path $tmp $name
    Invoke-WebRequest -UseBasicParsing -Uri "$base/SHA256SUMS" -OutFile $sums
    $want = Get-Content -LiteralPath $sums | ForEach-Object { if ($_ -match '^([0-9a-f]{64}) [ *](.+)$' -and $Matches[2] -eq $name) { $Matches[1] } } | Select-Object -First 1
    if (-not $want) { throw "the release has no program for windows-$arch" }
    Invoke-WebRequest -UseBasicParsing -Uri "$base/$name" -OutFile $file
    $sha = [Security.Cryptography.SHA256]::Create()
    $s = [IO.File]::OpenRead($file)
    try { $got = -join ($sha.ComputeHash($s) | ForEach-Object { $_.ToString('x2') }) } finally { $s.Dispose() }
    if ($got -ne $want) { throw "the SHA-256 of $name does not match the release: not installed" }
    & $file self-update --install
    if ($LASTEXITCODE -ne 0) { throw 'the program could not install itself' }
  } finally {
    Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
  }
} $Version
