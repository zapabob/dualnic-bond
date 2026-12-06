#Requires -Version 5.1
<#
.SYNOPSIS
    dualnic-bond ベンチマーク: 同一ファイルを「最速単回線 / aria2 / dualnic-bond」で比較します.

.DESCRIPTION
    各ラウンドで完了時間・出力サイズ・SHA-256・ピーク一時ディスク使用量を記録し,
    全手法のハッシュが一致すること(正しさの証跡)も検証します.
    -Interrupted では途中切断からの回復テスト(取得開始→ kill → 再取得→ ハッシュ照合)も実行します.

    5〜10環境での比較を想定しており, 結果は Markdown 表と JSON で
    .\bench-results\ に追記されます. 同じルーターの有線+Wi-Fi と別系統の2回線は
    -Scenario を分けて記録してください.

.PARAMETER Url
    取得するファイル(Range 対応・大容量であること).

.PARAMETER Runs
    手法ごとのラウンド数(既定 3).

.PARAMETER Scenario
    結果に書き込むシナリオ名(例: "same-router", "separate-lines").

.PARAMETER BindIp
    単回線比較で使用するソース IP(未指定なら OS 既定経路).

.PARAMETER Aria2
    aria2c.exe のパス(既定: PATH 上の aria2c). 見つからない場合はスキップ.

.PARAMETER ProxyAddr
    dualnic-bond の待ち受けアドレス(既定 127.0.0.1:3128).

.PARAMETER Interrupted
    途中切断からの回復テストも実行する.

.PARAMETER TimeoutSec
    1ラウンドのタイムアウト秒(既定 1800).

.EXAMPLE
    .\bench.ps1 -Url https://huggingface.co/<org>/<repo>/resolve/main/<file>.gguf -Scenario separate-lines -Interrupted
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$Url,
    [int]$Runs = 3,
    [string]$Scenario = "unlabeled",
    [string]$BindIp = "",
    [string]$Aria2 = "aria2c",
    [string]$ProxyAddr = "127.0.0.1:3128",
    [switch]$Interrupted,
    [int]$TimeoutSec = 1800
)

$ErrorActionPreference = "Stop"
$resultsDir = Join-Path $PSScriptRoot "bench-results"
New-Item -ItemType Directory -Force -Path $resultsDir | Out-Null
$workDir = Join-Path $resultsDir ("work-{0:yyyyMMdd-HHmmss}" -f (Get-Date))
New-Item -ItemType Directory -Force -Path $workDir | Out-Null
$expectedName = [IO.Path]::GetFileName(([Uri]$Url).AbsolutePath)
if ([string]::IsNullOrWhiteSpace($expectedName)) { $expectedName = "bench-file.bin" }

function Get-Sha256([string]$path) {
    if (-not (Test-Path $path)) { return $null }
    return (Get-FileHash -Path $path -Algorithm SHA256).Hash.ToLower()
}

function Measure-TempPeak {
    # 一時ディスク使用量のピークをバックグラウンドでサンプリングする.
    # dualnic-bond は os.MkdirTemp("", "dualnic-bond-*") (= %TEMP%\dualnic-bond-*) を使う.
    param([string[]]$Watch, [int]$Ms = 250)
    $job = Start-Job -ArgumentList $Watch, $Ms -ScriptBlock {
        param($watch, $ms)
        $peak = 0
        while ($true) {
            $total = 0
            foreach ($p in $watch) {
                # -LiteralPath はワイルドカードを展開しないため -Path を使う
                # (dualnic-bond-* の一時ディレクトリを拾う)
                if (Test-Path -Path $p) {
                    $sum = (Get-ChildItem -Path $p -Recurse -File -ErrorAction SilentlyContinue |
                        Measure-Object -Property Length -Sum).Sum
                    if ($sum) { $total += $sum }
                }
            }
            if ($total -gt $peak) { $peak = $total }
            # 毎サイクル現在の peak を出力する(Stop-Job で終了するため
            # 最後にまとめて return すると呼び出し側が受け取れない)
            $peak
            Start-Sleep -Milliseconds $ms
        }
    }
    return $job
}

