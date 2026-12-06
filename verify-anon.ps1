#Requires -Version 5.1
<#
.SYNOPSIS
    dualnic-bond の匿名化が効いているかを出口IPで検証します.

.DESCRIPTION
    ダイレクト(プロキシ経由なし)と dualnic-bond 経由で同じエコーURLを取得し、
    出口IPを比較します。両者が同じ場合は匿名化が効いていない(設定ミスか
    ホップ未接続)可能性が高いです。

    Tor経由ではサンプルごとに出口IPが変わるのが正常です(-Samples 2 で確認)。
    ループバックだけの検査用チェーンでは両者が同じアドレスになります
    (出口がこのマシンなので)。その場合はTor/VPN経路で再実行してください。

.PARAMETER ProxyAddr
    dualnic-bond の待ち受けアドレス(既定 127.0.0.1:3128).

.PARAMETER EchoUrl
    自分の外向けIPを返すURL(既定 https://api.ipify.org).

.PARAMETER Samples
    プロキシ経由の取得回数(既定 2). Torの出口ローテーション確認用.

.PARAMETER TorCheck
    出口IP比較に加えて check.torproject.org の判定(判断の正)も取得する.
    VPNホップの場合はTor判定が陰性でも設定ミスではないので、参考情報として扱う.

.EXAMPLE
    .\verify-anon.ps1
.EXAMPLE
    .\verify-anon.ps1 -ProxyAddr 127.0.0.1:13128 -Samples 3 -TorCheck
#>
[CmdletBinding()]
param(
    [string]$ProxyAddr = "127.0.0.1:3128",
    [string]$EchoUrl = "https://api.ipify.org",
    [int]$Samples = 2,
    [switch]$TorCheck
)

$ErrorActionPreference = "Stop"
$torCheckUrl = "https://check.torproject.org/"

function Get-ExitIp {
    # switch で判定する(string にして $false を渡すと "False"(非空)=真になり、
    # direct サンプルまでプロキシ経路になってしまう)
    param([switch]$ViaProxy)
    if ($ViaProxy) {
        $curlArgs = @("-s", "--max-time", "20", "-x", "http://$ProxyAddr", $EchoUrl)
    }
    else {
        $curlArgs = @("-s", "--max-time", "20", $EchoUrl)
    }
    $out = & curl.exe @curlArgs 2>$null
    if ($LASTEXITCODE -ne 0 -or -not $out) {
        $via = if ($ViaProxy) { "proxy $ProxyAddr" } else { "direct" }
        throw "request failed (curl exit $LASTEXITCODE) via $via"
    }
    return ($out | Out-String).Trim()
}

function Get-TorDetection {
    # check.torproject.org の見出しから Tor 判定を读み取る.
    # "Congratulations. This browser is configured to use Tor." = positive
    # "Sorry. You are not using Tor." = negative
    param([switch]$ViaProxy)
    if ($ViaProxy) {
        $curlArgs = @("-s", "-L", "--max-time", "30", "-x", "http://$ProxyAddr", $torCheckUrl)
    }
    else {
        $curlArgs = @("-s", "-L", "--max-time", "30", $torCheckUrl)
    }
    $html = & curl.exe @curlArgs 2>$null
    if ($LASTEXITCODE -ne 0 -or -not $html) {
        $via = if ($ViaProxy) { "proxy $ProxyAddr" } else { "direct" }
        throw "check.torproject.org request failed (curl exit $LASTEXITCODE) via $via"
    }
    $text = ($html -join "`n")
    if ($text -match 'Congratulations\. This browser is configured to use Tor\.') {
        return [pscustomobject]@{ tor = $true; label = "Congratulations. This browser is configured to use Tor." }
    }
    if ($text -match 'Sorry\. You are not using Tor\.') {
        return [pscustomobject]@{ tor = $false; label = "Sorry. You are not using Tor." }
    }
    return [pscustomobject]@{ tor = $false; label = "unrecognized response (no verdict line found)" }
}

$direct = Get-ExitIp
$proxyIps = @()
for ($i = 1; $i -le $Samples; $i++) {
    $proxyIps += Get-ExitIp -ViaProxy
}

Write-Host "direct ip      : $direct"
for ($i = 0; $i -lt $proxyIps.Count; $i++) {
    Write-Host ("proxy ip #{0}   : {1}" -f ($i + 1), $proxyIps[$i])
}

$torDirect = $null
$torProxy = $null
if ($TorCheck) {
    $torDirect = Get-TorDetection
    $torProxy = Get-TorDetection -ViaProxy
    Write-Host "tor check (direct) : $($torDirect.label)"
    Write-Host "tor check (proxy)  : $($torProxy.label)"
}

$verdict = "FAIL"
$note = ""
if ($proxyIps | Where-Object { $_ -eq $direct }) {
    $note = "proxy exit equals the direct exit: anonymity is NOT in effect. Check -plan output."
}
elseif (($proxyIps | Select-Object -Unique).Count -gt 1) {
    $verdict = "OK"
    $note = "exit rotates per connection (Tor-like). Direct exit differs from every proxy exit."
}
else {
    $verdict = "OK"
    $note = "proxy exit differs from direct. Same exit every sample (VPN-like / sticky exit)."
}

if ($verdict -eq "OK" -and $TorCheck) {
    # Tor判定はホップ種別による参考情報。Tor経由なのに陰性=設定不備のサイン。
    if ($torProxy.tor) {
        $note += " check.torproject.org confirms Tor (exit relay)."
    }
    else {
        $note += " check.torproject.org: not Tor. Expected for VPN-only hops; if you intended Tor, the hop is not Tor."
    }
}

Write-Host "result         : $verdict"
Write-Host "note           : $note"
if ($verdict -eq "FAIL") { exit 1 }
exit 0