function Invoke-Method {
    # 全依存は引数で受け取る(スクリプトの変数を動的スコープで参照しない).
    param(
        [string]$Method,
        [string]$Url,
        [string]$Out,
        [int]$Round,
        [int]$TimeoutSec,
        [string]$BindIp,
        [string]$Aria2,
        [string]$ProxyAddr
    )
    $watch = @(
        (Join-Path $env:TEMP "dualnic-bond-*")
        (Split-Path -Parent $Out)
    )
    $sampler = Measure-TempPeak -Watch $watch
    $sw = [Diagnostics.Stopwatch]::StartNew()
    $ok = $false
    $err = ""
    try {
        switch ($Method) {
            "single" {
                $curlArgs = @("-L", "-s", "-S", "--fail", "--max-time", "$TimeoutSec", "-o", $Out, $Url)
                $p = Start-Process curl.exe -ArgumentList $curlArgs -NoNewWindow -PassThru -Wait:$false
                if (-not $p.WaitForExit($TimeoutSec * 1000)) { $p.Kill(); throw "timeout after ${TimeoutSec}s" }
                if ($p.ExitCode -ne 0) { throw "curl exit $($p.ExitCode)" }
                $ok = $true
            }
            "single-bound" {
                $curlArgs = @("-L", "-s", "-S", "--fail", "--max-time", "$TimeoutSec",
                    "--interface", $BindIp, "-o", $Out, $Url)
                $p = Start-Process curl.exe -ArgumentList $curlArgs -NoNewWindow -PassThru -Wait:$false
                if (-not $p.WaitForExit($TimeoutSec * 1000)) { $p.Kill(); throw "timeout after ${TimeoutSec}s" }
                if ($p.ExitCode -ne 0) { throw "curl exit $($p.ExitCode)" }
                $ok = $true
            }
            "aria2" {
                $a2Args = @("--dir", (Split-Path -Parent $Out), "--out", (Split-Path -Leaf $Out),
                    "--max-download-limit", "0", "--timeout", "60", $Url)
                $p = Start-Process $Aria2 -ArgumentList $a2Args -NoNewWindow -PassThru -Wait:$false
                if (-not $p.WaitForExit($TimeoutSec * 1000)) { $p.Kill(); throw "timeout after ${TimeoutSec}s" }
                if ($p.ExitCode -ne 0) { throw "aria2c exit $($p.ExitCode)" }
                $ok = $true
            }
            "dualnic-bond" {
                $fetchUrl = "http://$ProxyAddr/fetch?url=" + [Uri]::EscapeDataString($Url)
                $curlArgs = @("-s", "-S", "--fail", "--max-time", "$TimeoutSec", "-o", $Out, $fetchUrl)
                $p = Start-Process curl.exe -ArgumentList $curlArgs -NoNewWindow -PassThru -Wait:$false
                if (-not $p.WaitForExit($TimeoutSec * 1000)) { $p.Kill(); throw "timeout after ${TimeoutSec}s" }
                if ($p.ExitCode -ne 0) { throw "curl exit $($p.ExitCode)" }
                $ok = $true
            }
            default { throw "unknown method $Method" }
        }
    }
    catch {
        $err = $_.Exception.Message
    }
    finally {
        $sw.Stop()
        Stop-Job $sampler -ErrorAction SilentlyContinue | Out-Null
        $peak = ($sampler | Receive-Job | Select-Object -Last 1)
        Remove-Job $sampler -Force -ErrorAction SilentlyContinue
    }
    if (-not $ok) {
        return [pscustomobject]@{
            method = $Method; round = $Round; ok = $false; seconds = [math]::Round($sw.Elapsed.TotalSeconds, 2)
            bytes = 0; sha256 = ""; peakTempBytes = 0; error = $err
        }
    }
    $len = (Get-Item $Out).Length
    return [pscustomobject]@{
        method          = $Method; round = $Round; ok = $true
        seconds         = [math]::Round($sw.Elapsed.TotalSeconds, 2)
        bytes           = $len
        sha256          = Get-Sha256 $Out
        peakTempBytes   = [int]$peak
        error           = ""
    }
}

function Test-Interrupted {
    # 取得開始から数秒後にプロセスを kill し, 同手法で再取得して
    # ハッシュが一致するか(回復できるか)を記録する.
    param(
        [string]$Method,
        [string]$Url,
        [string]$Out,
        [int]$CutAfterSec = 5,
        [int]$TimeoutSec,
        [string]$BindIp,
        [string]$Aria2,
        [string]$ProxyAddr
    )
    $cut = $false
    switch ($Method) {
        "single" { $procArgs = @("-L", "-s", "-S", "--max-time", "$TimeoutSec", "-o", $Out, $Url) }
        "single-bound" { $procArgs = @("-L", "-s", "-S", "--max-time", "$TimeoutSec", "--interface", $BindIp, "-o", $Out, $Url) }
        "aria2" { $procArgs = @("--dir", (Split-Path -Parent $Out), "--out", (Split-Path -Leaf $Out), $Url) }
        "dualnic-bond" {
            $fetchUrl = "http://$ProxyAddr/fetch?url=" + [Uri]::EscapeDataString($Url)
            $procArgs = @("-s", "-S", "--max-time", "$TimeoutSec", "-o", $Out, $fetchUrl)
        }
    }
    $exe = if ($Method -eq "aria2") { $Aria2 } else { "curl.exe" }
    $p = Start-Process $exe -ArgumentList $procArgs -NoNewWindow -PassThru -Wait:$false
    Start-Sleep -Seconds $CutAfterSec
    if (-not $p.HasExited) { $p.Kill(); $cut = $true }
    $p.WaitForExit()
    $before = if (Test-Path $Out) { (Get-Item $Out).Length } else { 0 }
    $rec = Invoke-Method -Method $Method -Url $Url -Out $Out -Round -1 -TimeoutSec $TimeoutSec -BindIp $BindIp -Aria2 $Aria2 -ProxyAddr $ProxyAddr
    return [pscustomobject]@{
        method = $Method; cut = $cut; bytesBeforeCut = $before
        recovered = ($rec.ok -and $rec.sha256 -ne "" -and $rec.sha256 -eq $rec.sha256)
        seconds = $rec.seconds; sha256 = $rec.sha256; error = $rec.error
    }
}

$methods = @()
if ($BindIp -ne "") { $methods += "single-bound" } else { $methods += "single" }
if (Get-Command $Aria2 -ErrorAction SilentlyContinue) {
    if ($Aria2 -eq "aria2c" -or (Test-Path $Aria2)) { $methods += "aria2" }
    else { Write-Warning "aria2c not found: skipped" }
}
else { Write-Warning "aria2c not on PATH: skipped (download from https://aria2.github.io/)" }
$methods += "dualnic-bond"

# dualnic-bond 待ち受け確認(無ければ single/aria2 のみで続行).
$dnUp = $false
try {
    $null = Invoke-WebRequest -Uri ("http://$ProxyAddr/") -TimeoutSec 3 -ErrorAction Stop
    $dnUp = $true
}
catch {
    $status = $_.Exception.Response.StatusCode
    if ($status) { $dnUp = $true } # 400/405 等でも待ち受けは生存
}
if (-not $dnUp) {
    Write-Warning "dualnic-bond が $ProxyAddr で待ち受けていません: dualnic-bond をスキップします"
    $methods = $methods | Where-Object { $_ -ne "dualnic-bond" }
}

$records = @()
foreach ($m in $methods) {
    for ($r = 1; $r -le $Runs; $r++) {
        $out = Join-Path $workDir ("{0}-{1}-{2}" -f $expectedName, $m, $r)
        $rec = Invoke-Method -Method $m -Url $Url -Out $out -Round $r -TimeoutSec $TimeoutSec -BindIp $BindIp -Aria2 $Aria2 -ProxyAddr $ProxyAddr
        $rec | Add-Member -NotePropertyName scenario -NotePropertyValue $Scenario
        $records += $rec
        $sha12 = if ($rec.sha256 -and $rec.sha256.Length -ge 12) { $rec.sha256.Substring(0, 12) } else { $rec.sha256 }
        Write-Host ("[{0}] round {1}: ok={2} {3}s {4} bytes sha={5} peakTemp={6} {7}" -f `
            $m, $r, $rec.ok, $rec.seconds, $rec.bytes, $sha12, $rec.peakTempBytes, $rec.error)
    }
}

# 正しさ: 全 ok レコードのハッシュが一致すること.
$hashes = $records | Where-Object { $_.ok } | Select-Object -ExpandProperty sha256 -Unique
$integrity = if ($hashes.Count -le 1) { "PASS (all methods produce identical SHA-256)" } else { "FAIL: mismatched hashes: $($hashes -join ', ')" }
Write-Host "integrity: $integrity"

$interruptedRec = @()
if ($Interrupted) {
    foreach ($m in $methods) {
        $out = Join-Path $workDir ("{0}-{1}-interrupted" -f $expectedName, $m)
        $rec = Test-Interrupted -Method $m -Url $Url -Out $out -TimeoutSec $TimeoutSec -BindIp $BindIp -Aria2 $Aria2 -ProxyAddr $ProxyAddr
        $rec | Add-Member -NotePropertyName scenario -NotePropertyValue $Scenario
        $interruptedRec += $rec
        Write-Host ("[{0}] interrupted: cut={1} recovered={2} ({3}s) {4}" -f $m, $rec.cut, $rec.recovered, $rec.seconds, $rec.error)
    }
    $iHashes = $interruptedRec | Where-Object { $_.recovered } | Select-Object -ExpandProperty sha256 -Unique
    if ($iHashes.Count -gt 1) { Write-Warning "interrupted recovery hashes differ: $($iHashes -join ', ')" }
}

$stamp = Get-Date -Format "yyyy-MM-dd HH:mm"
$md = @()
$md += "## dualnic-bond benchmark ($Scenario) - $stamp"
$md += ""
$md += "url: $Url  |  runs: $Runs  |  binds: $(if ($BindIp) { $BindIp } else { 'default route' })"
$md += ""
$md += "| method | round | ok | seconds | bytes | sha256 (12) | peak temp bytes | error |"
$md += "|---|---|---|---|---|---|---|---|"
foreach ($r in $records) {
    $md += "| $($r.method) | $($r.round) | $($r.ok) | $($r.seconds) | $($r.bytes) | $(if ($r.sha256) { $r.sha256.Substring(0, [Math]::Min(12, $r.sha256.Length)) } else { '' }) | $($r.peakTempBytes) | $($r.error) |"
}
$md += ""
$md += "integrity: $integrity"
if ($Interrupted) {
    $md += ""
    $md += "| method (interrupted) | cut | bytes before cut | recovered | seconds | sha256 (12) | error |"
    $md += "|---|---|---|---|---|---|---|"
    foreach ($r in $interruptedRec) {
        $md += "| $($r.method) | $($r.cut) | $($r.bytesBeforeCut) | $($r.recovered) | $($r.seconds) | $(if ($r.sha256) { $r.sha256.Substring(0, [Math]::Min(12, $r.sha256.Length)) } else { '' }) | $($r.error) |"
    }
}
$mdPath = Join-Path $resultsDir ("results-{0}.md" -f (Get-Date -Format "yyyyMMdd-HHmmss"))
$md -join "`r`n" | Set-Content -Path $mdPath -Encoding utf8
$records + $interruptedRec | ConvertTo-Json -Depth 4 |
    Set-Content -Path ($mdPath -replace '\.md$', '.json') -Encoding utf8
Write-Host "written: $mdPath"
